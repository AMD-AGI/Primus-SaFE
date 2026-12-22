/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonopsjob "github.com/AMD-AIG-AIMA/SAFE/common/pkg/ops_job"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/netutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	sliceutil "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
	unstructuredutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/unstructured"
)

const (
	ForceDeleteDelaySeconds = 60
	MaxRayJobWaitTime       = 3600
	LogTailLines            = 1000

	appComponent     = "app.kubernetes.io/component"
	scaleSetListener = "runner-scale-set-listener"
	monarchMeshLabel = "monarch.pytorch.org/mesh-name"
)

// handlePod processes Pod resource events (add, update, delete).
// Manages the synchronization of pod status between data plane and admin plane.
func (r *SyncerReconciler) handlePod(ctx context.Context,
	message *resourceMessage, clusterClientSets *ClusterClientSets) (ctrlruntime.Result, error) {
	r.noteExternalPodDeleteRequest(ctx, message)
	informer, err := clusterClientSets.GetResourceInformer(ctx, message.gvk)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	obj, err := jobutils.GetObjectByInformer(informer, message.name, message.namespace)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if obj != nil && message.uid != "" && obj.GetUID() != message.uid {
		klog.V(4).InfoS("ignore pod event for a replaced object",
			"namespace", message.namespace, "pod", message.name,
			"eventUID", message.uid, "currentUID", obj.GetUID())
		r.recordReplacedExternalPod(ctx, message)
		if message.disruption == "" {
			return ctrlruntime.Result{}, nil
		}
		// The pod is gone, and another of its name is in the cache: a controller
		// recreated it before this event was handled. The disruption that took
		// the pod is still recorded, never on the replacement as its own, and
		// the replacement is not deleted.
		replacementStart := ""
		if replacement := convertPodFromUnstructured(obj); replacement != nil {
			replacementStart = podStartTime(replacement)
		}
		return ctrlruntime.Result{}, r.removeReplacedPod(ctx, clusterClientSets, message, replacementStart)
	}
	if obj == nil || !obj.GetDeletionTimestamp().IsZero() {
		if obj != nil && message.meshName == "" {
			message.meshName = obj.GetLabels()[monarchMeshLabel]
		}
		if obj != nil {
			if disruption := disruptionTargetOf(obj); disruption != "" {
				message.disruption = disruption
			}
			if reason := podReasonOf(obj); reason != "" {
				message.podReason = reason
			}
			message.phase = podPhaseOf(obj)
		}
		if err = r.removeWorkloadPod(ctx, clusterClientSets, message); err != nil {
			return ctrlruntime.Result{}, err
		}
		return r.deletePod(ctx, obj, message, clusterClientSets)
	}
	return r.updateAdminWorkloadByPod(ctx, clusterClientSets, obj, message)
}

// deletePod forcefully deletes a pod from the data plane.
// Implements a delayed force deletion strategy to avoid premature deletion.
// obj is nil once the pod is gone; message is the event about it.
func (r *SyncerReconciler) deletePod(ctx context.Context, obj *unstructured.Unstructured,
	message *resourceMessage, clusterClientSets *ClusterClientSets) (ctrlruntime.Result, error) {
	if obj == nil {
		r.observeExternalPodDeleted(ctx, message)
		return ctrlruntime.Result{}, nil
	}
	if obj.GetDeletionTimestamp().IsZero() {
		return ctrlruntime.Result{}, nil
	}
	nowTime := time.Now().Unix()
	if nowTime-obj.GetDeletionTimestamp().Unix() < ForceDeleteDelaySeconds {
		return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
	}

	// Specify the delete options (force delete)
	gracePeriodSeconds := int64(0)
	deleteOptions := metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriodSeconds,
	}
	err := clusterClientSets.dataClientFactory.ClientSet().CoreV1().
		Pods(obj.GetNamespace()).Delete(ctx, obj.GetName(), deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete pod", "name", obj.GetName())
		} else {
			err = nil
		}
		return ctrlruntime.Result{}, err
	}
	klog.Infof("force to delete pod, namespace: %s, name: %s, generation: %d",
		obj.GetNamespace(), obj.GetName(), obj.GetGeneration())
	r.countExternalForceDelete(ctx, obj, clusterClientSets.name)
	return ctrlruntime.Result{}, nil
}

// updateAdminWorkloadByPod updates the workload status based on pod information.
// Synchronizes pod details like phase, node assignment, and container status.
func (r *SyncerReconciler) updateAdminWorkloadByPod(ctx context.Context, clientSets *ClusterClientSets,
	obj *unstructured.Unstructured, message *resourceMessage) (ctrlruntime.Result, error) {
	pod := convertPodFromUnstructured(obj)
	if pod == nil {
		return ctrlruntime.Result{}, nil
	}

	unlock, err := r.lockPodStatusForPod(ctx, clientSets, pod, message)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	defer unlock()

	adminWorkload, err := r.getAdminWorkloadAndSyncPod(ctx, clientSets, pod, message)
	if adminWorkload == nil || err != nil {
		return ctrlruntime.Result{}, err
	}
	if !v1.IsWorkloadDispatched(adminWorkload) {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}

	// Submitter pod is handled as an independent module, no further updates needed
	if ok, err := r.handleRaySubmitterTimeout(ctx, adminWorkload, pod); err != nil || ok {
		return ctrlruntime.Result{}, err
	}

	k8sNode, err := r.getK8sNode(ctx, clientSets, pod.Spec.NodeName)
	if err != nil {
		return ctrlruntime.Result{}, err
	}

	podInfo, oldPodPhase, isUpdated := r.updateWorkloadNodeAndPods(ctx, clientSets, adminWorkload, pod, k8sNode)
	if !isUpdated {
		// This pod's detail is already current, but the aggregate built from the
		// whole set may still be behind a lost patch race, and no other writer
		// rebuilds it. Repair it alone rather than falling into the full status
		// write, which would rewrite the DB from this snapshot. The stage is repaired the
		// same way: with status offload, the detail can be in the DB while the write of
		// the stage it moved to was lost. So are the phase and the start time that a
		// runner set takes from its listener pod.
		stageChange, staged := advanceExternalStageByPod(adminWorkload, pod, message)
		repairPatch := map[string]any{}
		if staged {
			repairPatch["externalExecution"] = jobutils.ExternalStagePatch(adminWorkload.Status.ExternalExecution)
		}
		if commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
			phase, started := adminWorkload.Status.Phase, adminWorkload.Status.StartTime != nil
			updateCICDScalingRunnerSetPhase(adminWorkload, pod)
			if adminWorkload.Status.Phase != phase {
				repairPatch["phase"] = adminWorkload.Status.Phase
			}
			if !started && adminWorkload.Status.StartTime != nil {
				repairPatch["startTime"] = adminWorkload.Status.StartTime.DeepCopy()
			}
		}
		if _, err = r.repairNodeUsage(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		if err = jobutils.PatchWorkloadStatusFields(ctx, r.Client, adminWorkload, repairPatch); err != nil {
			return ctrlruntime.Result{}, err
		}
		if staged {
			jobutils.ObserveExternalStageChange(adminWorkload, stageChange)
		}
		return ctrlruntime.Result{}, nil
	}

	if isAllPodsAssigned(adminWorkload) {
		if err = r.createStickyNodeFaults(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	// CICD scaling runner sets are the only pod-driven case that owns the
	// workload phase; carry it in the field patch so it is not dropped.
	var extraStatusFields map[string]any
	if commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
		updateCICDScalingRunnerSetPhase(adminWorkload, pod)
		extraStatusFields = map[string]any{"phase": adminWorkload.Status.Phase}
		if adminWorkload.Status.StartTime != nil {
			extraStatusFields["startTime"] = adminWorkload.Status.StartTime
		}
	}
	// On the kube-scheduler path a Pending/Unschedulable pod means B should scale up.
	// Surface that wait on Status.Message. AdminScheduling is only the queue entry
	// written before AdminScheduled. After dispatch the same wait is K8sNotReady or
	// K8sRunning, and its reason is the current dispatch count.
	if msg := externalWaitingMessage(ctx, clientSets, adminWorkload, pod); msg != "" {
		if extraStatusFields == nil {
			extraStatusFields = map[string]any{}
		}
		adminWorkload.Status.Message = msg
		extraStatusFields["message"] = msg
		if syncExternalWaitCondition(adminWorkload, msg) {
			extraStatusFields["conditions"] = adminWorkload.Status.Conditions
		}
	} else if shouldClearExternalScaleUpMessage(adminWorkload, pod) {
		if extraStatusFields == nil {
			extraStatusFields = map[string]any{}
		}
		adminWorkload.Status.Message = ""
		extraStatusFields["message"] = ""
	}
	stageChange, staged := advanceExternalStageByPod(adminWorkload, pod, message)
	if staged {
		if extraStatusFields == nil {
			extraStatusFields = map[string]any{}
		}
		extraStatusFields["externalExecution"] = jobutils.ExternalStagePatch(adminWorkload.Status.ExternalExecution)
	}
	if err = r.patchWorkloadPodStatus(ctx, adminWorkload, extraStatusFields); err != nil {
		klog.ErrorS(err, "failed to update admin workload status", "name", adminWorkload.Name)
		return ctrlruntime.Result{}, err
	}
	jobutils.ObserveExternalStageChange(adminWorkload, stageChange)
	if oldPodPhase != podInfo.Phase {
		if commonworkload.IsRayJob(adminWorkload) && podInfo.ResourceId == 0 && v1.IsPodTerminated(&podInfo) {
			return ctrlruntime.Result{RequeueAfter: MaxRayJobWaitTime * time.Second}, nil
		}
	}
	return ctrlruntime.Result{}, nil
}

func convertPodFromUnstructured(obj *unstructured.Unstructured) *corev1.Pod {
	pod := &corev1.Pod{}
	err := unstructuredutils.ConvertUnstructuredToObject(obj, pod)
	if err != nil {
		// This error cannot be resolved by retrying, so it is ignored by returning nil.
		klog.ErrorS(err, "failed to convert object to pod", "data", obj)
		return nil
	}
	if pod.Status.Phase == corev1.PodFailed {
		klog.Infof("pod(%s) is failed. reason: %s, message: %s, container: %s",
			pod.Name, pod.Status.Reason, pod.Status.Message, string(jsonutils.MarshalSilently(pod.Status.ContainerStatuses)))
	}
	return pod
}

func (r *SyncerReconciler) lockPodStatusForPod(ctx context.Context, clientSets *ClusterClientSets,
	pod *corev1.Pod, message *resourceMessage) (func(), error) {
	if meshName := pod.GetLabels()[monarchMeshLabel]; meshName != "" {
		message.meshName = meshName
		message.namespace = pod.GetNamespace()
		if v1.GetWorkloadId(pod) == "" {
			meshObj, err := r.getMonarchMesh(ctx, clientSets, meshName, pod.GetNamespace())
			if err != nil {
				return nil, err
			}
			message.workloadId = v1.GetWorkloadId(meshObj)
			if uid := v1.GetLabel(meshObj, v1.WorkloadUidLabel); uid != "" {
				v1.SetLabel(pod, v1.WorkloadUidLabel, uid)
			}
			if err = r.persistMeshPodOwnership(ctx, clientSets, pod, message.workloadId,
				v1.GetLabel(meshObj, v1.GroupIdLabel),
				v1.GetAnnotation(meshObj, v1.ResourceIdAnnotation),
				v1.GetAnnotation(meshObj, v1.MainContainerAnnotation)); err != nil {
				return nil, err
			}
		} else {
			message.workloadId = v1.GetWorkloadId(pod)
		}
	}
	id, err := r.resolvePodWorkloadID(ctx, clientSets, message)
	if err != nil {
		return nil, err
	}
	return r.lockPodStatus(id), nil
}

func (r *SyncerReconciler) resolvePodWorkloadID(ctx context.Context, clientSets *ClusterClientSets,
	message *resourceMessage) (string, error) {
	if message.workloadId != "" {
		return message.workloadId, nil
	}
	if message.meshName == "" || clientSets == nil {
		return "", nil
	}
	meshObj, err := r.getMonarchMesh(ctx, clientSets, message.meshName, message.namespace)
	if err != nil {
		return "", err
	}
	return v1.GetWorkloadId(meshObj), nil
}

func (r *SyncerReconciler) getAdminWorkloadAndSyncPod(ctx context.Context,
	clientSets *ClusterClientSets, pod *corev1.Pod, message *resourceMessage) (*v1.Workload, error) {
	var adminWorkload *v1.Workload
	var err error
	if meshName := pod.GetLabels()[monarchMeshLabel]; meshName != "" {
		workloadID := v1.GetWorkloadId(pod)
		if workloadID == "" {
			var meshObj *unstructured.Unstructured
			meshObj, err = r.getMonarchMesh(ctx, clientSets, meshName, pod.GetNamespace())
			if err != nil {
				return nil, err
			}
			workloadID = v1.GetWorkloadId(meshObj)
			groupID := v1.GetLabel(meshObj, v1.GroupIdLabel)
			resourceID := v1.GetAnnotation(meshObj, v1.ResourceIdAnnotation)
			mainContainer := v1.GetAnnotation(meshObj, v1.MainContainerAnnotation)
			if uid := v1.GetLabel(meshObj, v1.WorkloadUidLabel); uid != "" {
				v1.SetLabel(pod, v1.WorkloadUidLabel, uid)
			}
			if err = r.persistMeshPodOwnership(ctx, clientSets, pod,
				workloadID, groupID, resourceID, mainContainer); err != nil {
				return nil, err
			}
		}
		adminWorkload, err = r.getAdminWorkload(ctx, workloadID)
	} else {
		adminWorkload, err = r.getAdminWorkload(ctx, message.workloadId)
	}
	if err != nil || adminWorkload == nil {
		return nil, err
	}
	podUid := v1.GetLabel(pod, v1.WorkloadUidLabel)
	if podUid == "" {
		podUid = message.workloadUid
	}
	if isStaleWorkloadGeneration(adminWorkload, podUid) {
		klog.V(4).InfoS("ignore pod event from a previous workload run",
			"workload", adminWorkload.Name, "pod", pod.Name,
			"eventUID", podUid, "currentUID", adminWorkload.UID)
		return nil, nil
	}
	if podUid == "" && adminWorkload.UID != "" {
		v1.SetLabel(pod, v1.WorkloadUidLabel, string(adminWorkload.UID))
	}
	if message.dispatchCount > v1.GetWorkloadDispatchCnt(adminWorkload) {
		v1.SetLabel(adminWorkload, v1.WorkloadDispatchCntLabel, strconv.Itoa(message.dispatchCount))
	}
	return adminWorkload, nil
}

// persistMeshPodOwnership stores stable ownership on a generated mesh pod.
func (r *SyncerReconciler) persistMeshPodOwnership(ctx context.Context, clientSets *ClusterClientSets,
	pod *corev1.Pod, workloadID, groupID, resourceID, mainContainer string) error {
	labelsPatch := map[string]any{v1.WorkloadIdLabel: workloadID}
	if uid := v1.GetLabel(pod, v1.WorkloadUidLabel); uid != "" {
		labelsPatch[v1.WorkloadUidLabel] = uid
	}
	annotationsPatch := map[string]any{}
	if groupID != "" {
		labelsPatch[v1.GroupIdLabel] = groupID
	}
	if resourceID != "" {
		annotationsPatch[v1.ResourceIdAnnotation] = resourceID
	}
	if mainContainer != "" {
		annotationsPatch[v1.MainContainerAnnotation] = mainContainer
	}
	metadataPatch := map[string]any{"labels": labelsPatch}
	if pod.ResourceVersion != "" {
		// Guard against stamping ownership from an old event onto a same-name
		// replacement pod.
		metadataPatch["resourceVersion"] = pod.ResourceVersion
	}
	patch := map[string]any{"metadata": metadataPatch}
	if len(annotationsPatch) > 0 {
		metadataPatch["annotations"] = annotationsPatch
	}
	_, err := clientSets.dataClientFactory.ClientSet().CoreV1().Pods(pod.Namespace).Patch(
		ctx, pod.Name, apitypes.MergePatchType, jsonutils.MarshalSilently(patch), metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	v1.SetLabel(pod, v1.WorkloadIdLabel, workloadID)
	if groupID != "" {
		v1.SetLabel(pod, v1.GroupIdLabel, groupID)
	}
	if resourceID != "" {
		v1.SetAnnotation(pod, v1.ResourceIdAnnotation, resourceID)
	}
	if mainContainer != "" {
		v1.SetAnnotation(pod, v1.MainContainerAnnotation, mainContainer)
	}
	return nil
}

func (r *SyncerReconciler) getK8sNode(ctx context.Context, clientSets *ClusterClientSets, nodeName string) (*corev1.Node, error) {
	k8sNode := &corev1.Node{}
	if nodeName == "" {
		return k8sNode, nil
	}
	var err error
	if k8sNode, err = clientSets.dataClientFactory.ClientSet().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{}); err != nil {
		klog.ErrorS(err, "failed to get k8s node", "name", nodeName)
		return nil, err
	}
	return k8sNode, nil
}

// isNodeUsageStale reports whether the offloaded aggregate in etcd disagrees
// with the per-pod detail the workload carries, which is hydrated from the DB.
// A concurrent status writer can win the patch race and leave the aggregate
// behind, and the pod sync is the only writer that rebuilds it.
//
// The condition mirrors the one patchWorkloadPodStatus writes the aggregate
// under. The offload annotation alone does not imply the aggregate is
// maintained: the webhook stamps it on every workload it creates, while the
// aggregate is only written when the DB is configured. Comparing without the DB
// would report every aggregate as stale, since none is ever published.
func (r *SyncerReconciler) isNodeUsageStale(w *v1.Workload) bool {
	if !commonconfig.IsDBEnable() || r.dbClient == nil || !v1.IsWorkloadStatusOffloadEnabled(w) {
		return false
	}
	return !commonworkload.NodeUsageEquivalent(commonworkload.BuildNodeUsage(w), w.Status.NodeUsage)
}

// repairNodeUsage republishes the offloaded aggregate when it no longer matches
// the pod detail hydrated from the DB, and reports whether it patched.
//
// Only the aggregate is written. The DB already holds the detail this rebuild
// comes from, so it needs no correction, and a full status write would carry
// this snapshot's pod set into DeleteWorkloadPodsNotIn: events are keyed per
// pod, so a worker handling a sibling pod of the same workload runs
// concurrently, and its committed rows are absent from a snapshot taken before
// it wrote.
func (r *SyncerReconciler) repairNodeUsage(ctx context.Context, w *v1.Workload) (bool, error) {
	if !r.isNodeUsageStale(w) {
		return false, nil
	}
	w.Status.NodeUsage = commonworkload.BuildNodeUsage(w)
	if err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, w,
		map[string]any{"nodeUsage": w.Status.NodeUsage}); err != nil {
		return false, err
	}
	klog.Infof("repaired stale node usage of workload %s, nodes: %d",
		w.Name, len(w.Status.NodeUsage))
	return true, nil
}

func (r *SyncerReconciler) updateWorkloadNodeAndPods(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload, pod *corev1.Pod, k8sNode *corev1.Node) (v1.WorkloadPod, corev1.PodPhase, bool) {
	id := -1
	for i, p := range adminWorkload.Status.Pods {
		if p.PodId != pod.Name {
			continue
		}
		id = i
		// A record with no pod uid is not rewritten for the uid alone: one
		// written before records carried uids is told by its start time, and
		// a Workload CRD that predates the field drops it from every write.
		if p.Phase == pod.Status.Phase && p.AdminNodeName == adminNodeNameOf(k8sNode) &&
			p.StartTime != "" && p.StartTime == podStartTime(pod) &&
			(p.PodUid == "" || p.PodUid == string(pod.UID)) &&
			p.HostIp == pod.Status.HostIP &&
			!currentDispatchNodesNeedRepair(adminWorkload) {
			// Return early if no critical changes detected
			return v1.WorkloadPod{}, "", false
		}
		break
	}

	podInfo := r.buildWorkloadPodInfo(ctx, clientSets, adminWorkload, pod, k8sNode)
	var oldPhase corev1.PodPhase
	needUpdateNode := false
	if id >= 0 {
		carryEarlierDisruption(&adminWorkload.Status.Pods[id], &podInfo)
		oldPhase = adminWorkload.Status.Pods[id].Phase
		if adminWorkload.Status.Pods[id].AdminNodeName != podInfo.AdminNodeName ||
			adminWorkload.Status.Pods[id].HostIp != podInfo.HostIp ||
			adminWorkload.Status.Pods[id].Rank != podInfo.Rank {
			needUpdateNode = true
		}
		adminWorkload.Status.Pods[id] = podInfo
	} else {
		adminWorkload.Status.Pods = append(adminWorkload.Status.Pods, podInfo)
		needUpdateNode = true
	}
	if currentDispatchNodesNeedRepair(adminWorkload) {
		needUpdateNode = true
	}
	if commonworkload.IsRayJob(adminWorkload) {
		prunedPods := pruneStaleRayJobPods(adminWorkload.Status.Pods)
		if len(prunedPods) != len(adminWorkload.Status.Pods) {
			adminWorkload.Status.Pods = prunedPods
			needUpdateNode = true
		}
	}
	if needUpdateNode {
		r.updateWorkloadNodes(adminWorkload)
	}
	return podInfo, oldPhase, true

}

// adminNodeNameOf resolves the admin Node name for a data-plane node. Managed nodes carry
// the SaFE node id label; provider virtual kubelets are admitted under their own name.
func adminNodeNameOf(node *corev1.Node) string {
	if node == nil {
		return ""
	}
	if id := v1.GetNodeId(node); id != "" {
		return id
	}
	if node.Labels[v1.VirtualKubeletTypeLabelKey] == v1.VirtualKubeletTypeLabelValue &&
		v1.ExternalProviderFromLabels(node.Labels) != "" {
		return node.Name
	}
	return ""
}

func (r *SyncerReconciler) buildWorkloadPodInfo(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload, pod *corev1.Pod, k8sNode *corev1.Node) v1.WorkloadPod {
	resourceId, _ := v1.GetResourceId(pod)
	mainContainerName := getMainContainerName(adminWorkload, pod)
	groupId := -1
	if groupIdStr := v1.GetGroupId(pod); groupIdStr != "" {
		var err error
		if groupId, err = strconv.Atoi(groupIdStr); err != nil {
			groupId = -1
		}
	}

	workloadPod := v1.WorkloadPod{
		PodId:         pod.Name,
		PodUid:        string(pod.UID),
		ResourceId:    int8(resourceId),
		AdminNodeName: adminNodeNameOf(k8sNode),
		Phase:         pod.Status.Phase,
		HostIp:        pod.Status.HostIP,
		PodIp:         pod.Status.PodIP,
		Rank:          getMainContainerRank(mainContainerName, pod),
		GroupId:       int8(groupId),
	}
	workloadPod.StartTime = podStartTime(pod)
	buildPodTerminatedInfo(ctx, clientSets.dataClientFactory.ClientSet(),
		adminWorkload, pod, &workloadPod, mainContainerName)

	return workloadPod
}

// podStartTimeOf is podStartTime of an unstructured pod. The time is decoded as
// metav1.Time decodes it, in this process's local zone, as the records' start
// times are.
func podStartTimeOf(obj *unstructured.Unstructured) string {
	raw, _, _ := unstructured.NestedString(obj.Object, "status", "startTime")
	var at metav1.Time
	if raw == "" || at.UnmarshalQueryParameter(raw) != nil {
		return ""
	}
	return podStartTime(&corev1.Pod{Status: corev1.PodStatus{StartTime: &at}})
}

// podStartTime is the pod's start time as a pod record holds it, "" when unset.
// A pod keeps the start time it was given, so a record whose start time differs
// describes another pod of the same name; one whose start time is the same, in
// whole seconds, may too, and only its pod uid tells.
func podStartTime(pod *corev1.Pod) string {
	if pod.Status.StartTime == nil || pod.Status.StartTime.IsZero() {
		return ""
	}
	return timeutil.FormatRFC3339(pod.Status.StartTime.Time)
}

// updateCICDScalingRunnerSetPhase updates the workload phase for CICD scaling runner sets
// based on the phase of its listener pod, since these workloads don't have inherent status.
// Running pods result in WorkloadRunning status, pending pods result in WorkloadPending,
// and all other pod phases result in WorkloadNotReady status.
func updateCICDScalingRunnerSetPhase(adminWorkload *v1.Workload, pod *corev1.Pod) {
	if adminWorkload.IsEnd() {
		return
	}
	val, ok := pod.Labels[appComponent]
	if !ok || val != scaleSetListener {
		return
	}
	switch pod.Status.Phase {
	case corev1.PodRunning:
		adminWorkload.Status.Phase = v1.WorkloadRunning
		if adminWorkload.Status.StartTime == nil {
			adminWorkload.Status.StartTime = &metav1.Time{Time: time.Now().UTC()}
		}
	case corev1.PodPending:
		adminWorkload.Status.Phase = v1.WorkloadPending
	default:
		// The listener pod left Running/Pending; the runner set becomes NotReady.
		// This is the usual precursor to failover/deletion, so log the transition.
		if adminWorkload.Status.Phase != v1.WorkloadNotReady {
			klog.Infof("CICD scaling runner set %s phase -> NotReady (listener pod %s phase: %s)",
				adminWorkload.Name, pod.Name, pod.Status.Phase)
		}
		adminWorkload.Status.Phase = v1.WorkloadNotReady
	}
}

// updateWorkloadNodes updates the node information for a workload.
// Collects node assignments from workload pods.
func (r *SyncerReconciler) updateWorkloadNodes(adminWorkload *v1.Workload) {
	sortWorkloadPods(adminWorkload)

	nodeNames := make([]string, 0, len(adminWorkload.Status.Pods))
	ranks := make([]string, 0, len(adminWorkload.Status.Pods))
	nodeNameSet := sets.NewSet()
	for i := range adminWorkload.Status.Pods {
		if !nodeNameSet.Has(adminWorkload.Status.Pods[i].AdminNodeName) {
			nodeNames = append(nodeNames, adminWorkload.Status.Pods[i].AdminNodeName)
			if !commonworkload.IsTorchFT(adminWorkload) && !commonworkload.IsMonarchJob(adminWorkload) {
				ranks = append(ranks, adminWorkload.Status.Pods[i].Rank)
			}
			nodeNameSet.Insert(adminWorkload.Status.Pods[i].AdminNodeName)
		}
	}
	dispatchCount := v1.GetWorkloadDispatchCnt(adminWorkload)
	if dispatchCount <= 0 {
		return
	}
	// Pad missing earlier slots instead of appending the current assignment as
	// a new history entry. An empty Nodes after resume must land at
	// dispatchCount-1; writing it at index 0 fabricates dispatch history.
	for len(adminWorkload.Status.Nodes) < dispatchCount {
		adminWorkload.Status.Nodes = append(adminWorkload.Status.Nodes, []string{})
	}
	for len(adminWorkload.Status.Ranks) < dispatchCount {
		adminWorkload.Status.Ranks = append(adminWorkload.Status.Ranks, []string{})
	}
	adminWorkload.Status.Nodes[dispatchCount-1] = nodeNames
	adminWorkload.Status.Ranks[dispatchCount-1] = ranks
}

// getMainContainerRank retrieves the rank value from the main container's environment variables.
// Used for distributed training workloads to identify process rank.
func getMainContainerRank(mainContainerName string, pod *corev1.Pod) string {
	for _, container := range pod.Spec.Containers {
		if mainContainerName != "" && container.Name != mainContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == "RANK" {
				return env.Value
			}
		}
	}
	return ""
}

// removeWorkloadPod removes a pod entry from the workload status.
// Called when a pod is deleted to clean up the workload's pod list.
func (r *SyncerReconciler) removeWorkloadPod(ctx context.Context, clientSets *ClusterClientSets,
	message *resourceMessage) error {
	return r.removePodOf(ctx, clientSets, message, nil)
}

// removeReplacedPod is removeWorkloadPod for a pod that a pod of the same name,
// in the informer cache and started at replacementStart, has replaced. A
// record that carries another uid is the replacement's. One that carries none,
// as one written before records carried uids, is the replacement's when it
// started when the replacement did, and the deleted pod's otherwise.
func (r *SyncerReconciler) removeReplacedPod(ctx context.Context, clientSets *ClusterClientSets,
	message *resourceMessage, replacementStart string) error {
	return r.removePodOf(ctx, clientSets, message, &replacementStart)
}

// removePodOf removes the record of the deleted pod; replacementStart is set
// when a pod of the same name has replaced it, see removeReplacedPod.
func (r *SyncerReconciler) removePodOf(ctx context.Context, clientSets *ClusterClientSets,
	message *resourceMessage, replacementStart *string) error {
	workloadID, err := r.resolvePodWorkloadID(ctx, clientSets, message)
	if err != nil || workloadID == "" {
		return err
	}
	unlock := r.lockPodStatus(workloadID)
	defer unlock()
	adminWorkload, err := r.getAdminWorkload(ctx, workloadID)
	if adminWorkload == nil {
		return err
	}
	r.countExternalDisruption(ctx, adminWorkload, message)
	if isStaleWorkloadGeneration(adminWorkload, message.workloadUid) {
		klog.V(4).InfoS("ignore pod delete from a previous workload run",
			"workload", adminWorkload.Name, "pod", message.name,
			"eventUID", message.workloadUid, "currentUID", adminWorkload.UID)
		// The pod cache selects by workload id, so it holds such a pod too, and its
		// delete may be the one after which no pod remains.
		return r.writeExternalStageRelease(ctx, clientSets, adminWorkload, nil)
	}

	id := indexOfPod(adminWorkload.Status.Pods, message.name)
	if id >= 0 && replacementStart == nil && isLaterPodsDelete(&adminWorkload.Status.Pods[id], message) {
		// A later pod of the same name, none of whose events but its delete
		// was handled: the record is made its, the earlier pod's disruption
		// kept as the earlier pod's, and the delete is then applied to it.
		klog.V(4).InfoS("the delete of a later pod of the same name",
			"workload", adminWorkload.Name, "pod", message.name,
			"deletedUID", message.uid, "recordUID", adminWorkload.Status.Pods[id].PodUid)
		supersedeRecord(&adminWorkload.Status.Pods[id], message)
	}
	if id >= 0 && (isOtherPodsDelete(&adminWorkload.Status.Pods[id], message) ||
		isReplacementsRecord(&adminWorkload.Status.Pods[id], replacementStart)) {
		// The delete of an earlier pod of the same name, seen after its
		// replacement's record was written: its end is not the replacement's,
		// and its disruption is kept as the earlier pod's.
		klog.V(4).InfoS("the delete of an earlier pod of the same name",
			"workload", adminWorkload.Name, "pod", message.name,
			"deletedUID", message.uid, "recordUID", adminWorkload.Status.Pods[id].PodUid)
		if commonworkload.IsApplication(adminWorkload) || commonworkload.IsCICD(adminWorkload) ||
			!setEarlierDisruption(&adminWorkload.Status.Pods[id], message.disruption) {
			return r.writeExternalStageRelease(ctx, clientSets, adminWorkload, nil)
		}
		return r.writeExternalStageRelease(ctx, clientSets, adminWorkload, func(fields map[string]any) error {
			return r.patchWorkloadPodStatus(ctx, adminWorkload, fields)
		})
	}
	noted := false
	if id >= 0 && !commonworkload.IsApplication(adminWorkload) && !commonworkload.IsCICD(adminWorkload) {
		// Record why the platform took the pod away before the entry is marked
		// gone; kinds that drop the entry keep no per-pod history to record it in.
		// A pod seen to succeed before any disruption was not taken by one set
		// later, as on a completed pod (see seenSucceededClean).
		if p := &adminWorkload.Status.Pods[id]; !endedSucceededClean(p) {
			noted = appendPodDisruption(p, message.disruption)
		}
	}
	if id >= 0 && markPodEnded(adminWorkload, id, message.phase) {
		noted = true
	}
	stageChange, staged := r.releaseExternalStage(ctx, clientSets, adminWorkload)
	var extraStatusFields map[string]any
	if staged {
		extraStatusFields = map[string]any{
			"externalExecution": jobutils.ExternalStagePatch(adminWorkload.Status.ExternalExecution),
		}
	}
	if id < 0 || (!r.applyPodGone(adminWorkload, id) && !noted) {
		// A prior attempt may have written the DB (Stopped or dropped the row)
		// and then lost the etcd CAS. Hydration already shows the pod gone, so
		// there is no pod field to patch; the aggregate still needs publishing,
		// and so does a stage change: releasing while pods remain, or its removal.
		if _, err = r.repairNodeUsage(ctx, adminWorkload); err != nil {
			return err
		}
		if staged {
			if err = jobutils.PatchWorkloadStatusFields(ctx, r.Client, adminWorkload, extraStatusFields); err != nil {
				return err
			}
			jobutils.ObserveExternalStageChange(adminWorkload, stageChange)
		}
		return nil
	}

	if err = r.patchWorkloadPodStatus(ctx, adminWorkload, extraStatusFields); err != nil {
		klog.ErrorS(err, "failed to update workload status", "name", adminWorkload.Name)
		return err
	}
	jobutils.ObserveExternalStageChange(adminWorkload, stageChange)
	return nil
}

// writeExternalStageRelease applies releaseExternalStage after a pod delete that leaves the
// pod records as they are. write, when set, sends a pod status write the delete needs, with
// the stage fields to carry; without it a stage change is written on its own.
func (r *SyncerReconciler) writeExternalStageRelease(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload, write func(fields map[string]any) error) error {
	change, staged := r.releaseExternalStage(ctx, clientSets, adminWorkload)
	var fields map[string]any
	if staged {
		fields = map[string]any{"externalExecution": jobutils.ExternalStagePatch(adminWorkload.Status.ExternalExecution)}
	}
	var err error
	switch {
	case write != nil:
		err = write(fields)
	case staged:
		err = jobutils.PatchWorkloadStatusFields(ctx, r.Client, adminWorkload, fields)
	}
	if err == nil {
		jobutils.ObserveExternalStageChange(adminWorkload, change)
	}
	return err
}

// ReleaseExternalStage is releaseExternalStage for the scheduler, which repairs the stage of
// an ended workload whose pod deletes this syncer did not see. It reads the pods through cli
// and clientSets only.
func ReleaseExternalStage(ctx context.Context, cli ctrlclient.Client, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload) (jobutils.ExternalStageChange, bool) {
	return (&SyncerReconciler{Client: cli}).releaseExternalStage(ctx, clientSets, adminWorkload)
}

// releaseExternalStage moves a workload on the external path that has ended, or is being
// deleted, to releasing while pods of it remain, as livePodNames finds them, and removes its
// stage once none remains. It reports whether the stage changed; nothing changes when it
// cannot be told which pods remain.
func (r *SyncerReconciler) releaseExternalStage(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload) (jobutils.ExternalStageChange, bool) {
	state := adminWorkload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler || !adminWorkload.IsEnd() {
		return jobutils.ExternalStageChange{}, false
	}
	live, ok := r.livePodNames(ctx, clientSets, adminWorkload)
	if !ok {
		return jobutils.ExternalStageChange{}, false
	}
	now := time.Now().UTC()
	if len(live) > 0 {
		return jobutils.AdvanceExternalStage(state, v1.ExternalStageReleasing, "", now, false)
	}
	return jobutils.ClearExternalStage(state, now)
}

// isLaterPodsDelete reports whether a pod delete event is of a pod of the
// record's name that started after the record's pod: another pod uid, or a
// record with none, and a later start time.
func isLaterPodsDelete(p *v1.WorkloadPod, message *resourceMessage) bool {
	if message.uid == "" || p.PodUid == string(message.uid) || p.StartTime == "" || message.startTime == "" {
		return false
	}
	recorded, err := time.ParseInLocation(timeutil.TimeRFC3339Short, p.StartTime, time.Local)
	if err != nil {
		return false
	}
	deleted, err := time.ParseInLocation(timeutil.TimeRFC3339Short, message.startTime, time.Local)
	return err == nil && deleted.After(recorded)
}

// supersedeRecord makes the record describe the deleted later pod of its name:
// its uid and start time, not yet ended, with the DisruptionTarget of the
// earlier pod, its own or one it carried, kept as an earlier pod's. What only
// the earlier pod's events told (its node, addresses, rank, containers and
// end) is cleared rather than attributed to the later pod; the pod's
// workload resource and group are its name's.
func supersedeRecord(p *v1.WorkloadPod, message *resourceMessage) {
	own, earlier := podDisruptions(p.FailedMessage)
	if own != "" {
		earlier = own
	}
	*p = v1.WorkloadPod{
		PodId:      p.PodId,
		PodUid:     string(message.uid),
		ResourceId: p.ResourceId,
		GroupId:    p.GroupId,
		StartTime:  message.startTime,
	}
	if earlier != "" {
		p.FailedMessage = earlierPodPrefix + earlier
	}
}

// endedSucceededClean reports whether the record shows its pod ended Succeeded
// with no DisruptionTarget of its own.
func endedSucceededClean(p *v1.WorkloadPod) bool {
	own, _ := podDisruptions(p.FailedMessage)
	return p.Phase == corev1.PodSucceeded && own == ""
}

// isOtherPodsDelete reports whether a pod delete event is of another pod than
// the one the record describes. A record written before records carried the
// pod uid, or an event with none, is taken for the record's pod.
func isOtherPodsDelete(p *v1.WorkloadPod, message *resourceMessage) bool {
	return p.PodUid != "" && message.uid != "" && p.PodUid != string(message.uid)
}

// isReplacementsRecord reports whether a record with no pod uid describes the
// pod that replaced a deleted one of its name, started at replacementStart
// (nil when no pod has replaced it): it does when it started when the
// replacement did. A record that carries a uid is told by it, see
// isOtherPodsDelete.
func isReplacementsRecord(p *v1.WorkloadPod, replacementStart *string) bool {
	return replacementStart != nil && p.PodUid == "" && p.StartTime == *replacementStart
}

// setEarlierDisruption records disruption, when set, as the one an earlier pod
// of the same name carried, in place of any it held, and reports whether the
// record changed.
func setEarlierDisruption(p *v1.WorkloadPod, disruption string) bool {
	_, earlier := podDisruptions(p.FailedMessage)
	if disruption == "" || earlier == disruption {
		return false
	}
	if earlier != "" {
		part := earlierPodPrefix + earlier
		if at := strings.Index(p.FailedMessage, partSeparator+part); at >= 0 {
			p.FailedMessage = p.FailedMessage[:at] + p.FailedMessage[at+len(partSeparator+part):]
		} else {
			p.FailedMessage = strings.TrimPrefix(strings.TrimPrefix(p.FailedMessage, part), partSeparator)
		}
	}
	if p.FailedMessage != "" {
		p.FailedMessage += partSeparator
	}
	p.FailedMessage += earlierPodPrefix + disruption
	return true
}

// handleMonarchMesh releases one mesh group's pod records after its pods are gone.
func (r *SyncerReconciler) handleMonarchMesh(ctx context.Context, clientSets *ClusterClientSets,
	message *resourceMessage) (ctrlruntime.Result, error) {
	mesh, err := r.getMonarchMesh(ctx, clientSets, message.name, message.namespace)
	if message.action != ResourceDeleting && message.action != ResourceDel {
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		return ctrlruntime.Result{}, ensureMonarchMeshFinalizer(ctx, clientSets, mesh)
	}
	if err == nil && mesh.GetUID() != message.uid {
		klog.InfoS("skip stale mesh delete event after same-name mesh replacement",
			"namespace", message.namespace, "mesh", message.name,
			"deletedUID", message.uid, "currentUID", mesh.GetUID())
		return ctrlruntime.Result{}, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrlruntime.Result{}, err
	}

	remain, known, err := meshPodsRemain(ctx, clientSets, message.namespace, message.name)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if !known || remain {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}

	groupID, err := strconv.Atoi(message.groupId)
	if err != nil {
		return ctrlruntime.Result{}, fmt.Errorf("invalid MonarchMesh group id %q: %w", message.groupId, err)
	}
	unlock := r.lockPodStatus(message.workloadId)
	defer unlock()
	adminWorkload, err := r.getAdminWorkload(ctx, message.workloadId)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if adminWorkload == nil {
		return ctrlruntime.Result{}, removeMonarchMeshFinalizer(ctx, clientSets, mesh)
	}
	if !commonworkload.IsMonarchJob(adminWorkload) {
		return ctrlruntime.Result{}, fmt.Errorf("workload %s is not a MonarchJob", adminWorkload.Name)
	}

	changed := false
	for i := range adminWorkload.Status.Pods {
		pod := &adminWorkload.Status.Pods[i]
		if pod.ResourceId <= 0 || int(pod.GroupId) != groupID {
			continue
		}
		if r.applyPodGone(adminWorkload, i) {
			changed = true
		}
	}
	if !changed {
		_, err = r.repairNodeUsage(ctx, adminWorkload)
	} else {
		err = r.patchWorkloadPodStatus(ctx, adminWorkload, nil)
	}
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, removeMonarchMeshFinalizer(ctx, clientSets, mesh)
}

// ensureMonarchMeshFinalizer keeps a mesh readable until pod status cleanup.
func ensureMonarchMeshFinalizer(ctx context.Context, clientSets *ClusterClientSets,
	mesh *unstructured.Unstructured) error {
	if mesh == nil || controllerutil.ContainsFinalizer(mesh, v1.MonarchMeshFinalizer) {
		return nil
	}
	finalizers := append([]string(nil), mesh.GetFinalizers()...)
	finalizers = append(finalizers, v1.MonarchMeshFinalizer)
	return patchMonarchMeshFinalizers(ctx, clientSets, mesh, finalizers)
}

// removeMonarchMeshFinalizer allows a mesh to disappear after cleanup.
func removeMonarchMeshFinalizer(ctx context.Context, clientSets *ClusterClientSets,
	mesh *unstructured.Unstructured) error {
	if mesh == nil || !controllerutil.ContainsFinalizer(mesh, v1.MonarchMeshFinalizer) {
		return nil
	}
	finalizers := make([]string, 0, len(mesh.GetFinalizers())-1)
	for _, finalizer := range mesh.GetFinalizers() {
		if finalizer != v1.MonarchMeshFinalizer {
			finalizers = append(finalizers, finalizer)
		}
	}
	return patchMonarchMeshFinalizers(ctx, clientSets, mesh, finalizers)
}

func patchMonarchMeshFinalizers(ctx context.Context, clientSets *ClusterClientSets,
	mesh *unstructured.Unstructured, finalizers []string) error {
	metadata := map[string]any{"finalizers": finalizers}
	if mesh.GetResourceVersion() != "" {
		metadata["resourceVersion"] = mesh.GetResourceVersion()
	}
	return jobutils.PatchObject(ctx, clientSets.ClientFactory(), mesh,
		jsonutils.MarshalSilently(map[string]any{"metadata": metadata}))
}

// meshPodsRemain checks the synced pod cache for pods owned by a mesh name.
func meshPodsRemain(ctx context.Context, clientSets *ClusterClientSets,
	namespace, meshName string) (bool, bool, error) {
	informer, err := clientSets.GetResourceInformer(ctx, podResourceGVK)
	if err != nil || !informer.Informer().HasSynced() {
		return false, false, nil
	}
	selector := labels.SelectorFromSet(labels.Set{monarchMeshLabel: meshName})
	pods, err := informer.Lister().ByNamespace(namespace).List(selector)
	if err != nil {
		return false, false, err
	}
	return len(pods) > 0, true, nil
}

// applyPodGone records in the workload status that one of its pods no longer
// exists, and reports whether the status changed.
//
// Shared by the delete-event path and reconcileVanishedPods so both treat a
// vanished pod the same way.
func (r *SyncerReconciler) applyPodGone(adminWorkload *v1.Workload, id int) bool {
	// CICD keeps no per-pod history either, but is grouped here rather than in
	// IsApplication, which describes the create-once + sync update dispatch
	// lifecycle a runner set does not follow.
	if commonworkload.IsApplication(adminWorkload) || commonworkload.IsCICD(adminWorkload) {
		// Drop the pod entry and refresh node assignment so the status tracks the
		// current replica set.
		adminWorkload.Status.Pods = append(adminWorkload.Status.Pods[:id], adminWorkload.Status.Pods[id+1:]...)
		r.updateWorkloadNodes(adminWorkload)
		return true
	}
	// Other kinds keep the entry as history and only flip a still-live pod to
	// Stopped; a terminal phase is left as is, and IsPodTerminated counts Stopped
	// among them.
	p := &adminWorkload.Status.Pods[id]
	if v1.IsPodTerminated(p) {
		return false
	}
	p.Phase = corev1.PodPhase(v1.WorkloadStopped)
	return true
}

// markPodEnded records a deleted pod seen to have ended Succeeded as it ended,
// rather than Stopped, and reports whether the record changed. A pod evicted
// is deleted before its containers exit: one that exited 0 on the SIGTERM ends
// Succeeded while being deleted, and a controller may have counted that
// success (see lastEndedAttempts). The deletion is seen first, while the pod
// still runs, and stops the record; the pod's end is seen on a later event of
// the same deletion. Kinds that drop the record, and records that ended
// Succeeded or Failed, are left as they are.
func markPodEnded(adminWorkload *v1.Workload, id int, phase corev1.PodPhase) bool {
	p := &adminWorkload.Status.Pods[id]
	if phase != corev1.PodSucceeded || commonworkload.IsApplication(adminWorkload) ||
		commonworkload.IsCICD(adminWorkload) ||
		(v1.IsPodTerminated(p) && p.Phase != corev1.PodPhase(v1.WorkloadStopped)) {
		return false
	}
	adminWorkload.Status.Pods[id].Phase = corev1.PodSucceeded
	return true
}

// podPhaseOf returns the phase of an unstructured pod, "" when unset.
func podPhaseOf(obj *unstructured.Unstructured) corev1.PodPhase {
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return corev1.PodPhase(phase)
}

// podResourceGVK identifies the pod informer whose cache says which pods exist.
var podResourceGVK = schema.GroupVersionKind{Version: "v1", Kind: common.PodKind}

// vanishedPodGracePeriod is the minimum age of a pod record before it may be
// released.
const vanishedPodGracePeriod = 5 * time.Minute

// reconcileVanishedPods releases the pod records of a dispatched workload whose
// pods no longer exist, so they stop counting toward the workspace's resource
// usage. Existence is read from the pod informer's cache rather than the API,
// except for a mesh workload, whose pods are attributed through a live Get of the
// mesh objects their records name.
//
// Runs at most once per workload per process: within one process the delete events
// that release a record are reliable, so the drift it repairs can only be left
// behind by a process that ended.
func (r *SyncerReconciler) reconcileVanishedPods(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload, message *resourceMessage) error {
	if adminWorkload == nil {
		return nil
	}
	if message.action == ResourceDel || message.action == ResourceDeleting {
		r.forgetWorkloadChecks(adminWorkload.Name)
		return nil
	}
	// An ended workload's records no longer count toward usage, and teardown deletes
	// its pods on purpose, so neither is a case for releasing records. Keep the CICD
	// failure-attempt key until the workload is actually deleted: enrichment is queued
	// before this cleanup during the reconcile that first marks the workload failed.
	if adminWorkload.IsEnd() {
		r.forgetVanishedPodsCheck(adminWorkload.Name)
		r.successVerdictWaits.Delete(adminWorkload.Name)
		return nil
	}
	// Dispatch is a precondition rather than an assumption about the caller: its
	// timestamp is what ages a record whose pod never started, and reSchedule drops
	// the annotation while it retries. Dropping the entry gives the round that
	// follows a re-schedule its own pass.
	if !v1.IsWorkloadDispatched(adminWorkload) {
		r.forgetWorkloadChecks(adminWorkload.Name)
		return nil
	}
	if len(adminWorkload.Status.Pods) == 0 {
		return nil
	}
	if _, done := r.vanishedPodsChecked.LoadOrStore(adminWorkload.Name, struct{}{}); done {
		return nil
	}

	// Re-read rather than work from the caller's copy: this event may have written the
	// status through a deep copy, leaving that copy a version behind. Patching from it
	// would rewrite the database from a stale pod list -- writeWorkloadStatusToDB ends
	// with DeleteWorkloadPodsNotIn -- and then have the guarded etcd patch rejected, so
	// the NodeUsage aggregate the scheduler reads would never land. The Get also
	// re-hydrates the pod list and gives IsEnd a current phase.
	// Hold the name separately: the short declaration below assigns to the parameter
	// instead of shadowing it, and getAdminWorkload yields nil both on a failed Get and
	// on a workload that no longer exists.
	name := adminWorkload.Name
	fresh, err := r.getAdminWorkload(ctx, name)
	if err != nil || fresh == nil || len(fresh.Status.Pods) == 0 {
		r.forgetWorkloadChecks(name)
		return err
	}
	adminWorkload = fresh
	if adminWorkload.IsEnd() {
		r.forgetVanishedPodsCheck(adminWorkload.Name)
		r.successVerdictWaits.Delete(adminWorkload.Name)
		return nil
	}

	live, ok := r.livePodNames(ctx, clientSets, adminWorkload)
	if !ok {
		// Unknown answer: nothing may be concluded from a record's absence. Re-armed
		// so the next event retries.
		r.forgetWorkloadChecks(adminWorkload.Name)
		return nil
	}

	gone := vanishedPodIds(adminWorkload, live)
	if len(gone) == 0 {
		return nil
	}

	released := 0
	for _, podId := range gone {
		// Resolved per pod: applyPodGone removes entries for some workload kinds,
		// which invalidates any index taken before it ran.
		id := indexOfPod(adminWorkload.Status.Pods, podId)
		if id < 0 {
			continue
		}
		if r.applyPodGone(adminWorkload, id) {
			released++
		}
	}
	if released == 0 {
		return nil
	}
	// The count is the signal that pod delete events are being lost, so it counts the
	// records this pass actually changed rather than the candidates it considered.
	klog.Infof("released %d vanished pod record(s) of workload %s, live pods: %d",
		released, adminWorkload.Name, len(live))
	if err := r.patchWorkloadPodStatus(ctx, adminWorkload, nil); err != nil {
		// A conflict is expected when this event also wrote the status, since the
		// copy in hand is then a version behind. Logged as information, because the
		// re-armed entry means the next event retries with a fresh copy.
		klog.V(2).Infof("deferred releasing vanished pod records of workload %s: %v",
			adminWorkload.Name, err)
		r.forgetWorkloadChecks(adminWorkload.Name)
		return err
	}
	return nil
}

// livePodNames returns the names of the workload's pods that currently exist, and
// whether that could be established.
//
// False means the answer is unknown, and must never be read as "no pods exist": an
// unsynced cache reports empty rather than reporting nothing.
func (r *SyncerReconciler) livePodNames(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload) (map[string]struct{}, bool) {
	objs, lister, ok := listCachedWorkloadPods(ctx, clientSets, adminWorkload)
	if !ok {
		return nil, false
	}
	live := make(map[string]struct{}, len(objs))
	if !addPodNames(objs, live, adminWorkload.Name) {
		return nil, false
	}
	// A mesh pod gets the workload label after its first successful sync. Pods not
	// yet observed by this process still need ownership resolved from the mesh.
	if commonworkload.IsMonarchJob(adminWorkload) &&
		!r.addMeshPodNames(ctx, clientSets, lister, adminWorkload, live) {
		return nil, false
	}
	return live, true
}

// listCachedWorkloadPods lists the workload's pods from the pod informer cache, and
// reports whether the cache could answer. False means the answer is unknown: an
// unsynced cache lists nothing rather than reporting that it cannot answer.
func listCachedWorkloadPods(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload) ([]runtime.Object, cache.GenericLister, bool) {
	if clientSets == nil {
		return nil, nil, false
	}

	if clusterId := v1.GetClusterId(adminWorkload); clusterId != clientSets.name {
		klog.Errorf("workload %s belongs to cluster %q, not %q: not reading its pods",
			adminWorkload.Name, clusterId, clientSets.name)
		return nil, nil, false
	}
	informer, err := clientSets.GetResourceInformer(ctx, podResourceGVK)
	if err != nil {
		klog.V(2).Infof("no pod informer to read the pods of workload %s from: %v", adminWorkload.Name, err)
		return nil, nil, false
	}
	if !informer.Informer().HasSynced() {
		return nil, nil, false
	}
	// Selected by the workload id label, and across all namespaces. Both are load
	// bearing and easy to undo by accident:
	//
	// A pod carries primus-safe.workload.id = the root workload id, and its own
	// workload's name under primus-safe.k8s.object.id (buildPodLabels ->
	// buildObjectLabels -> getRootWorkloadId). Pod records are attached to whichever
	// workload GetWorkloadId names, which is that same label, so the owner of a
	// record and this selector are the same value by construction. Selecting on
	// k8s.object.id instead would release a child workload's records while its pods
	// run.
	//
	// The namespace is not the workspace either: a CICD runner set owns the ARC
	// listener pod, which runs in the controller's namespace.
	objs, err := informer.Lister().List(
		labels.SelectorFromSet(labels.Set{v1.WorkloadIdLabel: adminWorkload.Name}))
	if err != nil {
		klog.ErrorS(err, "failed to list pods from informer cache", "name", adminWorkload.Name)
		return nil, nil, false
	}
	return objs, informer.Lister(), true
}

// addPodNames adds the names of the given cache objects to live, and reports whether
// all of them could be read. An object that cannot be read leaves the set incomplete,
// and an incomplete set reads as a vanished pod, so it is not a partial answer.
func addPodNames(objs []runtime.Object, live map[string]struct{}, workloadName string) bool {
	for _, obj := range objs {
		pod, ok := obj.(*unstructured.Unstructured)
		if !ok {
			klog.Errorf("unexpected object type %T in the pod informer cache of workload %s",
				obj, workloadName)
			return false
		}
		live[pod.GetName()] = struct{}{}
	}
	return true
}

// addMeshPodNames adds the workload's Monarch mesh pods to live, and reports whether
// their ownership could be established.
//
// Persisted workload labels are authoritative for one pod generation. Unlabeled
// pods are resolved from their live mesh. Only a pod that a record names is
// resolved, and each mesh is read once.
func (r *SyncerReconciler) addMeshPodNames(ctx context.Context, clientSets *ClusterClientSets,
	lister cache.GenericLister, adminWorkload *v1.Workload, live map[string]struct{}) bool {
	selector, err := labels.Parse(monarchMeshLabel)
	if err != nil {
		return false
	}
	objs, err := lister.List(selector)
	if err != nil {
		klog.ErrorS(err, "failed to list mesh pods from informer cache", "name", adminWorkload.Name)
		return false
	}
	recorded := make(map[string]struct{}, len(adminWorkload.Status.Pods))
	for i := range adminWorkload.Status.Pods {
		recorded[adminWorkload.Status.Pods[i].PodId] = struct{}{}
	}
	ownedByWorkload := make(map[string]bool, len(objs))
	for _, obj := range objs {
		pod, ok := obj.(*unstructured.Unstructured)
		if !ok {
			klog.Errorf("unexpected object type %T in the pod informer cache of workload %s",
				obj, adminWorkload.Name)
			return false
		}
		if _, hasRecord := recorded[pod.GetName()]; !hasRecord {
			continue
		}
		if workloadID := v1.GetWorkloadId(pod); workloadID != "" {
			if workloadID == adminWorkload.Name {
				live[pod.GetName()] = struct{}{}
			}
			continue
		}
		meshName := pod.GetLabels()[monarchMeshLabel]
		meshKey := pod.GetNamespace() + "/" + meshName
		owned, resolved := ownedByWorkload[meshKey]
		if !resolved {
			meshObj, err := r.getMonarchMesh(ctx, clientSets, meshName, pod.GetNamespace())
			if err != nil || meshObj == nil {
				// A mesh that cannot be read may be this workload's own.
				klog.V(2).Infof("cannot resolve mesh %s while reconciling workload %s: %v",
					meshKey, adminWorkload.Name, err)
				return false
			}
			owned = v1.GetWorkloadId(meshObj) == adminWorkload.Name
			ownedByWorkload[meshKey] = owned
		}
		if owned {
			live[pod.GetName()] = struct{}{}
		}
	}
	return true
}

// vanishedPodIds returns the ids of the non-terminal pod records whose pod is not
// among the live ones and whose age is past the grace period.
//
// Age comes from the record's own start time, or from the workload's dispatch when
// the pod never started. The grace period covers a record hydrated from the
// database, which may describe a pod this process has not observed yet.
func vanishedPodIds(adminWorkload *v1.Workload, live map[string]struct{}) []string {
	now := time.Now().UTC()
	cutoff := now.Add(-vanishedPodGracePeriod)
	dispatchedBeforeCutoff := false
	if dispatchedAt, err := timeutil.CvtStrToRFC3339Milli(
		v1.GetAnnotation(adminWorkload, v1.WorkloadDispatchedAnnotation)); err == nil {
		dispatchedBeforeCutoff = dispatchedAt.Before(cutoff)
	}

	gone := make([]string, 0)
	for i := range adminWorkload.Status.Pods {
		p := &adminWorkload.Status.Pods[i]
		if p.PodId == "" || v1.IsPodTerminated(p) {
			continue
		}
		if _, ok := live[p.PodId]; ok {
			continue
		}
		// A start time is written by FormatRFC3339, which drops the zone, while
		// metav1.Time has already converted the instant to local -- so east of UTC the
		// record parses as starting in the future. Such a time says nothing about age,
		// and the workload's dispatch, written in UTC, is used instead.
		startedAt, err := timeutil.CvtStrToRFC3339Milli(p.StartTime)
		usable := err == nil && !startedAt.After(now)
		switch {
		case usable && startedAt.After(cutoff):
			continue
		case !usable && !dispatchedBeforeCutoff:
			continue
		}
		gone = append(gone, p.PodId)
	}
	return gone
}

// indexOfPod locates a pod record by id, or -1.
func indexOfPod(pods []v1.WorkloadPod, podId string) int {
	for i := range pods {
		if pods[i].PodId == podId {
			return i
		}
	}
	return -1
}

// isStaleWorkloadGeneration reports whether a data-plane object belongs to a
// previous CR that reused this workload id. Only a mismatched uid label is
// stale. Objects without a uid are not classified; dispatch count is ignored.
// The data plane uid recorded on an adopted workload counts as current.
func isStaleWorkloadGeneration(w *v1.Workload, workloadUid string) bool {
	if w == nil || w.UID == "" || workloadUid == "" {
		return false
	}
	if adopted := v1.GetAnnotation(w, v1.WorkloadAdoptUidAnnotation); adopted != "" && workloadUid == adopted {
		return false
	}
	return workloadUid != string(w.UID)
}

// MonarchMeshLabel is the label a MonarchMesh sets on its pods, valued with the mesh name.
const MonarchMeshLabel = monarchMeshLabel

// IsStaleWorkloadGeneration reports whether a data-plane object carrying workloadUid
// belongs to a previous CR that reused this workload id.
func IsStaleWorkloadGeneration(w *v1.Workload, workloadUid string) bool {
	return isStaleWorkloadGeneration(w, workloadUid)
}

// createReservedFaults creates fault to reserve nodes for the workload
// This ensures that after failover, the workload can still use the same nodes
func (r *SyncerReconciler) createStickyNodeFaults(ctx context.Context, adminWorkload *v1.Workload) error {
	count := v1.GetWorkloadDispatchCnt(adminWorkload)
	if !v1.IsRetryingOnOriginal(adminWorkload) || count <= 0 || shouldWorkloadStopRetry(adminWorkload, count) {
		return nil
	}
	previousNodesMissing := count >= 2 &&
		(len(adminWorkload.Status.Nodes) < count-1 || len(adminWorkload.Status.Nodes[count-2]) == 0)
	if currentDispatchNodesNeedRepair(adminWorkload) {
		r.updateWorkloadNodes(adminWorkload)
	}
	if len(adminWorkload.Status.Nodes) < count {
		return nil
	}
	var toAddNodes, toDelNodes []string
	if count >= 2 {
		toAddNodes = sliceutil.Difference(adminWorkload.Status.Nodes[count-1], adminWorkload.Status.Nodes[count-2])
		toDelNodes = sliceutil.Difference(adminWorkload.Status.Nodes[count-2], adminWorkload.Status.Nodes[count-1])
	} else {
		toAddNodes = adminWorkload.Status.Nodes[count-1]
	}

	for _, n := range toAddNodes {
		fault, err := generateStickyFault(adminWorkload, n, r.Client.Scheme())
		if err != nil {
			return err
		}
		if fault == nil {
			continue
		}
		if err = r.Create(ctx, fault); err != nil && !apierrors.IsAlreadyExists(err) {
			klog.ErrorS(err, "failed to create sticky node fault", "name", fault.Name)
			return err
		}
	}
	for _, n := range toDelNodes {
		faultId := commonfaults.GenerateFaultId(n, v1.StickyNodesMonitorId)
		if err := r.Delete(ctx, &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: faultId}}); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete sticky node fault", "name", faultId)
			return err
		}
	}
	if previousNodesMissing {
		if err := r.deleteStaleStickyNodeFaults(ctx, adminWorkload, adminWorkload.Status.Nodes[count-1]); err != nil {
			return err
		}
	}
	klog.Infof("Create sticky nodes faults for the workload %s.", adminWorkload.Name)
	return nil
}

// deleteStaleStickyNodeFaults removes reservations that cannot be diffed after
// an offloaded previous dispatch was archived.
func (r *SyncerReconciler) deleteStaleStickyNodeFaults(
	ctx context.Context, workload *v1.Workload, currentNodes []string,
) error {
	faults := &v1.FaultList{}
	if err := r.List(ctx, faults, ctrlclient.MatchingLabels{v1.WorkloadIdLabel: workload.Name}); err != nil {
		return err
	}
	current := sets.NewSet()
	for _, node := range currentNodes {
		current.Insert(node)
	}
	for i := range faults.Items {
		fault := &faults.Items[i]
		if fault.Spec.MonitorId != v1.StickyNodesMonitorId ||
			current.Has(fault.Labels[v1.NodeIdLabel]) {
			continue
		}
		if err := r.Delete(ctx, fault); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *SyncerReconciler) handleRaySubmitterTimeout(ctx context.Context, adminWorkload *v1.Workload, pod *corev1.Pod) (bool, error) {
	if !commonworkload.IsRayJob(adminWorkload) || adminWorkload.IsEnd() {
		return false, nil
	}
	id := -1
	for i, p := range adminWorkload.Status.Pods {
		if p.PodId != pod.Name {
			continue
		}
		id = i
		break
	}
	if id < 0 || adminWorkload.Status.Pods[id].ResourceId > 0 || adminWorkload.Status.Pods[id].EndTime == "" {
		return false, nil
	}
	endTime, err := time.Parse(timeutil.TimeRFC3339Short, adminWorkload.Status.Pods[id].EndTime)
	if err != nil {
		return false, nil
	}
	if time.Since(endTime) < MaxRayJobWaitTime*time.Second {
		return false, nil
	}
	return true, jobutils.SetWorkloadFailed(ctx, r.Client, adminWorkload, "rayJob submitter has timed out")
}

func (r *SyncerReconciler) getMonarchMesh(ctx context.Context,
	clusterClientSets *ClusterClientSets, name, namespace string) (*unstructured.Unstructured, error) {
	meshGvk := commonworkload.MonarchMeshWorkloadGVK()
	rt, err := commonworkload.GetResourceTemplateByGVK(ctx, r.Client, meshGvk)
	if err != nil {
		return nil, err
	}
	meshObject, err := jobutils.GetObject(ctx, clusterClientSets.ClientFactory(), name, namespace, rt.ToSchemaGVK())
	if err != nil {
		return nil, err
	}
	return meshObject, nil
}

func generateStickyFault(adminWorkload *v1.Workload,
	adminNodeId string, scheme *runtime.Scheme) (*v1.Fault, error) {
	if adminNodeId == "" {
		return nil, nil
	}
	fault := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonfaults.GenerateFaultId(adminNodeId, v1.StickyNodesMonitorId),
			Labels: map[string]string{
				v1.WorkloadIdLabel: adminWorkload.Name,
				v1.NodeIdLabel:     adminNodeId,
			},
		},
		Spec: v1.FaultSpec{
			MonitorId: v1.StickyNodesMonitorId,
			Message:   fmt.Sprintf("sticky node for workload %s", adminWorkload.Name),
			Action:    common.TaintAction,
			Node: &v1.FaultNode{
				ClusterName: v1.GetClusterId(adminWorkload),
				AdminName:   adminNodeId,
			},
		},
	}
	err := controllerutil.SetControllerReference(adminWorkload, fault, scheme)
	if err != nil {
		return nil, err
	}
	return fault, err
}

// buildPodTerminatedInfo constructs termination information for a pod.
// Extracts container termination details and finished time for completed pods.
func buildPodTerminatedInfo(ctx context.Context, clientSet kubernetes.Interface,
	adminWorkload *v1.Workload, pod *corev1.Pod, workloadPod *v1.WorkloadPod, mainContainerName string) {
	if pod.Status.Phase == corev1.PodFailed {
		if pod.Status.Reason != "" {
			workloadPod.FailedMessage += pod.Status.Reason
		}
		if pod.Status.Message != "" {
			if workloadPod.FailedMessage != "" {
				workloadPod.FailedMessage += ", "
			}
			workloadPod.FailedMessage += pod.Status.Message
		}
	} else if pod.Status.Phase != corev1.PodSucceeded {
		return
	}
	appendPodDisruption(workloadPod, podDisruption(&pod.Status))

	var finishedTime *metav1.Time
	for i, container := range pod.Status.ContainerStatuses {
		terminated := container.State.Terminated
		if terminated == nil {
			continue
		}
		if finishedTime == nil || terminated.FinishedAt.After(finishedTime.Time) {
			finishedTime = &pod.Status.ContainerStatuses[i].State.Terminated.FinishedAt
		}
		c := v1.Container{
			Name:     container.Name,
			Reason:   terminated.Reason,
			ExitCode: terminated.ExitCode,
			Message:  terminated.Message,
		}
		if mainContainerName == "" {
			mainContainerName = c.Name
		}
		// The preflight results are handled by job self-parse.
		// A job that logs no result lines keeps its termination message, the reason it gives for ending.
		if commonworkload.IsOpsJob(adminWorkload) && c.Name == mainContainerName &&
			v1.GetOpsJobType(adminWorkload) != string(v1.OpsJobPreflightType) {
			if message := getPodLog(ctx, clientSet, pod, mainContainerName); message != "" {
				c.Message = message
			}
		}
		// A submitter whose log has no result of its run, or could not be read, keeps its termination message.
		if commonworkload.IsPostTraining(adminWorkload) && c.Name == common.RayJobSubmitterName {
			runID := v1.GetLabel(adminWorkload, v1.PostTrainingRunIdLabel)
			if result := getPostTrainingResult(ctx, clientSet, pod, runID); result != "" {
				c.Message = result
			}
		}
		workloadPod.Containers = append(workloadPod.Containers, c)
	}

	if finishedTime != nil && !finishedTime.IsZero() {
		workloadPod.EndTime = timeutil.FormatRFC3339(finishedTime.Time)
	} else {
		workloadPod.EndTime = timeutil.FormatRFC3339(time.Now())
	}
}

// disruptionTargetPrefix starts the part of WorkloadPod.FailedMessage that
// carries a pod's DisruptionTarget condition.
const disruptionTargetPrefix = "DisruptionTarget: "

// podDisruption returns the pod's DisruptionTarget condition, when it is True
// and the pod had not ended before it, formatted by formatDisruptionTarget;
// otherwise "".
//
// Kubernetes sets this condition on a pod that is about to be terminated
// because of a disruption rather than its own exit: eviction by the taint
// manager (DeletionByTaintManager), termination by the kubelet
// (TerminationByKubelet), deletion by the pod garbage collector
// (DeletionByPodGC), scheduler preemption (PreemptionByScheduler) or the
// Eviction API (EvictionByEvictionAPI).
//
// The condition is set before the pod's containers are signalled, so a
// disruption that ended the pod is never later than its containers' finish.
// The taint manager and a drain also mark a pod that had already completed;
// such a condition, set after every container had finished, did not end the
// pod and is not returned. Both times have a resolution of one second, and
// come from different clocks: the condition's from the control plane, a
// container's finish from its node's kubelet. A condition set less than
// disruptionClockSkew after a container finished is taken as the one that
// ended it.
func podDisruption(status *corev1.PodStatus) string {
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type != corev1.DisruptionTarget {
			continue
		}
		if endedBefore(status.ContainerStatuses, c.LastTransitionTime) {
			return ""
		}
		return formatDisruptionTarget(c)
	}
	return ""
}

// disruptionClockSkew is how much later than a container's recorded finish a
// DisruptionTarget condition may be recorded and still be taken as the one
// that ended the container. Each time is truncated to the second, and a
// kubelet clock a fraction of a second behind the control plane's records the
// SIGTERM exit a second before the condition that caused it.
const disruptionClockSkew = time.Second

// endedBefore reports whether every container had terminated before at, by
// more than disruptionClockSkew. A container still running, or a time that is
// unset, is not.
func endedBefore(statuses []corev1.ContainerStatus, at metav1.Time) bool {
	if at.IsZero() || len(statuses) == 0 {
		return false
	}
	for i := range statuses {
		terminated := statuses[i].State.Terminated
		if terminated == nil || terminated.FinishedAt.IsZero() ||
			!terminated.FinishedAt.Add(disruptionClockSkew).Before(at.Time) {
			return false
		}
	}
	return true
}

// disruptionTargetOf reads the DisruptionTarget condition from an unstructured
// pod, see podDisruption.
func disruptionTargetOf(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	var status corev1.PodStatus
	status.Conditions = podStatusItems[corev1.PodCondition](obj, "conditions")
	status.ContainerStatuses = podStatusItems[corev1.ContainerStatus](obj, "containerStatuses")
	return podDisruption(&status)
}

// podStatusItems decodes the list at status.<field> of an unstructured pod,
// skipping an item that does not decode.
func podStatusItems[T any](obj *unstructured.Unstructured, field string) []T {
	items, found, err := unstructured.NestedSlice(obj.Object, "status", field)
	if err != nil || !found {
		return nil
	}
	out := make([]T, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var v T
		if runtime.DefaultUnstructuredConverter.FromUnstructured(m, &v) != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

// formatDisruptionTarget renders a True DisruptionTarget condition as
// "DisruptionTarget: <reason> (<lastTransitionTime>): <message>", omitting the
// time when it is unset. The reason is a CamelCase token and the time is
// RFC3339, so the first ": " after the reason starts the free-text message.
func formatDisruptionTarget(c *corev1.PodCondition) string {
	if c == nil || c.Type != corev1.DisruptionTarget || c.Status != corev1.ConditionTrue {
		return ""
	}
	s := disruptionTargetPrefix + c.Reason
	if !c.LastTransitionTime.IsZero() {
		s += " (" + timeutil.FormatRFC3339(c.LastTransitionTime.Time) + ")"
	}
	return s + ": " + c.Message
}

// appendPodDisruption adds a formatted DisruptionTarget to the pod's
// FailedMessage, keeping whatever the message already says, and reports
// whether it changed. A message that already carries a DisruptionTarget is
// left as is.
func appendPodDisruption(workloadPod *v1.WorkloadPod, disruption string) bool {
	if own, _ := podDisruptions(workloadPod.FailedMessage); disruption == "" || own != "" {
		return false
	}
	if workloadPod.FailedMessage != "" {
		workloadPod.FailedMessage += partSeparator
	}
	workloadPod.FailedMessage += disruption
	return true
}

// earlierPodPrefix marks a DisruptionTarget in a pod record's FailedMessage
// that an earlier pod of the same name carried, see carryEarlierDisruption.
const earlierPodPrefix = "earlier pod of this name: "

// podDisruptions splits a pod record's FailedMessage into the DisruptionTarget
// of the pod it describes and the one carried from an earlier pod of the same
// name, each "" when absent.
//
// A part starts only at a known prefix, at the start of the message or after
// "; ", and runs to the start of the next such part: a condition's message is
// free text and may itself hold "; ".
func podDisruptions(message string) (own, earlier string) {
	type part struct {
		start, body int
		earlier     bool
	}
	var parts []part
	for from := 0; from < len(message); {
		at := strings.Index(message[from:], disruptionTargetPrefix)
		if at < 0 {
			break
		}
		at += from
		from = at + len(disruptionTargetPrefix)
		start, isEarlier := at, false
		if strings.HasSuffix(message[:at], earlierPodPrefix) {
			start, isEarlier = at-len(earlierPodPrefix), true
		}
		if start == 0 || strings.HasSuffix(message[:start], partSeparator) {
			parts = append(parts, part{start: start, body: at, earlier: isEarlier})
		}
	}
	for i, p := range parts {
		end := len(message)
		if i+1 < len(parts) {
			end = parts[i+1].start - len(partSeparator)
		}
		switch {
		case p.earlier && earlier == "":
			earlier = message[p.body:end]
		case !p.earlier && own == "":
			own = message[p.body:end]
		}
	}
	return own, earlier
}

// partSeparator separates the parts of a pod record's FailedMessage.
const partSeparator = "; "

// carryEarlierDisruption keeps, in the record built for a pod, the
// DisruptionTarget of an earlier pod of the same name that the old record
// holds.
//
// A controller that recreates a pod under the same name (a Sandbox, for one)
// replaces the record of a pod a disruption took away. Without this the
// workload, later stopped by its owner, ends with no record that its pod was
// taken. The old record describes an earlier pod when it has ended and holds
// another pod uid (see isEarlierPod); otherwise it is the same pod, which
// keeps its own disruption, as one the delete path recorded on a pod still
// seen running. Only the latest earlier disruption is
// carried, marked by earlierPodPrefix so that it is not read as the new pod's
// own.
func carryEarlierDisruption(old, cur *v1.WorkloadPod) {
	own, earlier := podDisruptions(old.FailedMessage)
	if own != "" && v1.IsPodTerminated(old) {
		if isEarlierPod(old, cur) {
			earlier = own
		} else {
			appendPodDisruption(cur, own)
		}
	}
	if curOwn, _ := podDisruptions(cur.FailedMessage); earlier == "" || curOwn == earlier {
		return
	}
	if cur.FailedMessage != "" {
		cur.FailedMessage += partSeparator
	}
	cur.FailedMessage += earlierPodPrefix + earlier
}

// isEarlierPod reports whether the old record, which has ended, describes an
// earlier pod of the same name than cur. Records carry their pod's uid; one
// written before they did is told by its start time: an earlier pod when the
// new pod has not ended, or when the two started at different times. An old
// record with no start time describes a pod that never started, as one PodGC
// took while Pending, and is taken for an earlier pod; when it was the same
// pod, the new record already holds that disruption as its own and nothing is
// carried.
func isEarlierPod(old, cur *v1.WorkloadPod) bool {
	if old.PodUid != "" && cur.PodUid != "" {
		return old.PodUid != cur.PodUid
	}
	return !v1.IsPodTerminated(cur) || old.StartTime == "" || old.StartTime != cur.StartTime
}

// getPodLog retrieves and filters logs from a pod's main container.
// Keeps only the lines carrying the [ERROR] or [SUCCESS] markers, see FilterResultLog.
func getPodLog(ctx context.Context, clientSet kubernetes.Interface, pod *corev1.Pod, mainContainerName string) string {
	var tailLine int64 = LogTailLines
	opt := &corev1.PodLogOptions{
		Container: mainContainerName,
		TailLines: &tailLine,
	}
	data, err := clientSet.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, opt).DoRaw(ctx)
	if err != nil {
		klog.ErrorS(err, "failed to get log of pod", "namespace", pod.Namespace, "podName", pod.Name)
		return ""
	}

	return commonopsjob.FilterResultLog(data)
}

// getPostTrainingResult reads the tail of a Post Training submitter log and keeps the result lines of run.
func getPostTrainingResult(ctx context.Context, clientSet kubernetes.Interface, pod *corev1.Pod, run string) string {
	var tailLine int64 = LogTailLines
	opt := &corev1.PodLogOptions{Container: common.RayJobSubmitterName, TailLines: &tailLine}
	data, err := clientSet.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, opt).DoRaw(ctx)
	if err != nil {
		klog.ErrorS(err, "failed to get log of pod", "namespace", pod.Namespace, "podName", pod.Name)
		return ""
	}
	return commonopsjob.FilterRunResultLog(data, run)
}

// sortWorkloadPods sorts workload pods by host IP and pod ID to maintain consistent ordering.
// For TorchFT workloads, pods are first sorted by GroupId, then by host IP and pod ID within the same group.
// For RayJob workloads, pods are sorted by role: submitter (no -head-/-worker-) first, then head, then worker (by name).
// For regular workloads, pods are sorted directly by host IP and pod ID.
// This ensures consistent ordering of pods for node assignment tracking.
func sortWorkloadPods(adminWorkload *v1.Workload) {
	pods := adminWorkload.Status.Pods

	if commonworkload.IsTorchFT(adminWorkload) {
		// For TorchFT workloads, sort by GroupId first, then by host IP and pod ID within the same group
		sort.Slice(pods, func(i, j int) bool {
			if pods[i].GroupId == pods[j].GroupId {
				return comparePodsByIPAndID(pods[i], pods[j])
			}
			return pods[i].GroupId < pods[j].GroupId
		})
	} else if commonworkload.IsMonarchJob(adminWorkload) {
		sort.Slice(pods, func(i, j int) bool {
			if pods[i].ResourceId == pods[j].ResourceId {
				if pods[i].GroupId == pods[j].GroupId {
					return comparePodsByIPAndID(pods[i], pods[j])
				}
				return pods[i].GroupId < pods[j].GroupId
			}
			return pods[i].ResourceId < pods[j].ResourceId
		})
	} else if commonworkload.IsRayJob(adminWorkload) {
		// For RayJob: submitter first, then head, then worker (by name)
		sort.Slice(pods, func(i, j int) bool {
			tierI := getRayJobPodTier(pods[i].PodId)
			tierJ := getRayJobPodTier(pods[j].PodId)
			if tierI != tierJ {
				return tierI < tierJ
			}
			return pods[i].PodId < pods[j].PodId
		})
	} else {
		// For regular workloads, sort directly by host IP and pod ID
		sort.Slice(pods, func(i, j int) bool {
			return comparePodsByIPAndID(pods[i], pods[j])
		})
	}
}

// getRayJobPodTier returns sort tier for RayJob pods: 0=submitter, 1=head, 2=worker
func getRayJobPodTier(podId string) int {
	if strings.Contains(podId, "-head-") {
		return 1
	}
	if strings.Contains(podId, "-worker-") {
		return 2
	}
	return 0 // submitter or other
}

// getRayJobPodSlotKey returns the stable slot key for a RayJob pod.
// Head and submitter are single-instance per generation, so they share a fixed
// slot to dedup stale pods across RayJob restarts. Worker pods, however, may
// have multiple concurrent replicas within one worker group (e.g. ray.io/group
// "1" with 8 replicas, all named "<cluster>-1-worker-<random>"); keying them by
// the group index would collapse those distinct replicas into one slot and drop
// all but one from the status. Each worker pod therefore gets its own slot
// (full pod name); stale workers from a previous generation are pruned via pod
// deletion events (removeWorkloadPod), not by this slot dedup.
func getRayJobPodSlotKey(podId string) string {
	if strings.Contains(podId, "-head-") {
		return "head"
	}
	if strings.Contains(podId, "-worker-") {
		return podId
	}
	return "submitter"
}

// pruneStaleRayJobPods keeps only the current pod for each RayJob role slot.
func pruneStaleRayJobPods(pods []v1.WorkloadPod) []v1.WorkloadPod {
	if len(pods) <= 1 {
		return pods
	}
	slots := make(map[string][]v1.WorkloadPod)
	for _, pod := range pods {
		key := getRayJobPodSlotKey(pod.PodId)
		slots[key] = append(slots[key], pod)
	}
	result := make([]v1.WorkloadPod, 0, len(slots))
	for _, group := range slots {
		result = append(result, selectCurrentRayJobPod(group))
	}
	return result
}

// selectCurrentRayJobPod picks the active pod from candidates sharing the same RayJob slot.
func selectCurrentRayJobPod(pods []v1.WorkloadPod) v1.WorkloadPod {
	if len(pods) == 1 {
		return pods[0]
	}
	candidates := pods
	active := make([]v1.WorkloadPod, 0, len(pods))
	for i := range pods {
		if !v1.IsPodTerminated(&pods[i]) {
			active = append(active, pods[i])
		}
	}
	if len(active) > 0 {
		candidates = active
	}
	sort.Slice(candidates, func(i, j int) bool {
		return compareRayJobPodPriority(candidates[i], candidates[j]) > 0
	})
	return candidates[0]
}

// compareRayJobPodPriority returns positive when pod a is preferred over pod b.
func compareRayJobPodPriority(a, b v1.WorkloadPod) int {
	if phaseDiff := rayJobPodPhasePriority(a.Phase) - rayJobPodPhasePriority(b.Phase); phaseDiff != 0 {
		return phaseDiff
	}
	timeA, hasTimeA := parseRayJobPodStartTime(a.StartTime)
	timeB, hasTimeB := parseRayJobPodStartTime(b.StartTime)
	if hasTimeA && hasTimeB && !timeA.Equal(timeB) {
		if timeA.After(timeB) {
			return 1
		}
		return -1
	}
	if hasTimeA != hasTimeB {
		if hasTimeA {
			return 1
		}
		return -1
	}
	if a.PodId > b.PodId {
		return 1
	}
	if a.PodId < b.PodId {
		return -1
	}
	return 0
}

func rayJobPodPhasePriority(phase corev1.PodPhase) int {
	switch phase {
	case corev1.PodRunning:
		return 3
	case corev1.PodPending:
		return 2
	case corev1.PodUnknown:
		return 1
	default:
		return 0
	}
}

func parseRayJobPodStartTime(startTime string) (time.Time, bool) {
	if startTime == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(timeutil.TimeRFC3339Short, startTime)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// comparePodsByIPAndID sort by hostIp and podId
func comparePodsByIPAndID(podI, podJ v1.WorkloadPod) bool {
	if podI.HostIp == podJ.HostIp {
		return podI.PodId < podJ.PodId
	}

	ipI := netutil.ConvertIpToInt(podI.HostIp)
	ipJ := netutil.ConvertIpToInt(podJ.HostIp)
	return ipI < ipJ
}

// getMainContainerName get main container name of pod
func getMainContainerName(adminWorkload *v1.Workload, pod *corev1.Pod) string {
	mainContainerName := v1.GetMainContainer(pod)
	if mainContainerName == "" {
		// TODO: Keep old logic for compatibility; remove it later.
		resourceId, _ := v1.GetResourceId(pod)
		mainContainerName = commonworkload.GetMainContainer(adminWorkload, adminWorkload.SpecKind(), resourceId)
	}
	return mainContainerName
}

const externalWaitingScaleUpPrefix = "In queue - waiting for scale-up"

// syncExternalWaitCondition records a kube-scheduler wait on the timeline.
// AdminScheduling exists only before AdminScheduled. After dispatch the wait uses
// the Kubernetes phase condition, and the reason is the current dispatch count.
func syncExternalWaitCondition(workload *v1.Workload, message string) bool {
	if workload == nil || workload.IsEnd() {
		return false
	}
	if !v1.IsWorkloadScheduled(workload) {
		return jobutils.SyncAdminSchedulingCondition(workload, message)
	}
	condType := string(v1.K8sNotReady)
	if workload.Status.Phase == v1.WorkloadRunning {
		condType = string(v1.K8sRunning)
	}
	count := v1.GetWorkloadDispatchCnt(workload)
	if count < 1 {
		count = 1
	}
	cond := jobutils.NewCondition(condType, message, commonworkload.GenerateDispatchReason(count))
	current := jobutils.FindCondition(workload, cond)
	if current != nil && current.Message == message && current.Status == metav1.ConditionTrue {
		return false
	}
	updateWorkloadCondition(workload, cond)
	return true
}

// externalWaitingMessage builds the UI wait reason from PodScheduled plus the
// autoscaler's newest decision on the Pod (TriggeredScaleUp / NotTriggerScaleUp),
// or, before it has made one, the newest scheduling-related Event.
// The decision is carried last so that a caller can read whether a node is being
// added for the Pod; Events are best-effort, the workload's status is what callers read.
func externalWaitingMessage(ctx context.Context, clusterClientSets *ClusterClientSets,
	workload *v1.Workload, pod *corev1.Pod) string {
	base := externalUnschedulableMessage(workload, pod)
	if base == "" {
		return ""
	}
	var cs kubernetes.Interface
	if clusterClientSets != nil && clusterClientSets.ClientFactory() != nil {
		cs = clusterClientSets.ClientFactory().ClientSet()
	}
	if hint := latestPodSchedulingEvent(ctx, cs, pod); hint != "" && !strings.Contains(base, hint) {
		return base + " - " + hint
	}
	return base
}

// externalUnschedulableMessage builds the waiting-for-scale-up reason for kube-scheduler
// external pods that kube-scheduler left Unschedulable (R11), or that are held by a
// scheduling gate until their node is bought (Autopilot's group-job pools gate a Pod
// at admission and buy its group's node before kube-scheduler ever sees it, so such
// a Pod is SchedulingGated and never Unschedulable).
func externalUnschedulableMessage(workload *v1.Workload, pod *corev1.Pod) string {
	if workload == nil || pod == nil || workload.IsEnd() {
		return ""
	}
	state := workload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return ""
	}
	if pod.Status.Phase != corev1.PodPending {
		return ""
	}
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type != corev1.PodScheduled || c.Status != corev1.ConditionFalse {
			continue
		}
		if c.Reason != corev1.PodReasonUnschedulable && c.Reason != corev1.PodReasonSchedulingGated {
			continue
		}
		msg := strings.TrimSpace(c.Message)
		if msg == "" {
			return externalWaitingScaleUpPrefix
		}
		return externalWaitingScaleUpPrefix + " - " + msg
	}
	return ""
}

// latestPodSchedulingEvent returns "reason: message" for the autoscaler's newest decision
// on the pod (TriggeredScaleUp / NotTriggerScaleUp), or, when it has made none, for the
// newest Event that looks like a scheduling signal. The decision wins over newer events
// of other kinds (the scheduler's repeated FailedScheduling, an autoscaler's progress
// notes, unrelated warnings): it is what says whether a node is coming, and it stands
// until the autoscaler makes another. Best-effort: empty on any list failure.
func latestPodSchedulingEvent(ctx context.Context, clientSet kubernetes.Interface, pod *corev1.Pod) string {
	if clientSet == nil || pod == nil || pod.Name == "" || pod.Namespace == "" {
		return ""
	}
	list, err := clientSet.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + pod.Name + ",involvedObject.kind=Pod",
		Limit:         30,
	})
	if err != nil || list == nil || len(list.Items) == 0 {
		return ""
	}
	var best, decision *corev1.Event
	for i := range list.Items {
		ev := &list.Items[i]
		// An Event outlives its Pod: one about an earlier Pod of the same name
		// says nothing about this one.
		if ev.InvolvedObject.UID != "" && pod.UID != "" && ev.InvolvedObject.UID != pod.UID {
			continue
		}
		if isScaleUpDecisionReason(ev.Reason) &&
			(decision == nil || eventTime(ev).After(eventTime(decision))) {
			decision = ev
		}
		if !isSchedulingRelatedEvent(ev) {
			continue
		}
		if best == nil || eventTime(ev).After(eventTime(best)) {
			best = ev
		}
	}
	if decision != nil {
		best = decision
	}
	if best == nil {
		return ""
	}
	reason := strings.TrimSpace(best.Reason)
	msg := strings.TrimSpace(best.Message)
	switch {
	case reason != "" && msg != "":
		return reason + ": " + msg
	case reason != "":
		return reason
	default:
		return msg
	}
}

// The autoscaler's Event reasons for its decision on a pending Pod: cluster-autoscaler's
// own, which Autopilot reuses.
const (
	eventReasonTriggeredScaleUp  = "TriggeredScaleUp"
	eventReasonNotTriggerScaleUp = "NotTriggerScaleUp"
)

// isScaleUpDecisionReason says reason is an autoscaler's decision on a pending Pod.
func isScaleUpDecisionReason(reason string) bool {
	return reason == eventReasonTriggeredScaleUp || reason == eventReasonNotTriggerScaleUp
}

func isSchedulingRelatedEvent(ev *corev1.Event) bool {
	if ev == nil {
		return false
	}
	reason := strings.ToLower(ev.Reason)
	msg := strings.ToLower(ev.Message)
	for _, needle := range []string{
		"triggeredscaleup", "nottriggerscaleup", "failedscheduling", "nominated",
		"scale", "lease", "pool", "quota", "backoff", "unschedulable", "preempt",
	} {
		if strings.Contains(reason, needle) || strings.Contains(msg, needle) {
			return true
		}
	}
	return ev.Type == corev1.EventTypeWarning
}

func eventTime(ev *corev1.Event) time.Time {
	if ev == nil {
		return time.Time{}
	}
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	if !ev.FirstTimestamp.IsZero() {
		return ev.FirstTimestamp.Time
	}
	return ev.CreationTimestamp.Time
}

// shouldClearExternalScaleUpMessage reports that a stale waiting-for-scale-up status
// message should be cleared because every expected pod is scheduled or finished, or
// because this pod has been bound to a node and no sibling is still waiting for one.
// A bound pod is no longer waiting for scale-up even while it is Pending (pulling its
// image, starting), so the message must not stay until it runs.
// Clearing on the first scheduled member would flicker the UI while siblings wait.
func shouldClearExternalScaleUpMessage(workload *v1.Workload, pod *corev1.Pod) bool {
	if workload == nil || pod == nil {
		return false
	}
	state := workload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return false
	}
	if !strings.HasPrefix(workload.Status.Message, externalWaitingScaleUpPrefix) {
		return false
	}
	return isAllPodsAssigned(workload) ||
		(isPodBound(pod) && allExpectedPodsRecorded(workload) && !anySiblingAwaitingNode(workload, pod.Name))
}

// isPodBound says the scheduler has bound pod to a node: spec.nodeName is set, or
// PodScheduled is True.
func isPodBound(pod *corev1.Pod) bool {
	if pod.Spec.NodeName != "" {
		return true
	}
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// anySiblingAwaitingNode says another recorded pod of the workload is still Pending
// with no node, so its wait for scale-up is still what the workload is waiting for.
func anySiblingAwaitingNode(workload *v1.Workload, podName string) bool {
	for _, p := range workload.Status.Pods {
		if p.PodId == podName {
			continue
		}
		if p.Phase == corev1.PodPending && p.AdminNodeName == "" && p.HostIp == "" {
			return true
		}
	}
	return false
}

// allExpectedPodsRecorded says the workload has a pod record for every pod it expects.
// Records arrive through separate pod events, so a sibling that has not been recorded
// yet may still be waiting for a node.
func allExpectedPodsRecorded(workload *v1.Workload) bool {
	if commonworkload.IsRayJob(workload) {
		// For RayJob, the ray-job-submitter pod is automatically created as the management pod
		return len(workload.Status.Pods) == commonworkload.GetTotalReplica(workload)+1
	}
	return len(workload.Status.Pods) == commonworkload.GetTotalReplica(workload)
}

// advanceExternalStageByPod moves a dispatched workload on the external path to the stage
// its pods show after an event of pod, and reports whether the stage changed. An event of
// a pod of an earlier dispatch changes nothing.
func advanceExternalStageByPod(workload *v1.Workload, pod *corev1.Pod,
	message *resourceMessage) (jobutils.ExternalStageChange, bool) {
	state := workload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler || pod == nil ||
		!v1.IsWorkloadDispatched(workload) {
		return jobutils.ExternalStageChange{}, false
	}
	if message != nil && message.dispatchCount > 0 && message.dispatchCount < v1.GetWorkloadDispatchCnt(workload) {
		return jobutils.ExternalStageChange{}, false
	}
	// The stage of an ended workload is removed once its last pod is gone, and only the
	// pod deletes, which read the pod cache, enter or remove releasing after that: a late
	// event of a pod that is already gone does not bring the stage back.
	if workload.IsEnd() && state.Stage == "" {
		return jobutils.ExternalStageChange{}, false
	}
	stage, reason := externalStageByPod(workload, pod)
	return jobutils.AdvanceExternalStage(state, stage, reason, time.Now().UTC(), false)
}

// externalStageByPod returns the stage the pods of a dispatched workload show, with its
// waiting reason, after an event of pod, which still exists:
//   - releasing once the workload has ended or is being deleted;
//   - waiting_node while a pod has no node, with the reason of the pod's NodeProvisioning
//     condition, as NodeBootstrapping once its node is coming up. A pod that waits gives
//     the reason; a pod that does not wait keeps the reason recorded. A workload of
//     several pods keeps the reason recorded for the stage, so that pods waiting for
//     different reasons do not move it back and forth;
//   - starting once every pod has a node, and running once every pod runs.
func externalStageByPod(workload *v1.Workload, pod *corev1.Pod) (string, string) {
	if workload.IsEnd() {
		return v1.ExternalStageReleasing, ""
	}
	state := workload.Status.ExternalExecution
	waiting := pod.Status.Phase == corev1.PodPending && !isPodBound(pod) && isStagePod(workload, pod.Name)
	if waiting || !stagePodsRecorded(workload) || anyStagePodAwaitingNode(workload, pod.Name) {
		recorded := state.Stage == v1.ExternalStageWaitingNode && state.StageReason != ""
		if wait, told := commonworkload.NodeProvisioningWaitOf(pod); told {
			if recorded && !isSinglePodWorkload(workload) {
				return v1.ExternalStageWaitingNode, state.StageReason
			}
			return v1.ExternalStageWaitingNode, string(wait.Reason)
		}
		if !waiting && state.Stage == v1.ExternalStageWaitingNode {
			return v1.ExternalStageWaitingNode, state.StageReason
		}
		return v1.ExternalStageWaitingNode, ""
	}
	if isAllStagePodsRunning(workload) {
		return v1.ExternalStageRunning, ""
	}
	return v1.ExternalStageStarting, ""
}

// isSinglePodWorkload says the workload runs as one pod, whose reason is the workload's.
func isSinglePodWorkload(workload *v1.Workload) bool {
	return commonworkload.GetTotalReplica(workload) <= 1 && !commonworkload.IsRayJob(workload) &&
		!commonworkload.IsApplication(workload) && !commonworkload.IsCICD(workload)
}

// stagePods returns the records of the pods the stage of a workload follows: its live
// pods, as records of ended pods are kept as history. The submitter of a RayJob is created
// only once its cluster is ready, so the stage of a RayJob follows the pods of its
// cluster: the head and the workers.
func stagePods(workload *v1.Workload) []v1.WorkloadPod {
	pods := make([]v1.WorkloadPod, 0, len(workload.Status.Pods))
	for i := range workload.Status.Pods {
		p := &workload.Status.Pods[i]
		if v1.IsPodTerminated(p) {
			continue
		}
		if commonworkload.IsRayJob(workload) && getRayJobPodSlotKey(p.PodId) == "submitter" {
			continue
		}
		pods = append(pods, *p)
	}
	return pods
}

// isStagePod says the stage of the workload follows the pod of the given name.
func isStagePod(workload *v1.Workload, podName string) bool {
	return !commonworkload.IsRayJob(workload) || getRayJobPodSlotKey(podName) != "submitter"
}

// anyStagePodAwaitingNode says another pod the stage follows is still Pending with no node.
func anyStagePodAwaitingNode(workload *v1.Workload, podName string) bool {
	for _, p := range stagePods(workload) {
		if p.PodId != podName && p.Phase == corev1.PodPending && p.AdminNodeName == "" && p.HostIp == "" {
			return true
		}
	}
	return false
}

// stagePodsRecorded says the workload has a live record for every pod its stage waits for.
// An application or a CICD runner set has no fixed number of pods: it scales, and surges
// during a rollout, so its stage follows the pods it has.
func stagePodsRecorded(workload *v1.Workload) bool {
	if commonworkload.IsApplication(workload) || commonworkload.IsCICD(workload) {
		return true
	}
	return len(stagePods(workload)) >= commonworkload.GetTotalReplica(workload)
}

// isAllStagePodsRunning says every live pod the stage follows runs.
func isAllStagePodsRunning(workload *v1.Workload) bool {
	pods := stagePods(workload)
	for i := range pods {
		if pods[i].Phase != corev1.PodRunning {
			return false
		}
	}
	return len(pods) > 0
}

// isAllPodsAssigned checks if all pods in the workload are in Running or Termination phase
func isAllPodsAssigned(workload *v1.Workload) bool {
	if !allExpectedPodsRecorded(workload) {
		return false
	}
	for _, p := range workload.Status.Pods {
		if p.Phase == corev1.PodPending || p.AdminNodeName == "" {
			return false
		}
	}
	return true
}

func isAllPodRunning(workload *v1.Workload) bool {
	for _, p := range workload.Status.Pods {
		if p.Phase != corev1.PodRunning {
			return false
		}
	}
	return true
}
