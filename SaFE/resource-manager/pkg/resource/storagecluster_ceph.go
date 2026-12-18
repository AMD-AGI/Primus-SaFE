/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	cephOsdSelector = "app=rook-ceph-osd"
	cephOsdIdLabel  = "ceph-osd-id"
)

var cephClusterGVR = schema.GroupVersionResource{Group: "ceph.rook.io", Version: "v1", Resource: "cephclusters"}

// getCephCluster reads the Rook CephCluster of a storage cluster from its hosting cluster.
func getCephCluster(ctx context.Context, dyn dynamic.Interface, namespace, name string) (*unstructured.Unstructured, error) {
	return dyn.Resource(cephClusterGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}

// listCephClusters returns the CephClusters of every namespace of a hosting cluster, none when the
// cluster does not serve the Rook API.
func listCephClusters(ctx context.Context, dyn dynamic.Interface) ([]unstructured.Unstructured, error) {
	list, err := dyn.Resource(cephClusterGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return list.Items, nil
}

// otherCephDevices returns the devices listed by the CephClusters of a hosting cluster other than the
// named one, by Kubernetes node name.
func otherCephDevices(ctx context.Context, dyn dynamic.Interface, namespace, name string) (map[string][]string, error) {
	clusters, err := listCephClusters(ctx, dyn)
	if err != nil {
		return nil, err
	}
	devices := map[string][]string{}
	for i := range clusters {
		if clusters[i].GetNamespace() == namespace && clusters[i].GetName() == name {
			continue
		}
		_, listed := cephNodeDevices(&clusters[i])
		for k8sNode, names := range listed {
			devices[k8sNode] = append(devices[k8sNode], names...)
		}
	}
	return devices, nil
}

// isCephCreatedBy reports whether the CephCluster was created by the storage cluster.
func isCephCreatedBy(ceph *unstructured.Unstructured, sc *v1.StorageCluster) bool {
	return ceph.GetLabels()[v1.StorageClusterNameLabel] == sc.Name
}

// updateCephCluster writes a modified CephCluster back to its hosting cluster.
func updateCephCluster(ctx context.Context, dyn dynamic.Interface, ceph *unstructured.Unstructured) error {
	updated, err := dyn.Resource(cephClusterGVR).Namespace(ceph.GetNamespace()).Update(ctx, ceph, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	ceph.SetResourceVersion(updated.GetResourceVersion())
	return nil
}

// cephImage returns the Ceph image of the cluster.
func cephImage(ceph *unstructured.Unstructured) string {
	image, _, _ := unstructured.NestedString(ceph.Object, "spec", "cephVersion", "image")
	return image
}

// cephStorageNodes returns the per-node entries of the storage spec.
func cephStorageNodes(ceph *unstructured.Unstructured) []interface{} {
	nodes, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "storage", "nodes")
	return nodes
}

// cephSelectsDevices reports whether the cluster picks nodes or devices by itself instead of listing them.
func cephSelectsDevices(ceph *unstructured.Unstructured) bool {
	storage, _, _ := unstructured.NestedMap(ceph.Object, "spec", "storage")
	if selectsDevices(storage) {
		return true
	}
	if all, _ := storage["useAllNodes"].(bool); all {
		return true
	}
	if sets, _ := storage["storageClassDeviceSets"].([]interface{}); len(sets) > 0 {
		return true
	}
	for _, item := range cephStorageNodes(ceph) {
		if node, ok := item.(map[string]interface{}); ok && selectsDevices(node) {
			return true
		}
	}
	return false
}

// selectsDevices reports whether a storage scope uses every device or a device filter.
func selectsDevices(scope map[string]interface{}) bool {
	if all, _ := scope["useAllDevices"].(bool); all {
		return true
	}
	for _, key := range []string{"deviceFilter", "devicePathFilter"} {
		if filter, _ := scope[key].(string); filter != "" {
			return true
		}
	}
	return false
}

// cephNodeDevices returns the node names of the storage spec in order and the device names listed for each.
func cephNodeDevices(ceph *unstructured.Unstructured) ([]string, map[string][]string) {
	var order []string
	devices := map[string][]string{}
	for _, item := range cephStorageNodes(ceph) {
		node, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := node["name"].(string)
		if name == "" {
			continue
		}
		order = append(order, name)
		devices[name] = []string{}
		list, _ := node["devices"].([]interface{})
		for _, d := range list {
			device, ok := d.(map[string]interface{})
			if !ok {
				continue
			}
			if deviceName, _ := device["name"].(string); deviceName != "" {
				devices[name] = append(devices[name], deviceName)
			}
		}
	}
	return order, devices
}

// addCephDevices appends devices to the storage spec, creating the entry of a node that has none.
func addCephDevices(ceph *unstructured.Unstructured, additions map[string][]string) error {
	nodes := cephStorageNodes(ceph)
	index := map[string]int{}
	for i, item := range nodes {
		if node, ok := item.(map[string]interface{}); ok {
			if name, _ := node["name"].(string); name != "" {
				index[name] = i
			}
		}
	}
	names := make([]string, 0, len(additions))
	for name := range additions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var added []interface{}
		for _, device := range additions[name] {
			added = append(added, map[string]interface{}{"name": device})
		}
		if i, ok := index[name]; ok {
			node := nodes[i].(map[string]interface{})
			existing, _ := node["devices"].([]interface{})
			node["devices"] = append(existing, added...)
			continue
		}
		nodes = append(nodes, map[string]interface{}{"name": name, "devices": added})
	}
	return unstructured.SetNestedSlice(ceph.Object, nodes, "spec", "storage", "nodes")
}

// cephDaemonScopes are the placements of the storage daemons and of the jobs preparing their disks.
var cephDaemonScopes = []string{"osd", "prepareosd"}

// cephTolerations returns the tolerations of a placement in the order they are matched: its own, then
// the ones shared by every daemon unless the storage daemons leave those out.
func cephTolerations(ceph *unstructured.Unstructured, scope string) []interface{} {
	tolerations, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "placement", scope, "tolerations")
	if only, _, _ := unstructured.NestedBool(ceph.Object, "spec", "storage", "onlyApplyOSDPlacement"); !only {
		shared, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "placement", "all", "tolerations")
		tolerations = append(tolerations, shared...)
	}
	return tolerations
}

// tolerateNodeTaints lets the storage daemons and the jobs preparing their disks run on tainted nodes for
// an unlimited time, keeping the tolerations they already have. It reports whether the spec changed.
func tolerateNodeTaints(ceph *unstructured.Unstructured) (bool, error) {
	changed := false
	for _, scope := range cephDaemonScopes {
		if toleratesEveryTaint(cephTolerations(ceph, scope)) {
			continue
		}
		own, _, _ := unstructured.NestedSlice(ceph.Object, "spec", "placement", scope, "tolerations")
		own = append([]interface{}{map[string]interface{}{"operator": string(corev1.TolerationOpExists)}}, own...)
		if err := unstructured.SetNestedSlice(ceph.Object, own, "spec", "placement", scope, "tolerations"); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// toleratesEveryTaint reports whether the tolerations, in the order they are matched, hold a toleration
// matching every taint ahead of any toleration that is limited in time.
func toleratesEveryTaint(tolerations []interface{}) bool {
	for _, item := range tolerations {
		toleration, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if _, limited := toleration["tolerationSeconds"]; limited {
			return false
		}
		key, _ := toleration["key"].(string)
		effect, _ := toleration["effect"].(string)
		if toleration["operator"] == string(corev1.TolerationOpExists) && key == "" && effect == "" {
			return true
		}
	}
	return false
}

// unnamedTaints returns the taints keeping pods off a node that no toleration of the storage daemons or
// of the jobs preparing their disks names, each as key:effect.
func unnamedTaints(ceph *unstructured.Unstructured, taints []corev1.Taint) []string {
	var found []string
	for i := range taints {
		taint := &taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		for _, scope := range cephDaemonScopes {
			if !namesTaint(cephTolerations(ceph, scope), taint) {
				found = append(found, taint.Key+":"+string(taint.Effect))
				break
			}
		}
	}
	sort.Strings(found)
	return found
}

// namesTaint reports whether one of the tolerations names the key of the taint and matches it.
func namesTaint(tolerations []interface{}, taint *corev1.Taint) bool {
	for _, item := range tolerations {
		toleration, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if effect, _ := toleration["effect"].(string); effect != "" && effect != string(taint.Effect) {
			continue
		}
		if key, _ := toleration["key"].(string); key != taint.Key {
			continue
		}
		switch operator, _ := toleration["operator"].(string); operator {
		case string(corev1.TolerationOpExists):
			return true
		case "", string(corev1.TolerationOpEqual):
			if value, _ := toleration["value"].(string); value == taint.Value {
				return true
			}
		}
	}
	return false
}

// removeCephDevice removes a device from the storage spec, and the entry of its node when no device is
// left on it. It reports whether the spec changed.
func removeCephDevice(ceph *unstructured.Unstructured, k8sNode, device string) (bool, error) {
	nodes := cephStorageNodes(ceph)
	for i, item := range nodes {
		node, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := node["name"].(string); name != k8sNode {
			continue
		}
		list, _ := node["devices"].([]interface{})
		kept := make([]interface{}, 0, len(list))
		for _, d := range list {
			if entry, ok := d.(map[string]interface{}); ok {
				if name, _ := entry["name"].(string); name == device {
					continue
				}
			}
			kept = append(kept, d)
		}
		if len(kept) == len(list) {
			return false, nil
		}
		if len(kept) == 0 {
			nodes = append(nodes[:i], nodes[i+1:]...)
		} else {
			node["devices"] = kept
		}
		return true, unstructured.SetNestedSlice(ceph.Object, nodes, "spec", "storage", "nodes")
	}
	return false, nil
}

// cephFsid returns the unique id of the Ceph cluster.
func cephFsid(ceph *unstructured.Unstructured) string {
	fsid, _, _ := unstructured.NestedString(ceph.Object, "status", "ceph", "fsid")
	return fsid
}

// cephCrushHost returns the name of the CRUSH host bucket of a Kubernetes node.
func cephCrushHost(k8sNode string) string {
	return strings.ReplaceAll(k8sNode, ".", "-")
}

// stopCephOsd scales the deployment of a storage daemon to zero. It does nothing when the deployment is
// gone, and returns a problem instead of stopping a deployment that runs on another node.
func stopCephOsd(ctx context.Context, kube kubernetes.Interface, namespace, osdId, k8sNode string) (string, error) {
	deployments := kube.AppsV1().Deployments(namespace)
	deploy, err := deployments.Get(ctx, cephOsdDeployment(osdId), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if node := deploy.Spec.Template.Spec.NodeSelector[corev1.LabelHostname]; node != k8sNode {
		return fmt.Sprintf("the storage daemon osd.%s runs on node %s, not on %s", osdId, node, k8sNode), nil
	}
	if deploy.Spec.Replicas != nil && *deploy.Spec.Replicas == 0 {
		return "", nil
	}
	deploy.Spec.Replicas = pointer.Int32(0)
	_, err = deployments.Update(ctx, deploy, metav1.UpdateOptions{})
	return "", err
}

// deleteCephOsd removes the deployment of a storage daemon.
func deleteCephOsd(ctx context.Context, kube kubernetes.Interface, namespace, osdId string) error {
	err := kube.AppsV1().Deployments(namespace).Delete(ctx, cephOsdDeployment(osdId), metav1.DeleteOptions{})
	return client.IgnoreNotFound(err)
}

// cephOsdDeployment returns the name of the deployment of a storage daemon.
func cephOsdDeployment(osdId string) string {
	return "rook-ceph-osd-" + osdId
}

// cephHealth returns the health reported by the cluster, e.g. HEALTH_OK.
func cephHealth(ceph *unstructured.Unstructured) string {
	health, _, _ := unstructured.NestedString(ceph.Object, "status", "ceph", "health")
	return health
}

// cephCapacity returns the raw capacity reported by the cluster.
func cephCapacity(ceph *unstructured.Unstructured) v1.Capacity {
	capacity, _, _ := unstructured.NestedMap(ceph.Object, "status", "ceph", "capacity")
	lastUpdated, _ := capacity["lastUpdated"].(string)
	return v1.Capacity{
		TotalBytes:     toUint64(capacity["bytesTotal"]),
		UsedBytes:      toUint64(capacity["bytesUsed"]),
		AvailableBytes: toUint64(capacity["bytesAvailable"]),
		LastUpdated:    lastUpdated,
	}
}

// toUint64 converts a JSON number to uint64, returning 0 for a negative or non-numeric value.
func toUint64(value interface{}) uint64 {
	switch n := value.(type) {
	case int64:
		if n > 0 {
			return uint64(n)
		}
	case float64:
		if n > 0 {
			return uint64(n)
		}
	}
	return 0
}

// listCephOsds returns the storage daemons of the namespace grouped by the node they run on.
func listCephOsds(ctx context.Context, kube kubernetes.Interface, namespace string) (map[string][]v1.StorageOsd, error) {
	list, err := kube.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: cephOsdSelector})
	if err != nil {
		return nil, err
	}
	osds := map[string][]v1.StorageOsd{}
	for i := range list.Items {
		deploy := &list.Items[i]
		node := deploy.Spec.Template.Spec.NodeSelector[corev1.LabelHostname]
		id := deploy.Labels[cephOsdIdLabel]
		if node == "" || id == "" {
			continue
		}
		osds[node] = append(osds[node], v1.StorageOsd{Id: id, Ready: deploy.Status.ReadyReplicas > 0})
	}
	for node := range osds {
		list := osds[node]
		sort.Slice(list, func(i, j int) bool {
			a, errA := strconv.Atoi(list[i].Id)
			b, errB := strconv.Atoi(list[j].Id)
			if errA != nil || errB != nil {
				return list[i].Id < list[j].Id
			}
			return a < b
		})
	}
	return osds, nil
}
