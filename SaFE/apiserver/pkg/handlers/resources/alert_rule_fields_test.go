/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
)

// A rule that counts how workloads end is written as the console writes it, and read back the same.
func TestOutcomeAlertRule(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	body := `{"name": "ci-runner-start-failures", "type": "outcome", "description": "runners do not start", "severity": "critical",
		"clusters": {"selector": {}}, "workloads": {"scopes": ["CICD"]}, "notification": {"owners": false, "defaultChannels": false},
		"outcome": {"causes": ["start_failed"], "window": "10m", "threshold": 10, "ratio": 0.5}}`
	rsp := call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, json.RawMessage(body))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rule := &v1.AlertRule{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "ci-runner-start-failures"}, rule))
	assert.Equal(t, "0.5", rule.Spec.Outcome.Ratio)
	got := decodeAs[map[string]any](t, rsp.Body.Bytes())
	for field, want := range decodeAs[map[string]any](t, []byte(body)) {
		assert.Equal(t, want, got[field], field)
	}
	assert.Equal(t, false, got["builtin"])

	rsp = call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, json.RawMessage(`{"name": "r", "type": "outcome", "outcome": {"causes": ["evicted"]}}`))
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Equal(t, "outcome.window", decodeAs[apiutils.PrimusApiError](t, rsp.Body.Bytes()).Errors[0].Field)
}

// Of a built-in rule only the overrides are changed; a PUT of another rule without overrides keeps them.
func TestAlertRuleOverrides(t *testing.T) {
	builtin := &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: "train-not-started", Labels: map[string]string{v1.BuiltinRuleLabel: "true"}},
		Spec:   v1.AlertRuleSpec{Type: v1.AlertRuleMetric, Metric: &v1.MetricRule{Expr: "up == 0"}},
		Status: v1.AlertRuleStatus{Clusters: []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true, HasData: ptr.To(false)}, {Name: "c2"}}}}
	h, admin, _ := newAlertCenterHandler(t, nil, builtin)
	put := func(name string, o ...view.AlertRuleOverride) view.AlertRuleItem {
		t.Helper()
		rsp := call(t, h.UpdateAlertRuleOverrides, admin, http.MethodPut, name, "", nil, view.AlertRuleOverridesRequest{Overrides: o})
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		return decodeAs[view.AlertRuleItem](t, rsp.Body.Bytes())
	}
	o := view.AlertRuleOverride{Clusters: []string{"c1"}, Severity: v1.AlertSeverityInfo, For: "2h", Channels: []string{"ops"}}
	got := put("train-not-started", o)
	assert.True(t, got.Builtin)
	assert.Equal(t, []view.AlertRuleOverride{o}, *got.Overrides)
	assert.Equal(t, []*bool{ptr.To(false), nil}, []*bool{got.ClusterStatus[0].HasData, got.ClusterStatus[1].HasData})
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateAlertRule, admin, http.MethodPut, "train-not-started", "", nil, metricRuleRequest("")).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.DeleteAlertRule, admin, http.MethodDelete, "train-not-started", "", nil, nil).Code)
	refs, err := h.channelReferences(context.Background(), "ops")
	require.NoError(t, err)
	assert.Equal(t, []string{"train-not-started"}, refs)
	assert.Empty(t, *put("train-not-started").Overrides)

	require.Equal(t, http.StatusOK, call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, metricRuleRequest("own")).Code)
	put("own", o)
	rsp := call(t, h.UpdateAlertRule, admin, http.MethodPut, "own", "", nil, metricRuleRequest(""))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Len(t, *decodeAs[view.AlertRuleItem](t, rsp.Body.Bytes()).Overrides, 1)

	list := decodeAs[view.ListAlertRuleResponse](t, call(t, h.ListAlertRule, admin, http.MethodGet, "", "builtin=true", nil, nil).Body.Bytes())
	assert.Equal(t, 1, list.TotalCount)
	assert.Equal(t, http.StatusNotFound, call(t, h.UpdateAlertRuleOverrides, admin, http.MethodPut, "gone", "", nil, view.AlertRuleOverridesRequest{}).Code)
	rsp = call(t, h.UpdateAlertRuleOverrides, admin, http.MethodPut, "own", "", nil, view.AlertRuleOverridesRequest{Overrides: []view.AlertRuleOverride{{For: "soon"}}})
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Equal(t, "overrides[0].for", decodeAs[apiutils.PrimusApiError](t, rsp.Body.Bytes()).Errors[0].Field)
}

// An alert that names a workspace and no workload or node is about the workspace, whose members see it, except those who
// see their own workloads only.
func TestAlertsOfAWorkspace(t *testing.T) {
	m, isolated := member(), member()
	isolated.Name, isolated.Labels[v1.UserIdLabel], isolated.Spec.Roles = "isolated", "isolated", []v1.UserRole{v1.IsolatedUserRole}
	for _, u := range []*v1.User{m, isolated} {
		u.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-a"}}
	}
	h, admin, db, readers := newAlertHandler(t, m, isolated, cluster("c9"), &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}, Spec: v1.WorkspaceSpec{Cluster: "c9"}})
	workloadRows(db)
	of := func(id, ws string) dataplaneclient.Alert {
		return dataplaneclient.Alert{Fingerprint: fp(id), AlertName: "ci-runner-start-failures", Severity: "critical", Status: "firing",
			Labels: map[string]string{"workspace": ws}, FiredAt: at(11, 0), LastSeen: at(11, 0)}
	}
	readers["c9"] = &fakeAlertReader{alerts: []dataplaneclient.Alert{of("1", "ws-a"), of("2", "ws-z")}}
	list := func(u *v1.User, query string) []view.AlertItem {
		t.Helper()
		return decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, u, http.MethodGet, "", query, nil, nil).Body.Bytes()).Items
	}
	got := list(m, "")
	require.Len(t, got, 1)
	assert.Equal(t, view.AlertSubject{Kind: v1.AlertSubjectWorkspace, Name: "ws-a", Cluster: "c9", Workspace: "ws-a"}, got[0].Subject)
	assert.Empty(t, list(isolated, ""))
	assert.Len(t, list(admin, "cluster=c9"), 2)
	assert.Len(t, list(admin, "workspace=ws-z"), 1)
}
