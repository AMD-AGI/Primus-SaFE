/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	storageTestCluster   = "c1"
	storageTestName      = "c1-ceph"
	storageTestFlavor    = "cpu-vm"
	storageTestNamespace = v1.DefaultCephNamespace
	storageTestFsid      = "11111111-2222-3333-4444-555555555555"
	storageTestImage     = "quay.io/ceph/ceph:v19.2.2"
	storageTestTaint     = "example.com/fault"
	// storageTestDiskSize is the size in bytes of a data disk of the test node flavor.
	storageTestDiskSize = "536870912000"
)

// storageFixture is a reconciler over a fake management cluster and a fake hosting cluster.
type storageFixture struct {
	r       *StorageClusterReconciler
	clients *storageClients
	kube    *k8sfake.Clientset
	// logs holds the output of the pods of the hosting cluster by pod name
	logs map[string]string
}

// storageTestHost is a node of a test CephCluster with the devices listed for it.
type storageTestHost struct {
	name    string
	devices []string
}

// newStorageFixture builds a fixture holding the given objects of the management cluster, of the typed
// API of the hosting cluster and of its Rook API.
func newStorageFixture(t *testing.T, mgmt []client.Object, hosting []runtime.Object, rook ...runtime.Object) *storageFixture {
	t.Helper()
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1.StorageCluster{}).WithObjects(mgmt...).Build()
	kube := k8sfake.NewSimpleClientset(hosting...)
	kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		pod.CreationTimestamp = metav1.Now()
		return false, nil, nil
	})
	kinds := map[schema.GroupVersionResource]string{cephClusterGVR: "CephClusterList", bucketClaimGVR: "ObjectBucketClaimList"}
	for _, res := range cephChildResources {
		kinds[schema.GroupVersionResource{Group: cephGroup, Version: "v1", Resource: res}] = res + "List"
	}
	f := &storageFixture{kube: kube, logs: map[string]string{}}
	f.clients = &storageClients{
		kube: kube,
		dyn:  dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, rook...),
		logs: func(_ context.Context, _, name string, _ *corev1.PodLogOptions) ([]byte, error) {
			return []byte(f.logs[name]), nil
		},
	}
	f.r = &StorageClusterReconciler{Client: cl, retries: map[string]storageRetry{}}
	return f
}

// storage reads the test storage cluster from the management cluster.
func (f *storageFixture) storage(t *testing.T) *v1.StorageCluster {
	t.Helper()
	sc := &v1.StorageCluster{}
	require.NoError(t, f.r.Get(context.Background(), client.ObjectKey{Name: storageTestName}, sc))
	return sc
}

// ceph reads a CephCluster from the hosting cluster.
func (f *storageFixture) ceph(t *testing.T, namespace, name string) *unstructured.Unstructured {
	t.Helper()
	ceph, err := getCephCluster(context.Background(), f.clients.dyn, namespace, name)
	require.NoError(t, err)
	return ceph
}

// sync runs one reconcile of the test storage cluster against the hosting cluster.
func (f *storageFixture) sync(t *testing.T) *v1.StorageCluster {
	t.Helper()
	_, err := f.r.syncCeph(context.Background(), f.clients, f.storage(t))
	require.NoError(t, err)
	return f.storage(t)
}

// advance carries out the next step of a data disk removal of the test storage cluster.
func (f *storageFixture) advance(t *testing.T, rm *v1.StorageDiskRemoval) (bool, string) {
	t.Helper()
	ctx := context.Background()
	nodes, err := f.r.listNodes(ctx, storageTestCluster)
	require.NoError(t, err)
	done, refusal, err := f.r.advanceRemoval(ctx, f.clients, f.storage(t),
		f.ceph(t, storageTestNamespace, v1.DefaultCephName), nodes, rm)
	require.NoError(t, err)
	return done, refusal
}

// pods lists the pods of the Ceph namespace of the hosting cluster.
func (f *storageFixture) pods(t *testing.T) []corev1.Pod {
	t.Helper()
	list, err := f.kube.CoreV1().Pods(storageTestNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	return list.Items
}

// hasPod reports whether the Ceph namespace of the hosting cluster holds the named pod.
func (f *storageFixture) hasPod(t *testing.T, name string) bool {
	t.Helper()
	for _, pod := range f.pods(t) {
		if pod.Name == name {
			return true
		}
	}
	return false
}

// finishPod ends a pod of the hosting cluster with the given exit code and output.
func (f *storageFixture) finishPod(t *testing.T, name string, exitCode int32, output string) {
	t.Helper()
	ctx := context.Background()
	pods := f.kube.CoreV1().Pods(storageTestNamespace)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.Phase = corev1.PodSucceeded
	if exitCode != 0 {
		pod.Status.Phase = corev1.PodFailed
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: storageTaskContainer,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: exitCode, FinishedAt: metav1.Now()}},
	}}
	_, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.logs[name] = output
}

// newTestStorageCluster builds the test storage cluster with the disk count of its nodes n1, n2, ...
func newTestStorageCluster(provisioned bool, diskCounts ...int) *v1.StorageCluster {
	sc := &v1.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: storageTestName, Labels: map[string]string{v1.ClusterIdLabel: storageTestCluster}},
		Spec: v1.StorageClusterSpec{
			Cluster:        storageTestCluster,
			Type:           v1.StorageClusterCeph,
			DeletionPolicy: v1.StorageDeletionRetain,
			Ceph:           &v1.CephStorageSpec{Namespace: storageTestNamespace, Name: v1.DefaultCephName},
		},
		Status: v1.StorageClusterStatus{Imported: !provisioned},
	}
	if provisioned {
		sc.Spec.Ceph.Provision = &v1.CephProvisionSpec{ReplicaSize: 1, ObjectStore: pointer.Bool(true)}
	}
	for i, count := range diskCounts {
		sc.Spec.Nodes = append(sc.Spec.Nodes, v1.StorageNode{Name: testStorageNodeName(i), DiskCount: count})
	}
	return sc
}

// testStorageNodeName returns the name of the SaFE node with the given index, starting at n1.
func testStorageNodeName(i int) string {
	return "n" + string(rune('1'+i))
}

// testStorageHostName returns the Kubernetes node name of the SaFE node with the given index.
func testStorageHostName(i int) string {
	return "host" + string(rune('1'+i))
}

// newTestStorageNodes builds count SaFE nodes of the test cluster and their node flavor, which provides
// four data disks.
func newTestStorageNodes(count int) []client.Object {
	objs := []client.Object{&v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: storageTestFlavor},
		Spec: v1.NodeFlavorSpec{DataDisk: &v1.DiskFlavor{
			Type: v1.SSD, Quantity: resource.MustParse("500Gi"), Count: 4}},
	}}
	for i := 0; i < count; i++ {
		objs = append(objs, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testStorageNodeName(i),
				Labels: map[string]string{v1.ClusterIdLabel: storageTestCluster, v1.NodeFlavorIdLabel: storageTestFlavor},
			},
			Spec: v1.NodeSpec{Cluster: pointer.String(storageTestCluster), Hostname: pointer.String(testStorageHostName(i))},
		})
	}
	return objs
}

// newTestCephCluster builds a ready CephCluster that lists the devices of the given hosts. The owner is
// the storage cluster that created it, empty for a CephCluster created by other means.
func newTestCephCluster(namespace, name, owner string, hosts ...storageTestHost) *unstructured.Unstructured {
	nodes := []interface{}{}
	for _, host := range hosts {
		devices := []interface{}{}
		for _, device := range host.devices {
			devices = append(devices, map[string]interface{}{"name": device})
		}
		nodes = append(nodes, map[string]interface{}{"name": host.name, "devices": devices})
	}
	ceph := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephGroup + "/v1",
		"kind":       "CephCluster",
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace},
		"spec": map[string]interface{}{
			"cephVersion": map[string]interface{}{"image": storageTestImage},
			"storage":     map[string]interface{}{"useAllNodes": false, "useAllDevices": false, "nodes": nodes},
		},
		"status": map[string]interface{}{
			"phase": cephPhaseReady,
			"ceph":  map[string]interface{}{"fsid": storageTestFsid, "health": "HEALTH_OK"},
		},
	}}
	if owner != "" {
		ceph.SetLabels(map[string]string{v1.StorageClusterNameLabel: owner})
	}
	return ceph
}

// newTestCephChild builds a ready Rook resource of the Ceph namespace created by the test storage cluster.
func newTestCephChild(kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	child := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephGroup + "/v1",
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": name, "namespace": storageTestNamespace},
		"spec":       spec,
		"status":     map[string]interface{}{"phase": cephPhaseReady},
	}}
	child.SetLabels(map[string]string{v1.StorageClusterNameLabel: storageTestName})
	return child
}

// newTestHostPlacement builds a placement that limits daemons to the given Kubernetes nodes.
func newTestHostPlacement(hosts ...string) map[string]interface{} {
	values := []interface{}{}
	for _, host := range hosts {
		values = append(values, host)
	}
	return map[string]interface{}{
		"nodeAffinity": map[string]interface{}{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
				"nodeSelectorTerms": []interface{}{map[string]interface{}{
					"matchExpressions": []interface{}{map[string]interface{}{
						"key":      corev1.LabelHostname,
						"operator": string(corev1.NodeSelectorOpIn),
						"values":   values,
					}},
				}},
			},
		},
	}
}

// newTestOsd builds the deployment of a storage daemon on a Kubernetes node.
func newTestOsd(id, k8sNode string, ready bool) *appsv1.Deployment {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cephOsdDeployment(id),
			Namespace: storageTestNamespace,
			Labels:    map[string]string{"app": "rook-ceph-osd", cephOsdIdLabel: id},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: pointer.Int32(1),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				NodeSelector: map[string]string{corev1.LabelHostname: k8sNode}}},
		},
	}
	if ready {
		deploy.Status.ReadyReplicas = 1
	}
	return deploy
}

// newTestDiskLine builds the probe output line of a whole disk without partitions.
func newTestDiskLine(kname string) string {
	return `NAME="` + kname + `" KNAME="` + kname + `" TYPE="disk" SIZE="` + storageTestDiskSize +
		`" FSTYPE="" MOUNTPOINT="" RO="0" PKNAME=""` + "\n"
}

// cephDevices returns the devices a CephCluster lists for a Kubernetes node.
func cephDevices(ceph *unstructured.Unstructured, k8sNode string) []string {
	_, devices := cephNodeDevices(ceph)
	return devices[k8sNode]
}

// A storage cluster in provision mode leaves a CephCluster it did not create untouched.
func TestSyncCephLeavesForeignCephClusterInProvisionMode(t *testing.T) {
	t.Parallel()
	foreign := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "",
		storageTestHost{testStorageHostName(0), []string{"/dev/sdb", "/dev/sdc", "/dev/sdd"}})
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(true, 1)), nil, foreign)

	sc := f.sync(t)

	assert.Equal(t, v1.StorageClusterFailed, sc.Status.Phase)
	assert.Contains(t, sc.Status.Message, "adopt")
	assert.False(t, sc.Status.Provisioned)
	assert.Empty(t, f.pods(t))
	assert.Len(t, cephDevices(f.ceph(t, storageTestNamespace, v1.DefaultCephName), testStorageHostName(0)), 3)
	pools, err := f.clients.dyn.Resource(schema.GroupVersionResource{Group: cephGroup, Version: "v1", Resource: "cephblockpools"}).
		Namespace(storageTestNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, pools.Items)
}

// A new Ceph is installed only on a cluster that runs neither a CephCluster nor a Rook operator.
func TestProvisionCephRefusesClusterWithRook(t *testing.T) {
	t.Parallel()
	template := &v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: rookAddonTemplate}}
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: rookOperatorName, Namespace: "rook-system"}}
	tests := []struct {
		name    string
		hosting []runtime.Object
		rook    []runtime.Object
		refused bool
	}{
		{name: "ceph cluster in another namespace", rook: []runtime.Object{newTestCephCluster("ceph-b", "ceph-b", "")}, refused: true},
		{name: "rook operator in another namespace", hosting: []runtime.Object{operator}, refused: true},
		{name: "no rook"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mgmt := append(newTestStorageNodes(1), newTestStorageCluster(true, 1), template)
			f := newStorageFixture(t, mgmt, tt.hosting, tt.rook...)

			sc := f.sync(t)

			addons := &v1.AddonList{}
			require.NoError(t, f.r.List(context.Background(), addons))
			_, err := getCephCluster(context.Background(), f.clients.dyn, storageTestNamespace, v1.DefaultCephName)
			assert.True(t, apierrors.IsNotFound(err))
			if tt.refused {
				assert.Equal(t, v1.StorageClusterFailed, sc.Status.Phase)
				assert.Contains(t, sc.Status.Message, "adopt")
				assert.Empty(t, addons.Items)
				return
			}
			assert.Equal(t, v1.StorageClusterCreating, sc.Status.Phase)
			assert.Len(t, addons.Items, 1)
		})
	}
}

// The Destroy policy removes a CephCluster that was taken over, and leaves the CephCluster a storage
// cluster in provision mode did not create.
func TestDestroyCephChecksOwnership(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		provisioned bool
		destroyed   bool
	}{
		{name: "provision mode with a foreign ceph cluster", provisioned: true},
		{name: "ceph cluster taken over", destroyed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			class := &storagev1.StorageClass{
				ObjectMeta:  metav1.ObjectMeta{Name: "rbd"},
				Provisioner: storageTestNamespace + "." + rbdDriverSuffix,
				Parameters:  map[string]string{"clusterID": storageTestNamespace},
			}
			sc := newTestStorageCluster(tt.provisioned, 1)
			sc.Spec.DeletionPolicy = v1.StorageDeletionDestroy
			foreign := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "",
				storageTestHost{testStorageHostName(0), []string{"/dev/sdb"}})
			f := newStorageFixture(t, append(newTestStorageNodes(1), sc), []runtime.Object{class}, foreign)
			ctx := context.Background()

			message, err := f.r.destroyCeph(ctx, f.clients, f.storage(t))

			require.NoError(t, err)
			_, classErr := f.kube.StorageV1().StorageClasses().Get(ctx, class.Name, metav1.GetOptions{})
			ceph, cephErr := getCephCluster(ctx, f.clients.dyn, storageTestNamespace, v1.DefaultCephName)
			if tt.destroyed {
				assert.NotEmpty(t, message)
				assert.True(t, apierrors.IsNotFound(classErr))
				assert.True(t, apierrors.IsNotFound(cephErr))
				return
			}
			assert.Empty(t, message)
			assert.NoError(t, classErr)
			require.NoError(t, cephErr)
			confirmation, _, _ := unstructured.NestedString(ceph.Object, "spec", "cleanupPolicy", "confirmation")
			assert.Empty(t, confirmation)
		})
	}
}

// A blank disk that another CephCluster of the hosting cluster lists is not given to the storage.
func TestScaleUpSkipsDisksOfOtherCephClusters(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	own := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb"}})
	other := newTestCephCluster("ceph-b", "ceph-b", "", storageTestHost{host, []string{"/dev/disk/by-id/scsi-x"}})
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(false, 2)),
		[]runtime.Object{newTestOsd("0", host, true)}, own, other)

	sc := f.sync(t)
	assert.Equal(t, v1.StorageClusterScaling, sc.Status.Phase)
	require.Len(t, f.pods(t), 1)
	f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb")+newTestDiskLine("sdc")+newTestDiskLine("sdd")+
		"LINK /dev/disk/by-id/scsi-x /dev/sdc\nOSD sdb id=0 fsid="+storageTestFsid+"\n")
	f.sync(t)

	assert.Equal(t, []string{"/dev/sdb", "/dev/sdd"}, cephDevices(f.ceph(t, storageTestNamespace, v1.DefaultCephName), host))
	assert.Equal(t, []string{"/dev/disk/by-id/scsi-x"}, cephDevices(f.ceph(t, "ceph-b", "ceph-b"), host))
}

// newTaintedStorageNodes builds count SaFE nodes of the test cluster, the listed ones carrying a taint.
func newTaintedStorageNodes(count int, tainted ...int) []client.Object {
	objs := newTestStorageNodes(count)
	for _, i := range tainted {
		objs[i+1].(*v1.Node).Status.Taints = []corev1.Taint{{Key: storageTestTaint, Effect: corev1.TaintEffectNoSchedule}}
	}
	return objs
}

// With the switch on, adding the data disks of a tainted node lets the storage daemons and the jobs
// preparing their disks tolerate every taint.
func TestScaleUpLetsDaemonsTolerateNodeTaints(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	ceph := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb"}})
	dedicated := map[string]interface{}{"key": "dedicated", "operator": string(corev1.TolerationOpExists)}
	require.NoError(t, unstructured.SetNestedSlice(ceph.Object, []interface{}{dedicated}, "spec", "placement", "osd", "tolerations"))
	sc := newTestStorageCluster(false, 2)
	sc.Spec.TolerateNodeTaints = true
	f := newStorageFixture(t, append(newTaintedStorageNodes(1, 0), sc), []runtime.Object{newTestOsd("0", host, true)}, ceph)

	sc = f.sync(t)
	assert.Equal(t, []v1.StorageTaintedNode{{Node: testStorageNodeName(0), Taints: []string{storageTestTaint + ":NoSchedule"}}},
		sc.Status.TaintedNodes)
	require.Len(t, f.pods(t), 1)
	f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb")+newTestDiskLine("sdc")+
		"OSD sdb id=0 fsid="+storageTestFsid+"\n")
	sc = f.sync(t)

	ceph = f.ceph(t, storageTestNamespace, v1.DefaultCephName)
	require.Equal(t, []string{"/dev/sdb", "/dev/sdc"}, cephDevices(ceph, host))
	every := map[string]interface{}{"operator": string(corev1.TolerationOpExists)}
	daemons, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "placement", "osd", "tolerations")
	assert.Equal(t, []interface{}{every, dedicated}, daemons)
	jobs, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "placement", "prepareosd", "tolerations")
	assert.Equal(t, []interface{}{every}, jobs)
	assert.Len(t, sc.Status.TaintedNodes, 1)
}

// With the switch off, the data disks of a tainted node are not added; the other nodes are served and the
// placement of the storage daemons stays as it is.
func TestScaleUpSkipsTaintedNodes(t *testing.T) {
	t.Parallel()
	for _, tolerate := range []bool{false, true} {
		clean, tainted := testStorageHostName(0), testStorageHostName(1)
		// With the switch on, the tainted node asks for nothing and the placement stays as it is too
		sc := newTestStorageCluster(false, 1, 1)
		sc.Spec.TolerateNodeTaints = tolerate
		if tolerate {
			sc.Spec.Nodes = sc.Spec.Nodes[:1]
		}
		f := newStorageFixture(t, append(newTaintedStorageNodes(2, 1), sc), nil,
			newTestCephCluster(storageTestNamespace, v1.DefaultCephName, ""))

		f.sync(t)
		require.Len(t, f.pods(t), 1)
		assert.Equal(t, clean, f.pods(t)[0].Spec.NodeName)
		f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb"))
		sc = f.sync(t)

		ceph := f.ceph(t, storageTestNamespace, v1.DefaultCephName)
		assert.Equal(t, []string{"/dev/sdb"}, cephDevices(ceph, clean))
		assert.Empty(t, cephDevices(ceph, tainted))
		placement, _, _ := unstructured.NestedMap(ceph.Object, "spec", "placement")
		assert.Empty(t, placement)
		assert.Equal(t, []v1.StorageTaintedNode{{Node: testStorageNodeName(1), Taints: []string{storageTestTaint + ":NoSchedule"}}},
			sc.Status.TaintedNodes)
		if !tolerate {
			assert.Equal(t, v1.StorageClusterFailed, sc.Status.Phase)
			assert.Contains(t, sc.Status.Message, "the data disks of node "+testStorageNodeName(1)+" are not added")
		}
	}
}

// A taint counts when it keeps pods off the node and no toleration of the storage daemons names it; a
// toleration for every taint does not name it.
func TestUnnamedTaints(t *testing.T) {
	t.Parallel()
	ceph := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "")
	controlPlane := map[string]interface{}{"key": "node-role.kubernetes.io/control-plane",
		"operator": string(corev1.TolerationOpExists), "effect": string(corev1.TaintEffectNoSchedule)}
	for _, scope := range cephDaemonScopes {
		require.NoError(t, unstructured.SetNestedSlice(ceph.Object, []interface{}{controlPlane}, "spec", "placement", scope, "tolerations"))
	}
	every := map[string]interface{}{"operator": string(corev1.TolerationOpExists)}
	require.NoError(t, unstructured.SetNestedSlice(ceph.Object, []interface{}{every}, "spec", "placement", "all", "tolerations"))
	taints := []corev1.Taint{
		{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule},
		{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoExecute},
		{Key: storageTestTaint, Effect: corev1.TaintEffectNoSchedule},
		{Key: "soft", Effect: corev1.TaintEffectPreferNoSchedule},
	}
	assert.Equal(t, []string{storageTestTaint + ":NoSchedule", "node-role.kubernetes.io/control-plane:NoExecute"},
		unnamedTaints(ceph, taints))
}

// A placement that already tolerates every taint for an unlimited time is left as it is.
func TestTolerateNodeTaintsKeepsSufficientPlacement(t *testing.T) {
	t.Parallel()
	wildcard := map[string]interface{}{"operator": string(corev1.TolerationOpExists)}
	limited := map[string]interface{}{"key": corev1.TaintNodeUnreachable, "operator": string(corev1.TolerationOpExists),
		"effect": string(corev1.TaintEffectNoExecute), "tolerationSeconds": int64(30)}
	every := map[string]interface{}{"tolerations": []interface{}{wildcard}}
	cases := []struct {
		name    string
		before  map[string]interface{}
		osdOnly bool
		after   map[string]interface{}
	}{
		{"all daemons", map[string]interface{}{"all": every}, false, map[string]interface{}{"all": every}},
		{"all daemons, not applied to the storage daemons", map[string]interface{}{"all": every}, true,
			map[string]interface{}{"all": every, "osd": every, "prepareosd": every}},
		{"storage daemons and jobs", map[string]interface{}{"osd": every, "prepareosd": every}, false,
			map[string]interface{}{"osd": every, "prepareosd": every}},
		{"storage daemons only", map[string]interface{}{"osd": every}, false,
			map[string]interface{}{"osd": every, "prepareosd": every}},
		{"storage daemons limited in time", map[string]interface{}{
			"all": every, "osd": map[string]interface{}{"tolerations": []interface{}{limited}}}, false,
			map[string]interface{}{
				"all": every, "osd": map[string]interface{}{"tolerations": []interface{}{wildcard, limited}}}},
	}
	for _, c := range cases {
		ceph := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "")
		require.NoError(t, unstructured.SetNestedMap(ceph.Object, c.before, "spec", "placement"))
		require.NoError(t, unstructured.SetNestedField(ceph.Object, c.osdOnly, "spec", "storage", "onlyApplyOSDPlacement"))

		changed, err := tolerateNodeTaints(ceph)
		require.NoError(t, err)
		placement, _, _ := unstructured.NestedMap(ceph.Object, "spec", "placement")
		assert.Equal(t, c.after, placement, c.name)
		assert.Equal(t, !assert.ObjectsAreEqual(c.before, c.after), changed, c.name)
	}
}

// A storage class of the same name that the storage cluster did not create stops the installation.
func TestSyncCephRejectsForeignStorageClass(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	pool := map[string]interface{}{"failureDomain": "host"}
	foreign := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: blockStorageClass}, Provisioner: "example.com/other"}
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(true, 1)),
		[]runtime.Object{newTestOsd("0", host, true), foreign},
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, storageTestName, storageTestHost{host, []string{"/dev/sdb"}}),
		newTestCephChild("CephBlockPool", cephBlockPoolName, pool),
		newTestCephChild("CephFilesystem", cephFilesystemName, map[string]interface{}{}),
		newTestCephChild("CephFilesystemSubVolumeGroup", cephFilesystemName+"-csi", map[string]interface{}{}),
		newTestCephChild("CephObjectStore", cephObjectStoreName, map[string]interface{}{}))

	sc := f.sync(t)

	assert.Equal(t, v1.StorageClusterFailed, sc.Status.Phase)
	assert.Contains(t, sc.Status.Message, blockStorageClass)
	assert.False(t, sc.Status.Provisioned)
	class, err := f.kube.StorageV1().StorageClasses().Get(context.Background(), blockStorageClass, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "example.com/other", class.Provisioner)
}

// Data disks are added before the removal of other data disks starts.
func TestSyncCephAddsDisksBeforePendingRemovals(t *testing.T) {
	t.Parallel()
	leaving, joining := testStorageHostName(0), testStorageHostName(1)
	f := newStorageFixture(t, append(newTestStorageNodes(2), newTestStorageCluster(false, 0, 1)),
		[]runtime.Object{newTestOsd("0", leaving, true)},
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{leaving, []string{"/dev/sdb"}}))

	sc := f.sync(t)

	require.Len(t, f.pods(t), 1)
	assert.Equal(t, joining, f.pods(t)[0].Spec.NodeName)
	require.Len(t, sc.Status.Removals, 1)
	assert.Equal(t, v1.StorageRemovalPending, sc.Status.Removals[0].Phase)

	f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb"))
	sc = f.sync(t)

	ceph := f.ceph(t, storageTestNamespace, v1.DefaultCephName)
	assert.Equal(t, []string{"/dev/sdb"}, cephDevices(ceph, joining))
	assert.Equal(t, []string{"/dev/sdb"}, cephDevices(ceph, leaving))
	require.Len(t, sc.Status.Removals, 1)
	assert.Equal(t, v1.StorageRemovalPending, sc.Status.Removals[0].Phase)
}

// The metadata servers and the gateways of a created Ceph follow the placement of its CephCluster.
func TestSyncCephKeepsDaemonPlacementInStep(t *testing.T) {
	t.Parallel()
	first, second := testStorageHostName(0), testStorageHostName(1)
	ceph := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, storageTestName,
		storageTestHost{first, []string{"/dev/sdb"}}, storageTestHost{second, []string{"/dev/sdb"}})
	require.NoError(t, unstructured.SetNestedMap(ceph.Object, newTestHostPlacement(first, second), "spec", "placement", "all"))
	sc := newTestStorageCluster(true, 1, 1)
	sc.Status.Provisioned = true
	f := newStorageFixture(t, append(newTestStorageNodes(2), sc),
		[]runtime.Object{newTestOsd("0", first, true), newTestOsd("1", second, true)}, ceph,
		newTestCephChild("CephFilesystem", cephFilesystemName, map[string]interface{}{
			"metadataServer": map[string]interface{}{"activeCount": int64(1), "placement": newTestHostPlacement(first)}}),
		newTestCephChild("CephObjectStore", cephObjectStoreName, map[string]interface{}{
			"gateway": map[string]interface{}{"instances": int64(1), "placement": newTestHostPlacement(first)}}))

	f.sync(t)

	ctx := context.Background()
	for _, daemon := range []struct{ resource, name, field string }{
		{"cephfilesystems", cephFilesystemName, "metadataServer"},
		{"cephobjectstores", cephObjectStoreName, "gateway"},
	} {
		child, err := f.clients.dyn.Resource(schema.GroupVersionResource{Group: cephGroup, Version: "v1", Resource: daemon.resource}).
			Namespace(storageTestNamespace).Get(ctx, daemon.name, metav1.GetOptions{})
		require.NoError(t, err)
		placement, _, _ := unstructured.NestedMap(child.Object, "spec", daemon.field, "placement")
		assert.Equal(t, newTestHostPlacement(first, second), placement, daemon.resource)
	}
}

// A data disk whose storage daemon is not running is not counted as serving.
func TestObserveCephCountsReadyOsds(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	ceph := newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb", "/dev/sdc"}})
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(false, 2)),
		[]runtime.Object{newTestOsd("0", host, true), newTestOsd("1", host, false)}, ceph)
	ctx := context.Background()
	nodes, err := f.r.listNodes(ctx, storageTestCluster)
	require.NoError(t, err)

	obs, err := observeCeph(ctx, f.clients, f.storage(t), ceph, nodes)

	require.NoError(t, err)
	assert.Equal(t, v1.StorageClusterScaling, obs.phase)
	assert.Equal(t, "waiting for 1 storage daemons to start", obs.message)
}

// The wipe task receives the path of a device that the CephCluster lists by its bare name.
func TestWipeDiskResolvesBareDeviceName(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	sc := newTestStorageCluster(false, 0)
	sc.Spec.WipeRemovedDisks = true
	f := newStorageFixture(t, append(newTestStorageNodes(1), sc), nil,
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, ""))
	rm := &v1.StorageDiskRemoval{Node: testStorageNodeName(0), Device: "sdb", OsdId: "0", Phase: v1.StorageRemovalWiping}

	done, _ := f.advance(t, rm)

	assert.False(t, done)
	require.Len(t, f.pods(t), 1)
	pod := f.pods(t)[0]
	assert.Equal(t, host, pod.Spec.NodeName)
	var device string
	for _, env := range pod.Spec.Containers[0].Env {
		if env.Name == "DEVICE" {
			device = env.Value
		}
	}
	assert.Equal(t, "/dev/sdb", device)
}

// newRemovalFixture builds a fixture whose storage gives up the only data disk of its node, served by
// osd.0, and returns the removal at its draining step.
func newRemovalFixture(t *testing.T, wipe bool) (*storageFixture, *v1.StorageDiskRemoval) {
	t.Helper()
	host := testStorageHostName(0)
	sc := newTestStorageCluster(false, 0)
	sc.Spec.WipeRemovedDisks = wipe
	f := newStorageFixture(t, append(newTestStorageNodes(1), sc), []runtime.Object{newTestOsd("0", host, true)},
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb"}}))
	rm := &v1.StorageDiskRemoval{Node: testStorageNodeName(0), Device: "/dev/sdb", OsdId: "0", Phase: v1.StorageRemovalDraining}
	return f, rm
}

// removalTaskNames returns the names of the drain, purge and wipe pods of the removal of a test fixture.
func removalTaskNames() (string, string, string) {
	return storageTaskName(osdDrainTaskPrefix, storageTestName, "0"),
		storageTaskName(osdPurgeTaskPrefix, storageTestName, "0"),
		storageTaskName(diskWipeTaskPrefix, storageTestName, testStorageHostName(0)+"/"+"/dev/sdb")
}

// osdReplicas returns the replicas of the deployment of osd.0, or -1 when the deployment is gone.
func (f *storageFixture) osdReplicas(t *testing.T) int32 {
	t.Helper()
	deploy, err := f.kube.AppsV1().Deployments(storageTestNamespace).Get(context.Background(), cephOsdDeployment("0"), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return -1
	}
	require.NoError(t, err)
	return *deploy.Spec.Replicas
}

// A drain the storage cannot afford returns the removal to pending without changing the storage.
func TestRemovalReturnsToPendingWhenDrainIsRefused(t *testing.T) {
	t.Parallel()
	f, rm := newRemovalFixture(t, true)
	drain, purge, wipe := removalTaskNames()

	done, refusal := f.advance(t, rm)
	assert.False(t, done)
	assert.Empty(t, refusal)
	assert.True(t, f.hasPod(t, drain))

	f.finishPod(t, drain, taskRefusedExitCode, "REFUSED the data would be left on 2 hosts\n")
	done, refusal = f.advance(t, rm)

	assert.False(t, done)
	assert.Contains(t, refusal, "the data would be left on 2 hosts")
	assert.Equal(t, v1.StorageRemovalPending, rm.Phase)
	assert.Empty(t, rm.OsdId)
	assert.False(t, f.hasPod(t, drain))
	assert.False(t, f.hasPod(t, purge))
	assert.False(t, f.hasPod(t, wipe))
	assert.Equal(t, int32(1), f.osdReplicas(t))
	assert.Equal(t, []string{"/dev/sdb"}, cephDevices(f.ceph(t, storageTestNamespace, v1.DefaultCephName), testStorageHostName(0)))
}

// A removal drains the storage daemon, then purges it, then erases the disk; a step that has not
// succeeded does not let the next one start.
func TestRemovalRunsDrainPurgeWipeInOrder(t *testing.T) {
	t.Parallel()
	f, rm := newRemovalFixture(t, true)
	drain, purge, wipe := removalTaskNames()
	host := testStorageHostName(0)
	listed := func() []string {
		return cephDevices(f.ceph(t, storageTestNamespace, v1.DefaultCephName), host)
	}

	// the drain is running
	f.advance(t, rm)
	f.advance(t, rm)
	assert.Equal(t, v1.StorageRemovalDraining, rm.Phase)
	assert.Len(t, f.pods(t), 1)
	assert.Equal(t, []string{"/dev/sdb"}, listed())
	assert.Equal(t, int32(1), f.osdReplicas(t))

	// the drain failed
	f.finishPod(t, drain, 1, "")
	done, refusal := f.advance(t, rm)
	assert.False(t, done)
	assert.Empty(t, refusal)
	assert.Equal(t, v1.StorageRemovalDraining, rm.Phase)
	assert.False(t, f.hasPod(t, purge))
	assert.Equal(t, []string{"/dev/sdb"}, listed())
	assert.Equal(t, int32(1), f.osdReplicas(t))

	// the drain succeeded
	f.finishPod(t, drain, 0, "")
	done, _ = f.advance(t, rm)
	assert.False(t, done)
	assert.Equal(t, v1.StorageRemovalPurging, rm.Phase)
	assert.Empty(t, listed())
	assert.Equal(t, int32(0), f.osdReplicas(t))
	assert.Empty(t, f.pods(t))

	// the purge failed
	f.advance(t, rm)
	assert.True(t, f.hasPod(t, purge))
	f.finishPod(t, purge, 1, "")
	done, _ = f.advance(t, rm)
	assert.False(t, done)
	assert.Equal(t, v1.StorageRemovalPurging, rm.Phase)
	assert.False(t, f.hasPod(t, wipe))
	assert.Equal(t, int32(0), f.osdReplicas(t))

	// the purge succeeded
	f.finishPod(t, purge, 0, "")
	done, _ = f.advance(t, rm)
	assert.False(t, done)
	assert.Equal(t, v1.StorageRemovalWiping, rm.Phase)
	assert.Equal(t, int32(-1), f.osdReplicas(t))
	assert.Empty(t, f.pods(t))

	// the wipe refused the disk
	f.advance(t, rm)
	assert.True(t, f.hasPod(t, wipe))
	f.finishPod(t, wipe, taskRefusedExitCode, "REFUSED /dev/sdb is mounted\n")
	done, _ = f.advance(t, rm)
	assert.False(t, done)
	assert.Equal(t, v1.StorageRemovalWiping, rm.Phase)
	assert.Equal(t, "/dev/sdb is mounted", rm.Message)

	// the wipe succeeded
	f.finishPod(t, wipe, 0, "")
	done, _ = f.advance(t, rm)
	assert.True(t, done)
	assert.Empty(t, f.pods(t))
}

// A removal completes without erasing the disk when the storage cluster does not ask for it.
func TestRemovalSkipsWipe(t *testing.T) {
	t.Parallel()
	_, purge, wipe := removalTaskNames()

	t.Run("not requested", func(t *testing.T) {
		t.Parallel()
		f, rm := newRemovalFixture(t, false)
		rm.Phase = v1.StorageRemovalPurging
		f.advance(t, rm)
		f.finishPod(t, purge, 0, "")

		done, _ := f.advance(t, rm)

		assert.True(t, done)
		assert.Equal(t, int32(-1), f.osdReplicas(t))
		assert.Empty(t, f.pods(t))
	})

	t.Run("withdrawn while wiping", func(t *testing.T) {
		t.Parallel()
		f, rm := newRemovalFixture(t, true)
		rm.Phase = v1.StorageRemovalWiping
		f.advance(t, rm)
		require.True(t, f.hasPod(t, wipe))
		f.finishPod(t, wipe, 4, "")
		sc := f.storage(t)
		sc.Spec.WipeRemovedDisks = false
		require.NoError(t, f.r.Update(context.Background(), sc))

		done, _ := f.advance(t, rm)

		assert.True(t, done)
		assert.Empty(t, f.pods(t))
	})
}

// A removal continues from the step recorded on the status after the controller restarts.
func TestRemovalResumesAfterRestart(t *testing.T) {
	t.Parallel()
	f, rm := newRemovalFixture(t, false)
	drain, purge, _ := removalTaskNames()

	f.advance(t, rm)
	require.True(t, f.hasPod(t, drain))
	created := f.pods(t)[0].CreationTimestamp

	recorded := rm.DeepCopy()
	f.r = &StorageClusterReconciler{Client: f.r.Client, retries: map[string]storageRetry{}}
	f.advance(t, recorded)
	require.Len(t, f.pods(t), 1)
	assert.Equal(t, created, f.pods(t)[0].CreationTimestamp)
	assert.Equal(t, v1.StorageRemovalDraining, recorded.Phase)

	f.finishPod(t, drain, 0, "")
	f.advance(t, recorded)
	assert.Equal(t, v1.StorageRemovalPurging, recorded.Phase)

	recorded = recorded.DeepCopy()
	f.r = &StorageClusterReconciler{Client: f.r.Client, retries: map[string]storageRetry{}}
	f.advance(t, recorded)
	require.True(t, f.hasPod(t, purge))
	f.finishPod(t, purge, 0, "")
	done, _ := f.advance(t, recorded)
	assert.True(t, done)
	assert.Equal(t, int32(-1), f.osdReplicas(t))
}

// weightTask returns the pod of the hosting cluster that gives the listed storage daemons their weight.
func (f *storageFixture) weightTask(t *testing.T, ids string) *corev1.Pod {
	t.Helper()
	pods := f.pods(t)
	for i := range pods {
		for _, env := range pods[i].Spec.Containers[0].Env {
			if env.Name == "OSD_IDS" && env.Value == ids {
				return &pods[i]
			}
		}
	}
	return nil
}

// addTestOsd starts the deployment of a storage daemon on the hosting cluster.
func (f *storageFixture) addTestOsd(t *testing.T, id, k8sNode string, ready bool) {
	t.Helper()
	_, err := f.kube.AppsV1().Deployments(storageTestNamespace).Create(context.Background(),
		newTestOsd(id, k8sNode, ready), metav1.CreateOptions{})
	require.NoError(t, err)
}

// The storage daemon of an added data disk is given its weight before the storage is ready again; the
// daemons the node already had are left as they are.
func TestSyncCephGivesAddedDisksTheirWeight(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(false, 2)),
		[]runtime.Object{newTestOsd("0", host, true)},
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb"}}))

	// the node is probed and its blank disk is listed
	f.sync(t)
	require.Len(t, f.pods(t), 1)
	f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb")+newTestDiskLine("sdc"))
	sc := f.sync(t)
	assert.Equal(t, []string{"/dev/sdb", "/dev/sdc"}, cephDevices(f.ceph(t, storageTestNamespace, v1.DefaultCephName), host))
	assert.Equal(t, v1.StorageClusterScaling, sc.Status.Phase)
	assert.Equal(t, []v1.StorageDiskAddition{{Node: testStorageNodeName(0), Osds: []string{"0"}}}, sc.Status.Additions)
	assert.Empty(t, f.pods(t))

	// the daemon of the new disk runs
	f.addTestOsd(t, "1", host, true)
	sc = f.sync(t)
	task := f.weightTask(t, "1")
	require.NotNil(t, task)
	assert.Equal(t, v1.StorageClusterScaling, sc.Status.Phase)

	// the daemon has its weight
	f.finishPod(t, task.Name, 0, "RESULT weighted\n")
	sc = f.sync(t)
	assert.Equal(t, v1.StorageClusterReady, sc.Status.Phase)
	assert.Empty(t, sc.Status.Message)
	assert.Empty(t, sc.Status.Additions)
	assert.Empty(t, f.pods(t))
}

// newAdditionFixture builds a fixture whose storage has just listed two blank data disks of a node that
// had none; their storage daemons have not started.
func newAdditionFixture(t *testing.T) *storageFixture {
	t.Helper()
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(false, 2)), nil,
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, ""))
	f.sync(t)
	require.Len(t, f.pods(t), 1)
	f.finishPod(t, f.pods(t)[0].Name, 0, newTestDiskLine("sdb")+newTestDiskLine("sdc"))
	sc := f.sync(t)
	require.Equal(t, []v1.StorageDiskAddition{{Node: testStorageNodeName(0)}}, sc.Status.Additions)
	return f
}

// The storage daemons of added data disks are given their weight as they start, one task at a time.
func TestSyncCephWeighsDaemonsAsTheyStart(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	f := newAdditionFixture(t)

	// the first daemon runs, the second has not started
	f.addTestOsd(t, "0", host, true)
	f.addTestOsd(t, "1", host, false)
	f.sync(t)
	first := f.weightTask(t, "0")
	require.NotNil(t, first)

	// the second daemon runs while the task of the first has not finished
	deploy := newTestOsd("1", host, true)
	_, err := f.kube.AppsV1().Deployments(storageTestNamespace).UpdateStatus(context.Background(), deploy, metav1.UpdateOptions{})
	require.NoError(t, err)
	sc := f.sync(t)
	require.Len(t, f.pods(t), 1)
	assert.Equal(t, v1.StorageClusterScaling, sc.Status.Phase)

	f.finishPod(t, first.Name, 0, "RESULT weighted\n")
	sc = f.sync(t)
	assert.Equal(t, []v1.StorageDiskAddition{{Node: testStorageNodeName(0), Osds: []string{"0"}}}, sc.Status.Additions)
	assert.Equal(t, v1.StorageClusterScaling, sc.Status.Phase)

	sc = f.sync(t)
	second := f.weightTask(t, "1")
	require.NotNil(t, second)
	f.finishPod(t, second.Name, 0, "RESULT weighted\n")
	sc = f.sync(t)
	assert.Equal(t, v1.StorageClusterReady, sc.Status.Phase)
	assert.Empty(t, sc.Status.Additions)
	assert.Empty(t, f.pods(t))
}

// A weight that cannot be given is reported and the addition stays open.
func TestSyncCephReportsDaemonsWithoutWeight(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	f := newAdditionFixture(t)
	f.addTestOsd(t, "0", host, true)
	f.addTestOsd(t, "1", host, true)
	f.sync(t)
	task := f.weightTask(t, "0,1")
	require.NotNil(t, task)

	f.finishPod(t, task.Name, taskRefusedExitCode, "REFUSED osd.1 is not up\n")
	sc := f.sync(t)

	assert.Equal(t, v1.StorageClusterFailed, sc.Status.Phase)
	assert.Contains(t, sc.Status.Message, "osd.1 is not up")
	require.Len(t, sc.Status.Additions, 1)
	assert.Empty(t, sc.Status.Additions[0].Osds)
	assert.True(t, f.hasPod(t, task.Name))
}

// Storage daemons that start on a node without added data disks are left as they are.
func TestSyncCephLeavesOtherDaemonsUnweighed(t *testing.T) {
	t.Parallel()
	host := testStorageHostName(0)
	f := newStorageFixture(t, append(newTestStorageNodes(1), newTestStorageCluster(false, 2)),
		[]runtime.Object{newTestOsd("0", host, true)},
		newTestCephCluster(storageTestNamespace, v1.DefaultCephName, "", storageTestHost{host, []string{"/dev/sdb", "/dev/sdc"}}))

	f.sync(t)
	f.addTestOsd(t, "1", host, true)
	sc := f.sync(t)

	assert.Equal(t, v1.StorageClusterReady, sc.Status.Phase)
	assert.Empty(t, sc.Status.Additions)
	assert.Empty(t, f.pods(t))
}
