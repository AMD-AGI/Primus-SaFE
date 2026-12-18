/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"
	"time"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const storageTestCluster = "c1"

// newStorageClusterForTest builds a storage cluster that takes over a Ceph cluster of the test cluster.
func newStorageClusterForTest(name, cephNamespace, cephName string) *v1.StorageCluster {
	return &v1.StorageCluster{
		TypeMeta: metav1.TypeMeta{APIVersion: v1.SchemeGroupVersion.String(), Kind: v1.StorageClusterKind},
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{v1.ClusterIdLabel: storageTestCluster},
		},
		Spec: v1.StorageClusterSpec{
			Cluster:        storageTestCluster,
			Type:           v1.StorageClusterCeph,
			DeletionPolicy: v1.StorageDeletionRetain,
			Ceph:           &v1.CephStorageSpec{Namespace: cephNamespace, Name: cephName},
		},
	}
}

// markStorageClusterDeleting makes a storage cluster one whose deletion has started.
func markStorageClusterDeleting(sc *v1.StorageCluster) *v1.StorageCluster {
	sc.DeletionTimestamp = &metav1.Time{Time: time.Now().Truncate(time.Second)}
	sc.Finalizers = []string{v1.StorageFinalizer}
	return sc
}

// newStorageClusterValidator builds a validator over the test cluster and the given objects.
func newStorageClusterValidator(t *testing.T, objs ...client.Object) *StorageClusterValidator {
	t.Helper()
	objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: storageTestCluster}})
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	return &StorageClusterValidator{Client: c, decoder: newDecoder(t)}
}

// A backend stays taken by a storage cluster that is being deleted.
func TestStorageClusterBackendStaysTakenWhileDeleting(t *testing.T) {
	t.Parallel()
	deleting := markStorageClusterDeleting(newStorageClusterForTest("old", "rook-ceph", "rook-ceph"))
	v := newStorageClusterValidator(t, deleting)

	sc := newStorageClusterForTest("new", "rook-ceph", "rook-ceph")
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, sc, nil))
	assert.Assert(t, !resp.Allowed)
}

// A Ceph namespace of a cluster backs one storage cluster.
func TestStorageClusterNamespaceHoldsOneBackend(t *testing.T) {
	t.Parallel()
	v := newStorageClusterValidator(t, newStorageClusterForTest("a", "rook-ceph", "rook-ceph"))

	sameNamespace := newStorageClusterForTest("b", "rook-ceph", "other")
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, sameNamespace, nil))
	assert.Assert(t, !resp.Allowed)

	otherNamespace := newStorageClusterForTest("b", "ceph-b", "rook-ceph")
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, otherNamespace, nil))
	assert.Assert(t, resp.Allowed)
}

// The spec of a storage cluster cannot change once its deletion has started.
func TestStorageClusterSpecFrozenWhileDeleting(t *testing.T) {
	t.Parallel()
	old := markStorageClusterDeleting(newStorageClusterForTest("s1", "rook-ceph", "rook-ceph"))
	old.Spec.DeletionPolicy = v1.StorageDeletionDestroy
	v := newStorageClusterValidator(t, old)

	retained := old.DeepCopy()
	retained.Spec.DeletionPolicy = v1.StorageDeletionRetain
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, retained, old))
	assert.Assert(t, !resp.Allowed)

	moved := old.DeepCopy()
	moved.Spec.Ceph.Namespace = "ceph-b"
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, moved, old))
	assert.Assert(t, !resp.Allowed)

	released := old.DeepCopy()
	released.Finalizers = nil
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, released, old))
	assert.Assert(t, resp.Allowed)
}

// The data disks of a tainted node are added only with tolerateNodeTaints, which later changes may leave out.
func TestStorageClusterTaintedNodes(t *testing.T) {
	t.Parallel()
	cluster := storageTestCluster
	flavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "f1"},
		Spec:       v1.NodeFlavorSpec{DataDisk: &v1.DiskFlavor{Count: 2, Quantity: resource.MustParse("500Gi")}},
	}
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{v1.NodeFlavorIdLabel: "f1"}},
		Spec:       v1.NodeSpec{Cluster: &cluster},
	}
	old := newStorageClusterForTest("s1", "rook-ceph", "rook-ceph")
	old.Status.TaintedNodes = []v1.StorageTaintedNode{{Node: "n1", Taints: []string{"example.com/fault:NoSchedule"}}}
	v := newStorageClusterValidator(t, old, flavor, node)

	added := old.DeepCopy()
	added.Spec.Nodes = []v1.StorageNode{{Name: "n1", DiskCount: 1}}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, added, old))
	assert.Assert(t, !resp.Allowed)

	tolerated := added.DeepCopy()
	tolerated.Spec.TolerateNodeTaints = true
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, tolerated, old))
	assert.Assert(t, resp.Allowed)

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, added, tolerated))
	assert.Assert(t, resp.Allowed)
}
