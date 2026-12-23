/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// The routes that write a secret keep its parameters out of the audit record: a general secret
// holds its values under names of the user's choice.
func TestSecretWriteRoutes_AuditWithoutTheParameters(t *testing.T) {
	guardEngine(t, false) // sets up the authentication of the real routes
	cli := sharedGuardCluster(t)
	var redacted any
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Next()
		redacted, _ = c.Get("audit-redact-fields")
	})
	InitCustomRouters(e, &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}})

	for _, r := range []guardRequest{
		{method: http.MethodPost, path: "/api/v1/secrets", body: `{}`, bearer: "idp-admin"},
		{method: http.MethodPatch, path: "/api/v1/secrets/s1", body: `[]`, bearer: "idp-admin"},
	} {
		redacted = nil
		w := r.serve(e)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s must reach the handler: %s", r.method, w.Body.String())
		require.Equal(t, []string{"params"}, redacted, "%s %s", r.method, r.path)
	}
}

// A secret patch that cannot be parsed is refused without its body in the log.
func TestPatchSecret_MalformedBodyIsNotLogged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	state := klog.CaptureState()
	defer state.Restore()
	var captured bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&captured)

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
	require.Equal(t, "[REDACTED]", withoutCredentials(inputs)[0].Value)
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
