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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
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

// An evaluation runs with the judge it names: a judge that cannot be looked up refuses the
// evaluation and leaves no task behind.
func TestEvaluation_NeedsTheJudgeItNames(t *testing.T) {
	model := &dbclient.Model{ID: "public", DisplayName: "public", ModelName: "m1", SourceURL: "http://m"}
	for _, tc := range []struct {
		name, judgeType string
		lookupErr       error
	}{
		{"model found", "remote_api", nil},
		{"model lookup fails", "remote_api", errors.New("db is away")},
		{"workload lookup fails", "local_workload", errors.New("db is away")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db := accessHandler(t)
			db.EXPECT().GetModelByID(gomock.Any(), "public").Return(model, nil)
			db.EXPECT().GetDataset(gomock.Any(), "shared").Return(&dbclient.Dataset{DatasetId: "shared", DisplayName: "d", DatasetType: "evaluation"}, nil).AnyTimes()
			judge := &dbclient.Model{ID: "judge", DisplayName: "judge", ModelName: "j1", SourceURL: "http://j"}
			if tc.judgeType == "remote_api" {
				db.EXPECT().GetModelByID(gomock.Any(), "judge").Return(judge, tc.lookupErr)
			} else {
				db.EXPECT().GetWorkload(gomock.Any(), "judge").Return(nil, tc.lookupErr)
			}
			if tc.lookupErr == nil {
				db.EXPECT().UpsertEvaluationTask(gomock.Any(), gomock.Any()).Return(nil)
				db.EXPECT().UpdateEvaluationTaskOpsJobId(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			}
			body, err := json.Marshal(map[string]any{"name": "eval", "type": "evaluation", "inputs": []v1.Parameter{
				{Name: v1.ParameterEvalServiceId, Value: "public"},
				{Name: v1.ParameterEvalServiceType, Value: "remote_api"},
				{Name: v1.ParameterEvalBenchmarks, Value: `[{"datasetId":"shared"}]`},
				{Name: v1.ParameterWorkspace, Value: "ws1"},
				{Name: "eval.judge", Value: fmt.Sprintf(`{"serviceId":"judge","serviceType":%q}`, tc.judgeType)},
			}})
			require.NoError(t, err)

			job, err := h.generateEvaluationJob(accessContext("member1", http.MethodPost, string(body)), body)
			if tc.lookupErr != nil {
				require.ErrorContains(t, err, "judge")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "j1", job.GetParameter(v1.ParameterJudgeModel).Value)
			require.Equal(t, "http://j", job.GetParameter(v1.ParameterJudgeEndpoint).Value)
		})
	}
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
