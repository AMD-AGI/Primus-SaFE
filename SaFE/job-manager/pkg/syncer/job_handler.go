/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	MaxFailedPodsToShow = 3
	MaxConditionHistory = 30
)

// runnerSetRegistrationTimeout is how long a dispatched CICD scaling runner set may
// go unregistered before it is failed. Registration completes in seconds when
// GitHub is reachable.
const runnerSetRegistrationTimeout = 10 * time.Minute

// handleJob processes job resource events and synchronizes status between data plane and admin plane.
// Manages the lifecycle of workload resources and handles failure scenarios.
func (r *SyncerReconciler) handleJob(ctx context.Context,
	message *resourceMessage, clientSets *ClusterClientSets) (ctrlruntime.Result, error) {
	adminWorkload, err := r.getAdminWorkload(ctx, message.workloadId)
	if err != nil || adminWorkload == nil {
		return ctrlruntime.Result{}, err
	}
	unlock := r.lockPodStatus(adminWorkload.Name)
	defer unlock()
	adminWorkload, err = r.getAdminWorkload(ctx, adminWorkload.Name)
	if err != nil || adminWorkload == nil {
		return ctrlruntime.Result{}, err
	}
	if isStaleWorkloadGeneration(adminWorkload, message.workloadUid) {
		klog.V(4).InfoS("ignore job event from a previous workload run",
			"workload", adminWorkload.Name, "object", message.name,
			"eventUID", message.workloadUid, "currentUID", adminWorkload.UID)
		return ctrlruntime.Result{}, nil
	}
	if message.namespace != adminWorkload.Spec.Workspace {
		return ctrlruntime.Result{}, nil
	}
	if commonworkload.IsMonarchJob(adminWorkload) && message.gvk.Kind != common.JobKind {
		return ctrlruntime.Result{}, nil
	}
	if commonworkload.IsCICDScalingRunnerSet(adminWorkload) && message.gvk.Kind != common.CICDScaleRunnerSetKind {
		return ctrlruntime.Result{}, nil
	}
	if commonworkload.IsCICDGithubRunner(adminWorkload) && message.gvk.Kind != common.StatefulSetKind {
		return ctrlruntime.Result{}, nil
	}
	if !v1.IsWorkloadDispatched(adminWorkload) {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}

	result, err := r.handleJobImpl(ctx, message, adminWorkload, clientSets)
	if errors.Is(err, errSuccessVerdictPending) {
		// The workload is left unended, and its object read again. Its pod
		// records are not reconciled meanwhile: one whose pod has left the cache
		// before its delete was recorded would be stopped with no disruption,
		// and decide the success that waits for that delete.
		return ctrlruntime.Result{RequeueAfter: successVerdictRetry}, nil
	}
	if jobutils.IsUnrecoverableError(err) && !adminWorkload.IsEnd() {
		// Errors defined internally are fatal and lead to a terminal state without retry
		err = jobutils.SetWorkloadFailed(ctx, r.Client, adminWorkload, err.Error())
		if err == nil {
			r.enqueueCICDFailureEnrichment(adminWorkload)
		}
	}
	if err != nil {
		return result, err
	}
	// Last, so it sees the state this event wrote, and best-effort so it cannot fail
	// the status sync.
	if reconcileErr := r.reconcileVanishedPods(ctx, clientSets, adminWorkload, message); reconcileErr != nil {
		klog.V(2).Infof("reconciling vanished pods of workload %s deferred: %v",
			adminWorkload.Name, reconcileErr)
	}
	return result, nil
}

// handleJobImpl implements the core logic for handling job resource events.
// Processes resource creation, update, and deletion events.
func (r *SyncerReconciler) handleJobImpl(ctx context.Context, message *resourceMessage,
	adminWorkload *v1.Workload, clientSets *ClusterClientSets) (ctrlruntime.Result, error) {
	if !adminWorkload.IsEnd() {
		var err error
		adminWorkload, err = r.updateAdminWorkloadByJob(ctx, clientSets, adminWorkload, message)
		if errors.Is(err, errSuccessVerdictPending) {
			return ctrlruntime.Result{}, err
		}
		if err != nil {
			klog.ErrorS(err, "failed to update admin workload status")
			var extractionError *cicdStatusExtractionError
			if errors.As(err, &extractionError) {
				if result, timeoutErr := checkRunnerSetRegistration(adminWorkload, message); timeoutErr != nil {
					return result, commonerrors.NewInternalError(timeoutErr.Error() + " ARC status could not be read.")
				}
			}
			return ctrlruntime.Result{}, err
		}
	}

	if message.action == ResourceDeleting {
		ok, err := r.waitAllPodsDeleted(ctx, message, clientSets)
		if err != nil || !ok {
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, err
		}
		ok, err = r.waitJobDeleted(ctx, adminWorkload, message, clientSets)
		if err != nil || !ok {
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, err
		}
	}

	if ok, err := r.shouldReSchedule(ctx, adminWorkload, message, clientSets); err != nil {
		return ctrlruntime.Result{}, err
	} else if ok {
		if err = r.reSchedule(ctx, adminWorkload, eventDispatchCount(adminWorkload, message)); err != nil {
			klog.ErrorS(err, "failed to reSchedule", "workload", adminWorkload.Name)
			return ctrlruntime.Result{}, err
		}
	}
	return checkRunnerSetRegistration(adminWorkload, message)
}

func checkRunnerSetRegistration(workload *v1.Workload, message *resourceMessage) (ctrlruntime.Result, error) {
	if !commonworkload.IsCICDScalingRunnerSet(workload) || workload.Status.RunnerScaleSetId != "" {
		return ctrlruntime.Result{}, nil
	}
	// Teardown reaches here with an empty id too, and must not be reported as a
	// registration failure. IsEnd covers a pending deletion and a terminal phase.
	if workload.IsEnd() || message.action == ResourceDel || message.action == ResourceDeleting {
		return ctrlruntime.Result{}, nil
	}
	// Measured from the dispatch annotation, which the dispatcher rewrites on every
	// attempt and drops on re-schedule. Without it the wait has no known length.
	dispatchedAt, err := timeutil.CvtStrToRFC3339Milli(
		v1.GetAnnotation(workload, v1.WorkloadDispatchedAnnotation))
	if err != nil {
		return ctrlruntime.Result{}, nil
	}
	if waited := time.Since(dispatchedAt); waited < runnerSetRegistrationTimeout {
		return ctrlruntime.Result{RequeueAfter: runnerSetRegistrationTimeout - waited}, nil
	}
	klog.Errorf("CICD scaling runner set %s was not registered with GitHub within %s of dispatch, failing it",
		workload.Name, runnerSetRegistrationTimeout)
	diagnostic := fmt.Sprintf("Runner scale set registration timed out after %s; no runner can start. Check ARC controller logs for details.", runnerSetRegistrationTimeout)
	if commonworkload.IsCICDProxyManaged(workload) && workload.GetEnv(common.ProxyUrl) != "" {
		diagnostic += " Proxy configuration is enabled; check proxy reachability and its credential Secret."
	}
	if detail := commonworkload.GetWorkloadFailureMessage(workload.Status.Conditions, v1.GetWorkloadDispatchCnt(workload)); detail != commonworkload.WorkloadFailureFallback {
		diagnostic += " " + detail
	}
	return ctrlruntime.Result{}, commonerrors.NewInternalError(diagnostic)
}

// getK8sObjectStatus retrieves the status of a Kubernetes object in data plane.
// Extracts phase and message information from the object.
func (r *SyncerReconciler) getK8sObjectStatus(ctx context.Context, message *resourceMessage,
	clientSets *ClusterClientSets, adminWorkload *v1.Workload) (*jobutils.K8sObjectStatus, error) {
	if message.action == ResourceDel {
		return &jobutils.K8sObjectStatus{
			Phase:   string(v1.K8sDeleted),
			Message: fmt.Sprintf("%s %s is deleted", message.gvk.Kind, message.name),
		}, nil
	}
	k8sObject, err := jobutils.GetObject(ctx, clientSets.ClientFactory(), message.name, message.namespace, message.gvk)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Infof("k8s object not found, treated as deleted: %s %s/%s, workload: %s, original action: %s",
				message.gvk.Kind, message.namespace, message.name, adminWorkload.Name, message.action)
			message.action = ResourceDel
			return &jobutils.K8sObjectStatus{
				Phase:   string(v1.K8sDeleted),
				Message: fmt.Sprintf("%s %s is not found", message.gvk.Kind, message.name),
			}, nil
		}
		klog.ErrorS(err, "failed to get k8s object", "name", message.name, "namespace", message.namespace)
		return nil, err
	}

	var rt *v1.ResourceTemplate
	if commonworkload.IsTorchFT(adminWorkload) || commonworkload.IsMonarchJob(adminWorkload) ||
		commonworkload.IsAtom(adminWorkload) || commonworkload.IsSGLangRouter(adminWorkload) {
		// For TorchFT or MonarchJob workloads, the GVK of the K8s object is not the workload GVK, but we can retrieve it via the object's own GVK.
		rt, err = commonworkload.GetResourceTemplateByGVK(ctx, r.Client, message.gvk)
	} else {
		// For other workloads, the resource template is associated with the workload GVK
		rt, err = commonworkload.GetResourceTemplate(ctx, r.Client, adminWorkload)
	}

	if err != nil {
		klog.ErrorS(err, "failed to get resource template", "workload", adminWorkload.Name, "kind", message.gvk.Kind)
		return nil, err
	}
	status, err := jobutils.GetK8sObjectStatus(k8sObject, rt)
	if err != nil {
		klog.ErrorS(err, "failed to get phase", "name", message.name, "namespace", message.namespace)
		if commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
			return status, &cicdStatusExtractionError{err}
		}
		return nil, commonerrors.NewInternalError(err.Error())
	}
	if status == nil {
		return nil, nil
	}

	// Obtain detailed failure information from the Pod upon failure
	if status.Phase == string(v1.K8sFailed) {
		if failedPodInfo := getFailedPodInfo(adminWorkload); failedPodInfo != "" {
			status.Message += ", details: " + failedPodInfo
		}
	}
	return status, nil
}

// waitAllPodsDeleted checks if all pods associated with a workload have been deleted.
func (r *SyncerReconciler) waitAllPodsDeleted(ctx context.Context,
	message *resourceMessage, clientSets *ClusterClientSets) (bool, error) {
	labelSelector := metav1.LabelSelector{
		MatchLabels: map[string]string{v1.K8sObjectIdLabel: message.name},
	}
	listOptions := metav1.ListOptions{
		LabelSelector: metav1.FormatLabelSelector(&labelSelector),
	}
	// klog.Infof("wait for all pods to be deleted, workload: %s, match labels: %v", message.workloadId, labelSelector.MatchLabels)
	podList, err := clientSets.dataClientFactory.ClientSet().CoreV1().Pods(message.namespace).List(ctx, listOptions)
	if err != nil {
		klog.ErrorS(err, "failed to list pods", "workload", message.workloadId, "namespace", message.namespace)
		return false, err
	}
	if len(podList.Items) == 0 {
		klog.Infof("all pods are deleted, workload: %s", message.workloadId)
		return true, nil
	}
	return false, nil
}

// waitJobDeleted wait all objects(not pods) associated with a workload have been deleted.
// Note: TorchFT workloads consist of multiple objects (groups), while other workloads have a single object.
// For TorchFT: wait until ALL objects in the group are deleted
// For other workloads: single job deletion is enough
func (r *SyncerReconciler) waitJobDeleted(ctx context.Context,
	adminWorkload *v1.Workload, message *resourceMessage, clientSets *ClusterClientSets) (bool, error) {
	unstructuredObjs, err := r.getObjectsByWorkload(ctx, adminWorkload, message, clientSets)
	if err != nil {
		return false, err
	}
	if len(unstructuredObjs) == 0 {
		return true, nil
	}

	for _, obj := range unstructuredObjs {
		// klog.Infof("wait for object(%s/%s) to be deleted, workload: %s", obj.GetNamespace(), obj.GetName(), message.workloadId)
		if ts := obj.GetDeletionTimestamp(); ts != nil && !ts.IsZero() &&
			time.Since(ts.Time) >= time.Duration(ForceDeleteDelaySeconds)*time.Second {
			patchObj := map[string]any{
				"metadata": map[string]any{
					"finalizers": []string{},
				},
			}
			p := jsonutils.MarshalSilently(patchObj)
			if patchErr := jobutils.PatchObject(ctx, clientSets.ClientFactory(), &obj, p); patchErr != nil {
				if !apierrors.IsNotFound(patchErr) {
					return false, patchErr
				}
			}
		}
	}
	return false, nil
}

// getObjectsByWorkload retrieves all Kubernetes objects associated with a workload.
// For TorchFT workloads: returns all objects belonging to the workload since TorchFT consists of multiple objects (groups)
// For other workloads: returns the single primary object identified by the message details
func (r *SyncerReconciler) getObjectsByWorkload(ctx context.Context,
	adminWorkload *v1.Workload, message *resourceMessage, clientSets *ClusterClientSets) ([]unstructured.Unstructured, error) {
	var unstructuredObjs []unstructured.Unstructured
	if commonworkload.IsTorchFT(adminWorkload) {
		var err error
		unstructuredObjs, err = jobutils.ListObjectsByWorkload(ctx, r.Client, clientSets.ClientFactory(), adminWorkload)
		if err != nil {
			klog.ErrorS(err, "failed to list objects by workload", "workload", adminWorkload.Name)
			return nil, err
		}
	} else {
		obj, err := jobutils.GetObject(ctx, clientSets.ClientFactory(), message.name, message.namespace, message.gvk)
		if err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		unstructuredObjs = append(unstructuredObjs, *obj)
	}
	return unstructuredObjs, nil
}

// shouldReSchedule determines if a workload needs to be rescheduled.
// Returns true when:
// 1. The workload is not in an end state but the associated Kubernetes object has been deleted (ResourceDel action)
// 2. The workload has been preempted and all associated objects no longer exist
func (r *SyncerReconciler) shouldReSchedule(ctx context.Context,
	adminWorkload *v1.Workload, message *resourceMessage, clientSets *ClusterClientSets) (bool, error) {
	if adminWorkload.IsEnd() {
		return false, nil
	}
	if message.action == ResourceDel {
		klog.Infof("workload %s should reschedule: k8s object %s/%s deleted (ResourceDel), phase: %s, dispatchCnt: %d",
			adminWorkload.Name, message.gvk.Kind, message.name, adminWorkload.Status.Phase, message.dispatchCount)
		return true, nil
	}
	// The additional IsWorkloadPreempted check prevents issues when the service restarts during
	// the preemption process, which could cause message loss and prevent proper cleanup/re-scheduling
	if v1.IsWorkloadPreempted(adminWorkload) && !v1.IsWorkloadDisableFailover(adminWorkload) {
		unstructuredObjs, err := r.getObjectsByWorkload(ctx, adminWorkload, message, clientSets)
		if err != nil {
			return false, err
		}
		if len(unstructuredObjs) == 0 {
			return true, nil
		}
	}
	return false, nil
}

// updateAdminWorkloadByJob updates the admin workload status based on job message.
// retrieve the status of the Kubernetes object associated with the workload
// and update workload phase and condition.
func (r *SyncerReconciler) updateAdminWorkloadByJob(ctx context.Context, clientSets *ClusterClientSets,
	originalWorkload *v1.Workload, message *resourceMessage) (*v1.Workload, error) {
	if originalWorkload.IsEnd() {
		return originalWorkload, nil
	}
	var status *jobutils.K8sObjectStatus
	var statusErr error
	if commonworkload.IsAtom(originalWorkload) || commonworkload.IsSGLangRouter(originalWorkload) {
		status, statusErr = r.aggregateAtomStatus(ctx, clientSets, originalWorkload)
	} else {
		status, statusErr = r.getK8sObjectStatus(ctx, message, clientSets, originalWorkload)
	}
	if status == nil {
		return originalWorkload, statusErr
	}
	adminWorkload := originalWorkload.DeepCopy()
	dispatchCount := v1.GetWorkloadDispatchCnt(adminWorkload)
	if commonworkload.IsCICDScalingRunnerSet(adminWorkload) && status.RunnerScaleSetId != "" {
		adminWorkload.Status.RunnerScaleSetId = status.RunnerScaleSetId
		if adminWorkload.Status.StartTime == nil {
			adminWorkload.Status.StartTime = &metav1.Time{Time: time.Now().UTC()}
		}
	}
	// The k8s status as the object reported it, when a disruption rewrote it.
	reportedStatus := ""
	// Whether the object's success is left unapplied, to be read again.
	pending := false
	phaseMessage := message
	if statusErr == nil && status.Phase == string(v1.K8sDeleted) {
		if reported, ok := r.waitingSuccess(adminWorkload, dispatchCount, message.uid); ok {
			klog.V(2).Infof("workload %s: k8s object %s was deleted while its success waited to be judged; "+
				"judging that success", adminWorkload.Name, message.name)
			status = reported
		}
	}
	if statusErr == nil && status.Phase == string(v1.K8sSucceeded) {
		pod, disruption, known := r.disruptedSuccess(ctx, clientSets, adminWorkload)
		switch {
		case known:
		case r.awaitSuccessVerdict(adminWorkload, dispatchCount, message.uid, status):
			pending = true
		default:
			klog.Infof("workload %s: k8s object reports success, and after %s the pod cache and "+
				"records still cannot tell whether its pod was disrupted; the success stands",
				adminWorkload.Name, maxSuccessVerdictWait)
		}
		if disruption != "" {
			// The object reports success only because the disrupted pod's
			// containers exited 0 on SIGTERM; the pod was taken away.
			reportedStatus = string(jsonutils.MarshalSilently(status))
			status.Phase = string(v1.K8sFailed)
			status.Message = disruptedSuccessMessage(pod, disruption, status.Message)
			if failedPodInfo := getFailedPodInfo(adminWorkload); failedPodInfo != "" {
				status.Message += ", details: " + failedPodInfo
			}
			// A success ends the workload whatever dispatch its event carries,
			// and the failure it becomes must too once failover will not act:
			// failover counts the workload's dispatches, so the retry limit is
			// judged on the same count. A late event of an earlier dispatch
			// would otherwise leave the workload past its limit and not ended.
			if message.dispatchCount < dispatchCount {
				current := *message
				current.dispatchCount = dispatchCount
				phaseMessage = &current
			}
		}
	}
	if !pending {
		r.successVerdictWaits.Delete(adminWorkload.Name)
	}
	if statusErr == nil && status.Phase != "" && !pending {
		if status.Phase == string(v1.K8sFailed) && strings.TrimSpace(status.Message) == "" {
			status.Message = commonworkload.GetWorkloadFailureMessage(adminWorkload.Status.Conditions, dispatchCount)
		}
		r.updateAdminWorkloadPhase(adminWorkload, status, phaseMessage)
		if !commonworkload.IsTorchFT(adminWorkload) ||
			adminWorkload.Status.Phase != originalWorkload.Status.Phase || isTorchFTGroupFailed(adminWorkload) {
			cond := jobutils.NewCondition(status.Phase, status.Message,
				commonworkload.GenerateDispatchReason(max(1, dispatchCount)))
			updateWorkloadCondition(adminWorkload, cond)
		}
	}
	if adminWorkload.Status.Phase == v1.WorkloadFailed {
		adminWorkload.Status.Message = commonworkload.GetWorkloadFailureMessage(adminWorkload.Status.Conditions, dispatchCount)
	}
	// The start time is the first time the workload runs. A workload that ends without
	// having run starts and ends at the same time.
	if adminWorkload.Status.StartTime == nil &&
		(adminWorkload.IsRunning() || v1.IsWorkloadPhaseEnded(adminWorkload.Status.Phase)) {
		adminWorkload.Status.StartTime = &metav1.Time{Time: time.Now().UTC()}
	}
	if adminWorkload.Status.Phase == v1.WorkloadRunning {
		// Admission failures from an earlier attempt must not stay on a running workload.
		adminWorkload.Status.Conditions = dropConditionType(adminWorkload.Status.Conditions, string(v1.AdminFailed))
		adminWorkload.Status.EndTime = nil
	}
	if adminWorkload.IsEnd() && adminWorkload.Status.EndTime == nil {
		adminWorkload.Status.EndTime = &metav1.Time{Time: time.Now().UTC()}
	}
	if pending {
		statusErr = errSuccessVerdictPending
	}
	if reflect.DeepEqual(adminWorkload.Status, originalWorkload.Status) {
		return originalWorkload, statusErr
	}
	// Only write fields owned by the job status path.
	statusFields := map[string]any{
		"phase":      adminWorkload.Status.Phase,
		"conditions": adminWorkload.Status.Conditions,
	}
	if adminWorkload.Status.RunnerScaleSetId != "" {
		statusFields["runnerScaleSetId"] = adminWorkload.Status.RunnerScaleSetId
	}
	if adminWorkload.Status.Phase == v1.WorkloadFailed {
		statusFields["message"] = adminWorkload.Status.Message
	}
	// A merge patch deletes a key sent as null. StartTime only goes from unset to set;
	// EndTime is cleared when a previously failed attempt reaches Running.
	if adminWorkload.Status.StartTime != nil {
		statusFields["startTime"] = adminWorkload.Status.StartTime
	}
	if adminWorkload.Status.Phase == v1.WorkloadRunning {
		statusFields["endTime"] = nil
	} else if adminWorkload.Status.EndTime != nil {
		statusFields["endTime"] = adminWorkload.Status.EndTime
	}
	if adminWorkload.Status.TorchFTPhase != nil {
		statusFields["torchFTPhase"] = adminWorkload.Status.TorchFTPhase
	}
	if err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, adminWorkload, statusFields); err != nil {
		klog.ErrorS(err, "failed to update admin workload status", "name", adminWorkload.Name)
		return nil, err
	}
	note := ""
	if reportedStatus != "" {
		note = ", k8s.status as reported: " + reportedStatus
	} else if pending {
		note = ", not applied until it is known whether a disruption caused the success"
	}
	klog.Infof("update workload status, name: %s, phase: %s, dispatchCount: %d, k8s.status: %s%s",
		adminWorkload.Name, adminWorkload.Status.Phase, message.dispatchCount, jsonutils.MarshalSilently(status), note)
	if adminWorkload.Status.Phase == v1.WorkloadFailed && originalWorkload.Status.Phase != v1.WorkloadFailed {
		r.enqueueCICDFailureEnrichment(adminWorkload)
	}
	return adminWorkload, statusErr
}

type cicdStatusExtractionError struct {
	error
}

// aggregateAtomStatus folds the router, prefill and decode Deployments into one phase.
// The workload is Running only after every role Deployment is Available.
func (r *SyncerReconciler) aggregateAtomStatus(ctx context.Context, clientSets *ClusterClientSets,
	adminWorkload *v1.Workload) (*jobutils.K8sObjectStatus, error) {
	gvk := commonworkload.AtomDeploymentGVK()
	rt, err := commonworkload.GetResourceTemplateByGVK(ctx, r.Client, gvk)
	if err != nil {
		return nil, err
	}
	objs, err := jobutils.ListObject(ctx, clientSets.ClientFactory(),
		v1.WorkloadIdLabel+"="+adminWorkload.Name, adminWorkload.Spec.Workspace, gvk)
	if err != nil {
		return nil, err
	}
	phases := map[string]string{}
	for i := range objs {
		role := atomRoleFromObjectName(adminWorkload.Name, objs[i].GetName())
		if role == "" {
			continue
		}
		st, err := jobutils.GetK8sObjectStatus(&objs[i], rt)
		if err != nil {
			return nil, err
		}
		if st != nil {
			phases[role] = st.Phase
		}
	}
	kind := "atom"
	if commonworkload.IsSGLangRouter(adminWorkload) {
		kind = "sglang"
	}
	return combineAtomRoleStatus(phases, kind), nil
}

// atomRoleFromObjectName maps a derived Deployment name back to its Atom role.
func atomRoleFromObjectName(rootName, objectName string) string {
	switch objectName {
	case commonworkload.AtomRoleObjectName(rootName, common.AtomRoleRouter):
		return common.AtomRoleRouter
	case commonworkload.AtomRoleObjectName(rootName, common.AtomRolePrefill):
		return common.AtomRolePrefill
	case commonworkload.AtomRoleObjectName(rootName, common.AtomRoleDecode):
		return common.AtomRoleDecode
	default:
		return ""
	}
}

// combineAtomRoleStatus returns Running only when router, prefill and decode are all running.
// kind names the workload type in the message, e.g. "atom" or "sglang".
func combineAtomRoleStatus(phases map[string]string, kind string) *jobutils.K8sObjectStatus {
	roles := []string{common.AtomRoleRouter, common.AtomRolePrefill, common.AtomRoleDecode}
	updating := false
	var waiting []string
	for _, role := range roles {
		switch phases[role] {
		case string(v1.K8sRunning):
		case string(v1.K8sUpdating):
			updating = true
			waiting = append(waiting, role)
		default:
			waiting = append(waiting, role)
		}
	}
	if len(waiting) == 0 {
		return &jobutils.K8sObjectStatus{
			Phase:   string(v1.K8sRunning),
			Message: kind + " router, prefill and decode are ready",
		}
	}
	if updating {
		return &jobutils.K8sObjectStatus{
			Phase:   string(v1.K8sUpdating),
			Message: kind + " deployment is updating: " + strings.Join(waiting, ","),
		}
	}
	return &jobutils.K8sObjectStatus{
		Phase:   string(v1.K8sNotReady),
		Message: kind + " deployment is not ready: " + strings.Join(waiting, ","),
	}
}

// updateAdminWorkloadPhase updates the workload phase based on k8s object status.
// It was previously determined that the workload has not reached a terminal state.
func (r *SyncerReconciler) updateAdminWorkloadPhase(adminWorkload *v1.Workload,
	status *jobutils.K8sObjectStatus, message *resourceMessage) {
	oldPhase := adminWorkload.Status.Phase
	defer func() {
		if adminWorkload.Status.Phase != oldPhase {
			jmmetrics.WorkloadPhaseTotal.WithLabelValues(string(adminWorkload.Status.Phase)).Inc()
		}
	}()
	phase := v1.WorkloadConditionType(status.Phase)
	switch phase {
	case v1.K8sPending:
		adminWorkload.Status.Phase = v1.WorkloadPending
	case v1.K8sSucceeded:
		if !commonworkload.IsTorchFT(adminWorkload) ||
			handleTorchFTGroupStatus(adminWorkload, message.groupId, v1.WorkloadSucceeded) == v1.WorkloadSucceeded {
			adminWorkload.Status.Phase = v1.WorkloadSucceeded
		}
	case v1.K8sNotReady:
		adminWorkload.Status.Phase = v1.WorkloadNotReady
	case v1.K8sFailed:
		if commonworkload.IsTorchFT(adminWorkload) {
			if handleTorchFTGroupStatus(adminWorkload, message.groupId, v1.WorkloadFailed) != v1.WorkloadFailed {
				break
			}
		}
		if shouldTerminateWorkload(adminWorkload, status, eventDispatchCount(adminWorkload, message)) {
			klog.Infof("workload %s phase -> Failed (k8s failed, kind: %s, dispatchCnt: %d, message: %s)",
				adminWorkload.Name, adminWorkload.SpecKind(), eventDispatchCount(adminWorkload, message), status.Message)
			adminWorkload.Status.Phase = v1.WorkloadFailed
		}
	case v1.K8sDeleted:
		if commonworkload.IsTorchFT(adminWorkload) {
			if handleTorchFTGroupStatus(adminWorkload, message.groupId, v1.WorkloadStopped) != v1.WorkloadStopped {
				break
			}
		}
		if shouldTerminateWorkload(adminWorkload, status, eventDispatchCount(adminWorkload, message)) {
			if commonworkload.IsCICDEphemeralRunner(adminWorkload) {
				// Currently, when an EphemeralRunner successfully completes,
				// it does not set a success status but is instead deleted directly.
				// refer: actions-runner-controller/ephemeralrunner_controller.go: 374-381
				adminWorkload.Status.Phase = v1.WorkloadSucceeded
			} else {
				klog.Infof("workload %s phase -> Stopped (k8s object %s deleted, kind: %s, dispatchCnt: %d)",
					adminWorkload.Name, message.name, adminWorkload.SpecKind(), message.dispatchCount)
				adminWorkload.Status.Phase = v1.WorkloadStopped
			}
		} else if commonworkload.IsApplication(adminWorkload) {
			adminWorkload.Status.Phase = v1.WorkloadNotReady
		}
	case v1.K8sRunning:
		if !commonworkload.IsTorchFT(adminWorkload) ||
			handleTorchFTGroupStatus(adminWorkload, message.groupId, v1.WorkloadRunning) == v1.WorkloadRunning {
			adminWorkload.Status.Phase = v1.WorkloadRunning
		}
	case v1.K8sUpdating:
		// only for deployment/statefulSet
		adminWorkload.Status.Phase = v1.WorkloadUpdating
	case v1.AdminStopped:
		// available for Rayjob
		adminWorkload.Status.Phase = v1.WorkloadStopped
	}
}

// reSchedule handles workload rescheduling by resetting status and annotations.
// Clears workload state and marks for rescheduling.
func (r *SyncerReconciler) reSchedule(ctx context.Context, workload *v1.Workload, count int) error {
	isStatusChanged := false
	if len(workload.Status.Pods) > 0 {
		workload.Status.Pods = nil
		isStatusChanged = true
	}
	if len(workload.Status.TorchFTPhase) > 0 {
		workload.Status.TorchFTPhase = nil
		isStatusChanged = true
	}
	if workload.Status.Phase != v1.WorkloadPending {
		workload.Status.Phase = v1.WorkloadPending
		reason := commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(workload) + 1)
		cond := jobutils.NewCondition(string(v1.AdminScheduling), "the workload is re-scheduling", reason)
		updateWorkloadCondition(workload, cond)
		isStatusChanged = true
	}
	if len(workload.Status.Nodes) < count {
		workload.Status.Nodes = append(workload.Status.Nodes, []string{})
		isStatusChanged = true
	}
	if len(workload.Status.Ranks) < count {
		workload.Status.Ranks = append(workload.Status.Ranks, []string{})
		isStatusChanged = true
	}
	if isStatusChanged {
		if err := r.persistWorkloadStatus(ctx, workload); err != nil {
			return err
		}
	}

	if v1.IsWorkloadDispatched(workload) {
		patch := client.MergeFrom(workload.DeepCopy())
		v1.RemoveAnnotation(workload, v1.WorkloadScheduledAnnotation)
		v1.RemoveAnnotation(workload, v1.WorkloadDispatchedAnnotation)
		v1.SetAnnotation(workload, v1.WorkloadReScheduledAnnotation, "")
		if err := r.Patch(ctx, workload, patch); err != nil {
			return err
		}
	}
	klog.Infof("reSchedule workload, name: %s, dispatchCount: %d", workload.Name, count)
	jmmetrics.WorkloadRescheduleTotal.Inc()
	return nil
}

// dropConditionType removes every condition whose Type matches typeName.
func dropConditionType(conditions []metav1.Condition, typeName string) []metav1.Condition {
	if len(conditions) == 0 {
		return conditions
	}
	kept := make([]metav1.Condition, 0, len(conditions))
	for i := range conditions {
		if conditions[i].Type == typeName {
			continue
		}
		kept = append(kept, conditions[i])
	}
	return kept
}

// updateWorkloadCondition updates workload conditions based on resource status.
// For all workload types, it searches the full condition list by Type+Reason
// to prevent duplicate conditions from being appended.
func updateWorkloadCondition(adminWorkload *v1.Workload, newCondition *metav1.Condition) {
	currentCondition := jobutils.FindCondition(adminWorkload, newCondition)
	if currentCondition != nil {
		if currentCondition.Status != newCondition.Status ||
			currentCondition.Message != newCondition.Message {
			*currentCondition = *newCondition
		}
		return
	}
	adminWorkload.Status.Conditions = append(adminWorkload.Status.Conditions, *newCondition)
	if commonworkload.IsApplication(adminWorkload) {
		maxReserved := MaxConditionHistory
		if l := len(adminWorkload.Status.Conditions); l > maxReserved {
			begin := l - maxReserved
			conditions := make([]metav1.Condition, 0, maxReserved)
			for i := begin; i < l; i++ {
				conditions = append(conditions, adminWorkload.Status.Conditions[i])
			}
			adminWorkload.Status.Conditions = conditions
		}
	}
}

// eventDispatchCount returns the dispatch count carried by an event when the
// object is labeled, and the workload's current count otherwise. Unlabeled
// mesh/sibling objects default to 0 on the message and must not look like
// dispatch 1.
func eventDispatchCount(w *v1.Workload, message *resourceMessage) int {
	if message != nil && message.dispatchCount > 0 {
		return message.dispatchCount
	}
	return v1.GetWorkloadDispatchCnt(w)
}

// shouldTerminateWorkload determines if a workload has reached its end state.
// Considers retry limits and failover settings.
func shouldTerminateWorkload(adminWorkload *v1.Workload, status *jobutils.K8sObjectStatus, count int) bool {
	if commonworkload.IsApplication(adminWorkload) || v1.IsWorkloadPreempted(adminWorkload) {
		return false
	}
	switch v1.WorkloadConditionType(status.Phase) {
	case v1.K8sSucceeded:
		return true
	case v1.K8sFailed, v1.K8sDeleted:
		if shouldWorkloadStopRetry(adminWorkload, count) {
			return true
		}
	}
	return false
}

// shouldWorkloadStopRetry determines if a workload should stop retrying based on its retry limit.
func shouldWorkloadStopRetry(adminWorkload *v1.Workload, count int) bool {
	if v1.IsWorkloadDisableFailover(adminWorkload) {
		return true
	}
	// Continue retrying until the max retry limit is reached
	if adminWorkload.Spec.MaxRetry <= 0 || count > adminWorkload.Spec.MaxRetry {
		return true
	}
	return false
}

// handleTorchFTGroupStatus handles status updates for TorchFT workload groups.
// groupId: 0 lighthouse and [1,totalGroups] workers.
// For failure status: available worker groups < minGroup. lighthouse status is temporarily not considered.
// For succeed status: all workers and lighthouse are succeed.
// For other status: returns status only when ALL groups have the same status.
// otherwise: returns empty string.
func handleTorchFTGroupStatus(adminWorkload *v1.Workload, groupIdStr string, phase v1.WorkloadPhase) v1.WorkloadPhase {
	// Get total group count
	totalGroups, err := commonworkload.GetReplicaCount(adminWorkload, common.ReplicaCount)
	if err != nil || totalGroups <= 0 {
		// If we can't get total groups, treat as single group
		return phase
	}
	groupId, err := strconv.Atoi(groupIdStr)
	if err != nil {
		// If we can't get group id, treat as single group
		return phase
	}
	// TorchFT job indices are 1 to totalGroups, index > totalGroups is invalid
	if groupId > totalGroups {
		return ""
	}

	minGroups, err := commonworkload.GetReplicaCount(adminWorkload, common.MinReplicaCount)
	if err != nil || minGroups <= 0 {
		// If we can't get total groups, treat as single group
		return phase
	}

	// Initialize TorchFTPhase map if nil
	if adminWorkload.Status.TorchFTPhase == nil {
		adminWorkload.Status.TorchFTPhase = make(map[string]v1.WorkloadPhase)
	}

	// Update current group phase
	adminWorkload.Status.TorchFTPhase[groupIdStr] = phase

	// Special handling for WorkloadFailed: only fail if remaining groups < minGroups
	if phase == v1.WorkloadFailed {
		if isTorchFTGroupFailed(adminWorkload) {
			return v1.WorkloadFailed
		}
		return ""
	}

	// Check if all groups have the same phase
	if len(adminWorkload.Status.TorchFTPhase) > totalGroups {
		allSamePhase := true
		beginId := 0
		if phase == v1.WorkloadSucceeded {
			beginId = 1
		}
		for i := beginId; i <= totalGroups; i++ {
			p := adminWorkload.Status.TorchFTPhase[strconv.Itoa(i)]
			if p != phase {
				allSamePhase = false
				break
			}
		}
		if allSamePhase {
			return phase
		}
	}

	// Not all groups have the same phase yet
	return ""
}

// isTorchFTGroupFailed checks if the TorchFT workload should be considered as failed
// if the number of remaining available worker groups falls below the minimum required groups
func isTorchFTGroupFailed(adminWorkload *v1.Workload) bool {
	totalGroups, _ := commonworkload.GetReplicaCount(adminWorkload, common.ReplicaCount)
	minGroups, _ := commonworkload.GetReplicaCount(adminWorkload, common.MinReplicaCount)

	failedCount := 0
	for i := 1; i <= totalGroups; i++ {
		p := adminWorkload.Status.TorchFTPhase[strconv.Itoa(i)]
		if p == v1.WorkloadFailed || p == v1.WorkloadStopped {
			failedCount++
		}
	}
	// Remaining groups = totalGroups - failedCount
	// If remaining < minGroups, the workload should fail
	if totalGroups-failedCount < minGroups {
		return true
	}
	return false
}

// getFailedPodInfo extracts information about failed pods for error reporting.
// Collects details about up to 3 failed pods.
func getFailedPodInfo(workload *v1.Workload) string {
	type FailedPodInfo struct {
		Pod       string       `json:"pod"`
		Node      string       `json:"node"`
		Message   string       `json:"message,omitempty"`
		Container v1.Container `json:"container"`
	}
	var result []FailedPodInfo
	i := 0
	for _, pod := range workload.Status.Pods {
		if pod.Phase != corev1.PodFailed {
			continue
		}
		info := FailedPodInfo{
			Pod:     pod.PodId,
			Node:    pod.AdminNodeName,
			Message: pod.FailedMessage,
		}
		for _, c := range pod.Containers {
			if c.ExitCode == int32(0) {
				continue
			}
			info.Container = c
			break
		}
		result = append(result, info)
		i++
		if i >= MaxFailedPodsToShow {
			break
		}
	}
	if len(result) == 0 {
		return ""
	}
	return string(jsonutils.MarshalSilently(result))
}
