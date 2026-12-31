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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

// engineTest is an engine over cluster c1, whose nodes, alerts and clock a test sets.
type engineTest struct {
	*FaultEngine
	t      *testing.T
	alerts cache.Indexer
	synced bool
	at     time.Time
	fail   func(verb string, obj client.Object) error
}

func newEngineTest(t *testing.T, objs ...client.Object) *engineTest {
	e := &engineTest{t: t, synced: true, at: t0, fail: func(string, client.Object) error { return nil },
		alerts: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})}
	objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})
	c := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithStatusSubresource(&v1.Fault{}, &v1.FaultRule{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := e.fail("create", obj); err != nil {
					return err
				}
				obj.SetUID(types.UID("uid-" + obj.GetName()))
				obj.SetCreationTimestamp(metav1.NewTime(e.at))
				return c.Create(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := e.fail("patch", obj); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	e.FaultEngine = NewFaultEngine(c, nil)
	e.now = func() time.Time { return e.at }
	e.watchers["c1"] = &watcher{lister: amdlisters.NewAlertLister(e.alerts).Alerts(v1.AlertNamespace), synced: func() bool { return e.synced },
		stop: make(chan struct{})}
	return e
}

// after runs a round once d has passed.
func (e *engineTest) after(d time.Duration) {
	e.t.Helper()
	e.at = e.at.Add(d)
	require.NoError(e.t, e.round(context.Background()))
}

func (e *engineTest) faults() map[string]v1.Fault {
	list := &v1.FaultList{}
	require.NoError(e.t, e.client.List(context.Background(), list))
	out := map[string]v1.Fault{}
	for _, f := range list.Items {
		out[f.Name] = f
	}
	return out
}

func (e *engineTest) lost(name string) bool {
	f := e.faults()[name]
	return f.SignalLost()
}

// why is the action of a fault, or why it has none.
func (e *engineTest) why(name string) string {
	e.t.Helper()
	f, ok := e.faults()[name]
	require.True(e.t, ok, "no fault %s", name)
	if f.Spec.Action != "" {
		require.Empty(e.t, f.Spec.NotIsolatedReason)
		return f.Spec.Action
	}
	return f.Spec.NotIsolatedReason
}

func change[T client.Object](e *engineTest, obj T, name string, f func(T)) {
	e.t.Helper()
	require.NoError(e.t, e.client.Get(context.Background(), client.ObjectKey{Name: name}, obj))
	f(obj)
	require.NoError(e.t, e.client.Update(context.Background(), obj))
}

func (e *engineTest) node(host string, f func(*v1.Node)) { change(e, &v1.Node{}, "sf-"+host, f) }

func (e *engineTest) rule(name string, f func(*v1.FaultRuleSpec)) {
	change(e, &v1.FaultRule{}, name, func(r *v1.FaultRule) { f(&r.Spec) })
}

// condition sets a condition of a node as of now.
func (e *engineTest) condition(host, condition string, status corev1.ConditionStatus) {
	e.node(host, func(n *v1.Node) { setCondition(n, condition, status, e.at) })
}

func setCondition(n *v1.Node, condition string, status corev1.ConditionStatus, at time.Time) {
	c := corev1.NodeCondition{Type: corev1.NodeConditionType(condition), Status: status, LastTransitionTime: metav1.NewTime(at)}
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == c.Type {
			n.Status.Conditions[i] = c
			return
		}
	}
	n.Status.Conditions = append(n.Status.Conditions, c)
}

// alert sets the alert of a signal on a node, seen now.
func (e *engineTest) alert(name, rule, source, host, state string, changes ...func(*v1.Alert)) {
	a := alertObj(name, rule, state, func(st *v1.AlertStatus) {
		st.Subject.Name, st.Subject.Node = host, host
		st.Labels["node"], st.Labels[v1.FaultSourceLabel] = host, source
		st.StartsAt, st.LastSeenAt = metav1.NewTime(e.at), metav1.NewTime(e.at)
	})
	for _, f := range changes {
		f(a)
	}
	require.NoError(e.t, e.alerts.Update(a))
}

func stale(a *v1.Alert) { a.Labels = map[string]string{v1.AlertStaleLabel: "true"} }

// readyNode is a ready node of cluster c1 with 8 GPUs, host in Kubernetes and sf-host in SaFE.
func readyNode(host string) *v1.Node {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "sf-" + host, Labels: map[string]string{v1.ClusterIdLabel: "c1", v1.NodeGpuCountLabel: "8"}},
		Spec: v1.NodeSpec{Cluster: ptr.To("c1"), Hostname: ptr.To(host)}}
	setCondition(n, "Ready", corev1.ConditionTrue, t0.Add(-time.Hour))
	n.Status.Resources = corev1.ResourceList{"amd.com/gpu": resource.MustParse("8")}
	return n
}

func readyNodes(n int) []client.Object {
	var out []client.Object
	for i := range n {
		out = append(out, readyNode(fmt.Sprintf("n%02d", i+1)))
	}
	return out
}

func faultRule(name string, severity v1.AlertSeverity, recoverAfter string, sources ...v1.FaultSource) *v1.FaultRule {
	return &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.FaultRuleSpec{Severity: severity, RecoverAfter: recoverAfter,
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{}}, Subject: v1.FaultRuleSubject{Kind: v1.FaultSubjectNode}, Sources: sources}}
}

func isolates(s v1.FaultSource) v1.FaultSource { s.Action = v1.FaultActionIsolate; return s }
func observed(s v1.FaultSource) v1.FaultSource {
	s.Action, s.Observe = v1.FaultActionIsolate, true
	return s
}
func metricSignal(name string) v1.FaultSource {
	return v1.FaultSource{Name: name, Metric: &v1.MetricRule{Expr: "x > 0"}}
}
func conditionSignal(name string, c v1.NodeConditionSource) v1.FaultSource {
	return v1.FaultSource{Name: name, NodeCondition: &c}
}

func notReadyRule() *v1.FaultRule {
	r := faultRule("node-not-ready", v1.AlertSeverityCritical, "0s",
		isolates(conditionSignal("notready", v1.NodeConditionSource{Type: "Ready", Status: []string{"False", "Unknown"}})))
	r.Spec.ID = "NotReady"
	return r
}

func pressureRule() *v1.FaultRule {
	r := faultRule("node-disk-pressure", v1.AlertSeverityWarning, "0s",
		isolates(conditionSignal("pressure", v1.NodeConditionSource{Type: "DiskPressure", Status: []string{"True"}})))
	r.Spec.ID = "DiskPressure"
	return r
}

func gpuLostRule() *v1.FaultRule {
	return faultRule("gpu-lost", v1.AlertSeverityCritical, "5m",
		isolates(conditionSignal("missing", v1.NodeConditionSource{Type: v1.NodeConditionGPUMissing, For: &metav1.Duration{Duration: 10 * time.Minute}})),
		isolates(conditionSignal("check-004", v1.NodeConditionSource{Check: "004"})))
}

// A node that disconnects has one Fault: its other conditions become Unknown, which tells nothing. It has the ID the
// failover list knows, and ends at once when the node is back.
func TestDisconnectIsOneFault(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(3), notReadyRule(), pressureRule())...)
	e.after(0)
	assert.Empty(t, e.faults())

	e.condition("n01", "Ready", corev1.ConditionUnknown)
	e.condition("n01", "DiskPressure", corev1.ConditionUnknown)
	e.after(time.Second)
	require.Len(t, e.faults(), 1)
	f := e.faults()["sf-n01-notready"]
	assert.Equal(t, v1.FaultSpec{MonitorId: "NotReady", Message: "node-not-ready: Ready is Unknown", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "sf-n01"},
		Action: "taint", IsAutoRepairEnabled: true, Source: "rule", Rule: "node-not-ready", Severity: "critical"}, f.Spec)
	assert.Equal(t, map[string]string{v1.ClusterIdLabel: "c1", v1.NodeIdLabel: "sf-n01"}, f.Labels)
	require.Len(t, f.Status.Signals, 1)
	assert.True(t, f.Status.Signals[0].Active)
	assert.NotNil(t, f.Status.IsolatedAt)

	e.condition("n01", "Ready", corev1.ConditionTrue)
	e.after(time.Minute)
	assert.Empty(t, e.faults())
}

// A node under pressure that disconnects stays under pressure until its condition is seen again.
func TestAnUnknownConditionIsNotARecovery(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(3), pressureRule())...)
	e.condition("n01", "DiskPressure", corev1.ConditionTrue)
	e.after(0)
	e.condition("n01", "DiskPressure", corev1.ConditionUnknown)
	e.after(time.Hour)
	f := e.faults()["sf-n01-diskpressure"]
	assert.True(t, f.Status.Signals[0].Active)
	assert.False(t, f.SignalLost())
	e.condition("n01", "DiskPressure", corev1.ConditionFalse)
	e.after(time.Minute)
	assert.Empty(t, e.faults())
}

// The Fault the ConfigMap made is taken over with its taint, so its node is not released in between.
func TestAFaultFromTheConfigMapIsTakenOver(t *testing.T) {
	old := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "sf-n01-notready", UID: "u1", Labels: map[string]string{v1.FaultMonitorId: "NotReady"},
		CreationTimestamp: metav1.NewTime(t0.Add(-time.Hour))},
		Spec: v1.FaultSpec{MonitorId: "NotReady", Action: "taint", Message: "kubelet stopped", IsAutoRepairEnabled: true,
			Node: &v1.FaultNode{ClusterName: "c1", AdminName: "sf-n01"}}, Status: v1.FaultStatus{Phase: v1.FaultPhaseSucceeded}}
	e := newEngineTest(t, append(readyNodes(3), old)...)
	e.condition("n01", "Ready", corev1.ConditionFalse)
	e.after(0)
	assert.Empty(t, e.faults()["sf-n01-notready"].Spec.Source, "changed without a rule")

	require.NoError(t, e.client.Create(context.Background(), notReadyRule()))
	e.after(0)
	f := e.faults()["sf-n01-notready"]
	assert.EqualValues(t, "u1", f.UID)
	assert.Equal(t, "node-not-ready", f.Spec.Rule)
	assert.Equal(t, "taint", f.Spec.Action)
	assert.Equal(t, v1.FaultPhaseSucceeded, f.Status.Phase)
	assert.True(t, f.Status.IsolatedAt.Time.Equal(t0.Add(-time.Hour)))
}

// Only that a virtual node is not ready is recorded, for failover, and it is not isolated.
func TestAVirtualNodeIsOnlyRecorded(t *testing.T) {
	vk := readyNode("vk1")
	vk.Labels[v1.VirtualKubeletTypeLabelKey] = v1.VirtualKubeletTypeLabelValue
	vk.Status.Resources = nil
	setCondition(vk, "Ready", corev1.ConditionFalse, t0)
	setCondition(vk, "DiskPressure", corev1.ConditionTrue, t0)
	setCondition(vk, v1.PrimusSafePrefix+"004", corev1.ConditionTrue, t0)
	e := newEngineTest(t, vk, notReadyRule(), pressureRule(), gpuLostRule())
	e.after(0)
	e.after(time.Hour)
	require.Len(t, e.faults(), 1)
	assert.Equal(t, v1.FaultVirtualNode, e.why("sf-vk1-notready"))
}

// Missing GPUs count after 10 minutes, and are not judged while the node is not ready.
func TestGPUMissing(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), gpuLostRule())...)
	gpus := func(n string) {
		e.node("n01", func(x *v1.Node) { x.Status.Resources = corev1.ResourceList{"amd.com/gpu": resource.MustParse(n)} })
	}
	gpus("7")
	e.after(0)
	e.after(9 * time.Minute)
	assert.Empty(t, e.faults())
	gpus("8")
	e.after(time.Minute)
	gpus("7")
	e.after(time.Minute)
	e.after(9 * time.Minute)
	assert.Empty(t, e.faults(), "the 10 minutes went on after the GPUs were back")
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why("sf-n01-gpu-lost"))
	assert.Equal(t, "gpu-lost: 7 of 8 GPUs are usable", e.faults()["sf-n01-gpu-lost"].Spec.Message)

	// A restart forgets since when, but not the Fault.
	e.gpusMissing = map[string]time.Time{}
	e.after(time.Minute)
	assert.Nil(t, e.faults()["sf-n01-gpu-lost"].Status.RecoveredAt)

	e.condition("n01", "Ready", corev1.ConditionUnknown)
	gpus("8")
	e.after(time.Hour)
	assert.Nil(t, e.faults()["sf-n01-gpu-lost"].Status.RecoveredAt, "judged while the node is not ready")

	e.condition("n01", "Ready", corev1.ConditionTrue)
	e.after(time.Minute)
	e.after(4 * time.Minute)
	assert.Len(t, e.faults(), 1)
	e.after(time.Minute)
	assert.Empty(t, e.faults())
}

// A check of the node-agent is in the Fault by its ID, which failover knows.
func TestACheckIsRecordedByItsID(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), gpuLostRule())...)
	e.condition("n01", v1.PrimusSafePrefix+"004", corev1.ConditionTrue)
	e.after(0)
	assert.Equal(t, []string{"004"}, e.faults()["sf-n01-gpu-lost"].Spec.CheckIds)
	assert.Equal(t, "gpu-lost", e.faults()["sf-n01-gpu-lost"].Spec.MonitorId)
}

// A light signal is recorded; one that asks to isolate does so for the whole Fault, also after it is gone; and putting it
// back to observe releases the node in the next round.
func TestTheActionFollowsTheSignalsAndTheRule(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), faultRule("gpu-memory-error", v1.AlertSeverityCritical, "24h",
		metricSignal("deferred"), observed(metricSignal("repeated"))))...)
	name := "sf-n01-gpu-memory-error"
	e.alert("alert-aa", "gpu-memory-error", "deferred", "n01", v1.AlertStateFiring)
	e.after(0)
	assert.Equal(t, v1.FaultLightSignal, e.why(name))

	e.alert("alert-bb", "gpu-memory-error", "repeated", "n01", v1.AlertStateFiring)
	e.after(time.Minute)
	require.Len(t, e.faults(), 1)
	assert.Equal(t, v1.FaultObserved, e.why(name))
	assert.Equal(t, "repeated", e.faults()[name].Status.IsolationSource)
	assert.Nil(t, e.faults()[name].Status.IsolatedAt)

	e.alert("alert-aa", "gpu-memory-error", "deferred", "n01", v1.AlertStateResolved)
	e.alert("alert-bb", "gpu-memory-error", "repeated", "n01", v1.AlertStateResolved)
	e.rule("gpu-memory-error", func(s *v1.FaultRuleSpec) { s.Sources[1].Observe = false })
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why(name))
	assert.NotNil(t, e.faults()[name].Status.RecoveredAt)

	e.rule("gpu-memory-error", func(s *v1.FaultRuleSpec) { s.Sources[1].Observe = true })
	e.after(time.Minute)
	assert.Equal(t, v1.FaultObserved, e.why(name))
	assert.NotNil(t, e.faults()[name].Status.ReleasedAt)

	// An override does the same on its cluster.
	e.rule("gpu-memory-error", func(s *v1.FaultRuleSpec) {
		s.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c1"}, Sources: []v1.FaultSourceOverride{{Name: "repeated", Observe: ptr.To(false)}}}}
	})
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why(name))
	assert.Nil(t, e.faults()[name].Status.ReleasedAt)

	e.after(23 * time.Hour)
	assert.Len(t, e.faults(), 1)
	e.after(time.Hour)
	assert.Empty(t, e.faults())
}

// Not seeing a metric signal is not its recovery: its source went quiet, its object is gone, the cluster's alerts are not
// known, or nothing has been reported for long. A log signal is over once its lines stop.
func TestALostSignalIsNotARecovery(t *testing.T) {
	logSignal := v1.FaultSource{Name: "log", Log: &v1.LogRule{}}
	e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "5m", isolates(metricSignal("metric")), logSignal))...)
	lost := func(want bool, what string) {
		t.Helper()
		f, ok := e.faults()["sf-n01-r"]
		require.True(t, ok, what)
		assert.Equal(t, want, f.SignalLost(), what)
		assert.Nil(t, f.Status.RecoveredAt, what)
		assert.Equal(t, "taint", f.Spec.Action, what)
	}
	fire := func() { e.alert("alert-aa", "r", "metric", "n01", v1.AlertStateFiring) }
	fire()
	e.after(0)
	lost(false, "firing")

	e.alert("alert-aa", "r", "metric", "n01", v1.AlertStateResolved, stale)
	e.after(time.Hour)
	lost(true, "stale")
	require.NoError(t, e.alerts.Replace(nil, ""))
	e.after(24 * time.Hour)
	lost(true, "its object is gone")
	fire()
	e.after(time.Minute)
	lost(false, "firing again")
	e.after(16 * time.Minute)
	lost(true, "not reported for 16 minutes")
	e.synced = false
	e.after(time.Hour)
	lost(true, "the alerts are not known")
	e.synced = true

	e.alert("alert-aa", "r", "metric", "n01", v1.AlertStateResolved)
	e.alert("alert-bb", "r", "log", "n01", v1.AlertStateFiring)
	e.after(time.Hour)
	assert.False(t, e.lost("sf-n01-r"))
	require.NoError(t, e.alerts.Replace(nil, ""))
	e.after(time.Minute)
	assert.NotNil(t, e.faults()["sf-n01-r"].Status.RecoveredAt, "a log signal whose lines stopped")
	e.after(5 * time.Minute)
	assert.Empty(t, e.faults())
}

// The rules isolate a fifth of the nodes, those isolated by hand included; the others wait and are isolated as nodes are
// released, critical first. A node Kubernetes reports is isolated over the limit.
func TestTheLimit(t *testing.T) {
	objs := append(readyNodes(14), faultRule("warn", v1.AlertSeverityWarning, "0s", isolates(metricSignal("m"))),
		faultRule("crit", v1.AlertSeverityCritical, "0s", isolates(metricSignal("m"))), notReadyRule())
	e := newEngineTest(t, objs...)
	e.node("n14", func(n *v1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: "primus-safe.broken-fan", Effect: corev1.TaintEffectNoSchedule}}
	})
	// None of these is an isolation.
	e.node("n13", func(n *v1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: v1.PrimusSafePrefix + v1.AddonMonitorId, Effect: corev1.TaintEffectNoSchedule}}
		n.Status.Taints = []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
	})
	e.alert("alert-01", "warn", "m", "n01", v1.AlertStateFiring)
	e.alert("alert-02", "crit", "m", "n02", v1.AlertStateFiring)
	e.alert("alert-03", "crit", "m", "n03", v1.AlertStateFiring)
	e.alert("alert-05", "warn", "m", "n02", v1.AlertStateFiring)
	e.condition("n04", "Ready", corev1.ConditionFalse)
	e.after(0)
	// 14 nodes make 2: the one isolated by hand and the one that is not ready.
	assert.Equal(t, "taint", e.why("sf-n04-notready"))
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n01-warn"))
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n02-crit"))

	e.condition("n04", "Ready", corev1.ConditionTrue)
	e.after(time.Minute)
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why("sf-n02-crit"), "critical first")
	assert.Equal(t, "taint", e.why("sf-n02-warn"), "another fault of an isolated node adds nothing")
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n03-crit"))
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n01-warn"))

	e.node("n14", func(n *v1.Node) { n.Spec.Taints = nil })
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why("sf-n03-crit"))
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n01-warn"))
}

// The taint of a Fault that lost its action does not keep its place, and a cluster of few nodes may have one isolated.
func TestAReleasedNodeMakesRoomAtOnce(t *testing.T) {
	assert.Equal(t, []int{1, 1, 2, 3}, []int{commonfaults.IsolationLimit(1), commonfaults.IsolationLimit(9), commonfaults.IsolationLimit(14), commonfaults.IsolationLimit(15)})
	e := newEngineTest(t, append(readyNodes(3), faultRule("a", v1.AlertSeverityCritical, "0s", isolates(metricSignal("m"))),
		faultRule("b", v1.AlertSeverityCritical, "0s", isolates(metricSignal("m"))))...)
	e.alert("alert-01", "a", "m", "n01", v1.AlertStateFiring)
	e.after(0)
	e.alert("alert-02", "b", "m", "n02", v1.AlertStateFiring)
	e.node("n01", func(n *v1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: "primus-safe.a", Effect: corev1.TaintEffectNoSchedule}}
	})
	e.after(time.Minute)
	assert.Equal(t, v1.FaultClusterLimit, e.why("sf-n02-b"))
	e.rule("a", func(s *v1.FaultRuleSpec) { s.Sources[0].Observe = true })
	e.after(time.Minute)
	assert.Equal(t, v1.FaultObserved, e.why("sf-n01-a"))
	assert.Equal(t, "taint", e.why("sf-n02-b"))
}

// A stopped Fault releases its node, stays while its signals hold, and ends as soon as they are gone; the next time they
// hold is another Fault.
func TestAStoppedFault(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "24h", isolates(metricSignal("m"))))...)
	e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring)
	e.after(0)
	change(e, &v1.Fault{}, "sf-n01-r", func(f *v1.Fault) { f.Spec.StoppedBy, f.Spec.StoppedAt = "admin", ptr.To(metav1.NewTime(e.at)) })
	e.after(time.Minute)
	assert.Equal(t, v1.FaultStopped, e.why("sf-n01-r"))
	e.after(10 * time.Minute)
	assert.Equal(t, "admin", e.faults()["sf-n01-r"].Spec.StoppedBy)
	e.alert("alert-01", "r", "m", "n01", v1.AlertStateResolved)
	e.after(time.Minute)
	assert.Empty(t, e.faults())
	e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring)
	e.after(time.Minute)
	assert.Equal(t, "taint", e.why("sf-n01-r"))
}

// While a silence matches, a Fault is recorded and isolates nothing; a node isolated before stays so.
func TestASilence(t *testing.T) {
	silence := &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "maintenance"}, Spec: v1.AlertSilenceSpec{
		StartsAt: metav1.NewTime(t0.Add(time.Minute)), EndsAt: metav1.NewTime(t0.Add(time.Hour)),
		Matchers: []v1.AlertMatcher{{Name: "rule", Value: "r"}}}}
	e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "24h", isolates(metricSignal("m"))), silence)...)
	e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring)
	e.after(0)
	e.alert("alert-02", "r", "m", "n02", v1.AlertStateFiring)
	e.after(2 * time.Minute)
	assert.Equal(t, "taint", e.why("sf-n01-r"))
	assert.Equal(t, v1.FaultSilenced, e.why("sf-n02-r"))
	e.alert("alert-02", "r", "m", "n02", v1.AlertStateFiring)
	e.after(time.Hour)
	assert.Equal(t, "taint", e.why("sf-n02-r"))
}

// The Faults of a rule that is disabled, on the cluster or in general, deleted, or given another ID end with that reason.
func TestTheFaultsOfARuleThatNoLongerRunsEnd(t *testing.T) {
	for name, stop := range map[string]func(*engineTest){
		"disabled": func(e *engineTest) { e.rule("r", func(s *v1.FaultRuleSpec) { s.Disabled = true }) },
		"disabled on the cluster": func(e *engineTest) {
			e.rule("r", func(s *v1.FaultRuleSpec) {
				s.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c1"}, Disabled: ptr.To(true)}}
			})
		},
		"another cluster": func(e *engineTest) {
			e.rule("r", func(s *v1.FaultRuleSpec) { s.Clusters = v1.SuiteClusterSelector{Names: []string{"c2"}} })
		},
		"deleted": func(e *engineTest) {
			require.NoError(e.t, e.client.Delete(context.Background(), &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "r"}}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "24h", isolates(metricSignal("m"))))...)
			e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring)
			e.after(0)
			require.Len(t, e.faults(), 1)
			var ended v1.FaultStatus
			e.fail = func(verb string, obj client.Object) error { return nil }
			// A finalizer keeps the object, as the FaultReconciler's does.
			change(e, &v1.Fault{}, "sf-n01-r", func(f *v1.Fault) { f.Finalizers = []string{v1.FaultFinalizer} })
			stop(e)
			e.after(time.Minute)
			f := e.faults()["sf-n01-r"]
			ended = f.Status
			assert.False(t, f.DeletionTimestamp.IsZero())
			assert.Equal(t, v1.FaultEndRuleDisabled, ended.EndReason)
			assert.NotNil(t, ended.ReleasedAt)
			e.after(time.Minute)
		})
	}
}

// A rule that is wrong makes 200 Faults on a cluster at most, and one whose signals name no node of it says so.
func TestARuleThatIsWrong(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(210), faultRule("r", v1.AlertSeverityWarning, "", metricSignal("m")))...)
	for i := range 210 {
		e.alert(fmt.Sprintf("alert-%03d", i), "r", "m", fmt.Sprintf("n%02d", i+1), v1.AlertStateFiring)
	}
	e.alert("alert-x", "r", "m", "elsewhere", v1.AlertStateFiring)
	e.after(0)
	e.after(time.Minute)
	assert.Len(t, e.faults(), maxOpenFaults)
	rule := &v1.FaultRule{}
	require.NoError(t, e.client.Get(context.Background(), client.ObjectKey{Name: "r"}, rule))
	assert.EqualValues(t, 1, rule.Status.SignalsWithoutSubject)
	assert.Equal(t, v1.FaultNotRequested, e.why("sf-n01-r"))
}

// A problem that lasts keeps one Fault open, however often its alerts are written.
func TestAFaultStaysOpenWhileTheProblemLasts(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "5m", isolates(metricSignal("m"))))...)
	started := e.at
	for range 48 * 12 {
		e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring, func(a *v1.Alert) { a.Status.StartsAt = metav1.NewTime(started) })
		e.after(5 * time.Minute)
	}
	f := e.faults()["sf-n01-r"]
	assert.True(t, f.CreationTimestamp.Time.Equal(started.Add(5*time.Minute)))
	assert.False(t, f.SignalLost())
}

// A write that fails is tried again in the next round, and does not hold up the other Faults.
func TestAFailedWriteIsTriedAgain(t *testing.T) {
	e := newEngineTest(t, append(readyNodes(10), faultRule("r", v1.AlertSeverityCritical, "5m", isolates(metricSignal("m"))))...)
	e.alert("alert-01", "r", "m", "n01", v1.AlertStateFiring)
	e.alert("alert-02", "r", "m", "n02", v1.AlertStateFiring)
	e.fail = func(verb string, obj client.Object) error {
		if verb == "create" && obj.GetName() == "sf-n01-r" {
			return errors.New("refused")
		}
		return nil
	}
	assert.ErrorContains(t, e.round(context.Background()), "fault sf-n01-r: refused")
	assert.Len(t, e.faults(), 1)
	e.fail = func(string, client.Object) error { return nil }
	e.after(time.Minute)
	assert.Len(t, e.faults(), 2)
}

func TestTheEngineRunsWithoutRules(t *testing.T) {
	e := newEngineTest(t, readyNodes(1)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	e.clients = func(string) (any, func() (versioned.Interface, error), error) {
		return nil, nil, errors.New("not connected")
	}
	go func() { done <- e.Start(ctx) }()
	e.Wake()
	e.Wake()
	cancel()
	require.NoError(t, <-done)
	assert.True(t, e.NeedLeaderElection())
}

func TestNodeConditionsChanged(t *testing.T) {
	a, b := readyNode("n1"), readyNode("n1")
	setCondition(b, "Ready", corev1.ConditionTrue, t0)
	assert.False(t, nodeConditionsChanged(a, b), "a heartbeat")
	setCondition(b, "Ready", corev1.ConditionUnknown, t0)
	assert.True(t, nodeConditionsChanged(a, b))
}

// The Fault of a workload the platform ended is a record: it ends in the next round, with the cause as its signal.
func TestTheFaultOfAWorkloadIsARecord(t *testing.T) {
	ended := metav1.NewTime(t0)
	e := newEngineTest(t, readyNode("n01"), &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "w-killed", UID: "u1", Finalizers: []string{v1.FaultFinalizer}},
		Spec: v1.FaultSpec{MonitorId: "killed", Source: v1.FaultSourceRule, Rule: "killed",
			Workload: &v1.FaultWorkload{ClusterName: "c1", ID: "w", Signal: "platform", Cause: v1.FailurePreempted, EndedAt: ended}}})
	e.after(time.Minute)
	f := e.faults()["w-killed"]
	assert.False(t, f.DeletionTimestamp.IsZero())
	assert.Equal(t, v1.FaultEndWorkloadEnded, f.Status.EndReason)
	require.Len(t, f.Status.Signals, 1)
	assert.Equal(t, "platform/failureCause/preempted", f.Status.Signals[0].Source+"/"+f.Status.Signals[0].Kind+"/"+f.Status.Signals[0].Message)
	assert.False(t, f.Status.Signals[0].Active)
	e.after(time.Minute)
}
