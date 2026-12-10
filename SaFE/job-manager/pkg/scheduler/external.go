/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// Waiting reasons surfaced for workloads in an external workspace.
const (
	ExternalCapacityReason      = commonworkload.ExternalCapacityReason
	ExternalProfileReason       = commonworkload.ExternalProfileReason
	ExternalConstraintReason    = commonworkload.ExternalConstraintReason
	ExternalUnsupportedReason   = commonworkload.ExternalUnsupportedReason
	ExternalInvalidReason       = commonworkload.ExternalInvalidReason
	ExternalBudgetMissingReason = commonworkload.ExternalBudgetMissingReason
	ExternalUnavailableReason   = commonworkload.ExternalUnavailableReason
	ExternalRateLimitedReason   = commonworkload.ExternalRateLimitedReason
	ExternalAuthReason          = commonworkload.ExternalAuthReason
)

// externalReleaseRetry paces a retry while kube-scheduler ProvisioningRequest
// objects are still being deleted.
const externalReleaseRetry = 15 * time.Second

// externalExchangeRetry re-stages the workspace schedule after a failed
// kube-scheduler admit that carried no Retry-After (for example a stale status patch).
const externalExchangeRetry = 10 * time.Second

// externalWaitRetry re-stages the workspace schedule while a workload waits
// on quota or ProvisioningRequest status.
const externalWaitRetry = 30 * time.Second

// isTerminalExternalReason reports whether an admission reason rules the workload
// out for good. Terminal reasons may carry a detail after the prefix.
func isTerminalExternalReason(reason string) bool {
	for _, prefix := range []string{
		ExternalUnsupportedReason, ExternalConstraintReason, ExternalInvalidReason,
		ExternalBudgetMissingReason, ExternalPRFailedReason,
	} {
		if strings.HasPrefix(reason, prefix) {
			return true
		}
	}
	return false
}

// holdsExternalBudgetWhileWaiting reports waits that already consume budget for this
// schedule pass (open ProvisioningRequest or scale-up).
func holdsExternalBudgetWhileWaiting(reason string) bool {
	for _, prefix := range []string{
		ExternalWaitingScaleUpReason,
		ExternalWaitingPRAcceptReason,
		ExternalWaitingPRReason,
		ExternalCapacityUnavailableReason,
		ExternalPRExpiredReason,
		ExternalCapacityReason,
	} {
		if strings.HasPrefix(reason, prefix) {
			return true
		}
	}
	return false
}

// externalStatePatchAttempts covers create-time races where another writer bumps
// resourceVersion between the cached read and the JSON-patch test.
const externalStatePatchAttempts = 5

// isExternalReclaiming reports whether a finished workload still holds a
// ProvisioningRequest booking that must count against workspace quota until deleted.
func isExternalReclaiming(workload *v1.Workload) bool {
	if workload == nil || workload.Status.ExternalExecution == nil {
		return false
	}
	state := workload.Status.ExternalExecution
	return state.PlacementMode == v1.ExternalPlacementKubeScheduler &&
		state.ProvisioningRequest != ""
}

// releaseBeforeDelete used to wait for an HTTP claim release. Kube-scheduler
// objects are deleted separately; this always allows the finalizer to proceed.
func (r *SchedulerReconciler) releaseBeforeDelete(ctx context.Context, workload *v1.Workload) (bool, error) {
	return false, nil
}

// reconcileExternalRelease deletes ProvisioningRequest/PodTemplate once a workload
// has ended or is being deleted so bookings do not linger after the job finishes.
func (r *SchedulerReconciler) reconcileExternalRelease(ctx context.Context,
	workload *v1.Workload) (bool, error) {
	if workload == nil || workload.Status.ExternalExecution == nil {
		return false, nil
	}
	if !workload.IsEnd() && workload.DeletionTimestamp.IsZero() {
		return false, nil
	}
	state := workload.Status.ExternalExecution
	if state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return false, nil
	}
	// Single-pod workloads never create a ProvisioningRequest. Only clear
	// DispatchGeneration so ended work does not DELETE a synthetic name forever.
	if state.ProvisioningRequest == "" {
		if state.DispatchGeneration == 0 {
			return false, nil
		}
		updated := state.DeepCopy()
		updated.DispatchGeneration = 0
		if err := r.patchExternalState(ctx, workload, updated); err != nil {
			klog.ErrorS(err, "failed to clear dispatch generation after release",
				"workload", workload.Name)
			return true, nil
		}
		return false, nil
	}
	if err := r.deleteExternalProvisioningObjects(ctx, workload); err != nil {
		// Return (true, nil) so the caller requeues after externalReleaseRetry instead
		// of treating the error as an immediate reconcile failure that skips pacing.
		klog.ErrorS(err, "failed to delete external provisioning objects",
			"workload", workload.Name)
		return true, nil
	}
	updated := state.DeepCopy()
	updated.ProvisioningRequest = ""
	updated.ProvisioningAttempt = 0
	updated.ProvisioningCondition = ""
	// Clear DispatchGeneration so an ended workload becomes a no-op on the next pass.
	updated.DispatchGeneration = 0
	if err := r.patchExternalState(ctx, workload, updated); err != nil {
		klog.ErrorS(err, "failed to clear external execution after release",
			"workload", workload.Name)
		return true, nil
	}
	return false, nil
}

// externalStageReleaseRetry paces the check of an ended workload whose stage remains while
// its pods go.
const externalStageReleaseRetry = time.Minute

// reconcileExternalStageRelease moves the stage of an ended workload to releasing, or removes
// it, as the pod syncer does on a pod delete. It repairs a stage the syncer left behind, as
// when pod deletes went unseen while job-manager was down or while the pod cache could not
// answer. It reports whether to check again later: while the stage remains.
func (r *SchedulerReconciler) reconcileExternalStageRelease(ctx context.Context, workload *v1.Workload) bool {
	state := workload.Status.ExternalExecution
	if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler || state.Stage == "" ||
		!workload.IsEnd() || r.clusterClientSets == nil {
		return false
	}
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(workload))
	if err != nil {
		klog.V(2).InfoS("cannot read the pods of an ended workload yet", "workload", workload.Name, "err", err)
		return true
	}
	change, staged := syncer.ReleaseExternalStage(ctx, r.Client, clientSets, workload)
	if staged {
		if err = jobutils.PatchWorkloadStatusFields(ctx, r.Client, workload,
			map[string]any{"externalExecution": jobutils.ExternalStagePatch(state)}); err != nil {
			return true
		}
		jobutils.ObserveExternalStageChange(workload, change)
	}
	return state.Stage != ""
}

// patchExternalState writes the bookkeeping back to the workload status.
//
// A JSON patch, not a merge patch. Every field of the stored object is omitempty, so under
// merge semantics a field returning to its zero value simply vanishes from the payload and
// the old value survives.
//
// The test operation gives the same optimistic concurrency the merge path had through
// metadata.resourceVersion. A failed test returns 422 Invalid (not Conflict); concurrent
// status writers return Conflict. Both are retried after a fresh Get.
//
// The syncer records the stage of the workload in the same object. When state carries the
// stage the caller read, a retry takes the stage of the fresh object, so that a stage the
// syncer wrote in between is not written back to an older one.
func (r *SchedulerReconciler) patchExternalState(ctx context.Context, workload *v1.Workload,
	state *v1.WorkloadExternalExecution) error {
	var restage externalRestage
	if jobutils.SameExternalStage(workload.Status.ExternalExecution, state) {
		restage = keepExternalStage
	}
	_, _, err := r.patchExternalStateStaged(ctx, workload, state, restage)
	return err
}

// externalRestage sets the stage fields of state from current, the external state of the
// object a write attempt is tested against, and returns the stage change it makes. It
// returns write false when current already holds what the write is for, as when the object
// read before the write was stale: nothing is written then, and state is set to current.
type externalRestage func(current, state *v1.WorkloadExternalExecution) (change jobutils.ExternalStageChange, write bool)

func keepExternalStage(current, state *v1.WorkloadExternalExecution) (jobutils.ExternalStageChange, bool) {
	jobutils.CopyExternalStage(state, current)
	return jobutils.ExternalStageChange{}, true
}

// patchExternalStateStaged is patchExternalState for a caller that moves the stage: restage
// computes the move again on every attempt from the object the attempt is tested against,
// so that a retry after a fresh Get neither writes back a stage computed from a stale
// object nor reports the time spent in a stage that was already left. It returns the
// change of the attempt that was written, and whether one was. A nil restage writes the
// stage of state as is.
func (r *SchedulerReconciler) patchExternalStateStaged(ctx context.Context, workload *v1.Workload,
	state *v1.WorkloadExternalExecution, restage externalRestage) (jobutils.ExternalStageChange, bool, error) {
	var err error
	for attempt := 0; attempt < externalStatePatchAttempts; attempt++ {
		if attempt > 0 {
			if getErr := r.Get(ctx, client.ObjectKey{Name: workload.Name}, workload); getErr != nil {
				return jobutils.ExternalStageChange{}, false, getErr
			}
		}
		var change jobutils.ExternalStageChange
		if restage != nil {
			current := workload.Status.ExternalExecution
			var write bool
			if change, write = restage(current, state); !write && current != nil {
				*state = *current.DeepCopy()
				return jobutils.ExternalStageChange{}, false, nil
			}
		}
		var raw []byte
		raw, err = json.Marshal(externalStatePatch(workload, state))
		if err != nil {
			return jobutils.ExternalStageChange{}, false, err
		}
		err = r.Status().Patch(ctx, workload, client.RawPatch(apitypes.JSONPatchType, raw))
		if err == nil {
			workload.Status.ExternalExecution = state
			return change, true, nil
		}
		if !apierrors.IsConflict(err) && !apierrors.IsInvalid(err) {
			klog.ErrorS(err, "failed to patch external execution state", "workload", workload.Name)
			return jobutils.ExternalStageChange{}, false, err
		}
		klog.V(2).InfoS("retrying external execution state patch",
			"workload", workload.Name, "attempt", attempt+1, "err", err)
	}
	klog.ErrorS(err, "failed to patch external execution state", "workload", workload.Name)
	return jobutils.ExternalStageChange{}, false, err
}

// externalStatePatch builds the JSON patch for patchExternalState. A workload whose status
// has never been written has no /status object for an add to land in, so the whole status
// is added instead; with nothing stored there, that replaces nothing.
func externalStatePatch(workload *v1.Workload, state *v1.WorkloadExternalExecution) []map[string]any {
	test := map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": workload.ResourceVersion}
	if reflect.DeepEqual(workload.Status, v1.WorkloadStatus{}) {
		return []map[string]any{test,
			{"op": "add", "path": "/status", "value": map[string]any{"externalExecution": state}}}
	}
	return []map[string]any{test,
		{"op": "add", "path": "/status/externalExecution", "value": state}}
}
