/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

// faultTest is a dispatcher watching cluster c1, whose alerts and clock a test sets.
type faultTest struct {
	*Dispatcher
	t      *testing.T
	db     *fakeStore
	alerts cache.Indexer
	synced bool
	at     time.Time
}

func newFaultTest(t *testing.T, objs ...client.Object) *faultTest {
	f := &faultTest{t: t, db: newFakeStore(), synced: true, at: t0,
		alerts: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})}
	c := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithStatusSubresource(&v1.Fault{}, &v1.AlertRule{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(types.UID("uid-" + obj.GetName()))
			obj.SetCreationTimestamp(metav1.NewTime(f.at))
			return c.Create(ctx, obj, opts...)
		}}).Build()
	f.Dispatcher = NewDispatcher(c, f.db, nil, DefaultConfig())
	f.now = func() time.Time { return f.at }
	f.watchers["c1"] = &watcher{lister: amdlisters.NewAlertLister(f.alerts).Alerts(v1.AlertNamespace), synced: func() bool { return f.synced }}
	return f
}

// round compares the faults with the alerts after d.
func (f *faultTest) round(d time.Duration) {
	f.t.Helper()
	f.at = f.at.Add(d)
	require.NoError(f.t, f.syncFaults(context.Background()))
}

func (f *faultTest) set(alerts ...*v1.Alert) {
	for _, a := range alerts {
		require.NoError(f.t, f.alerts.Update(a))
	}
}

func (f *faultTest) faults() map[string]v1.Fault {
	list := &v1.FaultList{}
	require.NoError(f.t, f.client.List(context.Background(), list))
	out := map[string]v1.Fault{}
	for _, x := range list.Items {
		out[x.Name] = x
	}
	return out
}

func faultRule(name string, fault *v1.AlertFault, channels ...string) *v1.AlertRule {
	r := rule(name, channels, "")
	r.Spec.Fault = fault
	r.Status.Clusters = []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true, Written: true}}
	return r
}

// nodeObj is a node of cluster c1 with the name host in Kubernetes and sf-host in SaFE.
func nodeObj(host string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "sf-" + host, Labels: map[string]string{v1.ClusterIdLabel: "c1"}},
		Spec: v1.NodeSpec{Cluster: ptr.To("c1"), Hostname: ptr.To(host)}}
}

func nodeObjs(n int) []client.Object {
	var out []client.Object
	for i := range n {
		out = append(out, nodeObj(fmt.Sprintf("node-%02d", i+1)))
	}
	return out
}

func atNode(node string) func(*v1.AlertStatus) {
	return func(st *v1.AlertStatus) {
		st.Subject.Name, st.Subject.Node = node, node
		st.Labels["node"] = node
	}
}

var taint = &v1.AlertFault{Action: "taint"}

// Two alerts of a rule on a node make one Fault, which isolates the node until both have been resolved for 5 minutes.
func TestFaultIsolatesTheNodeUntilItsAlertsResolve(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(10), faultRule("gpu-hang", taint))...)
	gpu3 := alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil)
	gpu5 := alertObj("alert-bb", "gpu-hang", v1.AlertStateFiring, nil)
	f.set(gpu3, gpu5)
	f.round(0)

	require.Len(t, f.faults(), 1)
	got := f.faults()["sf-node-01-alert-gpu-hang"]
	assert.Equal(t, v1.FaultSpec{MonitorId: "alert-gpu-hang", Message: "gpu-hang: GPU 3 hung", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "sf-node-01"},
		Action: "taint", IsAutoRepairEnabled: true, Source: "alert", Severity: "critical"}, got.Spec)
	assert.Equal(t, map[string]string{v1.ClusterIdLabel: "c1", v1.NodeIdLabel: "sf-node-01"}, got.Labels)
	require.Len(t, got.Status.Alerts, 2)
	assert.Equal(t, "c1.aa", got.Status.Alerts[0].ID)
	assert.True(t, got.Status.Alerts[0].StartsAt.Time.Equal(t0))
	assert.EqualValues(t, 2, got.Status.AlertCount)

	// One of the two resolved.
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(10 * time.Minute)
	got = f.faults()["sf-node-01-alert-gpu-hang"]
	assert.NotNil(t, got.Status.Alerts[0].ResolvedAt)
	assert.Nil(t, got.Status.Alerts[1].ResolvedAt)
	assert.Nil(t, got.Status.RecoveredAt, "recovered with an alert still firing")

	// Both did, and one fires again within the 5 minutes.
	f.set(alertObj("alert-bb", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	assert.NotNil(t, f.faults()["sf-node-01-alert-gpu-hang"].Status.RecoveredAt)
	f.set(gpu5)
	f.round(4 * time.Minute)
	assert.Nil(t, f.faults()["sf-node-01-alert-gpu-hang"].Status.RecoveredAt)

	f.set(alertObj("alert-bb", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	f.round(4 * time.Minute)
	assert.Len(t, f.faults(), 1, "ended before the alerts had been resolved for 5 minutes")
	f.round(time.Minute)
	assert.Empty(t, f.faults())
}

// Not seeing an alert is not its recovery: neither while the cluster's alerts are not known, nor when their source
// stopped reporting them. A rule that no longer runs on the cluster does end its Faults.
func TestFaultStaysWhenTheDataPlaneGoesQuiet(t *testing.T) {
	r := faultRule("gpu-hang", taint)
	f := newFaultTest(t, append(nodeObjs(10), r)...)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil))
	f.round(0)
	require.Len(t, f.faults(), 1)

	f.synced = false
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(time.Hour)
	assert.Nil(t, f.faults()["sf-node-01-alert-gpu-hang"].Status.RecoveredAt, "recovered while the alerts are not known")
	f.synced = true

	stale := alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil)
	stale.Labels = map[string]string{v1.AlertStaleLabel: "true"}
	f.set(stale)
	f.round(time.Hour)
	// Its object is deleted a day later.
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(24 * time.Hour)
	got := f.faults()["sf-node-01-alert-gpu-hang"]
	require.Len(t, got.Status.Alerts, 1)
	assert.True(t, got.Status.Alerts[0].Stale)
	assert.Nil(t, got.Status.RecoveredAt, "recovered because the alert's source went quiet")

	require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(r), r))
	r.Spec.Disabled = true
	require.NoError(t, f.client.Update(context.Background(), r))
	f.round(time.Minute)
	f.round(5 * time.Minute)
	assert.Empty(t, f.faults(), "the fault of a disabled rule stays")
}

// A stale alert its source reports resolved after all is a recovery, also when its object had been deleted meanwhile.
func TestFaultEndsOnceAStaleAlertIsReportedResolved(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(10), faultRule("gpu-hang", taint))...)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil))
	f.round(0)
	stale := alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil)
	stale.Labels = map[string]string{v1.AlertStaleLabel: "true"}
	f.set(stale)
	f.round(time.Hour)
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(24 * time.Hour)
	require.Len(t, f.faults(), 1)

	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	got := f.faults()["sf-node-01-alert-gpu-hang"].Status
	assert.False(t, got.Alerts[0].Stale)
	assert.NotNil(t, got.RecoveredAt)
	f.round(5 * time.Minute)
	assert.Empty(t, f.faults())
}

// dataplane-api deletes the object of an alert that still fires, over its limit or when its database is rebuilt: that is
// not a recovery while the rule runs.
func TestFaultStaysWhenTheObjectOfAFiringAlertGoes(t *testing.T) {
	r := faultRule("gpu-hang", taint)
	f := newFaultTest(t, append(nodeObjs(10), r)...)
	firing := alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil)
	f.set(firing)
	f.round(0)
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(time.Minute)
	f.round(time.Hour)
	got := f.faults()["sf-node-01-alert-gpu-hang"].Status
	require.Len(t, got.Alerts, 1)
	assert.True(t, got.Alerts[0].Stale)
	assert.Nil(t, got.Alerts[0].ResolvedAt)
	assert.Nil(t, got.RecoveredAt)

	// It fires again as the same alert, and its recovery ends the Fault.
	f.set(firing)
	f.round(time.Minute)
	got = f.faults()["sf-node-01-alert-gpu-hang"].Status
	require.Len(t, got.Alerts, 1)
	assert.False(t, got.Alerts[0].Stale)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	// The object of a resolved alert goes too, a day later.
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(4 * time.Minute)
	assert.False(t, f.faults()["sf-node-01-alert-gpu-hang"].Status.Alerts[0].Stale, "a resolved alert became stale without its object")
	f.round(time.Minute)
	assert.Empty(t, f.faults())
}

// The rule's channels are told once of the nodes only stale alerts keep isolated, in one message; not while another
// alert of the node fires, nor of a node that is only recorded or that stays isolated without auto repair anyway.
func TestFaultsHeldByStaleAlertsAreToldOnce(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(30), faultRule("gpu-hang", taint, "teams-infra"), faultRule("record-only", &v1.AlertFault{}, "teams-infra"),
		faultRule("by-hand", &v1.AlertFault{Action: "taint", AutoRepair: ptr.To(false)}, "teams-infra"),
		channel("teams-infra", v1.NotificationChannelTeams, nil))...)
	stale := func(name, rule, node string) *v1.Alert {
		a := alertObj(name, rule, v1.AlertStateResolved, atNode(node))
		a.Labels = map[string]string{v1.AlertStaleLabel: "true"}
		return a
	}
	other := alertObj("alert-cc", "gpu-hang", v1.AlertStateFiring, atNode("node-02"))
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, atNode("node-01")), alertObj("alert-bb", "gpu-hang", v1.AlertStateFiring, atNode("node-02")),
		other, alertObj("alert-dd", "record-only", v1.AlertStateFiring, atNode("node-03")), alertObj("alert-ee", "by-hand", v1.AlertStateFiring, atNode("node-04")))
	f.round(0)
	require.Len(t, f.faults(), 4)
	require.Empty(t, f.db.deliveries(t))

	f.set(stale("alert-aa", "gpu-hang", "node-01"), stale("alert-bb", "gpu-hang", "node-02"), stale("alert-dd", "record-only", "node-03"),
		stale("alert-ee", "by-hand", "node-04"))
	f.round(time.Minute)
	told := f.db.deliveries(t)
	require.Len(t, told, 1)
	assert.Equal(t, alerttopic.KindFault, told[0].Kind)
	assert.Equal(t, "[STILL ISOLATED] gpu-hang", told[0].Title)
	assert.Contains(t, told[0].Body, "Still isolated: node-01.")
	assert.NotContains(t, told[0].Body, "node-02", "told of a node with an alert that fires")
	f.round(time.Hour)
	assert.Len(t, f.db.deliveries(t), 1, "told again")

	// Without any object left, node-02 is told of too.
	require.NoError(t, f.alerts.Replace(nil, ""))
	f.round(time.Minute)
	told = f.db.deliveries(t)
	require.Len(t, told, 2)
	assert.Contains(t, told[1].Body, "Still isolated: node-02.")
	f.round(time.Hour)
	assert.Len(t, f.db.deliveries(t), 2)
}

// Over the hourly limit a node is only recorded, its rule's channel is told of all such nodes at once, and it is not
// isolated later when there is room.
func TestFaultHourlyLimit(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(20), faultRule("gpu-hang", taint, "teams-infra"), channel("teams-infra", v1.NotificationChannelTeams, nil))...)
	for i := range 5 {
		node := fmt.Sprintf("node-%02d", i+1)
		f.set(alertObj("alert-"+node, "gpu-hang", v1.AlertStateFiring, atNode(node)))
	}
	f.round(0)
	reasons := func() map[string]int {
		out := map[string]int{}
		for _, x := range f.faults() {
			out[x.Spec.Action+x.Spec.NotIsolatedReason]++
		}
		return out
	}
	assert.Equal(t, map[string]int{"taint": 2, "HourlyLimit": 3}, reasons())

	told := f.db.deliveries(t)
	require.Len(t, told, 1, "one message for all the nodes")
	assert.Equal(t, alerttopic.KindFault, told[0].Kind)
	assert.Equal(t, "uid-sf-node-03-alert-gpu-hang", told[0].FaultID)
	assert.Empty(t, told[0].AlertID)
	assert.Equal(t, "[NOT ISOLATED] gpu-hang", told[0].Title)
	assert.Contains(t, told[0].Body, "node-03, node-04, node-05 (3 total)")

	f.round(2 * time.Hour)
	assert.Equal(t, map[string]int{"taint": 2, "HourlyLimit": 3}, reasons(), "isolated later on its own")
	assert.Len(t, f.db.deliveries(t), 1, "told again")
}

// Faults that ended within the hour count, or an alert that comes and goes would get around the limit. While they
// cannot be read, no Fault is made: made then, it would never isolate its node.
func TestFaultHourlyLimitCountsTheFaultsThatEnded(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(20), faultRule("gpu-hang", taint))...)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, atNode("node-05")))
	f.db.faultsErr = errors.New("connection refused")
	assert.ErrorContains(t, f.syncFaults(context.Background()), "connection refused")
	assert.Empty(t, f.faults())

	f.db.faultsErr = nil
	f.db.faults = []*dbclient.Fault{{Node: dbutils.NullString("sf-node-01")}, {Node: dbutils.NullString("sf-node-02")}}
	f.round(time.Minute)
	assert.Equal(t, v1.FaultHourlyLimit, f.faults()["sf-node-05-alert-gpu-hang"].Spec.NotIsolatedReason)
	assert.Contains(t, f.db.faultsQuery, "source = ?")

	// A node alerts isolated within the hour already adds nothing to it.
	f.set(alertObj("alert-bb", "gpu-hang", v1.AlertStateFiring, atNode("node-02")))
	f.round(time.Minute)
	assert.Equal(t, "taint", f.faults()["sf-node-02-alert-gpu-hang"].Spec.Action)
}

// The nodes the node checks isolated count for the cluster's limit; those of an addon upgrade do not.
func TestFaultClusterLimit(t *testing.T) {
	check := func(node, id, action string) *v1.Fault {
		return &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: node + "-" + id}, Spec: v1.FaultSpec{MonitorId: id, Action: action,
			Node: &v1.FaultNode{ClusterName: "c1", AdminName: node}}}
	}
	firing := []*v1.Alert{alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, atNode("node-08")),
		alertObj("alert-bb", "gpu-hang", v1.AlertStateFiring, atNode("node-01"))}

	// Two of 10 nodes may be isolated, and two are. node-01 is one of them, so it adds nothing.
	f := newFaultTest(t, append(nodeObjs(10), faultRule("gpu-hang", taint),
		check("sf-node-01", "NotReady", "taint"), check("sf-node-02", "002", "taint"), check("sf-node-02", "003", "taint"))...)
	f.set(firing...)
	f.round(0)
	assert.Equal(t, v1.FaultClusterLimit, f.faults()["sf-node-08-alert-gpu-hang"].Spec.NotIsolatedReason)
	assert.Equal(t, "taint", f.faults()["sf-node-01-alert-gpu-hang"].Spec.Action)

	f = newFaultTest(t, append(nodeObjs(10), faultRule("gpu-hang", taint),
		check("sf-node-03", v1.AddonMonitorId, "taint"), check("sf-node-04", v1.StickyNodesMonitorId, "taint"), check("sf-node-05", "006", ""))...)
	f.set(firing...)
	f.round(0)
	assert.Equal(t, "taint", f.faults()["sf-node-08-alert-gpu-hang"].Spec.Action)
}

func TestIsolationLimits(t *testing.T) {
	for _, tc := range []struct{ nodes, hourly, cluster int }{{4, 2, 0}, {14, 2, 2}, {15, 2, 3}, {28, 2, 5}, {35, 3, 7}, {500, 10, 100}} {
		assert.Equal(t, tc.hourly, hourlyIsolationLimit(tc.nodes), "%d nodes", tc.nodes)
		assert.Equal(t, tc.cluster, clusterIsolationLimit(tc.nodes), "%d nodes", tc.nodes)
	}
}

// What makes no Fault, and what makes one that isolates nothing.
func TestFaultOfOtherAlerts(t *testing.T) {
	external := nodeObj("vk-1")
	external.Labels[v1.VirtualKubeletTypeLabelKey] = v1.VirtualKubeletTypeLabelValue
	silence := &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "maintenance"}, Spec: v1.AlertSilenceSpec{
		StartsAt: metav1.NewTime(t0.Add(-time.Hour)), EndsAt: metav1.NewTime(t0.Add(time.Hour)),
		Matchers: []v1.AlertMatcher{{Name: "node", Value: "node-02"}}}}
	f := newFaultTest(t, append(nodeObjs(10), external, silence, faultRule("gpu-hang", taint), faultRule("record-only", &v1.AlertFault{}),
		faultRule("notify-only", nil))...)
	forged := alertObj("alert-forged", "gpu-hang", v1.AlertStateFiring, atNode("node-03"))
	delete(forged.Status.Labels, "rule")
	f.set(
		alertObj("alert-vk", "gpu-hang", v1.AlertStateFiring, atNode("vk-1")),
		alertObj("alert-silenced", "gpu-hang", v1.AlertStateFiring, atNode("node-02")),
		forged,
		alertObj("alert-resolved", "gpu-hang", v1.AlertStateResolved, atNode("node-04")),
		alertObj("alert-gone", "gpu-hang", v1.AlertStateFiring, atNode("left-the-cluster")),
		alertObj("alert-record", "record-only", v1.AlertStateFiring, atNode("node-05")),
		alertObj("alert-notify", "notify-only", v1.AlertStateFiring, atNode("node-06")))
	f.round(0)
	got := map[string]string{}
	for name, x := range f.faults() {
		got[name] = x.Spec.Action + x.Spec.NotIsolatedReason
	}
	assert.Equal(t, map[string]string{"sf-vk-1-alert-gpu-hang": "VirtualNode", "sf-node-05-alert-record-only": "NoAction"}, got)

	withoutNode := func() int32 {
		r := &v1.AlertRule{}
		require.NoError(t, f.client.Get(context.Background(), client.ObjectKey{Name: "gpu-hang"}, r))
		require.Len(t, r.Status.Clusters, 1, "the clusters of the status are another controller's")
		return r.Status.AlertsWithoutNode
	}
	assert.EqualValues(t, 1, withoutNode())
	f.set(alertObj("alert-gone", "gpu-hang", v1.AlertStateResolved, atNode("left-the-cluster")))
	f.round(time.Minute)
	assert.Zero(t, withoutNode())

	// A silence that begins later does not end a Fault.
	f.round(30 * time.Minute)
	assert.Len(t, f.faults(), 2)
}

// Without auto repair the node stays isolated after the alerts resolve; a Fault that was stopped, or never isolated its
// node, ends with them.
func TestFaultWithoutAutoRepair(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(10), faultRule("gpu-hang", &v1.AlertFault{Action: "taint", AutoRepair: ptr.To(false)}))...)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil))
	f.round(0)
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	f.round(24 * time.Hour)
	require.Len(t, f.faults(), 1)

	// Stopped while the alert fires again: it is not isolated again, and ends once the alert resolves.
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateFiring, nil))
	stopped := f.faults()["sf-node-01-alert-gpu-hang"]
	stopped.Spec.Action, stopped.Spec.NotIsolatedReason, stopped.Spec.StoppedBy = "", v1.FaultStopped, "admin"
	require.NoError(t, f.client.Update(context.Background(), &stopped))
	f.round(time.Hour)
	require.Len(t, f.faults(), 1)
	assert.Empty(t, f.faults()["sf-node-01-alert-gpu-hang"].Spec.Action, "isolated again after it was stopped")
	f.set(alertObj("alert-aa", "gpu-hang", v1.AlertStateResolved, nil))
	f.round(time.Minute)
	f.round(5 * time.Minute)
	assert.Empty(t, f.faults())
}

// A Fault lists at most 50 alerts and counts the others, and one it does not list keeps it open too.
func TestFaultListsAtMostFiftyAlerts(t *testing.T) {
	var alerts []*v1.Alert
	for i := range maxFaultAlerts + 7 {
		alerts = append(alerts, alertObj(fmt.Sprintf("alert-%03d", i), "gpu-hang", v1.AlertStateFiring, nil))
	}
	st := &v1.FaultStatus{}
	now := metav1.NewTime(t0)
	assert.True(t, recordAlerts(st, "c1", alerts, true, now))
	assert.Len(t, st.Alerts, maxFaultAlerts)
	assert.EqualValues(t, maxFaultAlerts+7, st.AlertCount)

	for i := range maxFaultAlerts {
		alerts[i] = alertObj(alerts[i].Name, "gpu-hang", v1.AlertStateResolved, nil)
	}
	assert.True(t, recordAlerts(st, "c1", alerts, true, now), "the 7 others still fire")
	assert.False(t, recordAlerts(st, "c1", alerts[:maxFaultAlerts], true, now))
	assert.EqualValues(t, maxFaultAlerts+7, st.AlertCount)
}

// Without a rule that asks for Faults, nothing is read from the clusters or the table.
func TestNoFaultsWithoutARuleThatAsksForThem(t *testing.T) {
	f := newFaultTest(t, append(nodeObjs(2), faultRule("gpu-hang", nil))...)
	f.watchers["c1"].lister = nil
	f.round(0)
	assert.Empty(t, f.faults())
	assert.Empty(t, f.db.faultsQuery)
}
