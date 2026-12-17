/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"

	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

const (
	ExternalWaitingScaleUpReason      = commonworkload.ExternalWaitingScaleUpReason
	ExternalWaitingPRAcceptReason     = commonworkload.ExternalWaitingPRAcceptReason
	ExternalWaitingPRReason           = commonworkload.ExternalWaitingPRReason
	ExternalCapacityUnavailableReason = commonworkload.ExternalCapacityUnavailableReason
	ExternalPRFailedReason            = commonworkload.ExternalPRFailedReason
	ExternalPRExpiredReason           = commonworkload.ExternalPRExpiredReason
)

var (
	podTemplateGVR = schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "podtemplates",
	}
	provisioningRequestGVR = schema.GroupVersionResource{
		Group: "autoscaling.x-k8s.io", Version: "v1", Resource: "provisioningrequests",
	}
)

// admitExternalViaScheduler admits an external workload on the kube-scheduler path.
// Kind and total replica count are not filtered. The dispatcher creates the objects
// immediately, and unschedulable pods trigger scale-up. An RDMA PyTorch gang still
// waits for a ProvisioningRequest before the Job is created (see ensureExternalProvisioning).
func (r *SchedulerReconciler) admitExternalViaScheduler(ctx context.Context,
	workload *v1.Workload, workspace *v1.Workspace) (bool, queueWait, error) {
	state, err := r.ensureExternalSchedulerState(ctx, workload)
	if err != nil {
		return false, queueWait{}, err
	}
	if commonworkload.IsExternalRDMAGang(workload) {
		return r.ensureExternalProvisioning(ctx, workload, workspace, state)
	}
	klog.V(2).InfoS("admitted external workload via kube-scheduler path",
		"workload", workload.Name, "workspace", workspace.Name,
		"generation", state.DispatchGeneration)
	return true, queueWait{}, nil
}

// ensureExternalSchedulerState persists PlacementMode=kube-scheduler and a dispatch
// generation before any Pod or ProvisioningRequest is created. Image digests are left
// to Autopilot VK admission (schedCheckImage); SaFE does not pin them here.
func (r *SchedulerReconciler) ensureExternalSchedulerState(ctx context.Context,
	workload *v1.Workload) (*v1.WorkloadExternalExecution, error) {
	generation := int32(v1.GetWorkloadDispatchCnt(workload) + 1)
	current := workload.Status.ExternalExecution
	if current != nil &&
		current.PlacementMode == v1.ExternalPlacementKubeScheduler &&
		current.DispatchGeneration == generation {
		return current.DeepCopy(), nil
	}
	// Drop bookings from a prior dispatch generation so retries do not leak PRs.
	if current != nil &&
		current.PlacementMode == v1.ExternalPlacementKubeScheduler &&
		current.DispatchGeneration != 0 &&
		current.DispatchGeneration != generation {
		if err := r.deleteExternalProvisioningObjects(ctx, workload); err != nil {
			return nil, err
		}
	}
	state := &v1.WorkloadExternalExecution{
		PlacementMode:      v1.ExternalPlacementKubeScheduler,
		DispatchGeneration: generation,
	}
	change, written, err := r.patchExternalStateStaged(ctx, workload, state,
		func(current, state *v1.WorkloadExternalExecution) (jobutils.ExternalStageChange, bool) {
			// The generation may be stored already, by a pass whose write the cache had not
			// shown yet: writing it again would restart the stage and drop its request.
			if current != nil && current.PlacementMode == v1.ExternalPlacementKubeScheduler &&
				current.DispatchGeneration == generation {
				return jobutils.ExternalStageChange{}, false
			}
			return leaveExternalQueue(workload, current, state), true
		})
	if err != nil {
		return nil, err
	}
	if written {
		jobutils.ObserveExternalStageChange(workload, change)
	}
	return state, nil
}

// leaveExternalQueue sets on state, the bookkeeping of a new dispatch generation, the
// stage the workload enters on leaving the SaFE queue: provisioning for a gang that
// waits for its ProvisioningRequest, otherwise waiting_node, as the dispatcher
// creates its pods next. A new generation starts its stages again, also from a stage of
// the same name left by a redispatch that was admitted before its queue wait was written.
// A first dispatch whose queue wait was not recorded is taken to have waited from its
// creation.
func leaveExternalQueue(workload *v1.Workload, current, state *v1.WorkloadExternalExecution) jobutils.ExternalStageChange {
	jobutils.CopyExternalStage(state, current)
	if state.Stage == "" && v1.GetWorkloadDispatchCnt(workload) == 0 {
		jobutils.AdvanceExternalStage(state, v1.ExternalStageQueued, "", workload.CreationTimestamp.Time, false)
	}
	next := v1.ExternalStageWaitingNode
	if commonworkload.IsExternalRDMAGang(workload) {
		next = v1.ExternalStageProvisioning
	}
	return jobutils.RestartExternalStage(state, next, "", time.Now().UTC())
}

// ensureExternalProvisioning creates PodTemplate + ProvisioningRequest and admits once
// Provisioned=True. Failed is terminal; BookingExpired/CapacityRevoked rebuild a new attempt.
func (r *SchedulerReconciler) ensureExternalProvisioning(ctx context.Context,
	workload *v1.Workload, workspace *v1.Workspace,
	state *v1.WorkloadExternalExecution) (bool, queueWait, error) {
	attempt := state.ProvisioningAttempt
	if attempt < 1 {
		attempt = 1
	}
	prName, nameErr := externalProvisioningRequestName(workload, state.DispatchGeneration, attempt)
	if nameErr != nil {
		return false, queueWait{message: ExternalInvalidReason + " - " + nameErr.Error()}, nil
	}
	ptName := externalPodTemplateName(workload, state.DispatchGeneration, attempt)
	if state.ProvisioningRequest != prName || state.ProvisioningAttempt != attempt {
		updated := state.DeepCopy()
		// The condition of an earlier request still explains the wait, but is not this
		// one's: unmarked, a first outcome equal to it would be taken as already recorded.
		if state.ProvisioningRequest != prName {
			updated.ProvisioningCondition = earlierRequestCondition(state.ProvisioningCondition)
		}
		updated.ProvisioningRequest = prName
		updated.ProvisioningAttempt = attempt
		if err := r.patchExternalState(ctx, workload, updated); err != nil {
			return false, queueWait{}, err
		}
		state = updated
	}

	dyn, err := r.dataPlaneDynamic(workload)
	if err != nil {
		return false, queueWait{}, err
	}
	ns := workspace.Name
	count := externalGangMemberCount(workload)
	template, err := buildGangPodTemplate(workload, ns, ptName, prName)
	if err != nil {
		return false, queueWait{message: ExternalUnsupportedReason}, err
	}
	if err = ensureUnstructured(ctx, dyn, podTemplateGVR, ns, template, workload.Name); err != nil {
		return false, queueWait{}, err
	}
	pr := buildProvisioningRequest(ns, prName, ptName, count, workload.Name, v1.GetUserAccount(workload))
	if err = ensureUnstructured(ctx, dyn, provisioningRequestGVR, ns, pr, workload.Name); err != nil {
		return false, queueWait{}, err
	}

	got, err := dyn.Resource(provisioningRequestGVR).Namespace(ns).Get(ctx, prName, metav1.GetOptions{})
	if err != nil {
		return false, queueWait{}, err
	}
	outcome := interpretProvisioningRequest(got)
	if recordsCondition(outcome.condition, state.ProvisioningCondition) {
		updated := state.DeepCopy()
		updated.ProvisioningCondition = outcome.condition
		change, written, patchErr := r.patchExternalStateStaged(ctx, workload, updated,
			func(current, state *v1.WorkloadExternalExecution) (jobutils.ExternalStageChange, bool) {
				// A pass whose write the cache had not shown yet may have recorded the
				// outcome already; it is counted once.
				if current != nil && current.ProvisioningRequest == prName &&
					current.ProvisioningCondition == outcome.condition {
					return jobutils.ExternalStageChange{}, false
				}
				jobutils.CopyExternalStage(state, current)
				var change jobutils.ExternalStageChange
				switch outcome.action {
				case prAdmit:
					change, _ = jobutils.AdvanceExternalStage(state, v1.ExternalStageWaitingNode, "",
						time.Now().UTC(), false)
				case prWait:
					jobutils.AdvanceExternalStage(state, v1.ExternalStageProvisioning, outcome.waitReason,
						time.Now().UTC(), false)
				}
				return change, true
			})
		switch {
		case patchErr == nil && !written:
			state = updated
		case patchErr == nil:
			state = updated
			// The condition is recorded once per change, so each outcome of a request
			// is counted once.
			jmmetrics.IncExternalProvisioning(v1.GetClusterId(workload), workload.Spec.Workspace, outcome.result)
			jobutils.ObserveExternalStageChange(workload, change)
		case outcome.action == prWait:
			// A wait is not acted on; the next pass records it, and the workload keeps
			// showing why it waits.
			klog.ErrorS(patchErr, "failed to record PR condition", "workload", workload.Name)
		default:
			// The outcome is acted on only once it is recorded: a rebuild carries the
			// condition forward and an admission ends the passes over the request, so an
			// outcome acted on before its write would never be counted.
			klog.ErrorS(patchErr, "failed to record PR condition", "workload", workload.Name)
			return false, queueWait{}, patchErr
		}
	}

	switch outcome.action {
	case prAdmit:
		klog.V(2).InfoS("external gang ProvisioningRequest is Provisioned",
			"workload", workload.Name, "pr", prName)
		return true, queueWait{}, nil
	case prFail:
		return false, queueWait{message: outcome.reason}, nil
	case prRebuild:
		if err = deleteProvisioningObjects(ctx, dyn, ns, prName, ptName); err != nil {
			return false, queueWait{}, err
		}
		updated := state.DeepCopy()
		updated.ProvisioningAttempt = attempt + 1
		updated.ProvisioningRequest = ""
		updated.ProvisioningCondition = earlierRequestCondition(outcome.condition)
		if err = r.patchExternalState(ctx, workload, updated); err != nil {
			return false, queueWait{}, err
		}
		return false, queueWait{message: ExternalPRExpiredReason, reason: jmmetrics.QueueReasonExternalCapacity}, nil
	default:
		reason := ExternalWaitingPRReason
		if outcome.reason != "" {
			reason = outcome.reason
		}
		return false, queueWait{message: reason, reason: jmmetrics.QueueReasonExternalCapacity}, nil
	}
}

// earlierRequestSuffix marks a condition carried from a rebuilt request to the next one. A
// condition read from a request never ends with it.
const earlierRequestSuffix = " (earlier request)"

// earlierRequestCondition returns condition marked as one of an earlier request.
func earlierRequestCondition(condition string) string {
	if condition == "" || strings.HasSuffix(condition, earlierRequestSuffix) {
		return condition
	}
	return condition + earlierRequestSuffix
}

type prAction int

const (
	prWait prAction = iota
	prAdmit
	prFail
	prRebuild
)

type prOutcome struct {
	action    prAction
	reason    string
	condition string
	// result is the value of the result label of safe_external_provisioning_total, empty
	// while the request has no outcome.
	result string
	// waitReason is the reason of a Provisioned condition that is not True.
	waitReason string
}

// interpretProvisioningRequest maps PR conditions to admit / wait / fail / rebuild (R11).
func interpretProvisioningRequest(pr *unstructured.Unstructured) prOutcome {
	if pr == nil {
		return prOutcome{action: prWait, reason: ExternalWaitingPRAcceptReason}
	}
	conditions, _, _ := unstructured.NestedSlice(pr.Object, "status", "conditions")
	var provisioned, failed, bookingExpired, capacityRevoked *metav1.Condition
	var unknown *metav1.Condition
	for i := range conditions {
		c, ok := conditions[i].(map[string]interface{})
		if !ok {
			continue
		}
		cond := mapToCondition(c)
		switch cond.Type {
		case "Provisioned":
			provisioned = &cond
		case "Failed":
			failed = &cond
		case "BookingExpired":
			bookingExpired = &cond
		case "CapacityRevoked":
			capacityRevoked = &cond
		default:
			if unknown == nil && cond.Status == metav1.ConditionTrue {
				copied := cond
				unknown = &copied
			}
		}
	}
	if failed != nil && failed.Status == metav1.ConditionTrue {
		msg := conditionDetail(failed)
		if msg == "" {
			msg = "ProvisioningRequest Failed"
		}
		return prOutcome{
			action:    prFail,
			reason:    ExternalPRFailedReason + " - " + msg,
			condition: formatCondition(failed),
			result:    jmmetrics.ProvisioningFailed,
		}
	}
	if bookingExpired != nil && bookingExpired.Status == metav1.ConditionTrue {
		return prOutcome{action: prRebuild, condition: formatCondition(bookingExpired),
			result: jmmetrics.ProvisioningBookingExpired}
	}
	if capacityRevoked != nil && capacityRevoked.Status == metav1.ConditionTrue {
		return prOutcome{action: prRebuild, condition: formatCondition(capacityRevoked),
			result: jmmetrics.ProvisioningCapacityRevoked}
	}
	if provisioned != nil && provisioned.Status == metav1.ConditionTrue {
		return prOutcome{action: prAdmit, condition: formatCondition(provisioned),
			result: jmmetrics.ProvisioningProvisioned}
	}
	if provisioned != nil {
		detail := conditionDetail(provisioned)
		reason := ExternalWaitingPRReason
		if provisioned.Reason == "CapacityUnavailable" {
			reason = ExternalCapacityUnavailableReason
		}
		if detail != "" {
			reason = reason + " - " + detail
		}
		return prOutcome{action: prWait, reason: reason, condition: formatCondition(provisioned),
			waitReason: strings.TrimSpace(provisioned.Reason)}
	}
	if unknown != nil {
		detail := conditionDetail(unknown)
		reason := ExternalWaitingPRReason
		if detail != "" {
			reason = reason + " - " + detail
		}
		return prOutcome{action: prWait, reason: reason, condition: formatCondition(unknown)}
	}
	return prOutcome{action: prWait, reason: ExternalWaitingPRAcceptReason, condition: prPendingCondition}
}

// prPendingCondition is the condition recorded for a request that reports none yet.
const prPendingCondition = "pending"

// recordsCondition says whether condition, read from the current request, is to be
// recorded over recorded: it differs, and it is not the pending read of a request that
// would replace the outcome carried from a rebuilt one before reporting anything.
func recordsCondition(condition, recorded string) bool {
	if condition == "" || condition == recorded {
		return false
	}
	return condition != prPendingCondition || !strings.HasSuffix(recorded, earlierRequestSuffix)
}

// conditionDetail joins reason and message for UI, omitting empty parts.
func conditionDetail(c *metav1.Condition) string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(strings.Trim(c.Reason+": "+c.Message, ": "))
}

func mapToCondition(c map[string]interface{}) metav1.Condition {
	cond := metav1.Condition{}
	cond.Type, _ = c["type"].(string)
	cond.Reason, _ = c["reason"].(string)
	cond.Message, _ = c["message"].(string)
	if s, _ := c["status"].(string); s != "" {
		cond.Status = metav1.ConditionStatus(s)
	}
	return cond
}

func formatCondition(c *metav1.Condition) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%s=%s/%s", c.Type, c.Status, c.Reason)
}

func (r *SchedulerReconciler) dataPlaneDynamic(workload *v1.Workload) (dynamic.Interface, error) {
	if r.dataPlaneDynamicOverride != nil {
		return r.dataPlaneDynamicOverride, nil
	}
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(workload))
	if err != nil {
		return nil, err
	}
	factory := clientSets.ClientFactory()
	if factory == nil || factory.DynamicClient() == nil {
		return nil, fmt.Errorf("data-plane dynamic client unavailable for cluster %s", v1.GetClusterId(workload))
	}
	return factory.DynamicClient(), nil
}

// deleteExternalProvisioningObjects removes PR and PodTemplate for a kube-scheduler gang.
func (r *SchedulerReconciler) deleteExternalProvisioningObjects(ctx context.Context,
	workload *v1.Workload) error {
	state := workload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return nil
	}
	if state.ProvisioningRequest == "" && state.DispatchGeneration == 0 {
		return nil
	}
	dyn, err := r.dataPlaneDynamic(workload)
	if err != nil {
		return err
	}
	ns := workload.Spec.Workspace
	attempt := state.ProvisioningAttempt
	if attempt < 1 {
		attempt = 1
	}
	prName := state.ProvisioningRequest
	if prName == "" {
		var nameErr error
		prName, nameErr = externalProvisioningRequestName(workload, state.DispatchGeneration, attempt)
		if nameErr != nil {
			// Nothing addressable to delete when the booking key cannot be formed.
			return nil
		}
	}
	ptName := externalPodTemplateName(workload, state.DispatchGeneration, attempt)
	return deleteProvisioningObjects(ctx, dyn, ns, prName, ptName)
}

func deleteProvisioningObjects(ctx context.Context, dyn dynamic.Interface,
	ns, prName, ptName string) error {
	if prName != "" {
		err := dyn.Resource(provisioningRequestGVR).Namespace(ns).Delete(ctx, prName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if ptName != "" {
		err := dyn.Resource(podTemplateGVR).Namespace(ns).Delete(ctx, ptName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func ensureUnstructured(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource,
	ns string, obj *unstructured.Unstructured, ownerWorkload string) error {
	_, err := dyn.Resource(gvr).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	got, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, obj.GetName(), metav1.GetOptions{})
	if err != nil {
		return err
	}
	if owner := got.GetLabels()[v1.WorkloadIdLabel]; owner != "" && owner != ownerWorkload {
		return fmt.Errorf("%s/%s already owned by workload %s", gvr.Resource, obj.GetName(), owner)
	}
	return nil
}

// buildProvisioningRequest returns the ProvisioningRequest of a gang, annotated with the submitter account
// when one is given.
func buildProvisioningRequest(ns, name, templateName string, count int64,
	ownerWorkload, account string) *unstructured.Unstructured {
	pr := &unstructured.Unstructured{}
	pr.SetAPIVersion("autoscaling.x-k8s.io/v1")
	pr.SetKind("ProvisioningRequest")
	pr.SetNamespace(ns)
	pr.SetName(name)
	pr.SetLabels(map[string]string{v1.WorkloadIdLabel: ownerWorkload})
	if account != "" {
		pr.SetAnnotations(map[string]string{v1.UserAccountAnnotation: account})
	}
	_ = unstructured.SetNestedField(pr.Object, v1.ProvisioningRequestClassName,
		"spec", "provisioningClassName")
	podSets := []interface{}{
		map[string]interface{}{
			"count": count,
			"podTemplateRef": map[string]interface{}{
				"name": templateName,
			},
		},
	}
	_ = unstructured.SetNestedSlice(pr.Object, podSets, "spec", "podSets")
	return pr
}

// buildGangPodTemplate returns the booking PodTemplate of a gang, annotated with the submitter account
// on both the PodTemplate and its pod template when the workload has one.
func buildGangPodTemplate(workload *v1.Workload, ns, name, prName string) (*unstructured.Unstructured, error) {
	res, err := maxGangBookingResource(workload)
	if err != nil {
		return nil, err
	}
	resourceList, err := quantity.CvtToResourceList(res.CPU, res.Memory, res.GPU,
		res.GPUName, res.EphemeralStorage, res.RdmaResource, 1)
	if err != nil {
		return nil, err
	}
	requests := map[string]interface{}{}
	for k, v := range resourceList {
		requests[string(k)] = v.String()
	}
	if rdma := commonconfig.GetRdmaName(); rdma != "" && res.RdmaResource != "" {
		requests[rdma] = res.RdmaResource
	}
	image := ""
	if len(workload.Spec.Images) > 0 {
		image = workload.Spec.Images[0]
	}
	bookingValue := ns + "." + prName
	priorityClass := commonworkload.ExternalPriorityClass(
		commonworkload.GeneratePriority(workload.Spec.Priority))

	podSpec := map[string]interface{}{
		"schedulerName":     v1.ExternalSchedulerName,
		"priorityClassName": priorityClass,
		"hostNetwork":       true,
		"dnsPolicy":         string(corev1.DNSClusterFirstWithHostNet),
		"containers": []interface{}{
			map[string]interface{}{
				"name":  "pytorch",
				"image": image,
				"resources": map[string]interface{}{
					"requests": requests,
					"limits":   requests,
				},
			},
		},
		"tolerations": append(externalVKTolerations(),
			map[string]interface{}{
				"key":      v1.ExternalProvisioningRequestTaint,
				"operator": string(corev1.TolerationOpEqual),
				"value":    bookingValue,
				"effect":   string(corev1.TaintEffectNoSchedule),
			},
		),
		// Same workspace + customerLabel affinity the dispatcher applies to real pods.
		"affinity": map[string]interface{}{
			"nodeAffinity": map[string]interface{}{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
					"nodeSelectorTerms": commonworkload.ExternalGangNodeSelectorTerms(workload),
				},
			},
		},
	}
	pt := &unstructured.Unstructured{}
	pt.SetAPIVersion("v1")
	pt.SetKind("PodTemplate")
	pt.SetNamespace(ns)
	pt.SetName(name)
	pt.SetLabels(map[string]string{v1.WorkloadIdLabel: workload.Name})
	_ = unstructured.SetNestedMap(pt.Object, podSpec, "template", "spec")
	podLabels := map[string]string{v1.WorkloadIdLabel: workload.Name}
	// The capacity provider groups the booked nodes by the workload uid, as it groups the real pods.
	if workload.UID != "" {
		podLabels[v1.WorkloadUidLabel] = string(workload.UID)
	}
	_ = unstructured.SetNestedStringMap(pt.Object, podLabels, "template", "metadata", "labels")
	annotations := map[string]string{}
	// The capacity provider runs the gang as the submitter's site account, read from the template.
	if account := v1.GetUserAccount(workload); account != "" {
		annotations[v1.UserAccountAnnotation] = account
	}
	// The capacity provider prefers nodes that live as long as the pods need to run.
	if seconds, ok := commonworkload.DeclaredTimeoutSeconds(workload); ok {
		annotations[v1.WorkloadTimeoutSecondsAnnotation] = strconv.FormatInt(seconds, 10)
	}
	if len(annotations) > 0 {
		pt.SetAnnotations(annotations)
		_ = unstructured.SetNestedStringMap(pt.Object, annotations, "template", "metadata", "annotations")
	}
	return pt, nil
}

func externalVKTolerations() []interface{} {
	out := make([]interface{}, 0, len(v1.ExternalVirtualKubeletTaintKeys()))
	for _, key := range v1.ExternalVirtualKubeletTaintKeys() {
		out = append(out, map[string]interface{}{
			"key":      key,
			"operator": string(corev1.TolerationOpExists),
			"effect":   string(corev1.TaintEffectNoSchedule),
		})
	}
	return out
}

// maxGangBookingResource takes the per-field max across roles so the PR reserves
// enough capacity when workers are larger than the master.
func maxGangBookingResource(workload *v1.Workload) (*v1.WorkloadResource, error) {
	if workload == nil || len(workload.Spec.Resources) == 0 {
		return nil, fmt.Errorf("workload has no resources")
	}
	out := workload.Spec.Resources[0]
	for i := 1; i < len(workload.Spec.Resources); i++ {
		r := workload.Spec.Resources[i]
		out.CPU = maxQuantityString(out.CPU, r.CPU)
		out.Memory = maxQuantityString(out.Memory, r.Memory)
		out.GPU = maxQuantityString(out.GPU, r.GPU)
		out.EphemeralStorage = maxQuantityString(out.EphemeralStorage, r.EphemeralStorage)
		out.RdmaResource = maxQuantityString(out.RdmaResource, r.RdmaResource)
		if out.GPUName == "" {
			out.GPUName = r.GPUName
		}
	}
	return &out, nil
}

func maxQuantityString(a, b string) string {
	if strings.TrimSpace(a) == "" {
		return b
	}
	if strings.TrimSpace(b) == "" {
		return a
	}
	qa, errA := resource.ParseQuantity(a)
	qb, errB := resource.ParseQuantity(b)
	if errA != nil {
		return b
	}
	if errB != nil {
		return a
	}
	if qa.Cmp(qb) >= 0 {
		return a
	}
	return b
}

func externalGangMemberCount(workload *v1.Workload) int64 {
	if !commonworkload.IsExternalRDMAGang(workload) {
		return 1
	}
	return int64(1 + workload.Spec.Resources[1].Replica)
}

func externalProvisioningRequestName(workload *v1.Workload, generation, attempt int32) (string, error) {
	base := fmt.Sprintf("pr-%s-%d-%d", externalObjectKey(workload), generation, attempt)
	ns := ""
	if workload != nil {
		ns = workload.Spec.Workspace
	}
	// Autopilot ledger.BookingKey is namespace+"."+prName and refuses values over 63.
	return v1.FitExternalBookingName(ns, base)
}

func externalPodTemplateName(workload *v1.Workload, generation, attempt int32) string {
	return fmt.Sprintf("pt-%s-%d-%d", externalObjectKey(workload), generation, attempt)
}

// externalObjectKey hashes UID+name so PR/PodTemplate names stay unique under DNS-1123.
func externalObjectKey(workload *v1.Workload) string {
	raw := string(workload.UID)
	if raw == "" {
		raw = workload.Name
	} else {
		raw = raw + "/" + workload.Name
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}
