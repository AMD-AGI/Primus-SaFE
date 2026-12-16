/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

const (
	cephGroup = "ceph.rook.io"

	rbdDriverSuffix    = "rbd.csi.ceph.com"
	cephfsDriverSuffix = "cephfs.csi.ceph.com"
	bucketDriverSuffix = "ceph.rook.io/bucket"

	cephForceDeletionAnnotation = "rook.io/force-deletion"
	cephCleanupConfirmation     = "yes-really-destroy-data"
	cephCleanupJobSelector      = "app=rook-ceph-cleanup"
	cephDeletionBlocked         = "DeletionIsBlocked"

	// maxListedNames is how many object names a status message spells out.
	maxListedNames = 3
)

var (
	// cephChildResources are the Rook resources that live in the namespace of a CephCluster.
	cephChildResources = []string{
		"cephfilesystemsubvolumegroups", "cephblockpoolradosnamespaces", "cephobjectstoreusers",
		"cephbucketnotifications", "cephbuckettopics", "cephclients", "cephnfses", "cephrbdmirrors",
		"cephfilesystemmirrors", "cephcosidrivers", "cephfilesystems", "cephobjectstores", "cephblockpools",
		"cephobjectzones", "cephobjectzonegroups", "cephobjectrealms",
	}
	// cephForceDeletable are the Rook resources removed together with the data they hold.
	cephForceDeletable = map[string]struct{}{
		"cephfilesystemsubvolumegroups": {}, "cephblockpoolradosnamespaces": {}, "cephblockpools": {},
	}
	bucketClaimGVR = schema.GroupVersionResource{
		Group: "objectbucket.io", Version: "v1alpha1", Resource: "objectbucketclaims"}
)

// reconcileDelete releases a storage cluster that is being deleted. The Retain policy leaves the backing
// storage untouched; the Destroy policy removes it together with its data first.
func (r *StorageClusterReconciler) reconcileDelete(ctx context.Context, sc *v1.StorageCluster) (ctrlruntime.Result, error) {
	if !controllerutil.ContainsFinalizer(sc, v1.StorageFinalizer) {
		return ctrlruntime.Result{}, nil
	}
	destroy := sc.Spec.Type == v1.StorageClusterCeph && sc.Spec.DeletionPolicy == v1.StorageDeletionDestroy
	factory := r.hostingClients(sc)
	reachable := factory != nil
	var err error
	switch {
	case !reachable && destroy:
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterDeleting,
			fmt.Sprintf("the cluster %s is not reachable", sc.Spec.Cluster)), storageSyncInterval)
	case reachable && destroy:
		message, err := r.destroyCeph(ctx, factory, sc)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if message != "" {
			return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterDeleting, message), storageScalingInterval)
		}
	}
	if reachable && sc.Spec.Type == v1.StorageClusterCeph {
		if err = deleteStorageTaskPods(ctx, factory.ClientSet(), sc); err != nil && !apierrors.IsNotFound(err) {
			return ctrlruntime.Result{}, err
		}
	}
	r.clearRetry(sc.Name)
	return ctrlruntime.Result{}, utils.RemoveFinalizer(ctx, r.Client, sc, v1.StorageFinalizer)
}

// deleteStorageTaskPods removes every one-shot pod a storage cluster started.
func deleteStorageTaskPods(ctx context.Context, kube kubernetes.Interface, sc *v1.StorageCluster) error {
	for _, app := range []string{diskProbeAppName, osdTaskAppName, diskWipeAppName} {
		if err := deleteStoragePods(ctx, kube, sc, sc.CephNamespace(), app); err != nil {
			return err
		}
	}
	return nil
}

// destroyCeph removes the Ceph cluster with its pools, filesystems, object stores and storage classes,
// has Rook erase its data disks, and uninstalls the Rook operator when the storage cluster installed it.
// It returns what the teardown is waiting for, or an empty string once everything is gone. Nothing is
// removed while volumes or buckets of the storage are still in use, and a CephCluster that a storage
// cluster installing its own Ceph did not create is left as it is.
func (r *StorageClusterReconciler) destroyCeph(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster) (string, error) {
	kube, dyn, namespace := factory.ClientSet(), factory.DynamicClient(), sc.CephNamespace()
	ceph, err := getCephCluster(ctx, dyn, namespace, sc.CephName())
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if err == nil && sc.IsProvisioned() && !isCephCreatedBy(ceph, sc) {
		klog.Infof("storage cluster %s: left ceph cluster %s/%s on cluster %s, which it did not create",
			sc.Name, namespace, ceph.GetName(), sc.Spec.Cluster)
		return "", nil
	}
	if err == nil {
		if ceph.GetDeletionTimestamp() == nil {
			if message, err := cephConsumers(ctx, kube, dyn, namespace, cephFsid(ceph)); err != nil || message != "" {
				return message, err
			}
			if err = deleteCephStorageClasses(ctx, kube, namespace, cephFsid(ceph)); err != nil {
				return "", err
			}
			if err = confirmCephCleanup(ctx, dyn, ceph); err != nil {
				return "", err
			}
		}
		message, err := deleteCephChildren(ctx, dyn, namespace)
		if err != nil || message != "" {
			return message, err
		}
		if ceph.GetDeletionTimestamp() == nil {
			err = dyn.Resource(cephClusterGVR).Namespace(namespace).Delete(ctx, ceph.GetName(), metav1.DeleteOptions{})
			if client.IgnoreNotFound(err) != nil {
				return "", err
			}
		}
		return fmt.Sprintf("waiting for the ceph cluster %s/%s to be removed", namespace, ceph.GetName()), nil
	}
	if message, err := cephCleanupJobs(ctx, kube, namespace); err != nil || message != "" {
		return message, err
	}
	message, err := r.removeRookOperator(ctx, sc)
	if err == nil && message == "" {
		klog.Infof("storage cluster %s: destroyed ceph cluster %s/%s on cluster %s",
			sc.Name, namespace, sc.CephName(), sc.Spec.Cluster)
	}
	return message, err
}

// cephConsumers describes the persistent volumes and bucket claims that still use the storage.
func cephConsumers(ctx context.Context, kube kubernetes.Interface, dyn dynamic.Interface, namespace, fsid string) (string, error) {
	pvs, err := kube.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	var volumes []string
	for i := range pvs.Items {
		if usesCeph(pvs.Items[i].Spec.CSI, namespace, fsid) {
			volumes = append(volumes, pvs.Items[i].Name)
		}
	}
	if len(volumes) > 0 {
		return fmt.Sprintf("%d persistent volumes still use the storage (%s), delete them first",
			len(volumes), listNames(volumes)), nil
	}
	classes, err := kube.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	bucketClasses := map[string]struct{}{}
	for i := range classes.Items {
		if classes.Items[i].Provisioner == namespace+"."+bucketDriverSuffix {
			bucketClasses[classes.Items[i].Name] = struct{}{}
		}
	}
	claims, err := dyn.Resource(bucketClaimGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	var buckets []string
	for i := range claims.Items {
		class, _, _ := unstructured.NestedString(claims.Items[i].Object, "spec", "storageClassName")
		if _, ok := bucketClasses[class]; ok {
			buckets = append(buckets, claims.Items[i].GetNamespace()+"/"+claims.Items[i].GetName())
		}
	}
	if len(buckets) > 0 {
		return fmt.Sprintf("%d bucket claims still use the storage (%s), delete them first",
			len(buckets), listNames(buckets)), nil
	}
	return "", nil
}

// usesCeph reports whether a CSI volume is served by the Ceph cluster of the namespace or the fsid.
func usesCeph(csi *corev1.CSIPersistentVolumeSource, namespace, fsid string) bool {
	if csi == nil || !isCephDriver(csi.Driver) {
		return false
	}
	return isCephClusterId(csi.VolumeAttributes["clusterID"], namespace, fsid)
}

// isCephDriver reports whether a CSI driver name is a Ceph block or file driver.
func isCephDriver(driver string) bool {
	return strings.HasSuffix(driver, rbdDriverSuffix) || strings.HasSuffix(driver, cephfsDriverSuffix)
}

// isCephClusterId reports whether a CSI cluster id names the Ceph cluster of the namespace or the fsid.
func isCephClusterId(clusterId, namespace, fsid string) bool {
	return clusterId != "" && (clusterId == namespace || clusterId == fsid)
}

// deleteCephStorageClasses removes the storage classes that provision volumes or buckets from the storage.
func deleteCephStorageClasses(ctx context.Context, kube kubernetes.Interface, namespace, fsid string) error {
	classes, err := kube.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range classes.Items {
		if !isCephStorageClass(&classes.Items[i], namespace, fsid) {
			continue
		}
		err = kube.StorageV1().StorageClasses().Delete(ctx, classes.Items[i].Name, metav1.DeleteOptions{})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// isCephStorageClass reports whether a storage class provisions from the Ceph cluster of the namespace
// or the fsid.
func isCephStorageClass(class *storagev1.StorageClass, namespace, fsid string) bool {
	if class.Provisioner == namespace+"."+bucketDriverSuffix {
		return true
	}
	return isCephDriver(class.Provisioner) && isCephClusterId(class.Parameters["clusterID"], namespace, fsid)
}

// confirmCephCleanup lets Rook erase the data directory and the data disks when the CephCluster is deleted.
func confirmCephCleanup(ctx context.Context, dyn dynamic.Interface, ceph *unstructured.Unstructured) error {
	confirmation, _, _ := unstructured.NestedString(ceph.Object, "spec", "cleanupPolicy", "confirmation")
	if confirmation == cephCleanupConfirmation {
		return nil
	}
	patch := fmt.Sprintf(`{"spec":{"cleanupPolicy":{"confirmation":%q}}}`, cephCleanupConfirmation)
	_, err := dyn.Resource(cephClusterGVR).Namespace(ceph.GetNamespace()).
		Patch(ctx, ceph.GetName(), types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

// deleteCephChildren deletes the Rook resources of the namespace and describes the ones still present.
func deleteCephChildren(ctx context.Context, dyn dynamic.Interface, namespace string) (string, error) {
	var remaining, blocked []string
	for _, resource := range cephChildResources {
		api := dyn.Resource(schema.GroupVersionResource{Group: cephGroup, Version: "v1", Resource: resource}).Namespace(namespace)
		list, err := api.List(ctx, metav1.ListOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return "", err
		}
		for i := range list.Items {
			item := &list.Items[i]
			remaining = append(remaining, item.GetKind()+"/"+item.GetName())
			if reason := cephDeletionBlockedReason(item); reason != "" {
				blocked = append(blocked, fmt.Sprintf("%s/%s: %s", item.GetKind(), item.GetName(), reason))
			}
			if item.GetDeletionTimestamp() != nil {
				continue
			}
			if _, ok := cephForceDeletable[resource]; ok && item.GetAnnotations()[cephForceDeletionAnnotation] != "true" {
				patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, cephForceDeletionAnnotation)
				_, err = api.Patch(ctx, item.GetName(), types.MergePatchType, []byte(patch), metav1.PatchOptions{})
				if client.IgnoreNotFound(err) != nil {
					return "", err
				}
			}
			if err = api.Delete(ctx, item.GetName(), metav1.DeleteOptions{}); client.IgnoreNotFound(err) != nil {
				return "", err
			}
		}
	}
	switch {
	case len(blocked) > 0:
		return strings.Join(blocked, "; "), nil
	case len(remaining) > 0:
		return fmt.Sprintf("waiting for %d ceph resources to be removed (%s)", len(remaining), listNames(remaining)), nil
	}
	return "", nil
}

// cephDeletionBlockedReason returns why Rook does not delete a resource, or an empty string.
func cephDeletionBlockedReason(item *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	for _, c := range conditions {
		condition, ok := c.(map[string]interface{})
		if !ok || condition["type"] != cephDeletionBlocked || condition["status"] != string(metav1.ConditionTrue) {
			continue
		}
		message, _ := condition["message"].(string)
		return message
	}
	return ""
}

// cephCleanupJobs describes the jobs of Rook that are still erasing the nodes of a deleted CephCluster,
// and removes them once all have finished.
func cephCleanupJobs(ctx context.Context, kube kubernetes.Interface, namespace string) (string, error) {
	jobs := kube.BatchV1().Jobs(namespace)
	list, err := jobs.List(ctx, metav1.ListOptions{LabelSelector: cephCleanupJobSelector})
	if err != nil {
		return "", client.IgnoreNotFound(err)
	}
	var running, failed []string
	for i := range list.Items {
		switch {
		case isJobFinished(&list.Items[i], batchv1.JobFailed):
			failed = append(failed, list.Items[i].Name)
		case !isJobFinished(&list.Items[i], batchv1.JobComplete):
			running = append(running, list.Items[i].Name)
		}
	}
	switch {
	case len(running) > 0:
		return fmt.Sprintf("erasing the storage data on %d nodes", len(running)), nil
	case len(failed) > 0:
		return fmt.Sprintf("%d cleanup jobs failed (%s), erase the nodes by hand and delete the jobs",
			len(failed), listNames(failed)), nil
	}
	policy := metav1.DeletePropagationBackground
	for i := range list.Items {
		err = jobs.Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{PropagationPolicy: &policy})
		if client.IgnoreNotFound(err) != nil {
			return "", err
		}
	}
	return "", nil
}

// isJobFinished reports whether a job carries the given terminal condition.
func isJobFinished(job *batchv1.Job, conditionType batchv1.JobConditionType) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == conditionType && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// removeRookOperator deletes the Rook operator addon that the storage cluster installed and describes
// the addon while it is being removed.
func (r *StorageClusterReconciler) removeRookOperator(ctx context.Context, sc *v1.StorageCluster) (string, error) {
	addon := &v1.Addon{}
	err := r.Get(ctx, client.ObjectKey{Name: rookAddonName(sc)}, addon)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if addon.Labels[v1.StorageClusterNameLabel] != sc.Name {
		return "", nil
	}
	if addon.GetDeletionTimestamp().IsZero() {
		if err = r.Delete(ctx, addon); client.IgnoreNotFound(err) != nil {
			return "", err
		}
	}
	return fmt.Sprintf("waiting for the rook operator addon %s to be removed", addon.Name), nil
}

// listNames joins the first names of a list, followed by an ellipsis when names are left out.
func listNames(names []string) string {
	sort.Strings(names)
	if len(names) <= maxListedNames {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:maxListedNames], ", ") + ", ..."
}
