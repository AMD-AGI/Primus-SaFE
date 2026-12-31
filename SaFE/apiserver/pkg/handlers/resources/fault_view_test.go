/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	sqrl "github.com/Masterminds/squirrel"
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
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

var faultAt = metav1.NewTime(time.Date(2027, 1, 8, 8, 0, 0, 0, time.UTC))

// faultRow is the row the exporter writes of a fault, ended when ended is set.
func faultRow(uid string, spec v1.FaultSpec, status v1.FaultStatus, ended bool) *dbclient.Fault {
	spec.Source = v1.FaultSourceRule
	f := &v1.Fault{Spec: spec, Status: status}
	row := &dbclient.Fault{Uid: uid, MonitorId: spec.MonitorId, Message: dbutils.NullString("m"), Action: dbutils.NullString(spec.Action), Phase: dbutils.NullString("Succeeded"),
		Cluster: dbutils.NullString("c1"), CreationTime: pq.NullTime{Time: faultAt.Time, Valid: true}, Source: dbutils.NullString(spec.Source),
		Severity: dbutils.NullString(spec.Severity), Rule: dbutils.NullString(spec.Rule), Detail: dbutils.NullString(commonfaults.EncodeDetail(f))}
	if ended {
		row.DeletionTime = pq.NullTime{Time: faultAt.Add(time.Hour), Valid: true}
	}
	if spec.Workload != nil {
		row.SubjectKind, row.SubjectName = dbutils.NullString("Workload"), dbutils.NullString(spec.Workload.ID)
	} else {
		row.Node, row.SubjectKind, row.SubjectName = dbutils.NullString("sf-n1"), dbutils.NullString("Node"), dbutils.NullString("sf-n1")
	}
	return row
}

// faultRows are a fault in each state and isolation, with what the API says of them.
func faultRows() (rows []*dbclient.Fault, want map[string][2]string) {
	spec := func(action, reason string) v1.FaultSpec {
		return v1.FaultSpec{MonitorId: "gpu-lost", Rule: "gpu-lost", Severity: "critical", Action: action, NotIsolatedReason: reason}
	}
	stopped := spec("", v1.FaultStopped)
	stopped.StoppedBy, stopped.StoppedAt = "admin", &faultAt
	lost := []v1.FaultSignal{{Source: "m", Kind: v1.FaultSignalMetric, Active: true, Lost: true, StartsAt: faultAt}}
	old := &dbclient.Fault{Uid: "old", MonitorId: "NotReady", Action: dbutils.NullString("taint"), Node: dbutils.NullString("sf-n1"), Cluster: dbutils.NullString("c1"),
		CreationTime: pq.NullTime{Time: faultAt.Time, Valid: true}}
	oldEnded := *old
	oldEnded.Uid, oldEnded.DeletionTime = "old-ended", pq.NullTime{Time: faultAt.Add(time.Hour), Valid: true}
	rows = []*dbclient.Fault{
		faultRow("isolated", spec("taint", ""), v1.FaultStatus{IsolatedAt: &faultAt, Signals: lost}, false),
		faultRow("observed", spec("", v1.FaultObserved), v1.FaultStatus{RecoveredAt: &faultAt}, false),
		faultRow("waiting", spec("", v1.FaultClusterLimit), v1.FaultStatus{}, false),
		faultRow("waited", spec("", v1.FaultClusterLimit), v1.FaultStatus{RecoveredAt: &faultAt, EndReason: v1.FaultEndRecovered}, true),
		faultRow("ended", spec("taint", ""), v1.FaultStatus{IsolatedAt: &faultAt, ReleasedAt: &faultAt, RecoveredAt: &faultAt, EndReason: v1.FaultEndRecovered}, true),
		faultRow("stopped", stopped, v1.FaultStatus{IsolatedAt: &faultAt}, false),
		faultRow("light", spec("", v1.FaultLightSignal), v1.FaultStatus{}, false),
		faultRow("workload", v1.FaultSpec{MonitorId: "killed", Rule: "killed", Severity: "warning", Workload: &v1.FaultWorkload{ClusterName: "c1", ID: "w1", Workspace: "ws1",
			OwnerID: "u1", Cause: v1.FailurePreempted, EndedAt: faultAt}}, v1.FaultStatus{EndReason: v1.FaultEndWorkloadEnded}, true),
		old, &oldEnded,
	}
	rows[0].Detail = dbutils.NullString(strings.Replace(rows[0].Detail.String, "{", `{"affected":[{"id":"w9","workspace":"ws1","ownerId":"u1"},{"id":"w8","workspace":"ws2","ownerId":"u2"}],"affectedCount":2,`, 1))
	return rows, map[string][2]string{"isolated": {"Open", "Isolated"}, "observed": {"Recovering", "Observed"}, "waiting": {"Open", "Waiting"}, "waited": {"Resolved", "None"},
		"ended": {"Resolved", "Released"}, "stopped": {"Closed", "Released"}, "light": {"Open", "None"}, "workload": {"Resolved", "None"},
		"old": {"Open", "Isolated"}, "old-ended": {"Resolved", "Released"}}
}

func nodeIn(ws string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "sf-n1", Labels: map[string]string{v1.ClusterIdLabel: "c1", v1.WorkspaceIdLabel: ws}},
		Spec: v1.NodeSpec{Cluster: ptr.To("c1"), Workspace: ptr.To(ws), Hostname: ptr.To("n1")}}
}

func TestFaultStatesAndIsolation(t *testing.T) {
	rows, want := faultRows()
	names := &faultNames{nodes: map[string]*v1.Node{"sf-n1": nodeIn("ws2")}, silences: []v1.AlertSilence{{ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec: v1.AlertSilenceSpec{Matchers: []v1.AlertMatcher{{Name: "node", Value: "n1"}}}}}}
	for _, row := range rows {
		item, _, labels := faultOf(row, names)
		assert.Equal(t, want[row.Uid], [2]string{item.State, item.Isolation}, row.Uid)
		assert.Equal(t, row.Uid == "isolated", item.SignalLost, row.Uid)
		if row.Uid == "workload" {
			assert.Equal(t, view.AlertSubject{Kind: "Workload", Name: "w1", Cluster: "c1", WorkloadID: "w1", Workspace: "ws1", Owner: "u1"}, item.Subject)
			assert.Equal(t, map[string]string{"rule": "killed", "cluster": "c1", "severity": "warning", "workload_id": "w1", "workspace": "ws1"}, labels)
			assert.False(t, item.Silenced)
			continue
		}
		assert.Equal(t, view.AlertSubject{Kind: "Node", Name: "n1", Cluster: "c1", Workspace: "ws2"}, item.Subject)
		assert.Equal(t, item.Rule != "", item.Silenced, row.Uid)
	}
}

func TestListFaultsLimitsAMemberToTheirWorkspaces(t *testing.T) {
	withDBEnabled(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	user := member()
	user.Spec.Resources = map[string][]string{}
	h, _, _ := newAlertCenterHandler(t, db, user)
	rsp := call(t, h.ListFault, user, http.MethodGet, "", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, 0, decodeAs[view.ListFaultResponse](t, rsp.Body.Bytes()).TotalCount, "a member of no workspace, without asking the database")
	assert.Equal(t, http.StatusNotFound, call(t, h.GetFault, user, http.MethodGet, "x", "", nil, nil).Code)

	names := &faultNames{nodes: map[string]*v1.Node{"sf-n1": nodeIn("ws1"), "sf-n2": nodeIn("ws2")}}
	text, args, err := names.visibleFaults(&alertViewer{workspaces: map[string]bool{"ws1": true}}).ToSql()
	require.NoError(t, err)
	assert.Equal(t, "((subject_kind = ? AND detail::jsonb->'workload'->>'workspace' IN (?)) OR node IN (?))", text)
	assert.Equal(t, []any{"Workload", "ws1", "sf-n1"}, args)
	_, args, err = names.visibleFaults(&alertViewer{own: "u1", workspaces: map[string]bool{"ws1": true}}).ToSql()
	require.NoError(t, err)
	assert.Equal(t, []any{"Workload", "u1"}, args, "one who reads their own workloads sees no node")
	assert.Nil(t, names.visibleFaults(&alertViewer{admin: true}))
}

func TestGetFault(t *testing.T) {
	withDBEnabled(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	rule := &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "gpu-lost"}, Spec: v1.FaultRuleSpec{RecoverAfter: "24h"}}
	h, admin, _ := newAlertCenterHandler(t, db, nodeIn("ws1"), rule)
	rows, _ := faultRows()
	db.EXPECT().SelectFaults(gomock.Any(), gomock.Any(), gomock.Any(), 1, 0).Return(rows[:1], nil).Times(2)
	db.EXPECT().ListDeliveries(gomock.Any(), gomock.Any(), dbclient.DeliveryFilter{Name: "isolated", Kind: "fault", Limit: maxFaultDeliveries}).Return([]*dbmodel.Notification{
		{ID: 2, Name: "isolated", Kind: "fault", SentAt: faultAt.Time, Data: dbmodel.ExtType{"workloadId": "w9", "notice": "StillRunning"}},
		{ID: 1, Name: "isolated", Kind: "fault", Channel: "ops", SentAt: faultAt.Time, Data: dbmodel.ExtType{"state": "firing"}},
	}, int64(2), nil).Times(2)
	resolved := faultAt.Add(10 * time.Minute)
	reader := &fakeFaultReader{list: &dataplaneclient.AlertList{Items: []dataplaneclient.Alert{
		{AlertName: "gpu-lost", FiredAt: faultAt.Time, ResolvedAt: &resolved, Labels: map[string]string{"rule": "gpu-lost", v1.FaultSourceLabel: "m", "node": "n1"}},
		{AlertName: "gpu-lost", FiredAt: faultAt.Time, Labels: map[string]string{"node": "n1"}},
	}}}
	saved := newAlertReader
	newAlertReader = func(*Handler, string) (alertReader, error) { return reader, nil }
	t.Cleanup(func() { newAlertReader = saved })

	rsp := call(t, h.GetFault, admin, http.MethodGet, "isolated", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.FaultDetail](t, rsp.Body.Bytes())
	assert.Equal(t, "24h", got.RecoverAfter)
	assert.Len(t, got.Deliveries, 2)
	assert.Equal(t, []string{"", "isolated"}, []string{got.Deliveries[0].AlertID, got.Deliveries[0].FaultID})
	assert.Equal(t, 2, got.AffectedWorkloadCount)
	assert.Equal(t, []string{"StillRunning", ""}, []string{got.AffectedWorkloads[0].OwnerNotice, got.AffectedWorkloads[1].OwnerNotice}, "the notifications are off")
	require.Len(t, got.Signals, 1)
	assert.True(t, got.Signals[0].Lost)
	assert.Equal(t, []view.AlertEvent{{State: "resolved", Time: formatTime(resolved)}, {State: "firing", Time: formatTime(faultAt.Time)}}, got.Signals[0].History)
	assert.Equal(t, "n1", got.Signals[0].Labels["node"])
	assert.Equal(t, "n1", reader.opts.Node)

	reader.err = errors.New("not reached")
	got = decodeAs[view.FaultDetail](t, call(t, h.GetFault, admin, http.MethodGet, "isolated", "", nil, nil).Body.Bytes())
	assert.True(t, got.Signals[0].HistoryUnavailable)
}

type fakeFaultReader struct {
	list *dataplaneclient.AlertList
	err  error
	opts dataplaneclient.ListAlertsOptions
}

func (f *fakeFaultReader) ListAlerts(_ context.Context, opts dataplaneclient.ListAlertsOptions) (*dataplaneclient.AlertList, error) {
	f.opts = opts
	return f.list, f.err
}

func TestWhatTheOwnersWereTold(t *testing.T) {
	commonconfig.SetValue("notification.faults", "true")
	t.Cleanup(func() { commonconfig.SetValue("notification.faults", "false") })
	off := member()
	off.Annotations = map[string]string{v1.UserPlatformNoticeAnnotation: "false"}
	h, _, _ := newAlertCenterHandler(t, nil, off)
	rule := &v1.FaultRule{Spec: v1.FaultRuleSpec{Notification: &v1.FaultNotification{Owners: true}}}
	workloads := []v1.FaultAffectedWorkload{{ID: "a", OwnerID: "u"}, {ID: "b", OwnerID: "member"}, {ID: "c", Unattended: true}}
	notices := func(state string, began time.Time) (out []string) {
		item := view.FaultResponseItem{State: state, StartTime: formatTime(began)}
		for _, w := range h.affectedWorkloads(context.Background(), &item, &commonfaults.Detail{}, rule, workloads, nil) {
			out = append(out, w.OwnerNotice)
		}
		return out
	}
	assert.Equal(t, []string{"Pending", "OptedOut", "NotNeeded"}, notices("Open", alertNow.Add(-5*time.Minute)))
	assert.Equal(t, []string{"NotNeeded", "OptedOut", "NotNeeded"}, notices("Open", alertNow.Add(-20*time.Minute)))
	assert.Equal(t, []string{"NotNeeded", "OptedOut", "NotNeeded"}, notices("Resolved", alertNow.Add(-5*time.Minute)))

	d := &commonfaults.Detail{Affected: []v1.FaultAffectedWorkload{{ID: "a", Workspace: "ws1", OwnerID: "u1"}, {ID: "b", Workspace: "ws1", OwnerID: "u2"}, {ID: "c", Workspace: "ws2"}}, AffectedCount: 300}
	for want, v := range map[int]*alertViewer{300: {admin: true}, 2: {workspaces: map[string]bool{"ws1": true}}, 1: {workspaces: map[string]bool{"ws1": true}, own: "u2"}} {
		_, n := affectedFor(d, v)
		assert.Equal(t, want, n)
	}
}

func TestPlatformNoticeSetting(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	get := func() view.UserSettingsResponse {
		rsp := call(t, h.GetUserSettings, admin, http.MethodGet, admin.Name, "", nil, nil)
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		return decodeAs[view.UserSettingsResponse](t, rsp.Body.Bytes())
	}
	put := func(body map[string]any) int {
		return call(t, h.UpdateUserSettings, admin, http.MethodPut, admin.Name, "", nil, body).Code
	}
	assert.Nil(t, get().PlatformNotice)
	assert.True(t, get().PlatformNoticeDefault)
	require.Equal(t, http.StatusOK, put(map[string]any{"platformNotice": false}))
	require.Equal(t, http.StatusOK, put(map[string]any{"enableNotification": true}))
	assert.Equal(t, ptr.To(false), get().PlatformNotice, "left as it was")
	assert.True(t, get().EnableNotification)
	require.Equal(t, http.StatusOK, put(map[string]any{"platformNotice": nil}))
	assert.Nil(t, get().PlatformNotice)
	assert.True(t, get().EnableNotification)
	assert.Equal(t, http.StatusBadRequest, put(map[string]any{"platformNotice": "x"}))
}

func TestSummarizeFaults(t *testing.T) {
	withDBEnabled(t)
	db := mock_client.NewMockInterface(gomock.NewController(t))
	node := nodeIn("ws1")
	node.Spec.Taints = []corev1.Taint{{Key: "primus-safe.gpu-lost", Effect: corev1.TaintEffectNoSchedule}}
	h, admin, _ := newAlertCenterHandler(t, db, node, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})
	rows, _ := faultRows()
	db.EXPECT().SelectFaults(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(rows[:3], nil)
	rsp := call(t, h.SummarizeFault, admin, http.MethodGet, "", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.FaultSummaryResponse](t, rsp.Body.Bytes())
	assert.Equal(t, []int{2, 1, 1}, []int{got.Open["critical"], got.Recovering["critical"], got.SignalLost})
	assert.Equal(t, map[string]int{"Isolated": 1, "Observed": 1, "Waiting": 1}, got.Isolation)
	assert.Equal(t, []view.FaultClusterSummary{{Cluster: "c1", IsolatedNodes: 1, IsolationLimit: 1, SignalLost: true}}, got.Clusters)
}

// A fault of a rule is stopped rather than deleted, also when its taint is taken off the node, and its record stays
// until it has ended; any other is deleted as before.
func TestStoppingAFault(t *testing.T) {
	withDBEnabled(t)
	fault := func(name string, rule string) *v1.Fault {
		f := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: v1.FaultSpec{Rule: rule, Action: "taint", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "sf-n1"}}}
		if rule != "" {
			f.Spec.Source = v1.FaultSourceRule
		}
		return f
	}
	db := mock_client.NewMockInterface(gomock.NewController(t))
	h, admin, _ := newAlertCenterHandler(t, db, fault("sf-n1-a", "a"), fault("sf-n1-b", "b"), fault("sf-n1-009", ""))
	get := func(name string) (*v1.Fault, error) {
		f := &v1.Fault{}
		return f, h.Get(context.Background(), client.ObjectKey{Name: name}, f)
	}
	assert.Equal(t, http.StatusConflict, call(t, h.DeleteFault, admin, http.MethodDelete, "uid-sf-n1-a", "", nil, nil).Code)
	require.Equal(t, http.StatusOK, call(t, h.StopFault, admin, http.MethodPost, "uid-sf-n1-a", "", nil, nil).Code)
	f, err := get("sf-n1-a")
	require.NoError(t, err)
	assert.Equal(t, []string{"", v1.FaultStopped}, []string{f.Spec.Action, f.Spec.NotIsolatedReason})
	assert.NotEmpty(t, f.Spec.StoppedBy)
	assert.NotNil(t, f.Spec.StoppedAt)
	assert.Equal(t, http.StatusConflict, call(t, h.DeleteFault, admin, http.MethodDelete, "uid-sf-n1-a", "", nil, nil).Code, "its record would be written again")

	require.Equal(t, http.StatusOK, call(t, h.StopFault, admin, http.MethodPost, "uid-sf-n1-009", "", nil, nil).Code)
	_, err = get("sf-n1-009")
	assert.Error(t, err)

	node := nodeIn("ws1")
	node.Spec.Taints = []corev1.Taint{{Key: "primus-safe.b"}}
	require.NoError(t, h.deleteRelatedFaults(context.Background(), node, nil, "someone"))
	f, err = get("sf-n1-b")
	require.NoError(t, err)
	assert.Equal(t, "someone", f.Spec.StoppedBy)
}

// The conditions of a list are run on PostgreSQL when SAFE_TEST_PG names one: they read the state and the isolation from
// JSON, which only a database can say is right. They must select what faultOf says of the same rows.
func TestFaultFiltersOnPostgres(t *testing.T) {
	dsn := os.Getenv("SAFE_TEST_PG")
	if dsn == "" {
		t.Skip("SAFE_TEST_PG is not set")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TEMP TABLE fault (uid TEXT, monitor_id TEXT, node TEXT, action TEXT, cluster TEXT, creation_time TIMESTAMP, deletion_time TIMESTAMP,
		severity TEXT, rule TEXT, subject_kind TEXT, subject_name TEXT, detail TEXT)`)
	require.NoError(t, err)
	rows, want := faultRows()
	for _, r := range rows {
		_, err = db.Exec(`INSERT INTO fault VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, r.Uid, r.MonitorId, r.Node, r.Action, r.Cluster, r.CreationTime, r.DeletionTime,
			r.Severity, r.Rule, r.SubjectKind, r.SubjectName, r.Detail)
		require.NoError(t, err)
	}
	names := &faultNames{nodes: map[string]*v1.Node{"sf-n1": nodeIn("ws2")}}
	run := func(q sqrl.Sqlizer) map[string]bool {
		t.Helper()
		text, args, err := sqrl.Select("uid").From("fault").Where(q).PlaceholderFormat(sqrl.Dollar).ToSql()
		require.NoError(t, err)
		res, err := db.Query(text, args...)
		require.NoError(t, err, text)
		defer res.Close()
		out := map[string]bool{}
		for res.Next() {
			var uid string
			require.NoError(t, res.Scan(&uid))
			out[uid] = true
		}
		require.NoError(t, res.Err())
		return out
	}
	list := func(q view.ListFaultRequest) map[string]bool {
		t.Helper()
		base, _ := cvtToListFaultSql(&q)
		filters, err := names.faultFilters(&q)
		require.NoError(t, err)
		return run(append(sqrl.And{base}, filters...))
	}
	set := func(keep func(uid string) bool) map[string]bool {
		out := map[string]bool{}
		for uid := range want {
			if keep(uid) {
				out[uid] = true
			}
		}
		return out
	}
	for _, state := range []string{"Open", "Recovering", "Resolved", "Closed"} {
		assert.Equal(t, set(func(uid string) bool { return want[uid][0] == state }), list(view.ListFaultRequest{State: state}), state)
	}
	for _, isolation := range []string{"Isolated", "Observed", "Waiting", "Released", "None"} {
		assert.Equal(t, set(func(uid string) bool { return want[uid][1] == isolation }), list(view.ListFaultRequest{Isolation: isolation}), isolation)
	}
	is := func(uids ...string) map[string]bool {
		return set(func(uid string) bool { return strings.Contains(","+strings.Join(uids, ",")+",", ","+uid+",") })
	}
	assert.Equal(t, set(func(uid string) bool { return !faultEnded(want[uid][0]) }), list(view.ListFaultRequest{OnlyOpen: true}))
	assert.Equal(t, is("isolated"), list(view.ListFaultRequest{SignalLost: ptr.To(true)}))
	assert.Len(t, list(view.ListFaultRequest{SignalLost: ptr.To(false)}), len(rows)-1)
	assert.Equal(t, is("workload"), list(view.ListFaultRequest{SubjectKind: "Workload"}))
	assert.Len(t, list(view.ListFaultRequest{SubjectKind: "Node"}), len(rows)-1)
	assert.Equal(t, is("workload"), list(view.ListFaultRequest{WorkloadId: "w1"}))
	assert.Equal(t, is("isolated"), list(view.ListFaultRequest{WorkloadId: "w9"}), "a workload on the node of a fault")
	assert.Equal(t, is("workload"), list(view.ListFaultRequest{Workspace: "ws1"}))
	assert.Len(t, list(view.ListFaultRequest{Workspace: "ws2"}), len(rows)-1)
	assert.Len(t, list(view.ListFaultRequest{Node: "n1"}), len(rows)-1, "by its name on the cluster")
	assert.Equal(t, is("workload"), list(view.ListFaultRequest{Severity: "warning,info"}))
	assert.Equal(t, is("isolated", "observed", "waiting", "stopped", "light", "old"), list(view.ListFaultRequest{Since: "2027-01-08T10:00:00"}))
	assert.Empty(t, list(view.ListFaultRequest{Until: "2027-01-08T07:00:00"}))
	assert.Equal(t, is("workload"), run(names.visibleFaults(&alertViewer{own: "u1"})))
	assert.Equal(t, is("workload"), run(names.visibleFaults(&alertViewer{workspaces: map[string]bool{"ws1": true}})))
}
