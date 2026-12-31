/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
)

// alertFault is a Fault of rule gpu-hang on a node, whose alerts fire, or have resolved when recovered.
func alertFault(node string, recovered bool) *v1.Fault {
	f := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: node + "-alert-gpu-hang", UID: types.UID("uid-" + node)},
		Spec: v1.FaultSpec{MonitorId: "alert-gpu-hang", Source: v1.FaultSourceAlert, Severity: "critical", Action: "taint", IsAutoRepairEnabled: true,
			Node: &v1.FaultNode{ClusterName: "c1", AdminName: node}}}
	if recovered {
		f.Status.RecoveredAt = &metav1.Time{Time: alertNow}
	}
	return f
}

func faultNamed(t *testing.T, h *Handler, name string) *v1.Fault {
	t.Helper()
	f := &v1.Fault{}
	if err := h.Get(context.Background(), client.ObjectKey{Name: name}, f); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	} else if err != nil {
		return nil
	}
	return f
}

// Stopping a fault whose alerts fire keeps it without its action, so they do not make it again; once they have resolved
// it is deleted, as a fault of the node checks is.
func TestStopFaultFromAlerts(t *testing.T) {
	check := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "n3-001", UID: "uid-n3"}, Spec: v1.FaultSpec{MonitorId: "001", Action: "taint"}}
	h, admin, _ := newAlertCenterHandler(t, nil, alertFault("n1", false), alertFault("n2", true), check, member())
	for _, uid := range []string{"uid-n1", "uid-n2", "uid-n3"} {
		require.Equal(t, http.StatusOK, call(t, h.StopFault, admin, http.MethodPost, uid, "", nil, nil).Code, uid)
	}
	stopped := faultNamed(t, h, "n1-alert-gpu-hang")
	require.NotNil(t, stopped)
	assert.Empty(t, stopped.Spec.Action, "the taint stays with the action")
	assert.Equal(t, v1.FaultStopped, stopped.Spec.NotIsolatedReason)
	assert.Equal(t, v1.GetUserName(admin), stopped.Spec.StoppedBy)
	assert.NotNil(t, stopped.Spec.StoppedAt)
	assert.Nil(t, faultNamed(t, h, "n2-alert-gpu-hang"))
	assert.Nil(t, faultNamed(t, h, "n3-001"))

	// Stopping it again keeps who stopped it first.
	at := stopped.Spec.StoppedAt
	require.Equal(t, http.StatusOK, call(t, h.StopFault, admin, http.MethodPost, "uid-n1", "", nil, nil).Code)
	assert.True(t, faultNamed(t, h, "n1-alert-gpu-hang").Spec.StoppedAt.Equal(at))

	assert.Equal(t, http.StatusForbidden, call(t, h.StopFault, member(), http.MethodPost, "uid-n1", "", nil, nil).Code)
}

func TestDeleteFaultFromAlerts(t *testing.T) {
	withDBEnabled(t)
	db := mockdb.NewMockInterface(gomock.NewController(t))
	h, admin, _ := newAlertCenterHandler(t, db, alertFault("n1", false), alertFault("n2", true))
	rsp := call(t, h.DeleteFault, admin, http.MethodDelete, "uid-n1", "", nil, nil)
	assert.Equal(t, http.StatusConflict, rsp.Code, "its alerts would make it again")
	assert.NotNil(t, faultNamed(t, h, "n1-alert-gpu-hang"))

	db.EXPECT().DeleteFault(gomock.Any(), "uid-n2").Return(nil)
	assert.Equal(t, http.StatusOK, call(t, h.DeleteFault, admin, http.MethodDelete, "uid-n2", "", nil, nil).Code)
	assert.Nil(t, faultNamed(t, h, "n2-alert-gpu-hang"))
}

// Taking a fault's taint off on the node page stops the fault, or it would be back within half a minute.
func TestRemovingTheTaintStopsTheFaultFromAlerts(t *testing.T) {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1.NodeSpec{Cluster: ptr.To("c1"),
		Taints: []corev1.Taint{{Key: "primus-safe.alert-gpu-hang"}, {Key: "primus-safe.001"}}}}
	check := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "n1-001", UID: "uid-check"}, Spec: v1.FaultSpec{MonitorId: "001", Action: "taint"}}
	h, _, _ := newAlertCenterHandler(t, nil, node, alertFault("n1", false), check)
	require.NoError(t, h.deleteRelatedFaults(context.Background(), node, nil, "alice"))
	stopped := faultNamed(t, h, "n1-alert-gpu-hang")
	require.NotNil(t, stopped)
	assert.Equal(t, []string{"", v1.FaultStopped, "alice"}, []string{stopped.Spec.Action, stopped.Spec.NotIsolatedReason, stopped.Spec.StoppedBy})
	assert.Nil(t, faultNamed(t, h, "n1-001"))
}

func TestGetFault(t *testing.T) {
	withDBEnabled(t)
	db := mockdb.NewMockInterface(gomock.NewController(t))
	h, admin, _ := newAlertCenterHandler(t, db, member())
	created := pq.NullTime{Time: time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC), Valid: true}
	row := &dbclient.Fault{Uid: "u1", MonitorId: "alert-gpu-hang", Node: dbutils.NullString("n1"), Action: dbutils.NullString("taint"), Cluster: dbutils.NullString("c1"),
		Source: dbutils.NullString("alert"), Severity: dbutils.NullString("critical"), CreationTime: created, IsAutoRepaired: true,
		Detail: dbutils.NullString(`{"alertCount":2,"alerts":[{"id":"c1.aaaaaaaaaaaaaaaa","startsAt":"2026-12-20T10:59:00Z","resolvedAt":"2026-12-20T11:30:00Z"},` +
			`{"id":"c1.bbbbbbbbbbbbbbbb","startsAt":"2026-12-20T10:59:30Z","stale":true}]}`)}
	db.EXPECT().GetFault(gomock.Any(), "u1").DoAndReturn(func(context.Context, string) (*dbclient.Fault, error) { return row, nil }).AnyTimes()

	rsp := call(t, h.GetFault, admin, http.MethodGet, "u1", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.FaultDetail](t, rsp.Body.Bytes())
	assert.Equal(t, view.FaultResponseItem{ID: "u1", NodeId: "n1", MonitorId: "alert-gpu-hang", Action: "taint", ClusterId: "c1", CreationTime: "2026-12-20T11:00:00",
		Source: "alert", Rule: "gpu-hang", Severity: "critical", State: "Open", Isolated: true, AlertCount: 2}, got.FaultResponseItem)
	assert.Equal(t, []view.FaultAlertItem{{AlertID: "c1.aaaaaaaaaaaaaaaa", StartsAt: "2026-12-20T10:59:00", EndsAt: ptr.To("2026-12-20T11:30:00")},
		{AlertID: "c1.bbbbbbbbbbbbbbbb", StartsAt: "2026-12-20T10:59:30", Stale: true}}, got.Alerts)
	assert.True(t, got.AutoRepair)

	for name, tc := range map[string]struct {
		detail   string
		ended    bool
		state    string
		isolated bool
	}{
		"recovering":        {`{"recoveredAt":"2026-12-20T11:30:00Z"}`, false, "Recovering", true},
		"resolved":          {`{"recoveredAt":"2026-12-20T11:30:00Z"}`, true, "Resolved", false},
		"stopped":           {`{"notIsolatedReason":"Stopped","stoppedBy":"admin","stoppedAt":"2026-12-20T11:40:00Z"}`, false, "Closed", false},
		"stopped and ended": {`{"notIsolatedReason":"Stopped","recoveredAt":"2026-12-20T11:50:00Z"}`, true, "Closed", false},
		"over a limit":      {`{"notIsolatedReason":"HourlyLimit"}`, false, "Open", false},
	} {
		row.Detail, row.DeletionTime = dbutils.NullString(tc.detail), pq.NullTime{Time: created.Time.Add(time.Hour), Valid: tc.ended}
		got = decodeAs[view.FaultDetail](t, call(t, h.GetFault, admin, http.MethodGet, "u1", "", nil, nil).Body.Bytes())
		assert.Equal(t, tc.state, got.State, name)
		assert.Equal(t, tc.isolated, got.Isolated, name)
	}

	// A fault of the node checks.
	row.MonitorId, row.Source, row.Severity, row.Detail, row.DeletionTime = "001", dbutils.NullString(""), dbutils.NullString(""), dbutils.NullString(""), pq.NullTime{}
	got = decodeAs[view.FaultDetail](t, call(t, h.GetFault, admin, http.MethodGet, "u1", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"condition", "", "", "Open"}, []string{got.Source, got.Rule, got.Severity, got.State})
	assert.True(t, got.Isolated)
	assert.Equal(t, []view.FaultAlertItem{}, got.Alerts)

	assert.Equal(t, http.StatusForbidden, call(t, h.GetFault, member(), http.MethodGet, "u1", "", nil, nil).Code)
}

func TestFaultFilters(t *testing.T) {
	where := func(q view.ListFaultRequest) (string, []interface{}) {
		sql, _ := cvtToListFaultSql(&q)
		s, args, err := sql.ToSql()
		require.NoError(t, err)
		return s, args
	}
	s, args := where(view.ListFaultRequest{Source: "alert", State: "Open, Recovering", Severity: "critical", Rule: "gpu-hang"})
	assert.Contains(t, s, "source = ?")
	assert.Contains(t, s, "ELSE 'Open' END) IN (?,?)")
	assert.Subset(t, args, []interface{}{"alert", "Open", "Recovering", "critical", "alert-gpu-hang"})
	s, _ = where(view.ListFaultRequest{Source: "condition"})
	assert.Contains(t, s, "COALESCE(source, '') <> ?")
	s, args = where(view.ListFaultRequest{OnlyOpen: true})
	assert.Contains(t, s, "deletion_time IS NULL")
	assert.Contains(t, args, "Closed")
}

// A rule's fault block is written and read back, with its Faults counted; a rule without one has no faultStatus.
func TestAlertRuleFault(t *testing.T) {
	over := alertFault("n2", false)
	over.Spec.Action, over.Spec.NotIsolatedReason = "", v1.FaultHourlyLimit
	stopped := alertFault("n3", false)
	stopped.Spec.Action, stopped.Spec.NotIsolatedReason = "", v1.FaultStopped
	h, admin, _ := newAlertCenterHandler(t, nil, alertFault("n1", false), over, stopped)
	req := metricRuleRequest("gpu-hang")
	req.Fault = &v1.AlertFault{Action: "taint", AutoRepair: ptr.To(false)}
	rsp := call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, req)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	require.Equal(t, http.StatusOK, call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, metricRuleRequest("notify-only")).Code)

	list := decodeAs[view.ListAlertRuleResponse](t, call(t, h.ListAlertRule, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	require.Len(t, list.Items, 2)
	assert.Equal(t, req.Fault, list.Items[0].Fault)
	assert.Equal(t, &view.AlertRuleFaultStatus{OpenFaults: 2, IsolatedNodes: 1}, list.Items[0].FaultStatus)
	assert.Nil(t, list.Items[1].Fault)
	assert.Nil(t, list.Items[1].FaultStatus)

	// PUT replaces the rule: without the block it is gone.
	require.Equal(t, http.StatusOK, call(t, h.UpdateAlertRule, admin, http.MethodPut, "gpu-hang", "", nil, metricRuleRequest("")).Code)
	got := decodeAs[view.AlertRuleItem](t, call(t, h.GetAlertRule, admin, http.MethodGet, "gpu-hang", "", nil, nil).Body.Bytes())
	assert.Nil(t, got.Fault)

	req.Name = strings.Repeat("a", v1.MaxFaultRuleName+1)
	valid := decodeAs[view.ValidateAlertRuleResponse](t, call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil, req).Body.Bytes())
	assert.False(t, valid.Valid, "the dry run has a name of its own, so the length is checked here")
}
