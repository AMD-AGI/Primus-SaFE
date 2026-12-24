/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/controller"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/githubapp"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonquota "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	defaultRetryCount = 3
	defaultRetryDelay = 100 * time.Millisecond
	userQuotaRetry    = 30 * time.Second

	dependentIndex = "spec.dependencies"
)

type SchedulerReconciler struct {
	client.Client
	// apiReader reads the GitHub App of a deleted runner past the cache.
	apiReader         client.Reader
	clusterClientSets *commonutils.ObjectManager
	// cronManager manages all cron jobs for workload scheduling
	cronManager *CronJobManager
	*controller.KeyedController[*SchedulerMessage]
	// dataPlaneDynamicOverride is used by unit tests to inject a fake dynamic client.
	dataPlaneDynamicOverride dynamic.Interface
}

type SchedulerMessage struct {
	WorkspaceId string
	ClusterId   string
}

// schedulerWorkers is the number of concurrent scheduling workers. The queue is
// keyed by cluster|workspace, so the same workspace is processed serially while
// different workspaces run in parallel. Bursts for one workspace coalesce.
const schedulerWorkers = 8

// schedulerMessageKey identifies the workspace a scheduling message targets.
func schedulerMessageKey(m *SchedulerMessage) string {
	return m.ClusterId + "|" + m.WorkspaceId
}

// SetupSchedulerController initializes and registers the SchedulerReconciler with the controller manager.
func SetupSchedulerController(ctx context.Context, mgr manager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx,
		&v1.Workload{}, dependentIndex, func(object client.Object) []string {
			workload := object.(*v1.Workload)
			if len(workload.Spec.Dependencies) == 0 {
				return nil
			}
			return workload.Spec.Dependencies
		}); err != nil {
		return fmt.Errorf("failed to setup field indexer for workload dependencies: %v", err)
	}

	r := &SchedulerReconciler{
		Client:            mgr.GetClient(),
		apiReader:         mgr.GetAPIReader(),
		clusterClientSets: commonutils.NewObjectManagerSingleton(),
		cronManager:       newCronJobManager(mgr),
	}
	r.KeyedController = controller.NewKeyedController[*SchedulerMessage](r, schedulerMessageKey, nil, schedulerWorkers)
	r.start(ctx)

	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Workload{}, builder.WithPredicates(predicate.Or(
			r.relevantChangePredicate(), predicate.GenerationChangedPredicate{}))).
		Watches(&v1.Workspace{}, r.handleWorkspaceEvent()).
		Complete(r)
	if err != nil {
		return err
	}
	// Keep GitHub I/O off the scheduler queue, including retries after a restart.
	if err = ctrlruntime.NewControllerManagedBy(mgr).
		Named("github-runner-cleanup").
		For(&v1.Workload{}, builder.WithPredicates(runnerDeletionPredicate())).
		WithOptions(runtimecontroller.Options{MaxConcurrentReconciles: 2}).
		Complete(reconcile.Func(r.reconcileRunnerDeletion)); err != nil {
		return err
	}
	klog.Infof("Setup Scheduler Controller successfully")
	return nil
}

// relevantChangePredicate defines which Workload changes should trigger scheduling reconciliation.
func (r *SchedulerReconciler) relevantChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			workload, ok := e.Object.(*v1.Workload)
			if !ok {
				return false
			}
			if len(workload.Spec.CronJobs) > 0 {
				r.cronManager.addOrReplace(workload)
			}
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldWorkload, ok1 := e.ObjectOld.(*v1.Workload)
			newWorkload, ok2 := e.ObjectNew.(*v1.Workload)
			if !ok1 || !ok2 {
				return false
			}
			if !reflect.DeepEqual(oldWorkload.Spec.CronJobs, newWorkload.Spec.CronJobs) {
				r.cronManager.addOrReplace(newWorkload)
			}
			if !oldWorkload.IsEnd() && newWorkload.IsEnd() {
				r.notifyDependentWorkspaces(newWorkload)
				return true
			}
			if v1.GetCronjobTimestamp(oldWorkload) != v1.GetCronjobTimestamp(newWorkload) {
				return true
			}
			if v1.IsWorkloadScheduled(oldWorkload) != v1.IsWorkloadScheduled(newWorkload) {
				return true
			}
			if !oldWorkload.IsDependenciesEnd() && newWorkload.IsDependenciesEnd() {
				return true
			}
			return false
		},
	}
}

// notifyDependentWorkspaces finds and notifies all workspaces that depend on the given workload
func (r *SchedulerReconciler) notifyDependentWorkspaces(workload *v1.Workload) {
	workspaceList := &v1.WorkspaceList{}
	labelSelector := labels.SelectorFromSet(map[string]string{v1.SourceWorkloadIdLabel: workload.Name})
	if r.List(context.Background(), workspaceList, &client.ListOptions{LabelSelector: labelSelector}) == nil {
		for _, item := range workspaceList.Items {
			r.Add(&SchedulerMessage{
				ClusterId:   item.Spec.Cluster,
				WorkspaceId: item.Name,
			})
		}
	}
}

// handleWorkspaceEvent creates an event handler that watches Workspace resource events.
func (r *SchedulerReconciler) handleWorkspaceEvent() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, evt event.CreateEvent, q v1.RequestWorkQueue) {},
		UpdateFunc: func(ctx context.Context, evt event.UpdateEvent, q v1.RequestWorkQueue) {
			oldWorkspace, ok1 := evt.ObjectOld.(*v1.Workspace)
			newWorkspace, ok2 := evt.ObjectNew.(*v1.Workspace)
			if !ok1 || !ok2 {
				return
			}
			// Since workspace resource updates may impact scheduling decisions, a rescheduling reconciliation is triggered.
			if !quantity.Equal(oldWorkspace.Status.AvailableResources, newWorkspace.Status.AvailableResources) ||
				oldWorkspace.Spec.QueuePolicy != newWorkspace.Spec.QueuePolicy {
				r.Add(&SchedulerMessage{
					ClusterId:   newWorkspace.Spec.Cluster,
					WorkspaceId: newWorkspace.Name,
				})
			}
		},
		DeleteFunc: func(ctx context.Context, evt event.DeleteEvent, q v1.RequestWorkQueue) {
			workspace, ok := evt.Object.(*v1.Workspace)
			if !ok {
				return
			}
			jmmetrics.DeleteSchedulerWorkspaceSeries(workspace.Name)
			// A pass that read the workspace before it was deleted may set its series again;
			// the pass queued here runs after it, finds no workspace and removes them.
			if r.KeyedController != nil {
				r.Add(&SchedulerMessage{
					ClusterId:   workspace.Spec.Cluster,
					WorkspaceId: workspace.Name,
				})
			}
		},
	}
}

// deletingGithubRunner selects the workloads handled by the cleanup controller.
func deletingGithubRunner(obj client.Object) bool {
	w, ok := obj.(*v1.Workload)
	return ok && !w.DeletionTimestamp.IsZero() && commonworkload.IsCICDGithubRunner(w)
}

// runnerDeletionPredicate accepts initial cache entries and transitions into cleanup.
func runnerDeletionPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return deletingGithubRunner(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return deletingGithubRunner(e.ObjectNew) && !deletingGithubRunner(e.ObjectOld)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// Reconcile processes ordinary workload events on the scheduler queue.
func (r *SchedulerReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	return r.reconcileWorkload(ctx, req, false)
}

// reconcileRunnerDeletion processes GithubRunner deletions on the cleanup queue.
func (r *SchedulerReconciler) reconcileRunnerDeletion(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	return r.reconcileWorkload(ctx, req, true)
}

// reconcileWorkload checks queue ownership again after loading the latest workload.
func (r *SchedulerReconciler) reconcileWorkload(ctx context.Context, req ctrlruntime.Request, cleanup bool) (ctrlruntime.Result, error) {
	workload := new(v1.Workload)
	if err := r.Get(ctx, req.NamespacedName, workload); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if deletingGithubRunner(workload) != cleanup {
		return ctrlruntime.Result{}, nil
	}
	if !workload.GetDeletionTimestamp().IsZero() {
		// Give the reservation back before the finalizer goes. Once the object is gone
		// there is nothing left to retry a failed release from, and nothing to carry the
		// Revoking to Released confirmation -- the provider would hold those devices with
		// no record on this side that they were ever owed back.
		stillHolding, err := r.releaseBeforeDelete(ctx, workload)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if stillHolding {
			return ctrlruntime.Result{RequeueAfter: externalReleaseRetry}, nil
		}
		if result, err := r.delete(ctx, workload); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	if workload.Spec.Workspace == corev1.NamespaceDefault {
		return ctrlruntime.Result{}, nil
	}

	if err := r.updateDependentsPhase(ctx, workload); err != nil {
		return ctrlruntime.Result{}, err
	}

	// Release ProvisioningRequest/PodTemplate when the workload has ended.
	stillReclaiming, err := r.reconcileExternalRelease(ctx, workload)
	if err != nil {
		return ctrlruntime.Result{}, err
	}

	msg := &SchedulerMessage{
		ClusterId:   v1.GetClusterId(workload),
		WorkspaceId: workload.Spec.Workspace,
	}
	r.Add(msg)
	if stillReclaiming {
		return ctrlruntime.Result{RequeueAfter: externalReleaseRetry}, nil
	}
	if r.reconcileExternalStageRelease(ctx, workload) {
		return ctrlruntime.Result{RequeueAfter: externalStageReleaseRetry}, nil
	}
	return ctrlruntime.Result{}, nil
}

// delete handles the deletion of a workload and its associated resources.
func (r *SchedulerReconciler) delete(ctx context.Context, adminWorkload *v1.Workload) (ctrlruntime.Result, error) {
	// Cascade-stop any child workloads (Spec.OwnerWorkloadId pointing here)
	// before tearing down the data-plane object. This handles the deletion
	// path; updateDependentsPhase + cascadeStopChildren in Reconcile cover
	// the phase-end path. Both are idempotent.
	if err := r.cascadeStopChildren(ctx, adminWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}

	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(adminWorkload))
	if err != nil {
		klog.Errorf("failed to get cluster clientSets, clusterId: %s, workspaceId: %s, workloadId: %s",
			v1.GetClusterId(adminWorkload), adminWorkload.Spec.Workspace, adminWorkload.Name)
		return ctrlruntime.Result{}, err
	}
	if err = r.deleteExternalProvisioningObjects(ctx, adminWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}
	if err = r.markSandboxKilled(ctx, adminWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}
	r.recordStopEvents(ctx, clientSets, adminWorkload)
	if hasFound, err := jobutils.DeleteObjectsByWorkload(ctx, r.Client, clientSets.ClientFactory(), adminWorkload); err != nil {
		return ctrlruntime.Result{}, err
	} else if hasFound {
		return ctrlruntime.Result{RequeueAfter: time.Second * 10}, nil
	}

	if r.reconcileRunnerCleanup(ctx, adminWorkload, githubapp.APIBaseURL) {
		return ctrlruntime.Result{RequeueAfter: 15 * time.Second}, nil
	}
	if len(adminWorkload.Spec.CronJobs) > 0 {
		r.cronManager.remove(adminWorkload.Name)
	}
	if commonworkload.IsCICDScalingRunnerSet(adminWorkload) || commonworkload.IsCICDGithubRunner(adminWorkload) {
		if err = r.deleteRelatedSecrets(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
	} else if commonworkload.IsCICDEphemeralRunner(adminWorkload) {
		if err = r.deleteRelatedEphemeralRunner(ctx, adminWorkload, clientSets.ClientFactory()); err != nil {
			return ctrlruntime.Result{}, err
		}
	}

	if controllerutil.RemoveFinalizer(adminWorkload, v1.WorkloadFinalizer) {
		if err = commonutils.PatchObjectFinalizer(ctx, r.Client, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	klog.Infof("delete workload, name: %s", adminWorkload.Name)
	return ctrlruntime.Result{}, nil
}

// deleteRelatedSecrets removes all secrets associated with a CICD scaling runner set workload.
// This ensures proper cleanup of GitHub token secrets when the workload is deleted.
func (r *SchedulerReconciler) deleteRelatedSecrets(ctx context.Context, adminWorkload *v1.Workload) error {
	secList := &corev1.SecretList{}
	selector := labels.SelectorFromSet(map[string]string{v1.OwnerLabel: adminWorkload.Name})
	if err := r.List(ctx, secList, &client.ListOptions{
		Namespace:     common.PrimusSafeNamespace,
		LabelSelector: selector,
	}); err != nil {
		klog.ErrorS(err, "failed to list cicd token secrets", "workload", adminWorkload.Name)
		return err
	}
	for i := range secList.Items {
		sec := &secList.Items[i]
		if delErr := r.Client.Delete(ctx, sec); delErr != nil && !apierrors.IsNotFound(delErr) {
			klog.ErrorS(delErr, "failed to delete cicd token secret",
				"secret", sec.Name, "workload", adminWorkload.Name)
			return delErr
		}
		klog.Infof("deleted cicd token secret %s for workload %s", sec.Name, adminWorkload.Name)
	}
	return nil
}

// deleteRelatedEphemeralRunner deletes the associated ephemeral runner object for a CICD workload
func (r *SchedulerReconciler) deleteRelatedEphemeralRunner(ctx context.Context,
	adminWorkload *v1.Workload, k8sClientFactory *k8sclient.ClientFactory) error {
	scaleRunnerId := v1.GetLabel(adminWorkload, v1.CICDScaleRunnerIdLabel)
	if scaleRunnerId == "" {
		return nil
	}

	rt, err := commonworkload.GetResourceTemplate(ctx, r.Client, adminWorkload)
	if err != nil {
		klog.Error(err.Error())
		return client.IgnoreNotFound(err)
	}
	runnerObj, err := jobutils.GetObject(ctx,
		k8sClientFactory, scaleRunnerId, adminWorkload.Spec.Workspace, rt.ToSchemaGVK())
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if err = jobutils.DeleteObject(ctx, k8sClientFactory, runnerObj); err != nil {
		return err
	}
	return nil
}

// Start implements Runnable interface in controller runtime package.
func (r *SchedulerReconciler) start(ctx context.Context) {
	for i := 0; i < r.MaxConcurrent; i++ {
		r.Run(ctx)
	}
}

// Do processes a scheduling message by calling the main scheduling logic.
// It is the interface of the custom controller.
func (r *SchedulerReconciler) Do(ctx context.Context, message *SchedulerMessage) (ctrlruntime.Result, error) {
	err := r.scheduleWorkloads(ctx, message)
	if commonerrors.IsNonRetryableError(err) {
		err = nil
	}
	return ctrlruntime.Result{}, err
}

// scheduleWorkloads process all workloads that are currently queued,
// checking whether the available resources in the current workspace meet the requirements.
// Workloads that meet the criteria are passed to the next scheduling step,
// while those that do not remain in the queue and have their queue positions updated.
// Preemption of tasks is also supported.
func (r *SchedulerReconciler) scheduleWorkloads(ctx context.Context, message *SchedulerMessage) error {
	start := time.Now()
	defer func() { jmmetrics.ScheduleCycleDuration.Observe(time.Since(start).Seconds()) }()
	workspace, err := r.getWorkspace(ctx, message.WorkspaceId)
	if workspace == nil {
		if err == nil {
			jmmetrics.DeleteSchedulerWorkspaceSeries(message.WorkspaceId)
		}
		return err
	}

	schedulingWorkloads, scheduledWorkloads, err := r.getUnfinishedWorkloads(ctx, workspace)
	if err != nil {
		return err
	}
	if len(schedulingWorkloads) == 0 {
		jmmetrics.SetSchedulerQueue(workspace.Name, nil)
		return nil
	}
	leftAvailResources, leftTotalResources, err := r.getLeftTotalResources(ctx, workspace, scheduledWorkloads)
	if err != nil {
		return err
	}

	scheduledCount := 0
	userQuotaHeld := false
	unScheduledReasons := make(map[string]queueWait)
	for i, w := range schedulingWorkloads {
		requestResources, _ := commonworkload.GetTotalResourceList(w)
		var leftResources *corev1.ResourceList
		if w.Spec.IsTolerateAll {
			leftResources = &leftTotalResources
		} else {
			leftResources = &leftAvailResources
		}
		ok, wait, err := r.canScheduleWorkload(ctx, w, workspace, scheduledWorkloads, requestResources, *leftResources)
		if err != nil {
			return err
		}
		if !ok {
			reason := wait.message
			if w.IsEnd() {
				continue
			}
			// Terminal admission answers do not need re-evaluation. Persisting Failed can
			// still lose a resourceVersion race against another status writer; that write
			// must be retried or the workload stays Pending forever with no wake-up.
			if isTerminalExternalReason(reason) {
				klog.InfoS("external workload rejected with terminal reason",
					"workload", w.Name, "reason", reason)
				if failErr := r.persistExternalTerminalFailure(ctx, w, reason); failErr != nil {
					klog.ErrorS(failErr, "failed to mark external workload failed",
						"workload", w.Name, "reason", reason)
					r.AddAfter(&SchedulerMessage{
						WorkspaceId: w.Spec.Workspace,
						ClusterId:   v1.GetClusterId(w),
					}, externalExchangeRetry)
				}
				// persist reloads a fresh object; keep the in-loop snapshot ended so
				// updateUnScheduled does not overwrite the rejection message.
				continue
			}
			unScheduledReasons[w.Name] = wait
			// External waits that have already reserved against the budget (
			// ProvisioningRequest, scale-up) must reduce this pass's leftover so later
			// non-FIFO peers do not open a second booking for the same quota.
			if v1.IsExternalWorkspace(workspace) && holdsExternalBudgetWhileWaiting(reason) {
				leftAvailResources = quantity.SubResource(leftAvailResources, requestResources)
				leftTotalResources = quantity.SubResource(leftTotalResources, requestResources)
			}
			// Process scheduling workloads based on priority and policy
			// If the scheduling policy is FIFO, or the priority is higher than subsequent queued workloads
			// (excluding the workload which specified node), then break out of the queue directly and continue waiting.
			if commonquota.IsUserQuotaReason(reason) {
				userQuotaHeld = true
			}
			if isSkippableReason(reason) {
				// A CronJob, a job with unready dependencies, or a job held by its user's
				// ceiling waits on its own and does not hold the queue for other users.
				continue
			} else if workspace.IsEnableFifo() {
				// In FIFO mode, if current workload cannot be scheduled, subsequent ones won't be either
				break
			} else if w.HasSpecifiedNodes() {
				// Workloads with specific node assignments should remain in queue
				continue
			} else if i < len(schedulingWorkloads)-1 && w.Spec.Priority > schedulingWorkloads[i+1].Spec.Priority {
				// If current workload has higher priority than next one, stop scheduling for now
				break
			} else {
				continue
			}
		}
		if err = r.markAsScheduled(ctx, schedulingWorkloads[i]); err != nil {
			return err
		}
		klog.Infof("the workload is scheduled, name: %s, dispatch count: %d",
			w.Name, v1.GetWorkloadDispatchCnt(w)+1)
		leftAvailResources = quantity.SubResource(leftAvailResources, requestResources)
		leftTotalResources = quantity.SubResource(leftTotalResources, requestResources)
		scheduledWorkloads = append(scheduledWorkloads, schedulingWorkloads[i])
		scheduledCount++
	}
	if scheduledCount != len(schedulingWorkloads) {
		r.updateUnScheduled(ctx, schedulingWorkloads, unScheduledReasons, workspace)
	} else {
		jmmetrics.SetSchedulerQueue(workspace.Name, nil)
	}
	if userQuotaHeld {
		// A raised ceiling does not reach this workspace, so a held workload is checked again later.
		r.AddAfter(&SchedulerMessage{
			WorkspaceId: workspace.Name,
			ClusterId:   workspace.Spec.Cluster,
		}, userQuotaRetry)
	}
	return nil
}

// isSkippableReason reports whether a pending workload waits on its own condition and lets
// later workloads in the queue be scheduled.
func isSkippableReason(reason string) bool {
	return reason == CronjobReason || reason == DependencyReason || reason == SourceWorkloadReason ||
		commonquota.IsUserQuotaReason(reason)
}

// userQuotaHold returns the wait from the user's ceiling, or an empty wait when the workload fits.
// admitted holds workloads already scheduled, including those admitted earlier in this pass.
// A failed check holds only this workload.
func (r *SchedulerReconciler) userQuotaHold(ctx context.Context, workload *v1.Workload, admitted []*v1.Workload) queueWait {
	reason, err := r.userQuotaReason(ctx, workload, admitted)
	if err != nil {
		klog.ErrorS(err, "failed to check the user quota", "workload", workload.Name)
		return queueWait{message: fmt.Sprintf("%s: %v", commonquota.UserQuotaCheckFailedPrefix, err),
			reason: jmmetrics.QueueReasonUserQuotaCheckFailed}
	}
	if reason == "" {
		return queueWait{}
	}
	return queueWait{message: reason, reason: jmmetrics.QueueReasonUserQuota}
}

// quotaBefore reports whether a is admitted ahead of b.
func quotaBefore(a, b *v1.Workload) bool {
	return commonquota.AdmissionBefore(a, b)
}

// userQuotaReason reports when the user's ceiling or the total of one of the user's teams
// cannot take the request of this workload.
// Scheduled work counts, and so does ended work still holding a ProvisioningRequest booking,
// since its machines are kept. For a workload without a booking, queued work holding one
// counts, and other queued work counts when it is admitted ahead. For a booked workload,
// only queued work that is booked and admitted ahead counts.
// admitted is added by name, so a workload admitted in this pass counts before the cache
// sees its scheduled flag. A request that is already larger than the ceiling stays pending.
func (r *SchedulerReconciler) userQuotaReason(ctx context.Context, workload *v1.Workload, admitted []*v1.Workload) (string, error) {
	userID := v1.GetUserId(workload)
	workspaceID := commonquota.WorkspaceID(workload)
	if userID == "" || workspaceID == "" {
		return "", nil
	}
	limits, teams, err := commonpolicy.Ceilings(ctx, r.Client, userID, workspaceID, string(commonworkload.GetScope(workload)))
	if err != nil {
		return "", err
	}
	if limits.CPU == "" && limits.Memory == "" && limits.GPU == "" && len(teams) == 0 {
		return "", nil
	}
	request, err := commonworkload.GetTotalResourceList(workload)
	if err != nil {
		return "", err
	}
	owners := map[string]ownerCeilings{userID: {limits: limits, teams: teams}}
	usage := func(users []string) (corev1.ResourceList, error) {
		return r.quotaUsage(ctx, workload, admitted, workspaceID, users, owners)
	}
	return commonquota.CheckQuota(userID, workspaceID, request, limits, teams, usage, true, true, true)
}

// ownerCeilings is the per-user ceiling and the team totals of one workload owner.
type ownerCeilings struct {
	limits commonquota.Limits
	teams  []commonquota.TeamLimit
}

// quotaUsage sums the resources of the users in the workspace that count against workload.
// owners caches the ceilings of workload owners, keyed by user id.
func (r *SchedulerReconciler) quotaUsage(ctx context.Context, workload *v1.Workload, admitted []*v1.Workload,
	workspaceID string, users []string, owners map[string]ownerCeilings) (corev1.ResourceList, error) {
	members := make(map[string]bool, len(users))
	for _, user := range users {
		members[user] = true
	}
	held := &v1.WorkloadList{}
	if err := r.List(ctx, held, client.MatchingLabels{v1.WorkspaceIdLabel: workspaceID}); err != nil {
		return nil, err
	}
	used := corev1.ResourceList{}
	counted := make(map[string]bool)
	add := func(item *v1.Workload) error {
		part, err := commonworkload.GetTotalResourceList(item)
		if err != nil {
			return err
		}
		used = quantity.AddResource(used, part)
		counted[item.Name] = true
		return nil
	}
	selfBooked := commonworkload.HoldsExternalBooking(workload)
	for i := range held.Items {
		item := &held.Items[i]
		booked := commonworkload.HoldsExternalBooking(item)
		if item.Name == workload.Name || (item.IsEnd() && !booked) || !members[v1.GetUserId(item)] {
			continue
		}
		// A booking goes ahead of queued work without one, so a booked workload is not held
		// by it. Between two booked workloads the order decides, so one of them can start.
		if !item.IsEnd() && !v1.IsWorkloadScheduled(item) && (selfBooked || !booked) {
			if selfBooked && !booked {
				continue
			}
			if !quotaBefore(item, workload) {
				continue
			}
			above, err := r.aboveOwnerCeiling(ctx, workspaceID, item, owners)
			if err != nil {
				return nil, err
			}
			if above {
				continue
			}
		}
		if err := add(item); err != nil {
			return nil, err
		}
	}
	for _, item := range admitted {
		if item == nil || item.Name == workload.Name || counted[item.Name] || item.IsEnd() ||
			!members[v1.GetUserId(item)] || commonquota.WorkspaceID(item) != workspaceID {
			continue
		}
		if err := add(item); err != nil {
			return nil, err
		}
	}
	return used, nil
}

// aboveOwnerCeiling reports whether a workload's own request already exceeds the per-user ceiling
// or a team total of its owner. Such a queued workload can never start and does not count toward later work.
func (r *SchedulerReconciler) aboveOwnerCeiling(ctx context.Context, workspaceID string, workload *v1.Workload,
	owners map[string]ownerCeilings) (bool, error) {
	owner := v1.GetUserId(workload)
	ceilings, ok := owners[owner]
	if !ok {
		limits, teams, err := commonpolicy.OwnCeilings(ctx, r.Client, owner, workspaceID, string(commonworkload.GetScope(workload)))
		if err != nil {
			return false, err
		}
		ceilings = ownerCeilings{limits: limits, teams: teams}
		owners[owner] = ceilings
	}
	request, err := commonworkload.GetTotalResourceList(workload)
	if err != nil {
		return false, err
	}
	reason, err := commonquota.CheckQuota(owner, workspaceID, request, ceilings.limits, ceilings.teams,
		commonquota.NoUsage, true, true, true)
	return reason != "", err
}

// canScheduleWorkload checks if a workload can be scheduled based on resource availability.
func (r *SchedulerReconciler) canScheduleWorkload(ctx context.Context, requestWorkload *v1.Workload,
	workspace *v1.Workspace, scheduledWorkloads []*v1.Workload, requestResources, leftResources corev1.ResourceList) (bool, queueWait, error) {
	if wait := r.userQuotaHold(ctx, requestWorkload, scheduledWorkloads); wait.message != "" {
		klog.Infof("the workload(%s) is not scheduled, reason: %s", requestWorkload.Name, wait.message)
		jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonUserQuota).Inc()
		return false, wait, nil
	}
	var reason string
	if sourceWorkloadId := v1.GetSourceWorkloadId(workspace); sourceWorkloadId != "" {
		sourceWorkload := &v1.Workload{}
		err := r.Get(ctx, client.ObjectKey{Name: sourceWorkloadId}, sourceWorkload)
		if err == nil && !sourceWorkload.IsEnd() {
			reason = SourceWorkloadReason
			klog.Infof("the workload(%s) is not scheduled, reason: %s", requestWorkload.Name, reason)
			jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonSource).Inc()
			return false, queueWait{message: reason, reason: jmmetrics.QueueReasonSourceWorkload}, nil
		}
		patch := client.MergeFrom(workspace.DeepCopy())
		v1.RemoveLabel(workspace, v1.SourceWorkloadIdLabel)
		_ = r.Patch(ctx, workspace, patch)
	}

	for _, job := range requestWorkload.Spec.CronJobs {
		if job.Action == v1.CronStart {
			_, scheduleTime, err := timeutil.CvtTime3339ToCronStandard(job.Schedule)
			if err == nil && scheduleTime.After(time.Now().UTC()) {
				jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonCronjob).Inc()
				return false, queueWait{message: CronjobReason, reason: jmmetrics.QueueReasonScheduledStart}, nil
			}
		}
	}

	isDependencyReady, err := r.checkWorkloadDependencies(ctx, requestWorkload)
	if err != nil {
		return false, queueWait{}, err
	}
	if !isDependencyReady {
		reason = DependencyReason
		klog.Infof("the workload(%s) is not scheduled, reason: %s", requestWorkload.Name, reason)
		jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonDependency).Inc()
		return false, queueWait{message: reason, reason: jmmetrics.QueueReasonDependency}, nil
	}

	hasEnoughQuota, key := quantity.IsSubResource(requestResources, leftResources)
	isExternal := v1.IsExternalWorkspace(workspace)
	isPreemptable := false
	if !hasEnoughQuota {
		reason = fmt.Sprintf("%s, no %s available", InsufficientReason, formatResourceName(key))
		// Reject only when the budget hard quota itself omits the key. An empty or
		// fully consumed leftResources list is a wait, not a missing-budget error
		// (SubResource returns nil when available equals used).
		if isExternal && len(workspace.Status.TotalResources) > 0 {
			if _, inHard := workspace.Status.TotalResources[corev1.ResourceName(key)]; !inHard {
				reason = ExternalBudgetMissingReason + " - " + formatResourceName(key)
				klog.Infof("the workload(%s) is rejected, reason: %s, request.resource: %s, budget: %s",
					requestWorkload.Name, reason, string(jsonutils.MarshalSilently(requestResources)),
					string(jsonutils.MarshalSilently(workspace.Status.TotalResources)))
				jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonInsufficient).Inc()
				// A rejection, not a wait: scheduleWorkloads fails the workload on this
				// terminal reason, so it carries no queue reason.
				return false, queueWait{message: reason}, nil
			}
		}
		// Preemption is not attempted on the external path. Marking a victim preempted
		// records an intent, not a release: the devices return only once the provider has
		// stopped the task and verified cleanup, so the capacity a preemptor was admitted
		// against would not exist yet. The workload webhook already withholds the preempt
		// mark there, and skipping the call keeps the two from depending on each other.
		if !isExternal {
			isPreemptable, err = r.preempt(ctx, requestWorkload, scheduledWorkloads, leftResources)
		}
	}
	if !hasEnoughQuota && !isPreemptable {
		klog.Infof("the workload(%s) is not scheduled, reason: %s, request.resource: %s, left.resource: %s",
			requestWorkload.Name, reason, string(jsonutils.MarshalSilently(requestResources)),
			string(jsonutils.MarshalSilently(leftResources)))
		jmmetrics.SchedulerUnschedulableTotal.WithLabelValues(jmmetrics.ReasonInsufficient).Inc()
		// On the kube-scheduler path the ResourceQuota budget is the hard ceiling: stay
		// queued until hard rises or running work finishes.
		return false, queueWait{message: reason, reason: jmmetrics.QueueReasonInsufficientResources}, nil
	}
	if isExternal {
		admitted, wait, admitErr := r.admitExternalViaScheduler(ctx, requestWorkload, workspace)
		return r.externalOutcome(requestWorkload, admitted, wait, admitErr)
	}
	return true, queueWait{}, nil
}

// externalOutcome keeps one workload's failure from stopping the whole workspace.
//
// scheduleWorkloads abandons the pass on any error, which is right for a failure to read
// the queue but wrong for the external exchange: a lost connection to the provider, or a
// stale cached object losing the resourceVersion test, says nothing about the workloads
// behind this one. Left to propagate, one workload that cannot reach the provider would
// stall admission for every workload in the workspace.
//
// The error is recorded and turned into a wait, so this workload retries on the next pass
// and the queue keeps moving. Provider rate-limits carry Retry-After; other exchange
// failures (including a stale status patch) get a short default so the workspace is
// re-staged without waiting on an unrelated event.
func (r *SchedulerReconciler) externalOutcome(workload *v1.Workload,
	ok bool, wait queueWait, err error) (bool, queueWait, error) {
	if err == nil && ok {
		return true, wait, nil
	}
	if err != nil {
		klog.ErrorS(err, "external capacity exchange failed", "workload", workload.Name)
		if wait.message == "" {
			wait = queueWait{message: ExternalUnavailableReason, reason: jmmetrics.QueueReasonExternalCapacity}
		}
	}
	if d, retry := externalRetryDelay(wait.message, err); retry {
		r.AddAfter(&SchedulerMessage{
			WorkspaceId: workload.Spec.Workspace,
			ClusterId:   v1.GetClusterId(workload),
		}, d)
	}
	return false, wait, nil
}

// externalRetryDelay decides when a workload that was not admitted is looked at again.
// Nothing else wakes it: its status writes do not trigger a pass, and the workspace only
// does when its available resources change, so without a retry the demand would lapse
// unrenewed. Provider answers carry Retry-After; k8s write races (status patch
// Invalid/Conflict) take the short default.
//
// Terminal admission reasons are not re-evaluated here. A failed attempt to *persist*
// Failed for those reasons is requeued separately in scheduleWorkloads.
func externalRetryDelay(reason string, err error) (time.Duration, bool) {
	if isTerminalExternalReason(reason) {
		return 0, false
	}
	if err == nil {
		return externalWaitRetry, true
	}
	return externalExchangeRetry, true
}

// persistExternalTerminalFailure writes Failed for a terminal external admission reason.
// Reloads the workload first so a stale resourceVersion from the queue snapshot is less
// likely to Conflict against a concurrent status writer. On success the caller's
// workload snapshot is updated so later in-loop helpers (updateUnScheduled) see IsEnd.
func (r *SchedulerReconciler) persistExternalTerminalFailure(ctx context.Context,
	workload *v1.Workload, reason string) error {
	if workload == nil {
		return fmt.Errorf("nil workload")
	}
	current := &v1.Workload{}
	if err := r.Get(ctx, client.ObjectKey{Name: workload.Name}, current); err != nil {
		return err
	}
	if current.IsEnd() {
		workload.Status.Phase = current.Status.Phase
		workload.Status.Message = current.Status.Message
		workload.Status.EndTime = current.Status.EndTime
		return nil
	}
	if err := jobutils.SetWorkloadFailed(ctx, r.Client, current, reason); err != nil {
		return err
	}
	workload.Status.Phase = current.Status.Phase
	workload.Status.Message = current.Status.Message
	workload.Status.EndTime = current.Status.EndTime
	workload.Status.Conditions = current.Status.Conditions
	return nil
}

// checkWorkloadDependencies checks whether all dependencies of the workload are satisfied.
func (r *SchedulerReconciler) checkWorkloadDependencies(ctx context.Context, workload *v1.Workload) (bool, error) {
	isReady := true
	isChange := false
	for _, dep := range workload.Spec.Dependencies {
		phase, ok := workload.GetDependenciesPhase(dep)
		if !ok {
			depWorkload := &v1.Workload{}
			if err := r.Get(ctx, client.ObjectKey{Name: dep}, depWorkload); err != nil {
				if apierrors.IsNotFound(err) {
					message := fmt.Sprintf("dependency workload %s not found", dep)
					if err = jobutils.SetWorkloadFailed(ctx, r.Client, workload, message); err != nil {
						klog.Errorf("failed to set workload %s dependency failed", workload.Name)
					}
				}
				return false, err
			}
			phase = depWorkload.Status.Phase
			if depWorkload.IsEnd() {
				workload.SetDependenciesPhase(dep, depWorkload.Status.Phase)
				isChange = true
			}
		}
		if phase != v1.WorkloadSucceeded {
			isReady = false
		}
	}
	if isChange {
		// Patch ONLY dependenciesPhase (the field this reconciler owns) with an
		// optimistic-lock guard. A full Status().Update() here would write back
		// this reconciler's possibly-stale status.phase and clobber the phase the
		// event-driven syncer owns (multi-writer lost-update).
		if err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, workload,
			map[string]any{"dependenciesPhase": workload.Status.DependenciesPhase}); err != nil {
			return isReady, err
		}
	}
	return isReady, nil
}

// getWorkspace retrieves a workspace by cluster ID and workspace ID.
func (r *SchedulerReconciler) getWorkspace(ctx context.Context, workspaceId string) (*v1.Workspace, error) {
	workspace := &v1.Workspace{}
	if err := r.Get(ctx, client.ObjectKey{Name: workspaceId}, workspace); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return workspace, nil
}

// getUnfinishedWorkloads Retrieve the list of unfinished workloads,
// sorted by priority and other criteria, including both queued and running ones.
func (r *SchedulerReconciler) getUnfinishedWorkloads(ctx context.Context,
	workspace *v1.Workspace) ([]*v1.Workload, []*v1.Workload, error) {
	filterFunc := func(w *v1.Workload) bool {
		// A finished workload whose external reservation has not been confirmed released
		// still holds devices on the provider side. Dropping it from the accounting here
		// would offer the next workload capacity that is not free yet, and the claim
		// transaction would refuse it -- after this side had already admitted it.
		if w.IsEnd() && isExternalReclaiming(w) {
			return false
		}
		return w.IsEnd()
	}
	workloads, err := commonworkload.GetWorkloadsOfWorkspace(ctx, r.Client,
		workspace.Spec.Cluster, []string{workspace.Name}, filterFunc)
	if err != nil {
		return nil, nil, err
	}
	var schedulingWorkloads, scheduledWorkloads []*v1.Workload
	for i, w := range workloads {
		// A finished workload is only here to keep holding its resources until the provider
		// confirms the release, so it belongs in the accounting and nowhere else. Letting it
		// reach the scheduling list would request capacity for work that already ended and
		// then mark the terminated workload scheduled again.
		if w.IsEnd() || v1.IsWorkloadScheduled(w) {
			scheduledWorkloads = append(scheduledWorkloads, workloads[i].DeepCopy())
			continue
		}
		schedulingWorkloads = append(schedulingWorkloads, workloads[i])
	}
	if len(schedulingWorkloads) > 0 {
		sort.Sort(WorkloadList(schedulingWorkloads))
	}
	if len(scheduledWorkloads) > 0 {
		sort.Sort(WorkloadList(scheduledWorkloads))
	}
	return schedulingWorkloads, scheduledWorkloads, nil
}

// getLeftTotalResources Retrieve the total amount of left resources.
// The system usually reserves a certain amount of CPU, memory, and other resources.
func (r *SchedulerReconciler) getLeftTotalResources(ctx context.Context,
	workspace *v1.Workspace, workloads []*v1.Workload) (corev1.ResourceList, corev1.ResourceList, error) {
	filterFunc := func(nodeName string) bool {
		n := &v1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, n); err != nil {
			return true
		}
		if n.GetSpecWorkspace() != workspace.Name {
			return true
		}
		return !n.IsAvailable(false)
	}
	usedTotalResource := make(corev1.ResourceList)
	usedAvailableResource := make(corev1.ResourceList)
	for _, w := range workloads {
		var totalResource, availableResource corev1.ResourceList
		var err error
		if w.IsRunning() {
			totalResource, availableResource, _, err = commonworkload.GetWorkloadResourceUsage(w, filterFunc)
		} else {
			totalResource, err = commonworkload.GetTotalResourceList(w)
			availableResource = totalResource
		}
		if err != nil {
			return nil, nil, err
		}
		usedTotalResource = quantity.AddResource(usedTotalResource, totalResource)
		usedAvailableResource = quantity.AddResource(usedAvailableResource, availableResource)
	}

	leftAvailResource := quantity.SubResource(workspace.Status.AvailableResources, usedAvailableResource)
	for key, val := range leftAvailResource {
		if val.Value() < 0 {
			leftAvailResource[key] = resource.Quantity{}
		}
	}
	// The total of an external workspace is its budget quota limit, which no node reserve applies to.
	totalResource := workspace.Status.TotalResources
	if !v1.IsExternalWorkspace(workspace) {
		totalResource = quantity.GetAvailableResource(totalResource)
	}
	leftTotalResource := quantity.SubResource(totalResource, usedTotalResource)
	klog.Infof("workspace: %s, total resource: %v, total used: %v, total avail: %v, left total: %v, left avail: %v",
		workspace.Name, totalResource, usedTotalResource, usedAvailableResource, leftTotalResource, leftAvailResource)
	return leftAvailResource, leftTotalResource, nil
}

// markAsScheduled updates a workload's status to indicate it has been scheduled.
func (r *SchedulerReconciler) markAsScheduled(ctx context.Context, workload *v1.Workload) error {
	name := workload.Name
	if err := backoff.ConflictRetry(func() error {
		if innerError := r.updateStatus(ctx, workload); innerError == nil {
			return nil
		} else {
			if apierrors.IsConflict(innerError) {
				if getErr := r.Get(ctx, client.ObjectKey{Name: name}, workload); getErr != nil {
					return getErr
				}
			}
			return innerError
		}
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update workload status", "name", workload.Name)
		return err
	}

	patch := client.MergeFrom(workload.DeepCopy())
	v1.RemoveAnnotation(workload, v1.WorkloadReScheduledAnnotation)
	v1.SetAnnotation(workload, v1.WorkloadScheduledAnnotation, timeutil.FormatRFC3339(time.Now().UTC()))
	if err := r.Patch(ctx, workload, patch); err != nil {
		klog.ErrorS(err, "failed to update workload", "name", workload.Name)
		return err
	}
	jmmetrics.SchedulerScheduledTotal.WithLabelValues(workload.Spec.Workspace).Inc()
	return nil
}

// updateStatus updates the workload status with scheduling information.
func (r *SchedulerReconciler) updateStatus(ctx context.Context, workload *v1.Workload) error {
	if workload.IsEnd() {
		return nil
	}
	reason := commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(workload) + 1)
	cond := jobutils.NewCondition(string(v1.AdminScheduled), "the workload is scheduled", reason)
	if jobutils.FindCondition(workload, cond) != nil {
		return nil
	}

	statusPatch := map[string]any{}
	if workload.Status.Phase == "" {
		statusPatch["phase"] = v1.WorkloadPending
	}
	if workload.Status.QueuePosition > 0 {
		statusPatch["queuePosition"] = 0
	}
	statusPatch["message"] = ""
	statusPatch["conditions"] = append(workload.Status.Conditions, *cond)
	return jobutils.PatchWorkloadStatusFields(ctx, r.Client, workload, statusPatch)
}

// workloadLeftQueue reports whether w is no longer waiting to be scheduled.
// markAsScheduled writes the AdminScheduled condition before the scheduled annotation,
// so the condition is checked as well.
func workloadLeftQueue(w *v1.Workload) bool {
	if w == nil || v1.IsWorkloadScheduled(w) || w.IsEnd() {
		return true
	}
	reason := commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(w) + 1)
	probe := jobutils.NewCondition(string(v1.AdminScheduled), "", reason)
	return jobutils.FindCondition(w, probe) != nil
}

// writeQueueStatus stores the queue position and wait message already applied to w.
// On a status conflict it reloads the workload and writes those fields once.
// queued is false when the latest object has left the queue and was not modified.
// For a workload of an external workspace the write also records the queued stage and
// its queue reason when they are not recorded yet.
func (r *SchedulerReconciler) writeQueueStatus(ctx context.Context, w *v1.Workload, external bool,
	reason string) (bool, error) {
	position := w.Status.QueuePosition
	message := w.Status.Message
	var change jobutils.ExternalStageChange
	staged := false
	if external {
		change, staged = enterExternalQueue(w, reason)
	}
	fields := func(current *v1.Workload) map[string]any {
		f := map[string]any{
			"queuePosition": current.Status.QueuePosition,
			"message":       current.Status.Message,
			"conditions":    current.Status.Conditions,
		}
		if staged {
			f["externalExecution"] = jobutils.ExternalStagePatch(current.Status.ExternalExecution)
		}
		return f
	}
	err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, w, fields(w))
	if err == nil {
		jobutils.ObserveExternalStageChange(w, change)
		return true, nil
	}
	if !apierrors.IsConflict(err) {
		return true, err
	}
	fresh := &v1.Workload{}
	if getErr := r.Get(ctx, client.ObjectKey{Name: w.Name}, fresh); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return false, nil
		}
		return true, getErr
	}
	*w = *fresh
	if workloadLeftQueue(w) {
		return false, nil
	}
	changed := false
	if w.Status.QueuePosition != position {
		w.Status.QueuePosition = position
		changed = true
	}
	if w.Status.Message != message {
		w.Status.Message = message
		changed = true
	}
	if jobutils.SyncAdminSchedulingCondition(w, message) {
		changed = true
	}
	if external {
		if change, staged = enterExternalQueue(w, reason); staged {
			changed = true
		}
	}
	if !changed {
		return true, nil
	}
	if err = jobutils.PatchWorkloadStatusFields(ctx, r.Client, w, fields(w)); err != nil {
		return true, err
	}
	jobutils.ObserveExternalStageChange(w, change)
	return true, nil
}

// enterExternalQueue records on w that it waits in the SaFE queue with the queue reason
// reason, and reports whether the stage fields changed. A queued workload whose queue
// reason changes keeps its stage start time. A workload back in the queue starts a new
// dispatch generation, so its stage moves to queued from any other. A workload whose state
// already belongs to its next dispatch generation has left the queue, as a gang waiting
// for its ProvisioningRequest, and keeps its stage. A workload not dispatched yet has
// waited since its creation.
func enterExternalQueue(w *v1.Workload, reason string) (jobutils.ExternalStageChange, bool) {
	if w.Status.ExternalExecution == nil {
		w.Status.ExternalExecution = &v1.WorkloadExternalExecution{}
	}
	if state := w.Status.ExternalExecution; state.PlacementMode == v1.ExternalPlacementKubeScheduler &&
		state.DispatchGeneration == int32(v1.GetWorkloadDispatchCnt(w)+1) {
		return jobutils.ExternalStageChange{}, false
	}
	at := time.Now().UTC()
	if v1.GetWorkloadDispatchCnt(w) == 0 && !w.CreationTimestamp.IsZero() {
		at = w.CreationTimestamp.Time
	}
	return jobutils.AdvanceExternalStage(w.Status.ExternalExecution, v1.ExternalStageQueued, reason, at, true)
}

// lacksExternalQueueStage reports whether enterExternalQueue would change the stage of w,
// without changing w.
func lacksExternalQueueStage(w *v1.Workload, reason string) bool {
	probe := *w
	probe.Status.ExternalExecution = w.Status.ExternalExecution.DeepCopy()
	_, staged := enterExternalQueue(&probe, reason)
	return staged
}

// requeueWorkspace schedules one later pass after a queue-status write is lost.
// The same workspace is coalesced, so repeated calls do not stack reconciles.
func (r *SchedulerReconciler) requeueWorkspace(workspace *v1.Workspace) {
	if r.KeyedController == nil || workspace == nil {
		return
	}
	r.AddAfter(&SchedulerMessage{
		WorkspaceId: workspace.Name,
		ClusterId:   workspace.Spec.Cluster,
	}, externalExchangeRetry)
}

// updateUnScheduled updates the status of unscheduled workloads with ordering and reasons.
// Status-only patches here do not re-enter this controller: relevantChangePredicate ignores
// them and generation is unchanged. Only write when queuePosition, message, or the
// AdminScheduling condition actually differs. A conflict reloads the workload and writes
// the queue fields once; a lost write requeues the workspace. The workloads that stay
// queued are reported by queue reason.
func (r *SchedulerReconciler) updateUnScheduled(ctx context.Context,
	workloads []*v1.Workload, unScheduledReasons map[string]queueWait, workspace *v1.Workspace) {
	position := 1
	queuedByReason := make(map[string]int)
	for i, w := range workloads {
		if workloadLeftQueue(w) {
			continue
		}
		isChanged := false
		if workloads[i].Status.QueuePosition != position {
			workloads[i].Status.QueuePosition = position
			isChanged = true
		}
		wait := unScheduledReasons[w.Name]
		if wait.message == "" {
			if position > 1 {
				wait = queueWait{message: QueuedBehindReason, reason: jmmetrics.QueueReasonQueuedBehind}
			}
		} else if position == 1 && strings.Contains(wait.message, InsufficientReason) {
			filterFunc := func(w *v1.Workload) bool {
				return !w.IsPending() || !v1.IsWorkloadScheduled(w)
			}
			pendingWorkloads, _ := commonworkload.GetWorkloadsOfWorkspace(ctx, r.Client,
				workspace.Spec.Cluster, []string{workspace.Name}, filterFunc)
			if len(pendingWorkloads) > 0 {
				wait.message += fmt.Sprintf(". Blocked by earlier %d workloads", len(pendingWorkloads))
				// The owner of a workload without node volumes, an isolated user, may read their own only.
				if !v1.IsNodeVolumesOff(w) {
					wait.message += ", like " + pendingWorkloads[0].Name
				}
			}
		}
		if wait.reason == "" {
			wait.reason = jmmetrics.QueueReasonOther
		}
		reason := wait.message
		if reason != workloads[i].Status.Message {
			workloads[i].Status.Message = reason
			isChanged = true
		}
		// Timeline shows AdminScheduling before AdminScheduled; message may be empty.
		if jobutils.SyncAdminSchedulingCondition(workloads[i], reason) {
			isChanged = true
		}
		// A workload queued before its stage or queue reason was recorded, as one queued
		// across an upgrade, gets them without waiting for its position or message to change.
		if !isChanged && v1.IsExternalWorkspace(workspace) && lacksExternalQueueStage(workloads[i], wait.reason) {
			isChanged = true
		}
		if isChanged {
			queued, err := r.writeQueueStatus(ctx, workloads[i], v1.IsExternalWorkspace(workspace), wait.reason)
			if err != nil {
				klog.ErrorS(err, "failed to patch workload status", "name", workloads[i].Name)
				r.requeueWorkspace(workspace)
			}
			if !queued {
				continue
			}
		}
		position++
		queuedByReason[wait.reason]++
	}
	jmmetrics.SetSchedulerQueue(workspace.Name, queuedByReason)
}

// updateDependentsPhase finds all workloads that depend on the given workload and updates their dependency status
func (r *SchedulerReconciler) updateDependentsPhase(ctx context.Context, workload *v1.Workload) error {
	if !workload.IsEnd() {
		return nil
	}
	var dependentWorkloads v1.WorkloadList
	if err := r.List(ctx, &dependentWorkloads, client.MatchingFields{dependentIndex: workload.Name}); err != nil {
		klog.Errorf("failed to list dependencies for workload %s: %v", workload.Name, err)
		return err
	}
	for _, depWorkload := range dependentWorkloads.Items {
		if depWorkload.IsEnd() {
			continue
		}
		if err := r.setDependencyPhase(ctx, workload, &depWorkload); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to set dependency phase",
				"workload", workload.Name, "depend", depWorkload.Name)
			return err
		}
	}
	return nil
}

// cascadeStopChildren stops every child workload that references this workload
// via the OwnerLabel. Triggers when the owner reaches a terminal phase
// (Succeeded/Failed/Stopped) or has a deletion timestamp set. Children that
// are already ended are skipped, so it is safe to call multiple times.
//
// Use case: the "Sandbox + companion RayJob" pattern. Sandbox is the owner;
// when the Sandbox session ends (idle-timeout, user-stop, crash) the
// long-lived RayJob hosting vllm/sglang server tears itself down so GPU pods
// don't leak.
func (r *SchedulerReconciler) cascadeStopChildren(ctx context.Context, owner *v1.Workload) error {
	var children v1.WorkloadList
	selector := labels.SelectorFromSet(map[string]string{v1.OwnerLabel: owner.Name})
	if err := r.List(ctx, &children, &client.ListOptions{LabelSelector: selector}); err != nil {
		klog.Errorf("failed to list owner-children for workload %s: %v", owner.Name, err)
		return err
	}
	for i := range children.Items {
		child := &children.Items[i]
		if child.IsEnd() {
			continue
		}
		msg := fmt.Sprintf("owner workload %q ended; cascading stop on child %q",
			owner.Name, child.Name)
		klog.Info(msg)
		if err := jobutils.MarkWorkloadStopped(
			ctx, r.Client, child,
			jobutils.StopReasonOwnerCascade, msg,
		); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "owner cascade stop failed",
				"owner", owner.Name, "child", child.Name)
			return err
		}
		r.recordChildStopEvents(ctx, child)
	}
	return nil
}

// setDependencyPhase sets the phase of a dependent workload based on the status of its dependency.
func (r *SchedulerReconciler) setDependencyPhase(ctx context.Context, workload, depWorkload *v1.Workload) error {
	depWorkload.SetDependenciesPhase(workload.Name, workload.Status.Phase)
	if workload.Status.Phase != v1.WorkloadSucceeded {
		if err := jobutils.SetWorkloadFailed(ctx, r.Client, depWorkload,
			fmt.Sprintf("dependency workload %s failed", workload.Name)); err != nil {
			return err
		}
		return nil
	}
	// Dependency succeeded: persist ONLY dependenciesPhase with an optimistic-lock
	// guard, never the whole status — a full Status().Update() would write back a
	// possibly-stale status.phase and clobber the phase owned by the syncer.
	return jobutils.PatchWorkloadStatusFields(ctx, r.Client, depWorkload,
		map[string]any{"dependenciesPhase": depWorkload.Status.DependenciesPhase})
}
