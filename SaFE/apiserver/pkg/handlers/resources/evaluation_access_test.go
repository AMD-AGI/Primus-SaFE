/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// accessHandler serves the roles of the chart to a member of ws1, a member of ws2 and a system
// administrator.
func accessHandler(t *testing.T, objs ...client.Object) (*Handler, *mock_client.MockInterface) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("db.enable", "") })
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	all := append(authtest.ChartRoles(t),
		genUserFixture("member1", []v1.UserRole{v1.DefaultRole}, []string{"ws1"}, nil),
		genUserFixture("member2", []v1.UserRole{v1.DefaultRole}, []string{"ws2"}, nil),
		genUserFixture("admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil))
	for _, ws := range []string{"ws1", "ws2"} {
		all = append(all, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: ws}, Spec: v1.WorkspaceSpec{Cluster: "c1"}})
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(all, objs...)...).WithStatusSubresource(&v1.Workload{}).Build()
	db := mock_client.NewMockInterface(gomock.NewController(t))
	return &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}, dbClient: db}, db
}

func accessContext(user, method, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	c.Set(common.UserId, user)
	return c
}

// An evaluation runs in a workspace its creator may create workloads in, on models, workloads
// and datasets the creator may read. A refused one leaves no task behind.
func TestEvaluation_ChecksWhatItUses(t *testing.T) {
	models := map[string]*dbclient.Model{
		"private": {ID: "private", DisplayName: "private", SourceURL: "http://m", Workspace: "ws1", UserId: "member1"},
		"public":  {ID: "public", DisplayName: "public", SourceURL: "http://m"},
	}
	datasets := map[string]*dbclient.Dataset{
		"shared": {DatasetId: "shared", DisplayName: "d", DatasetType: "evaluation",
			LocalPaths: `[{"workspace":"ws1","status":"Ready"},{"workspace":"ws2","status":"Ready"}]`},
		"private": {DatasetId: "private", DisplayName: "d", DatasetType: "evaluation", Workspace: "ws1", UserId: "member1"},
	}
	type request struct{ service, serviceType, dataset, workspace, judge, judgeType string }
	tests := []struct {
		name, user    string
		req           request
		wantWorkspace string // empty when the evaluation is refused
	}{
		{"own model", "member1", request{service: "private", dataset: "shared", workspace: "ws1"}, "ws1"},
		{"model of another workspace", "member2", request{service: "private", dataset: "shared", workspace: "ws2"}, ""},
		{"public model", "member2", request{service: "public", dataset: "shared", workspace: "ws2"}, "ws2"},
		{"workspace of others", "member2", request{service: "public", dataset: "shared", workspace: "ws1"}, ""},
		{"workspace is chosen among the user's", "member2", request{service: "public", dataset: "shared"}, "ws2"},
		{"judge model of another workspace", "member2", request{service: "public", dataset: "shared", workspace: "ws2", judge: "private", judgeType: "remote_api"}, ""},
		{"own workload", "member1", request{service: "wl1", serviceType: "local_workload", dataset: "shared"}, "ws1"},
		{"workload of another workspace", "member2", request{service: "wl1", serviceType: "local_workload", dataset: "shared", workspace: "ws2"}, ""},
		{"judge workload of another workspace", "member2", request{service: "public", dataset: "shared", workspace: "ws2", judge: "wl1", judgeType: "local_workload"}, ""},
		{"administrator", "admin", request{service: "private", dataset: "private", workspace: "ws2"}, "ws2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, db := accessHandler(t)
			db.EXPECT().GetModelByID(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Model, error) {
				return models[id], nil
			}).AnyTimes()
			db.EXPECT().GetDataset(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Dataset, error) {
				return datasets[id], nil
			}).AnyTimes()
			db.EXPECT().GetWorkload(gomock.Any(), "wl1").Return(&dbclient.Workload{WorkloadId: "wl1", DisplayName: "wl1", Workspace: "ws1", Cluster: "c1",
				UserId: sql.NullString{String: "member1", Valid: true}}, nil).AnyTimes()
			if tc.wantWorkspace != "" {
				db.EXPECT().UpsertEvaluationTask(gomock.Any(), gomock.Any()).Return(nil)
				db.EXPECT().UpdateEvaluationTaskOpsJobId(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			}
			if tc.req.serviceType == "" {
				tc.req.serviceType = "remote_api"
			}
			inputs := []v1.Parameter{
				{Name: v1.ParameterEvalServiceId, Value: tc.req.service},
				{Name: v1.ParameterEvalServiceType, Value: tc.req.serviceType},
				{Name: v1.ParameterEvalBenchmarks, Value: fmt.Sprintf(`[{"datasetId":%q}]`, tc.req.dataset)},
			}
			if tc.req.workspace != "" {
				inputs = append(inputs, v1.Parameter{Name: v1.ParameterWorkspace, Value: tc.req.workspace})
			}
			if tc.req.judge != "" {
				inputs = append(inputs, v1.Parameter{Name: "eval.judge", Value: fmt.Sprintf(`{"serviceId":%q,"serviceType":%q}`, tc.req.judge, tc.req.judgeType)})
			}
			body, err := json.Marshal(map[string]any{"name": "eval", "type": "evaluation", "inputs": inputs})
			require.NoError(t, err)

			job, err := h.generateEvaluationJob(accessContext(tc.user, http.MethodPost, string(body)), body)
			if tc.wantWorkspace == "" {
				require.True(t, commonerrors.IsForbidden(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantWorkspace, v1.GetWorkspaceId(job))
		})
	}
}

// An evaluation runs with the judge it names: a judge that cannot be read, looked up or reached
// refuses the evaluation and leaves no task behind.
func TestEvaluation_NeedsTheJudgeItNames(t *testing.T) {
	judgeModel := &dbclient.Model{ID: "judge", DisplayName: "judge", ModelName: "j1", SourceURL: "http://j"}
	unnamed := &dbclient.Model{ID: "judge", DisplayName: "shown", SourceURL: "http://j"}
	judgeWorkload := &dbclient.Workload{WorkloadId: "judge", DisplayName: "judge", Workspace: "ws1", Cluster: "c1",
		UserId: sql.NullString{String: "member1", Valid: true}}
	running := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "judge"}, Spec: v1.WorkloadSpec{Workspace: "ws1"}}
	away := errors.New("db is away")
	for _, tc := range []struct {
		name, judge   string
		model         *dbclient.Model
		workload      *dbclient.Workload
		lookupErr     error
		objs          []client.Object
		wantModelName string // empty when the evaluation is refused
	}{
		{name: "model", judge: `{"serviceId":"judge","serviceType":"remote_api"}`, model: judgeModel, wantModelName: "j1"},
		{name: "workload", judge: `{"serviceId":"judge","serviceType":"local_workload"}`, workload: judgeWorkload, objs: []client.Object{running}, wantModelName: "judge"},
		{name: "model without a model name", judge: `{"serviceId":"judge","serviceType":"remote_api"}`, model: unnamed, wantModelName: "shown"},
		{name: "model lookup fails", judge: `{"serviceId":"judge","serviceType":"remote_api"}`, lookupErr: away},
		{name: "workload lookup fails", judge: `{"serviceId":"judge","serviceType":"local_workload"}`, lookupErr: away},
		{name: "workload is gone from the cluster", judge: `{"serviceId":"judge","serviceType":"local_workload"}`, workload: judgeWorkload},
		{name: "unknown type", judge: `{"serviceId":"judge","serviceType":"remote-api"}`},
		{name: "no type", judge: `{"serviceId":"judge"}`},
		{name: "no service", judge: `{"serviceType":"remote_api"}`},
		{name: "not an object", judge: `judge`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db := accessHandler(t, tc.objs...)
			db.EXPECT().GetModelByID(gomock.Any(), "public").Return(
				&dbclient.Model{ID: "public", DisplayName: "public", ModelName: "m1", SourceURL: "http://m"}, nil).AnyTimes()
			db.EXPECT().GetDataset(gomock.Any(), "shared").Return(&dbclient.Dataset{DatasetId: "shared", DisplayName: "d", DatasetType: "evaluation"}, nil).AnyTimes()
			db.EXPECT().GetModelByID(gomock.Any(), "judge").Return(tc.model, tc.lookupErr).MaxTimes(1)
			db.EXPECT().GetWorkload(gomock.Any(), "judge").Return(tc.workload, tc.lookupErr).MaxTimes(1)
			if tc.wantModelName != "" {
				db.EXPECT().UpsertEvaluationTask(gomock.Any(), gomock.Any()).Return(nil)
				db.EXPECT().UpdateEvaluationTaskOpsJobId(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			}
			job, err := createEvaluation(t, h, "member1", map[string]string{v1.ParameterWorkspace: "ws1", "eval.judge": tc.judge})
			if tc.wantModelName == "" {
				require.ErrorContains(t, err, "judge")
				require.True(t, commonerrors.IsBadRequest(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantModelName, job.GetParameter(v1.ParameterJudgeModel).Value)
			require.NotNil(t, job.GetParameter(v1.ParameterJudgeEndpoint))
		})
	}
}

// createEvaluation creates an evaluation of the model "public" on the dataset "shared".
func createEvaluation(t *testing.T, h *Handler, user string, more map[string]string) (*v1.OpsJob, error) {
	t.Helper()
	inputs := []v1.Parameter{
		{Name: v1.ParameterEvalServiceId, Value: "public"},
		{Name: v1.ParameterEvalServiceType, Value: "remote_api"},
		{Name: v1.ParameterEvalBenchmarks, Value: `[{"datasetId":"shared"}]`},
	}
	for name, value := range more {
		inputs = append(inputs, v1.Parameter{Name: name, Value: value})
	}
	body, err := json.Marshal(map[string]any{"name": "eval", "type": "evaluation", "inputs": inputs})
	require.NoError(t, err)
	return h.generateEvaluationJob(accessContext(user, http.MethodPost, string(body)), body)
}

// An evaluation that names no workspace says so when its dataset is in none the user may use.
func TestEvaluation_SaysThatItNeedsAWorkspace(t *testing.T) {
	for _, user := range []string{"member1", "admin"} {
		h, db := accessHandler(t)
		db.EXPECT().GetModelByID(gomock.Any(), "public").Return(&dbclient.Model{ID: "public", DisplayName: "public", SourceURL: "http://m"}, nil)
		db.EXPECT().GetDataset(gomock.Any(), "shared").Return(&dbclient.Dataset{DatasetId: "shared", DisplayName: "d", DatasetType: "evaluation",
			LocalPaths: `[{"workspace":"ws1","status":"Downloading"}]`}, nil).AnyTimes()
		_, err := createEvaluation(t, h, user, nil)
		require.True(t, commonerrors.IsBadRequest(err), "%s: %v", user, err)
		require.ErrorContains(t, err, "workspace", user)
	}
}

// The names of the inputs are the ones the job is stored with, so the input that is authorized is
// the one that is used.
func TestOpsJobInputs_AreAuthorizedUnderTheirStoredName(t *testing.T) {
	job := genDefaultOpsJob(&view.BaseOpsJobRequest{Name: "dl", Type: v1.OpsJobDownloadType, Inputs: []v1.Parameter{
		{Name: "SECRET", Value: "other"}, {Name: v1.ParameterSecret, Value: "mine"}, {Name: " Dest.Path\n", Value: "Data/A"}}}, genMockUser())
	require.Equal(t, "other", job.GetParameter(v1.ParameterSecret).Value)
	require.Equal(t, "Data/A", job.GetParameter(v1.ParameterDestPath).Value)

	// A prewarm runs in the last workspace of its inputs; its label is the workspace that was authorized.
	h, _ := accessHandler(t)
	body := `{"inputs":[{"name":"image","value":"i"},{"name":"workspace","value":"ws1"},{"name":"WORKSPACE","value":"ws2"}]}`
	job, err := h.generatePrewarmImageJob(accessContext("admin", http.MethodPost, body), []byte(body))
	require.NoError(t, err)
	named := job.GetParameters(v1.ParameterWorkspace)
	require.Equal(t, "ws2", named[len(named)-1].Value)
	require.Equal(t, "ws2", v1.GetWorkspaceId(job))
}

// A preflight that cannot be read, or that holds the mask of a credential another user's job showed,
// is refused with the reason.
func TestPreflight_RefusesWhatItCannotUse(t *testing.T) {
	for body, reason := range map[string]string{
		`{"name":"p","type":"preflight","replica":"2"}`:                             "replica",
		`{"name":"p","type":"preflight","env":{"MODE":"fast","HF_TOKEN":"******"}}`: "HF_TOKEN",
	} {
		h, _ := accessHandler(t)
		_, err := h.generatePreflightJob(accessContext("admin", http.MethodPost, body), []byte(body))
		require.True(t, commonerrors.IsBadRequest(err), "%s: %v", body, err)
		require.ErrorContains(t, err, reason)
	}
}

// The Secret of an evaluation stays on that evaluation; another workload or download job cannot
// take it.
func TestRefuseEvaluationKeySecretElsewhere(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "eval-1-keys", Labels: map[string]string{
		v1.OpsJobIdLabel: "eval-1", v1.SecretTypeLabel: string(v1.SecretGeneral)}},
		Data: map[string][]byte{evaluationModelKeyEnv: []byte("sk")}}
	owner := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "eval-1", Labels: map[string]string{
		v1.OpsJobIdLabel: "eval-1", v1.OpsJobTypeLabel: string(v1.OpsJobEvaluationType)}}}
	other := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-1"}}
	require.NoError(t, refuseEvaluationKeySecretElsewhere(owner, secret))
	require.True(t, commonerrors.IsForbidden(refuseEvaluationKeySecretElsewhere(other, secret)))
	require.NoError(t, refuseEvaluationKeySecretElsewhere(other, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "user-secret", Labels: map[string]string{v1.UserIdLabel: "u1"}},
		Data:       map[string][]byte{"TOKEN": []byte("x")}}))
	require.True(t, isEvaluationKeySecret(secret))
}

// Reading an evaluation key Secret takes an unrestricted system administrator.
func TestGetSecret_EvaluationKeysAreForSystemAdministrators(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "eval-1-keys", Namespace: common.PrimusSafeNamespace,
		Labels:      map[string]string{v1.SecretTypeLabel: string(v1.SecretGeneral), v1.OpsJobIdLabel: "eval-1"},
		Annotations: map[string]string{v1.WorkspaceIdsAnnotation: `["ws1"]`}},
		Data: map[string][]byte{evaluationModelKeyEnv: []byte("sk")}}
	h, _ := accessHandler(t)
	h.clientSet = k8sfake.NewSimpleClientset(secret)
	for user, allowed := range map[string]bool{"member1": false, "admin": true} {
		c := accessContext(user, http.MethodGet, "")
		c.Set(common.Name, "eval-1-keys")
		_, err := h.getSecret(c)
		require.Equal(t, allowed, err == nil, "%s: %v", user, err)
	}
	c := accessContext("admin", http.MethodGet, "")
	c.Set(common.Name, "eval-1-keys")
	c.Set(common.ScopedApiKey, true)
	_, err := h.getSecret(c)
	require.True(t, commonerrors.IsForbidden(err), err)
}

// What an evaluation that holds API keys runs is changed by a system administrator only.
func TestPatchWorkload_EvaluationWithKeysKeepsWhatItRuns(t *testing.T) {
	evaluation := func(asEnv bool) *v1.Workload {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "eval-1", Labels: map[string]string{v1.UserIdLabel: "member1",
			v1.OpsJobIdLabel: "eval-1", v1.OpsJobTypeLabel: string(v1.OpsJobEvaluationType)}}, Spec: v1.WorkloadSpec{Workspace: "ws1"}}
		w.Spec.Secrets = []v1.SecretEntity{{Id: "eval-1-keys", Type: v1.SecretGeneral, AsEnv: asEnv}}
		return w
	}
	changes := map[string]string{
		"entry points": `{"entryPoints":["ZW52"]}`, "images": `{"images":["img"]}`, "env": `{"env":{"PATH":"/tmp"}}`,
	}
	for name, body := range changes {
		h, _ := accessHandler(t, evaluation(true))
		c := accessContext("member1", http.MethodPatch, body)
		c.Set(common.Name, "eval-1")
		_, err := h.patchWorkload(c)
		require.True(t, commonerrors.IsForbidden(err), "%s: got %v", name, err)

		c = accessContext("admin", http.MethodPatch, body)
		c.Set(common.Name, "eval-1")
		_, err = h.patchWorkload(c)
		require.False(t, commonerrors.IsForbidden(err), "%s by an administrator: got %v", name, err)

		h, _ = accessHandler(t, evaluation(true))
		c = accessContext("admin", http.MethodPatch, body)
		c.Set(common.Name, "eval-1")
		c.Set(common.ScopedApiKey, true)
		_, err = h.patchWorkload(c)
		require.True(t, commonerrors.IsForbidden(err), "%s with a scoped key of an administrator: got %v", name, err)
	}
	h, _ := accessHandler(t, evaluation(true))
	c := accessContext("member1", http.MethodPatch, `{"description":"mine"}`)
	c.Set(common.Name, "eval-1")
	_, err := h.patchWorkload(c)
	require.NoError(t, err, "other fields stay the creator's")

	h, _ = accessHandler(t, evaluation(false))
	c = accessContext("member1", http.MethodPatch, `{"entryPoints":["ZW52"]}`)
	c.Set(common.Name, "eval-1")
	_, err = h.patchWorkload(c)
	require.NoError(t, err, "an evaluation without keys is an ordinary workload")
}

// A user reads the ops jobs of their own; who may read every job still does.
func TestOpsJobs_OwnerReadsTheirOwn(t *testing.T) {
	for _, typ := range []v1.OpsJobType{v1.OpsJobEvaluationType, v1.OpsJobDumpLogType, v1.OpsJobModelPrewarmType} {
		for user, allowed := range map[string]bool{"member1": true, "member2": false, "admin": true} {
			h, db := accessHandler(t)
			db.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), 1, 0).Return([]*dbclient.OpsJob{{JobId: "j1", Type: string(typ),
				UserId: sql.NullString{String: "member1", Valid: true}}}, nil)
			c := accessContext(user, http.MethodGet, "")
			c.Set(common.Name, "j1")
			_, err := h.getOpsJob(c)
			require.Equal(t, allowed, err == nil, "%s job read by %s: %v", typ, user, err)
		}
		for user, wantOwner := range map[string]string{"member1": "member1", "admin": ""} {
			h, db := accessHandler(t)
			var filter sqrl.Sqlizer
			db.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, query sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.OpsJob, error) {
					filter = query
					return nil, nil
				})
			db.EXPECT().CountJobs(gomock.Any(), gomock.Any()).Return(0, nil)
			c := accessContext(user, http.MethodGet, "")
			c.Request.URL.RawQuery = "type=" + string(typ)
			_, err := h.listOpsJob(c)
			require.NoError(t, err, "%s jobs listed by %s", typ, user)
			text, args, err := filter.ToSql()
			require.NoError(t, err)
			require.Equal(t, wantOwner != "", strings.Contains(text, "user_id"), "%s jobs listed by %s: %s", typ, user, text)
			if wantOwner != "" {
				require.Contains(t, args, wantOwner)
			}
		}
	}
	h, _ := accessHandler(t, genUserFixture("reader", []v1.UserRole{v1.SelfReadRole}, nil, nil))
	c := accessContext("reader", http.MethodGet, "")
	c.Request.URL.RawQuery = "type=evaluation"
	_, err := h.listOpsJob(c)
	require.True(t, commonerrors.IsForbidden(err), "a user without a grant on ops jobs stays refused: %v", err)
}

// The inputs of a job are read as PostgreSQL returns a text array: an element with a special
// character is quoted and escaped.
func TestOpsJobInputs_ReadAsAPostgresArray(t *testing.T) {
	resp := cvtToGetOpsJobResponse(&dbclient.OpsJob{JobId: "eval-1", Type: string(v1.OpsJobEvaluationType), Inputs: []byte(
		`{model.name:m1,"eval.benchmarks:[{\"datasetId\":\"d1\",\"limit\":1}]","model.api.key:sk VALUE,\"1\\2","eval.judge.apikey:{VALUE}"}`)})
	require.Equal(t, []v1.Parameter{
		{Name: v1.ParameterModelName, Value: "m1"},
		{Name: v1.ParameterEvalBenchmarks, Value: `[{"datasetId":"d1","limit":1}]`},
		{Name: v1.ParameterModelApiKey, Value: "[REDACTED]"},
		{Name: v1.ParameterJudgeApiKey, Value: "[REDACTED]"},
	}, resp.Inputs)
}
