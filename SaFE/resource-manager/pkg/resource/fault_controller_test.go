/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

func newFaultReconciler(t *testing.T, objs ...client.Object) *FaultReconciler {
	t.Helper()
	scheme, err := genMockScheme()
	assert.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Fault{}).
		WithObjects(objs...).
		Build()
	return &FaultReconciler{
		ClusterBaseReconciler: &ClusterBaseReconciler{Client: cl},
		opt:                   &FaultReconcilerOption{processWait: time.Millisecond, maxRetryCount: 3},
	}
}

func TestGenerateTaintKeyAndVal(t *testing.T) {
	fault := &v1.Fault{Spec: v1.FaultSpec{MonitorId: "m1"}}
	key, val := generateTaintKeyAndVal(fault)
	assert.Equal(t, commonfaults.GenerateTaintKey("m1"), key)
	assert.Equal(t, "", val)
}

func TestFaultReconcileNotFound(t *testing.T) {
	r := newFaultReconciler(t)
	res, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "missing"}})
	assert.NoError(t, err)
	assert.Equal(t, ctrlruntime.Result{}, res)
}

func TestFaultUpdatePhase(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1"}}
	r := newFaultReconciler(t, fault)
	err := r.updatePhase(context.Background(), fault, v1.FaultPhaseSucceeded)
	assert.NoError(t, err)
	assert.Equal(t, v1.FaultPhaseSucceeded, fault.Status.Phase)
}

func TestFaultTaintAndRemoveNodeTaint(t *testing.T) {
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Spec:       v1.NodeSpec{Cluster: pointer.String("c1")},
	}
	fault := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{Name: "f1"},
		Spec: v1.FaultSpec{
			MonitorId: "m1",
			Node:      &v1.FaultNode{AdminName: "n1", ClusterName: "c1"},
		},
	}
	r := newFaultReconciler(t, node, fault)

	// Add taint.
	assert.NoError(t, r.taintNode(context.Background(), fault))
	updated := &v1.Node{}
	assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: "n1"}, updated))
	assert.NotEmpty(t, updated.Spec.Taints)

	// Tainting again is a no-op.
	assert.NoError(t, r.taintNode(context.Background(), fault))

	// Remove taint.
	assert.NoError(t, r.removeNodeTaint(context.Background(), fault))
}

func TestFaultTaintNodeNoNode(t *testing.T) {
	fault := &v1.Fault{Spec: v1.FaultSpec{MonitorId: "m1"}}
	r := newFaultReconciler(t)
	// No node spec -> nil.
	assert.NoError(t, r.taintNode(context.Background(), fault))
	assert.NoError(t, r.removeNodeTaint(context.Background(), fault))
}

func TestFaultProcessFaultNoAction(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1"}}
	r := newFaultReconciler(t, fault)
	_, err := r.processFault(context.Background(), fault)
	assert.NoError(t, err)
	assert.Equal(t, v1.FaultPhaseSucceeded, fault.Status.Phase)
}

func TestFaultDeleteFaults(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1", Labels: map[string]string{v1.NodeIdLabel: "n1"}}}
	r := newFaultReconciler(t, fault)
	sel := labels.SelectorFromSet(map[string]string{v1.NodeIdLabel: "n1"})
	assert.NoError(t, r.deleteFaults(context.Background(), sel, nil))
	// Fault should be gone.
	assert.Error(t, r.Get(context.Background(), client.ObjectKey{Name: "f1"}, &v1.Fault{}))
}

func TestFaultDelete(t *testing.T) {
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Spec:       v1.NodeSpec{Cluster: pointer.String("c1")},
	}
	fault := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{Name: "f1", Finalizers: []string{v1.FaultFinalizer}},
		Spec:       v1.FaultSpec{MonitorId: "m1", Node: &v1.FaultNode{AdminName: "n1", ClusterName: "c1"}},
	}
	r := newFaultReconciler(t, node, fault)
	res, err := r.delete(context.Background(), fault)
	assert.NoError(t, err)
	assert.Equal(t, ctrlruntime.Result{}, res)
}

func TestFaultReconcileProcess(t *testing.T) {
	fault := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{Name: "f1"},
		Spec:       v1.FaultSpec{MonitorId: "m1"},
	}
	r := newFaultReconciler(t, fault)
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "f1"}})
	assert.NoError(t, err)
}

func TestFaultRetry(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1"}}
	r := newFaultReconciler(t, fault)
	res, err := r.retry(context.Background(), fault)
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)

	// nil fault -> no result.
	res, err = r.retry(context.Background(), nil)
	assert.NoError(t, err)
	assert.Equal(t, ctrlruntime.Result{}, res)
}

func TestFaultHandleNodeEvent(t *testing.T) {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	node.Spec.Cluster = pointerStr("c1")
	r := newFaultReconciler(t, node)
	h := r.handleNodeEvent().(genericEventHandler)
	q := resWorkQueue()
	defer q.ShutDown()
	h.Create(context.Background(), event.CreateEvent{Object: node}, q)
	// Update: node loses cluster -> delete faults path.
	newNode := node.DeepCopy()
	newNode.Spec.Cluster = nil
	h.Update(context.Background(), event.UpdateEvent{ObjectOld: node, ObjectNew: newNode}, q)
}

func TestFaultHandleConfigmapEvent(t *testing.T) {
	r := newFaultReconciler(t)
	h := r.handleConfigmapEvent()
	q := resWorkQueue()
	defer q.ShutDown()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: common.PrimusFault, Namespace: common.PrimusSafeNamespace}}
	gh := h.(interface {
		Create(context.Context, event.CreateEvent, v1.RequestWorkQueue)
		Update(context.Context, event.UpdateEvent, v1.RequestWorkQueue)
		Delete(context.Context, event.DeleteEvent, v1.RequestWorkQueue)
	})
	gh.Create(context.Background(), event.CreateEvent{Object: cm}, q)
	gh.Update(context.Background(), event.UpdateEvent{ObjectOld: cm, ObjectNew: cm.DeepCopy()}, q)
	gh.Delete(context.Background(), event.DeleteEvent{Object: cm}, q)
}

func pointerStr(s string) *string { return &s }

// A Fault from alerts has no node condition and no entry in the configuration: neither a restart, which sends a Create
// for every node, nor a change of the configuration deletes it. It does go with its node.
func TestFaultFromAlertsSurvivesRestartsAndConfigChanges(t *testing.T) {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	node.Spec.Cluster = pointerStr("c1")
	fault := func(name, id, source string) *v1.Fault {
		return &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.NodeIdLabel: "n1"}},
			Spec: v1.FaultSpec{MonitorId: id, Source: source, Node: &v1.FaultNode{ClusterName: "c1", AdminName: "n1"}}}
	}
	r := newFaultReconciler(t, node, fault("n1-alert-gpu-hang", "alert-gpu-hang", v1.FaultSourceAlert))
	q := resWorkQueue()
	defer q.ShutDown()
	left := func() []string {
		list := &v1.FaultList{}
		assert.NoError(t, r.List(context.Background(), list))
		var out []string
		for _, f := range list.Items {
			out = append(out, f.Name)
		}
		return out
	}
	nodes := r.handleNodeEvent().(genericEventHandler)
	config := r.handleConfigmapEvent().(interface {
		Create(context.Context, event.CreateEvent, v1.RequestWorkQueue)
		Delete(context.Context, event.DeleteEvent, v1.RequestWorkQueue)
	})
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: common.PrimusFault, Namespace: common.PrimusSafeNamespace}}
	for name, happen := range map[string]func(){
		"restart":        func() { nodes.Create(context.Background(), event.CreateEvent{Object: node}, q) },
		"config created": func() { config.Create(context.Background(), event.CreateEvent{Object: cm}, q) },
		"config deleted": func() { config.Delete(context.Background(), event.DeleteEvent{Object: cm}, q) },
	} {
		assert.NoError(t, r.Create(context.Background(), fault("n1-001", "001", "")), name)
		happen()
		assert.Equal(t, []string{"n1-alert-gpu-hang"}, left(), name)
	}

	gone := node.DeepCopy()
	gone.Spec.Cluster = nil
	nodes.Update(context.Background(), event.UpdateEvent{ObjectOld: node, ObjectNew: gone}, q)
	assert.Empty(t, left())
}

// Two rules' Faults on a node have a taint each: ending one leaves the node isolated.
func TestFaultsFromAlertsHaveTheirOwnTaints(t *testing.T) {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1.NodeSpec{Cluster: pointer.String("c1")}}
	fault := func(rule string) *v1.Fault {
		return &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "n1-alert-" + rule}, Spec: v1.FaultSpec{MonitorId: commonfaults.AlertMonitorId(rule),
			Source: v1.FaultSourceAlert, Action: "taint", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "n1"}}}
	}
	hang, ecc := fault("gpu-hang"), fault("gpu-ecc")
	r := newFaultReconciler(t, node, hang, ecc)
	taints := func() []string {
		n := &v1.Node{}
		assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: "n1"}, n))
		var out []string
		for _, x := range n.Spec.Taints {
			out = append(out, x.Key)
		}
		return out
	}
	for _, f := range []*v1.Fault{hang, ecc} {
		_, err := r.processFault(context.Background(), f)
		assert.NoError(t, err)
	}
	assert.Equal(t, []string{"primus-safe.alert-gpu-hang", "primus-safe.alert-gpu-ecc"}, taints())

	// Stopping one takes its action away, which removes its taint and keeps the Fault.
	hang.Spec.Action = ""
	assert.NoError(t, r.Update(context.Background(), hang))
	_, err := r.processFault(context.Background(), hang)
	assert.NoError(t, err)
	assert.Equal(t, []string{"primus-safe.alert-gpu-ecc"}, taints())
}
