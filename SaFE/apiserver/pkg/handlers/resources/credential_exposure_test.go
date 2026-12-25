/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonjob "github.com/AMD-AIG-AIMA/SAFE/common/pkg/ops_job"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// The routes that write a secret or an addon keep the parameters or the Helm values out of the
// audit record: they hold credentials under names of the user's choice.
func TestCredentialWriteRoutes_AuditWithoutTheValues(t *testing.T) {
	guardEngine(t, false) // sets up the authentication of the real routes
	cli := sharedGuardCluster(t)
	var redacted any
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Next()
		redacted, _ = c.Get("audit-redact-fields")
	})
	InitCustomRouters(e, &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}})

	for _, r := range []struct {
		guardRequest
		field string
		code  int
	}{
		{guardRequest{method: http.MethodPost, path: "/api/v1/secrets", body: `{}`, bearer: "idp-admin"}, "params", http.StatusBadRequest},
		{guardRequest{method: http.MethodPatch, path: "/api/v1/secrets/s1", body: `[]`, bearer: "idp-admin"}, "params", http.StatusBadRequest},
		{guardRequest{method: http.MethodPost, path: "/api/v1/clusters/c1/addons", body: `{}`, bearer: "idp-admin"}, "values", http.StatusBadRequest},
		{guardRequest{method: http.MethodPatch, path: "/api/v1/clusters/c1/addons/none", body: `{}`, bearer: "idp-admin"}, "values", http.StatusNotFound},
	} {
		redacted = nil
		w := r.serve(e)
		require.Equal(t, r.code, w.Code, "%s %s must reach the handler: %s", r.method, r.path, w.Body.String())
		require.Equal(t, []string{r.field}, redacted, "%s %s", r.method, r.path)
	}
}

// captureLogs returns the buffer that receives the logs until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	captured := &bytes.Buffer{}
	klog.LogToStderr(false)
	klog.SetOutput(captured)
	return captured
}

// A secret patch that cannot be parsed is refused without its body in the log.
func TestPatchSecret_MalformedBodyIsNotLogged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	captured := captureLogs(t)

	h, user := newSecretHandlerWithCtrlSecrets(seedGeneralSecret("s1"))
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"params":{"config":"VkFMVUU="}}`))
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "s1")
	h.PatchSecret(c)
	klog.Flush()
	require.Equal(t, http.StatusBadRequest, rsp.Code)
	require.Contains(t, captured.String(), "failed to parse request")
	require.NotContains(t, captured.String(), "VkFMVUU=")
}

// The Helm values of an addon template are for unrestricted system administrators only.
func TestAddonTemplate_ValuesAreForSystemAdministrators(t *testing.T) {
	tpl := &v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tpl-1"}, Spec: v1.AddonTemplateSpec{
		Type: v1.AddonTemplateHelm, URL: "oci://r/c", Version: "1.0", HelmDefaultValues: "password: VALUE"}}
	for user, visible := range map[string]bool{"member1": false, "admin": true} {
		h, _ := accessHandler(t, tpl.DeepCopy())
		c := accessContext(user, http.MethodGet, "")
		c.Set(common.Name, "tpl-1")
		got, err := h.getAddonTemplate(c)
		require.NoError(t, err, user)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		require.Equal(t, visible, strings.Contains(string(raw), "VALUE"), "%s: %s", user, raw)
	}
}

// The Helm values of an addon, which may hold credentials, are stored on a create and are in
// neither its reply, which the audit record keeps, nor the log of a body that cannot be parsed.
func TestAddonWrites_KeepTheValuesOut(t *testing.T) {
	captured := captureLogs(t)
	h, _ := accessHandler(t, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, newHelmAddon("addon-1"),
		&v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tpl-1"}, Spec: v1.AddonTemplateSpec{
			Type: v1.AddonTemplateHelm, URL: "oci://r/c", Version: "1.0", HelmDefaultValues: "password: VALUE"}})
	write := func(method, body string) (any, error) {
		c := accessContext("admin", method, body)
		c.Set(common.Name, "c1")
		if method == http.MethodPost {
			return h.createAddon(c)
		}
		c.Params = gin.Params{{Key: common.AddonName, Value: "addon-1"}}
		return h.patchAddon(c)
	}

	for release, values := range map[string]string{"inherited": "", "own": "token: VALUE"} {
		reply, err := write(http.MethodPost, `{"releaseName":"`+release+`","template":"tpl-1","namespace":"ns","values":"`+values+`"}`)
		require.NoError(t, err, release)
		raw, err := json.Marshal(reply)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"releaseName":"`+release+`"`)
		require.NotContains(t, string(raw), "VALUE", release)
		stored := &v1.Addon{}
		require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: genAddonName("c1", "ns", release)}, stored))
		require.Contains(t, stored.Spec.AddonSource.HelmRepository.Values, "VALUE", release)
	}

	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		captured.Reset()
		_, err := write(method, `{"values":{"password":"VALUE"}}`)
		klog.Flush()
		require.Error(t, err, method)
		require.Contains(t, captured.String(), "failed to parse request", method)
		require.NotContains(t, captured.String(), "VALUE", method)
	}
}

// A value that is not Base64 refuses the write and leaves the stored secret as it is. The error
// names the parameter, not its value.
func TestSecretWrites_RefuseAValueThatIsNotBase64(t *testing.T) {
	const good, bad = "Z29vZA==", "not base64!"
	for name, tc := range map[string]struct {
		typ    v1.SecretType
		params map[view.SecretParam]string
		field  string
	}{
		"image password":  {v1.SecretImage, map[view.SecretParam]string{view.ServerParam: "s", view.UserNameParam: "u", view.PasswordParam: bad}, "password"},
		"ssh password":    {v1.SecretSSH, map[view.SecretParam]string{view.UserNameParam: "u", view.PasswordParam: bad}, "password"},
		"ssh private key": {v1.SecretSSH, map[view.SecretParam]string{view.UserNameParam: "u", view.PrivateKeyParam: bad, view.PublicKeyParam: good}, "privateKey"},
		"ssh public key":  {v1.SecretSSH, map[view.SecretParam]string{view.UserNameParam: "u", view.PrivateKeyParam: good, view.PublicKeyParam: bad}, "publicKey"},
		"general":         {v1.SecretGeneral, map[view.SecretParam]string{"one": good, "two": bad}, "two"},
	} {
		secret := &corev1.Secret{Data: map[string][]byte{"kept": []byte("value")}}
		err := buildSecretData(tc.typ, []map[view.SecretParam]string{tc.params}, secret)
		require.ErrorContains(t, err, tc.field, name)
		require.NotContains(t, err.Error(), bad, name)
		require.Equal(t, map[string][]byte{"kept": []byte("value")}, secret.Data, name)
	}

	gin.SetMode(gin.TestMode)
	h, user := newSecretHandlerWithCtrlSecrets(seedGeneralSecret("s1"))
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"params":[{"token":"not base64!"}]}`))
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "s1")
	h.PatchSecret(c)
	require.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	stored := &corev1.Secret{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Namespace: common.PrimusSafeNamespace, Name: "s1"}, stored))
	require.Equal(t, "abc", string(stored.Data["token"]))

	secret := &corev1.Secret{}
	require.NoError(t, buildSecretData(v1.SecretGeneral, []map[view.SecretParam]string{{"empty": "", "wrapped": "Z29v\nZA=="}}, secret))
	require.Equal(t, map[string][]byte{"empty": {}, "wrapped": []byte("good")}, secret.Data)
}

// The API keys an evaluation job carries among its inputs are neither returned nor logged.
func TestOpsJobInputs_KeepCredentialsOut(t *testing.T) {
	const key = "sk-VALUE"
	resp := cvtToGetOpsJobResponse(&dbclient.OpsJob{
		JobId:  "eval-1",
		Type:   string(v1.OpsJobEvaluationType),
		Inputs: []byte("[" + v1.ParameterModelName + ":m1," + v1.ParameterModelApiKey + ":" + key + "," + v1.ParameterJudgeApiKey + ":" + key + "]"),
	})
	want := []v1.Parameter{{Name: v1.ParameterModelName, Value: "m1"}, {Name: v1.ParameterModelApiKey, Value: "[REDACTED]"},
		{Name: v1.ParameterJudgeApiKey, Value: "[REDACTED]"}}
	require.Equal(t, want, resp.Inputs)

	inputs := []v1.Parameter{{Name: v1.ParameterModelApiKey, Value: key}}
	require.Equal(t, "[REDACTED]", commonjob.WithoutCredentials(inputs)[0].Value)
	require.Equal(t, key, inputs[0].Value, "the job itself keeps the key")
}

// A batch request that names nothing is refused.
func TestBatchRequests_RefuseAnEmptyList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects()
	for name, tc := range map[string]struct {
		body string
		call func(c *gin.Context)
	}{
		"delete nodes":     {`{"nodeIds":[]}`, h.DeleteNodes},
		"delete workloads": {`{"workloadIds":[]}`, h.DeleteWorkloads},
		"stop workloads":   {`{}`, h.StopWorkloads},
	} {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		c.Set(common.UserId, user.Name)
		require.NotPanics(t, func() { tc.call(c) }, name)
		require.Equal(t, http.StatusBadRequest, rsp.Code, "%s: %s", name, rsp.Body.String())
	}
}

// A credential limited in what it may do gets an addon without its Helm values and notes, also
// when it belongs to a system administrator.
func TestAddonValues_AreNotForLimitedCredentials(t *testing.T) {
	addon := newHelmAddon("addon-1")
	addon.Spec.AddonSource.HelmRepository.Values = "password: VALUE"
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Status: "deployed", Values: "password: VALUE", Notes: "VALUE", Description: "error calling fail: VALUE"}
	for name, tc := range map[string]struct {
		limit   func(c *gin.Context)
		visible bool
	}{
		"full":       {func(*gin.Context) {}, true},
		"scoped key": {func(c *gin.Context) { c.Set(common.ScopedApiKey, true) }, false},
		"delegated token": {func(c *gin.Context) {
			c.Set(common.UserType, authority.UserTypeDelegated)
			c.Set(common.ActorClientId, "client")
		}, false},
	} {
		h, _ := accessHandler(t, addon.DeepCopy())
		c := accessContext("admin", http.MethodGet, "")
		c.Params = gin.Params{{Key: common.AddonName, Value: "addon-1"}}
		tc.limit(c)
		one, err := h.getAddon(c)
		require.NoError(t, err, name)
		all, err := h.listAddon(c)
		require.NoError(t, err, name)
		for what, got := range map[string]any{"get": one, "list": all} {
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"status":"deployed"`, "%s with a %s credential", what, name)
			require.Equal(t, tc.visible, strings.Contains(string(raw), "VALUE"), "%s with a %s credential", what, name)
		}
	}
}

// The password of a user is in no log line, whether the request is carried out or cannot be parsed.
func TestUserWrites_PasswordIsNotLogged(t *testing.T) {
	mode := viper.Get("auth.mode")
	viper.Set("auth.mode", "builtin") // passwords exist with the built-in authentication only
	t.Cleanup(func() { viper.Set("auth.mode", mode) })
	captured := captureLogs(t)
	h, _ := accessHandler(t)
	patch := func(body string) error {
		c := accessContext("admin", http.MethodPatch, body)
		c.Set(common.Name, "member1")
		_, err := h.patchUser(c)
		return err
	}
	require.NoError(t, patch(`{"password":"VALUE","email":"a@b.c"}`))
	require.Error(t, patch(`{"password":"VALUE","roles":1}`))
	_, err := h.createUser(accessContext("admin", http.MethodPost, `{"name":"u","password":"VALUE","email":1}`))
	require.Error(t, err)
	klog.Flush()
	require.Contains(t, captured.String(), "patch user, target.user: member1")
	require.Contains(t, captured.String(), "a@b.c")
	require.NotContains(t, captured.String(), "VALUE")
	require.NotContains(t, captured.String(), "VkFMVUU=")
}

// A patch with an empty list of parameters is refused for every type and leaves the secret as it is.
func TestPatchSecret_RefusesEmptyParams(t *testing.T) {
	for _, typ := range []v1.SecretType{v1.SecretImage, v1.SecretSSH, v1.SecretGeneral} {
		secret := &corev1.Secret{Data: map[string][]byte{"kept": []byte("value")}}
		v1.SetLabel(secret, v1.SecretTypeLabel, string(typ))
		require.Error(t, applySecretPatch(secret, &view.PatchSecretRequest{Params: &[]map[view.SecretParam]string{}}), typ)
		require.Equal(t, map[string][]byte{"kept": []byte("value")}, secret.Data, typ)
	}
}

// The credentials among the env of an ops job are shown to its owner and to system administrators.
func TestGetOpsJob_EnvCredentialsAreForTheOwner(t *testing.T) {
	for user, visible := range map[string]bool{"member1": true, "mate": false, "admin": true} {
		h, db := accessHandler(t, genUserFixture("mate", []v1.UserRole{v1.DefaultRole}, []string{"ws1"}, nil))
		db.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), 1, 0).Return([]*dbclient.OpsJob{{JobId: "j1",
			Type: string(v1.OpsJobPreflightType), Workspace: sql.NullString{String: "ws1", Valid: true}, UserId: sql.NullString{String: "member1", Valid: true},
			Env: sql.NullString{String: `{"HF_TOKEN":"VALUE","MODE":"fast"}`, Valid: true}}}, nil)
		c := accessContext(user, http.MethodGet, "")
		c.Set(common.Name, "j1")
		job, err := h.getOpsJob(c)
		require.NoError(t, err, user)
		raw, err := json.Marshal(job)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"MODE":"fast"`, user)
		require.Equal(t, visible, strings.Contains(string(raw), "VALUE"), "%s: %s", user, raw)
	}
}

// The log of a workload patch names its env variables and shows no credential among them.
func TestPatchWorkloadLog_ShowsNoEnvCredential(t *testing.T) {
	env := map[string]string{"OPENAI_API_KEY": "VALUE", "DB": "postgresql://db/app?user=u&password=SECRET", "MODE": "fast"}
	raw, err := json.Marshal(sanitizePatchWorkloadRequestForLog(&view.PatchWorkloadRequest{Env: &env}))
	require.NoError(t, err)
	require.Contains(t, string(raw), "OPENAI_API_KEY")
	require.Contains(t, string(raw), "MODE")
	require.NotContains(t, string(raw), "VALUE")
	require.NotContains(t, string(raw), "SECRET")
	require.NotContains(t, string(raw), `"MODE":"fast"`)
	require.Equal(t, "VALUE", env["OPENAI_API_KEY"], "the request keeps the value")
}

// The command of an evaluation that takes its API keys from no Secret is returned without them; one
// that takes them from its environment, and that of any other workload, is returned as it is. The
// description of the workload does not decide whether the keys are hidden. Shell expansions stay.
func TestGetWorkload_EvaluationCommandShowsNoKey(t *testing.T) {
	const old = `timeout 60 evalscope eval --model m1 --api-key sk-VALUE --datasets d ` +
		`--judge-model-args '{"api_key":"sk\"VALUE","api_url":"http://j","model_id":"j1"}'`
	const spaced = `timeout 60 evalscope eval --model m1 --api-key first --second SECRET --datasets d`
	const quoted = `timeout 60 evalscope eval --model m1 --api-key "sk VALUE" --datasets d ` +
		`--judge-model-args '{"api_key":"sk\"VALUE","api_url":"http://j","model_id":"j1"}'`
	const singleQuoted = `timeout 60 evalscope eval --model m1 --api-key 'sk VALUE' --datasets d`
	const current = `timeout 60 evalscope eval --model "m1" --api-key "$EVAL_MODEL_API_KEY" --judge-model-args "$EVAL_JUDGE_MODEL_ARGS"`
	const userEnv = `evalscope eval --api-key $OPENAI_API_KEY --datasets d`
	const other = `myjob --api-key sk-VALUE`
	for _, tc := range []struct{ name, description, command, want string }{
		{"legacy", commonworkload.EvaluationDescription, old,
			`timeout 60 evalscope eval --model m1 --api-key [REDACTED]`},
		{"spaced", commonworkload.EvaluationDescription, spaced,
			`timeout 60 evalscope eval --model m1 --api-key [REDACTED]`},
		{"quoted", commonworkload.EvaluationDescription, quoted,
			`timeout 60 evalscope eval --model m1 --api-key "[REDACTED]"`},
		{"single-quoted", commonworkload.EvaluationDescription, singleQuoted,
			`timeout 60 evalscope eval --model m1 --api-key '[REDACTED]'`},
		{"current", commonworkload.EvaluationDescription, current, current},
		{"user-env", "mine", userEnv, userEnv},
		{"renamed", "mine", old, `timeout 60 evalscope eval --model m1 --api-key [REDACTED]`},
		{"other", "mine", other, other},
	} {
		h, db := accessHandler(t)
		db.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		db.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		got := h.cvtDBWorkloadToGetResponse(context.Background(), genMockUser(), nil, &dbclient.Workload{WorkloadId: "eval-1",
			GVK: `{"kind":"Job","version":"v1"}`, Resource: `{"replica":1}`, EntryPoint: base64.StdEncoding.EncodeToString([]byte(tc.command)),
			Description: sql.NullString{String: tc.description, Valid: true}})
		require.Equal(t, []string{tc.want}, got.EntryPoints, tc.name)
	}
}

// What Helm says of a failed service is shown to those who get the Helm values; others get the
// reason of the failure.
func TestAddonSuite_HelmErrorsAreForSystemAdministrators(t *testing.T) {
	failed := func(name string, reason v1.SuiteServiceReason, message string) v1.SuiteClusterStatus {
		return v1.SuiteClusterStatus{Name: name, Phase: v1.SuiteClusterFailed, Message: "db: " + message,
			Services: []v1.SuiteServiceStatus{{Name: "db", Phase: v1.SuiteServiceFailed, Reason: reason, Message: message}}}
	}
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: v1.AddonSuiteStatus{
		Clusters: []v1.SuiteClusterStatus{failed("c1", v1.SuiteServiceHelmFailed, "error calling fail: VALUE"),
			failed("c2", v1.SuiteServiceInvalidValues, "cannot render: VALUE"), failed("c3", v1.SuiteServiceTimeout, "not ready after 5m")},
		Conditions: []metav1.Condition{{Type: v1.AddonSuiteConditionReady, Status: metav1.ConditionFalse, Message: "c1: db: error calling fail: VALUE"}}}}
	for user, visible := range map[string]bool{"member1": false, "admin": true} {
		h, _ := accessHandler(t, suite.DeepCopy())
		c := accessContext(user, http.MethodGet, "")
		c.Set(common.Name, "s1")
		got, err := h.getAddonSuite(c)
		require.NoError(t, err, user)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		require.Equal(t, visible, strings.Contains(string(raw), "VALUE"), "%s: %s", user, raw)
		require.Contains(t, string(raw), `"reason":"HelmFailed"`, user)
		require.Contains(t, string(raw), "db: not ready after 5m", user)
	}
}

// The lists give no way to find out the credentials that their answers hide: not by the order of the environments, and not
// by a filter for the value of a credential. Other values, and the names, stay filters.
func TestListsDoNotTellHiddenEnvValues(t *testing.T) {
	for _, tags := range []map[string]string{dbclient.GetWorkloadFieldTags(), dbclient.GetOpsJobFieldTags()} {
		env := dbclient.GetFieldTag(tags, "Env")
		require.NotEmpty(t, env)
		for _, by := range []string{"env", " Env ", env} {
			order := buildOrderBy(by, dbclient.ASC, tags)
			require.Len(t, order, 1, by)
			require.Contains(t, order[0], dbclient.GetFieldTag(tags, "CreationTime"))
		}
	}
	for query, refused := range map[string]bool{
		"envKey=HF_TOKEN&envValue=guess":                          true,
		"envKey=%20HF_TOKEN%20&envValue=guess":                    true,
		"envKey=DATABASE_URL&envValue=postgres%3A%2F%2Fu%3Ap%40h": true,
		"envKey=HF_TOKEN":                                         false,
		"envKey=MODE&envValue=train":                              false,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workloads?"+query, nil)
		_, err := parseListWorkloadQuery(c)
		require.Equal(t, refused, err != nil, "%s: %v", query, err)
	}
}
