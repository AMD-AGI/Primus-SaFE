/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
)

// auditCtx builds a GET request context for the user with the query and the name in the path.
func auditCtx(userId, name, query string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/policy-audits?"+query, nil)
	c.Set(common.UserId, userId)
	c.Set(common.Name, name)
	return c, w
}

// System administrators, read-only ones included, list every audit; a workspace manager lists only a
// workspace it manages and must name it.
func TestListPolicyAuditAccess(t *testing.T) {
	f := newRuntimeFixture(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	f.h.dbClient = db

	db.EXPECT().ListPolicyAudits(gomock.Any(), dbclient.PolicyAuditFilter{Limit: view.DefaultQueryLimit}).
		Return([]*dbclient.PolicyAudit{{ID: 1, Action: auditUpdatePolicy}}, int64(1), nil).Times(2)
	for _, user := range []string{userAdmin, userReadonly} {
		c, _ := auditCtx(user, "", "")
		res, err := f.h.listPolicyAudit(c)
		require.NoError(t, err, user)
		assert.Equal(t, int64(1), res.(*view.ListPolicyAuditResponse).TotalCount)
	}

	c, _ := auditCtx(userManager, "", "")
	_, err := f.h.listPolicyAudit(c)
	assert.True(t, apierrors.IsForbidden(err), "a manager must name a workspace: %v", err)
	c, _ = auditCtx(userDefault, "", "workspace=ws1")
	_, err = f.h.listPolicyAudit(c)
	assert.True(t, apierrors.IsForbidden(err), "a member does not manage the workspace: %v", err)

	db.EXPECT().ListPolicyAudits(gomock.Any(), dbclient.PolicyAuditFilter{Workspace: "ws1", Subject: "alice",
		Actions: []string{"set-tier", "reset"}, Offset: 10, Limit: view.MaxPolicyAuditLimit}).
		Return(nil, int64(0), nil)
	c, _ = auditCtx(userManager, "", "workspace=ws1&subject=alice&action=set-tier,reset&offset=10&limit=100000")
	res, err := f.h.listPolicyAudit(c)
	require.NoError(t, err)
	assert.NotNil(t, res.(*view.ListPolicyAuditResponse).Items, "an empty page is [], not null")

	c, _ = auditCtx(userAdmin, "", "since=yesterday")
	_, err = f.h.listPolicyAudit(c)
	assert.True(t, apierrors.IsBadRequest(err), "%v", err)
}

// One audit is read with its values; a workspace manager reads only the audits of a workspace it manages.
func TestGetPolicyAuditAccess(t *testing.T) {
	f := newRuntimeFixture(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	f.h.dbClient = db
	after := `{"maxResources":{"gpu":"8"}}`
	db.EXPECT().GetPolicyAudit(gomock.Any(), int64(1)).Return(&dbclient.PolicyAudit{ID: 1, WorkspaceID: "ws1",
		AfterValue: &after}, nil).AnyTimes()
	db.EXPECT().GetPolicyAudit(gomock.Any(), int64(2)).Return(&dbclient.PolicyAudit{ID: 2}, nil).AnyTimes()
	db.EXPECT().GetPolicyAudit(gomock.Any(), int64(3)).Return(nil, gorm.ErrRecordNotFound).AnyTimes()

	c, _ := auditCtx(userManager, "1", "")
	res, err := f.h.getPolicyAudit(c)
	require.NoError(t, err)
	assert.JSONEq(t, after, string(res.(view.PolicyAuditItem).After))

	c, _ = auditCtx(userManager, "2", "")
	_, err = f.h.getPolicyAudit(c)
	assert.True(t, apierrors.IsForbidden(err), "an audit of no workspace is for system administrators: %v", err)
	c, _ = auditCtx(userDefault, "1", "")
	_, err = f.h.getPolicyAudit(c)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
	c, _ = auditCtx(userManager, "3", "")
	_, err = f.h.getPolicyAudit(c)
	assert.True(t, apierrors.IsForbidden(err), "a missing audit is not told to a manager: %v", err)
	c, _ = auditCtx(userReadonly, "3", "")
	_, err = f.h.getPolicyAudit(c)
	assert.True(t, apierrors.IsNotFound(err), "%v", err)
	c, _ = auditCtx(userAdmin, "x", "")
	_, err = f.h.getPolicyAudit(c)
	assert.True(t, apierrors.IsBadRequest(err), "%v", err)
}

// A workspace manager marking an important user is recorded with the workspace-admin role.
func TestImportantUserRecordsPolicyAudit(t *testing.T) {
	h := importantFixture(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	h.dbClient = db

	var got *dbclient.PolicyAudit
	db.EXPECT().InsertPolicyAudit(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ any, a *dbclient.PolicyAudit) error { got = a; return nil })
	require.Equal(t, http.StatusOK, callImportant(h, true, "manager", "ws-a", "member"))
	require.NotNil(t, got)
	assert.Equal(t, auditSetImportantUser, got.Action)
	assert.Equal(t, dbclient.PolicyAuditRoleWorkspaceAdmin, got.ActorRole)
	assert.Equal(t, []string{"member"}, []string(got.SubjectUsers))
	assert.Equal(t, "ws-a/member", got.ResourceName)
	assert.JSONEq(t, `{"important":true}`, *got.AfterValue)

	require.Equal(t, http.StatusOK, callImportant(h, true, "manager", "ws-a", "member"),
		"marking again changes nothing and records nothing")

	failures := testutil.ToFloat64(apimetrics.PolicyAuditWriteFailuresTotal)
	db.EXPECT().InsertPolicyAudit(gomock.Any(), gomock.Any()).Return(errors.New("db down"))
	require.Equal(t, http.StatusOK, callImportant(h, false, "manager", "ws-a", "member"),
		"a failure to store the audit is counted and the change stays")
	assert.Equal(t, failures+1, testutil.ToFloat64(apimetrics.PolicyAuditWriteFailuresTotal))
}

// Creating, updating and deleting a policy, and binding it, are recorded as such.
func TestPolicyWritesRecordPolicyAudit(t *testing.T) {
	f := newAccessFixture(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	f.h.dbClient = db
	var got []*dbclient.PolicyAudit
	db.EXPECT().InsertPolicyAudit(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ any, a *dbclient.PolicyAudit) error { got = append(got, a); return nil }).AnyTimes()

	body := view.PutPolicyRequest{WorkloadKinds: []string{common.PytorchJobKind},
		Rules: v1.PolicyRules{LowUtilization: trainLowUtil(10)}}
	rsp := handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var created view.PolicyResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &created))
	body.ResourceVersion = created.ResourceVersion
	body.Rules.LowUtilization = trainLowUtil(20)
	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	cfg := view.PutPolicyConfigRequest{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"}}
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodPut, cfg, f.h.PutPolicyConfig)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	bind := view.PolicyBindingRequest{Set: "allOf", Level: "default", Policy: "p1"}
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodPost, bind, f.h.BindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodPost, bind, f.h.BindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, "binding again changes nothing: %s", rsp.Body.String())

	actions := make([]string, 0, len(got))
	for _, a := range got {
		actions = append(actions, a.Action)
	}
	assert.Equal(t, []string{auditCreatePolicy, auditUpdatePolicy, auditCreatePolicyConfig, auditBindPolicy}, actions)
	assert.Nil(t, got[0].BeforeValue)
	assert.NotNil(t, got[1].BeforeValue)
	assert.Equal(t, "c1", got[3].ClusterID)
	assert.Equal(t, "bind Policy p1 at allOf.default", got[3].Summary)
}

func TestAuditJSON(t *testing.T) {
	assert.Nil(t, auditJSON(nil))
	assert.Nil(t, auditJSON((*v1.PolicySpec)(nil)))
	assert.Nil(t, auditJSON(map[string]int(nil)))
	assert.Equal(t, `{"a":1}`, *auditJSON(map[string]int{"a": 1}))
}
