/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	osdDrainTaskPrefix = "safe-osd-drain"
	osdPurgeTaskPrefix = "safe-osd-purge"
	diskWipeTaskPrefix = "safe-disk-wipe"

	// storageFullRatio is the share of the remaining raw capacity that the stored data may take after a
	// data disk has left the storage.
	storageFullRatio = "0.70"
)

// scalePlan is the difference between the disk counts of the spec and the devices the CephCluster lists.
type scalePlan struct {
	// requests are the nodes that need more data disks
	requests []diskRequest
	// removals are the data disks leaving the storage: the ones already being removed first, then the
	// ones the spec no longer counts
	removals []v1.StorageDiskRemoval
	// problems are the requests that cannot be carried out
	problems []string
}

// planScale compares the disk count of every node of the spec with the devices the CephCluster lists.
// A node that lists more devices than its disk count gives up the devices listed last.
func planScale(sc *v1.StorageCluster, ceph *unstructured.Unstructured, nodes *storageNodeIndex) scalePlan {
	_, devices := cephNodeDevices(ceph)
	selects := cephSelectsDevices(ceph)
	plan := scalePlan{}
	leaving := map[string]struct{}{}
	messages := map[string]string{}
	for _, rm := range sc.Status.Removals {
		key := rm.Node + "/" + rm.Device
		if rm.Phase == v1.StorageRemovalPending {
			messages[key] = rm.Message
			continue
		}
		leaving[key] = struct{}{}
		plan.removals = append(plan.removals, rm)
	}
	for _, n := range sc.Spec.Nodes {
		node := nodes.byName[n.Name]
		if node == nil || node.GetK8sNodeName() == "" {
			plan.problems = append(plan.problems,
				fmt.Sprintf("the node %s is not found in cluster %s", n.Name, sc.Spec.Cluster))
			continue
		}
		k8sNode := node.GetK8sNodeName()
		var listed []string
		for _, device := range devices[k8sNode] {
			if _, ok := leaving[n.Name+"/"+device]; !ok {
				listed = append(listed, device)
			}
		}
		switch {
		case n.DiskCount == len(listed):
		case selects:
			plan.problems = append(plan.problems, fmt.Sprintf(
				"the ceph cluster selects devices by itself, the disk count of node %s is not applied", n.Name))
		case n.DiskCount < len(listed):
			for _, device := range listed[n.DiskCount:] {
				plan.removals = append(plan.removals, v1.StorageDiskRemoval{
					Node:    n.Name,
					Device:  device,
					Wipe:    sc.Spec.WipeRemovedDisks,
					Phase:   v1.StorageRemovalPending,
					Message: messages[n.Name+"/"+device],
				})
			}
		default:
			plan.requests = append(plan.requests,
				diskRequest{node: n.Name, k8sNode: k8sNode, count: n.DiskCount - len(listed)})
		}
	}
	return plan
}

// describeRemoval returns the step a data disk removal is at.
func describeRemoval(rm *v1.StorageDiskRemoval) string {
	var text string
	switch rm.Phase {
	case v1.StorageRemovalDraining:
		text = fmt.Sprintf("moving the data of osd.%s on node %s to the other data disks", rm.OsdId, rm.Node)
	case v1.StorageRemovalPurging:
		text = fmt.Sprintf("removing osd.%s on node %s from the storage", rm.OsdId, rm.Node)
	case v1.StorageRemovalWiping:
		text = fmt.Sprintf("erasing the data disk %s of node %s", rm.Device, rm.Node)
	default:
		text = fmt.Sprintf("reading the data disk %s of node %s", rm.Device, rm.Node)
	}
	if rm.Message != "" {
		text += ": " + rm.Message
	}
	return text
}

// advanceRemoval carries out the next step of a data disk removal and records the step on it.
// The first result is true once the removal is complete. The second result tells why a removal that has
// not changed the storage yet cannot start; such a removal is left pending.
func (r *StorageClusterReconciler) advanceRemoval(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured, nodes *storageNodeIndex,
	rm *v1.StorageDiskRemoval) (bool, string, error) {
	node := nodes.byName[rm.Node]
	if node == nil || node.GetK8sNodeName() == "" {
		rm.Message = fmt.Sprintf("the node %s is not found in cluster %s", rm.Node, sc.Spec.Cluster)
		return false, pendingRefusal(rm), nil
	}
	image := cephImage(ceph)
	if image == "" {
		rm.Message = "the ceph cluster has no image to run the removal with"
		return false, pendingRefusal(rm), nil
	}
	k8sNode := node.GetK8sNodeName()
	rm.Wipe = sc.Spec.WipeRemovedDisks
	switch rm.Phase {
	case v1.StorageRemovalDraining:
		return r.drainDisk(ctx, factory, sc, ceph, k8sNode, image, rm)
	case v1.StorageRemovalPurging:
		return r.purgeDisk(ctx, factory, sc, k8sNode, image, rm)
	case v1.StorageRemovalWiping:
		return r.wipeDisk(ctx, factory, sc, ceph, k8sNode, image, rm)
	default:
		return r.identifyDisk(ctx, factory, sc, ceph, k8sNode, image, rm)
	}
}

// pendingRefusal returns the message of a removal when the removal has not changed the storage yet.
func pendingRefusal(rm *v1.StorageDiskRemoval) string {
	if rm.Phase != v1.StorageRemovalPending {
		return ""
	}
	return fmt.Sprintf("the data disk %s of node %s is not removed: %s", rm.Device, rm.Node, rm.Message)
}

// identifyDisk probes the node for the storage daemon recorded on the data disk. A blank disk is only
// taken off the CephCluster; a disk holding a daemon of this Ceph cluster moves on to draining.
func (r *StorageClusterReconciler) identifyDisk(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured, k8sNode, image string,
	rm *v1.StorageDiskRemoval) (bool, string, error) {
	kube := factory.ClientSet()
	result, err := runDiskProbe(ctx, factory, sc, sc.CephNamespace(), k8sNode, image)
	if err != nil {
		return false, "", err
	}
	if !result.done {
		rm.Message = ""
		return false, "", nil
	}
	if err = deleteDiskProbePods(ctx, kube, sc, sc.CephNamespace()); err != nil {
		return false, "", err
	}
	if result.failure != "" {
		rm.Message = result.failure
		return false, pendingRefusal(rm), nil
	}
	label, device := result.inventory.osdOn(rm.Device)
	switch {
	case device == nil:
		rm.Message = "the device is not found on the node"
	case label.id == "" && device.isBlank():
		if err = r.unlistDevice(ctx, factory, sc, ceph, k8sNode, rm.Device); err != nil {
			return false, "", err
		}
		return true, "", nil
	case label.id == "":
		rm.Message = "the device holds data that is not a storage daemon"
	case label.fsid != cephFsid(ceph):
		rm.Message = fmt.Sprintf("the device holds osd.%s of another ceph cluster %s", label.id, label.fsid)
	default:
		rm.OsdId = label.id
		rm.Phase = v1.StorageRemovalDraining
		rm.Message = ""
		return false, "", nil
	}
	return false, pendingRefusal(rm), nil
}

// drainDisk marks the storage daemon out and waits until its data has moved to the other daemons. It
// then takes the device off the CephCluster and stops the daemon. A removal the storage cannot afford
// goes back to pending.
func (r *StorageClusterReconciler) drainDisk(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured, k8sNode, image string,
	rm *v1.StorageDiskRemoval) (bool, string, error) {
	kube := factory.ClientSet()
	name := storageTaskName(osdDrainTaskPrefix, sc.Name, rm.OsdId)
	env := append(osdTaskEnv(rm.OsdId, k8sNode), corev1.EnvVar{Name: "FULL_RATIO", Value: storageFullRatio})
	pod := newCephTaskPod(sc, sc.CephNamespace(), image, name, cephDrainScript, env)
	result, err := runStorageTask(ctx, factory, pod, storageRetryInterval)
	if err != nil {
		return false, "", err
	}
	rm.Message = result.message
	switch {
	case !result.done || !result.succeeded && !result.refused:
		return false, "", nil
	case result.refused:
		if err = deleteStorageTask(ctx, kube, sc.CephNamespace(), name); err != nil {
			return false, "", err
		}
		rm.Phase = v1.StorageRemovalPending
		rm.OsdId = ""
		return false, pendingRefusal(rm), nil
	}
	if err = r.unlistDevice(ctx, factory, sc, ceph, k8sNode, rm.Device); err != nil {
		return false, "", err
	}
	problem, err := stopCephOsd(ctx, kube, sc.CephNamespace(), rm.OsdId, k8sNode)
	if err != nil {
		return false, "", err
	}
	if problem != "" {
		rm.Message = problem
		return false, "", nil
	}
	if err = deleteStorageTask(ctx, kube, sc.CephNamespace(), name); err != nil {
		return false, "", err
	}
	rm.Phase = v1.StorageRemovalPurging
	return false, "", nil
}

// purgeDisk removes the drained storage daemon from the storage and deletes its deployment.
func (r *StorageClusterReconciler) purgeDisk(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, k8sNode, image string, rm *v1.StorageDiskRemoval) (bool, string, error) {
	kube := factory.ClientSet()
	name := storageTaskName(osdPurgeTaskPrefix, sc.Name, rm.OsdId)
	pod := newCephTaskPod(sc, sc.CephNamespace(), image, name, cephPurgeScript, osdTaskEnv(rm.OsdId, k8sNode))
	result, err := runStorageTask(ctx, factory, pod, storageRetryInterval)
	if err != nil {
		return false, "", err
	}
	rm.Message = result.message
	if !result.succeeded {
		return false, "", nil
	}
	if err = deleteCephOsd(ctx, kube, sc.CephNamespace(), rm.OsdId); err != nil {
		return false, "", err
	}
	if err = deleteStorageTask(ctx, kube, sc.CephNamespace(), name); err != nil {
		return false, "", err
	}
	klog.Infof("storage cluster %s: removed osd.%s (%s on node %s) from ceph cluster %s/%s on cluster %s",
		sc.Name, rm.OsdId, rm.Device, rm.Node, sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster)
	if !rm.Wipe {
		return true, "", nil
	}
	rm.Phase = v1.StorageRemovalWiping
	return false, "", nil
}

// wipeDisk erases the data disk of the removed storage daemon. The removal completes without erasing
// once the storage cluster no longer asks for it.
func (r *StorageClusterReconciler) wipeDisk(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured, k8sNode, image string,
	rm *v1.StorageDiskRemoval) (bool, string, error) {
	kube := factory.ClientSet()
	name := storageTaskName(diskWipeTaskPrefix, sc.Name, k8sNode+"/"+rm.Device)
	if !rm.Wipe {
		return true, "", deleteStorageTask(ctx, kube, sc.CephNamespace(), name)
	}
	env := []corev1.EnvVar{
		{Name: "DEVICE", Value: devicePath(rm.Device)},
		{Name: "OSD_ID", Value: rm.OsdId},
		{Name: "CEPH_FSID", Value: cephFsid(ceph)},
	}
	pod := newNodeTaskPod(sc, sc.CephNamespace(), k8sNode, image, name, diskWipeAppName, diskWipeScript, env)
	result, err := runStorageTask(ctx, factory, pod, storageRetryInterval)
	if err != nil {
		return false, "", err
	}
	rm.Message = result.message
	if !result.succeeded {
		return false, "", nil
	}
	if err = deleteCephOsd(ctx, kube, sc.CephNamespace(), rm.OsdId); err != nil {
		return false, "", err
	}
	klog.Infof("storage cluster %s: erased %s on node %s of cluster %s", sc.Name, rm.Device, rm.Node, sc.Spec.Cluster)
	return true, "", deleteStorageTask(ctx, kube, sc.CephNamespace(), name)
}

// devicePath returns the path of a device of the storage spec, which may be listed by its bare name.
func devicePath(name string) string {
	if strings.HasPrefix(name, "/") {
		return name
	}
	return "/dev/" + name
}

// unlistDevice takes a device off the storage spec of the CephCluster.
func (r *StorageClusterReconciler) unlistDevice(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured, k8sNode, device string) error {
	changed, err := removeCephDevice(ceph, k8sNode, device)
	if err != nil || !changed {
		return err
	}
	if err = updateCephCluster(ctx, factory.DynamicClient(), ceph); err != nil {
		return err
	}
	klog.Infof("storage cluster %s: took %s on node %s off ceph cluster %s/%s on cluster %s",
		sc.Name, device, k8sNode, sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster)
	return nil
}

// osdTaskEnv returns the environment that names a storage daemon and its CRUSH host to a Ceph task.
func osdTaskEnv(osdId, k8sNode string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "OSD_ID", Value: osdId},
		{Name: "CRUSH_HOST", Value: cephCrushHost(k8sNode)},
	}
}
