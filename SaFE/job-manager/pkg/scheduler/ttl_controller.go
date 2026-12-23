/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"reflect"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	// podTimeoutSyncTimeout bounds one pass over a workload's pods.
	podTimeoutSyncTimeout = 10 * time.Second
	// podTimeoutSyncRetry is the delay before a pass that did not complete is repeated.
	podTimeoutSyncRetry = 30 * time.Second
	// podTimeoutSyncWorkers bounds the passes that run at the same time.
	podTimeoutSyncWorkers = 5
	// torchFTLighthouseGroupId is the group id of a TorchFT workload's lighthouse, a
	// long-running Deployment; its worker groups are numbered from 1.
	torchFTLighthouseGroupId = "0"
)

// pyTorchJobGVK is the data-plane object whose pod templates state the timeout and can be
// changed after the object is created.
var pyTorchJobGVK = schema.GroupVersionKind{
	Group: "kubeflow.org", Version: common.DefaultVersion, Kind: common.PytorchJobKind,
}

type WorkloadTTLController struct {
	client.Client
	clusterClientSets *commonutils.ObjectManager

	// syncMu guards syncing.
	syncMu sync.Mutex
	// syncing holds the workloads that have a background pass over their pods, by name.
	// The value is the workload state the pass has not taken yet, nil once it is taken.
	syncing map[string]*v1.Workload
	// syncSlots bounds the passes that run at the same time.
	syncSlots chan struct{}
	// syncRetries carries the workloads whose pass did not complete back to the reconcile queue.
	syncRetries chan event.GenericEvent
}

// newWorkloadTTLController returns a WorkloadTTLController that reaches the data plane through
// clusterClientSets.
func newWorkloadTTLController(c client.Client, clusterClientSets *commonutils.ObjectManager) *WorkloadTTLController {
	return &WorkloadTTLController{
		Client:            c,
		clusterClientSets: clusterClientSets,
		syncing:           make(map[string]*v1.Workload),
		syncSlots:         make(chan struct{}, podTimeoutSyncWorkers),
		syncRetries:       make(chan event.GenericEvent, podTimeoutSyncWorkers),
	}
}

// SetupWorkloadTTLController initializes and registers the WorkloadTTLController with the controller manager.
func SetupWorkloadTTLController(mgr manager.Manager) error {
	r := newWorkloadTTLController(mgr.GetClient(), commonutils.NewObjectManagerSingleton())
	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Workload{}, builder.WithPredicates(WorkloadTTLChangePredicate{})).
		WatchesRawSource(source.Channel(r.syncRetries, handler.Funcs{
			GenericFunc: func(_ context.Context, e event.GenericEvent, q v1.RequestWorkQueue) {
				q.AddAfter(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)}, podTimeoutSyncRetry)
			},
		})).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup Workload TTL Controller successfully")
	return nil
}

type WorkloadTTLChangePredicate struct {
	predicate.Funcs
}

// Create determines if a CreateEvent should trigger workload TTL reconciliation.
func (WorkloadTTLChangePredicate) Create(e event.CreateEvent) bool {
	workload, ok := e.Object.(*v1.Workload)
	if !ok {
		return false
	}
	if workload.IsEnd() || workload.GetTimeout() > 0 || workload.GetPendingTimeout() > 0 {
		return true
	}
	return false
}

// Update determines if an UpdateEvent should trigger workload TTL reconciliation.
func (WorkloadTTLChangePredicate) Update(e event.UpdateEvent) bool {
	oldWorkload, ok1 := e.ObjectOld.(*v1.Workload)
	newWorkload, ok2 := e.ObjectNew.(*v1.Workload)
	if !ok1 || !ok2 {
		return false
	}
	if !oldWorkload.IsEnd() && newWorkload.IsEnd() {
		return true
	}
	if !oldWorkload.IsTimeout() && newWorkload.IsTimeout() {
		return true
	}
	if oldWorkload.GetTimeout() != newWorkload.GetTimeout() ||
		oldWorkload.GetPendingTimeout() != newWorkload.GetPendingTimeout() {
		return true
	}
	if newWorkload.GetTimeout() > 0 && oldWorkload.Status.StartTime == nil && newWorkload.Status.StartTime != nil {
		return true
	}
	// The queue deadline depends on the scheduled start, so a change to it is reconciled.
	if newWorkload.GetPendingTimeout() > 0 && !reflect.DeepEqual(oldWorkload.Spec.CronJobs, newWorkload.Spec.CronJobs) {
		return true
	}
	return false
}

// Reconcile is the main control loop for Workload TTL management.
func (r *WorkloadTTLController) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	startTime := time.Now().UTC()
	defer func() {
		klog.V(4).Infof("Finished reconcile workload-ttl %s cost (%v)", req.Name, time.Since(startTime))
	}()

	workload := new(v1.Workload)
	if err := r.Get(ctx, req.NamespacedName, workload); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !workload.GetDeletionTimestamp().IsZero() {
		return ctrlruntime.Result{}, nil
	}
	return r.handle(ctx, workload)
}

// handle processes the TTL logic for workloads based on their state and TTL settings.
func (r *WorkloadTTLController) handle(ctx context.Context, workload *v1.Workload) (ctrlruntime.Result, error) {
	var err error
	result := ctrlruntime.Result{}

	// A workload that has ended or timed out is being removed; its pods keep the
	// annotation they have.
	if !workload.IsEnd() && !workload.IsTimeout() {
		r.startPodTimeoutSync(ctx, workload)
	}
	nowTime := time.Now().UTC()

	switch {
	case workload.IsEnd():
		ttlSeconds := workload.GetTTLSecond()
		elapsedSeconds := ttlSeconds
		if workload.Status.EndTime != nil {
			elapsedSeconds = int(nowTime.Sub(workload.Status.EndTime.Time).Seconds())
		}
		if elapsedSeconds >= ttlSeconds {
			klog.Infof("TTL controller deleting workload %s: ended (phase: %s) and TTL elapsed (%d >= %d seconds)",
				workload.Name, workload.Status.Phase, elapsedSeconds, ttlSeconds)
			err = r.deleteWorkload(ctx, workload)
		} else {
			result.RequeueAfter = time.Duration(ttlSeconds-elapsedSeconds) * time.Second
		}
	case workload.IsTimeout():
		klog.Infof("TTL controller stopping and deleting workload %s: timed out (timeout: %d seconds, phase: %s)",
			workload.Name, workload.GetTimeout(), workload.Status.Phase)
		if err = jobutils.MarkWorkloadStopped(
			ctx, r.Client, workload,
			jobutils.StopReasonTimeout, "the workload has timed out",
		); err != nil {
			break
		}
		err = r.deleteWorkload(ctx, workload)
	case workload.IsPendingTimeout(scheduledStartTime(workload)):
		klog.Infof("TTL controller stopping and deleting workload %s: pending timed out (pending timeout: %d seconds)",
			workload.Name, workload.GetPendingTimeout())
		if err = jobutils.MarkWorkloadStopped(
			ctx, r.Client, workload,
			jobutils.StopReasonPendingTimeout, "the workload has been pending longer than its pending timeout",
		); err != nil {
			break
		}
		err = r.deleteWorkload(ctx, workload)
	case workload.Status.StartTime == nil:
		if workload.GetPendingTimeout() > 0 && workload.IsWaitingToStart() {
			// The deadline may pass after IsPendingTimeout was evaluated, so keep the delay positive.
			result.RequeueAfter = max(workload.PendingTimeoutRemaining(scheduledStartTime(workload)), time.Second)
		}
	case workload.GetTimeout() > 0:
		timeoutStamp := workload.Status.StartTime.Add(time.Duration(workload.GetTimeout()) * time.Second)
		remaining := timeoutStamp.Sub(nowTime)
		result.RequeueAfter = remaining
		klog.Infof("the workload %s will time out in %d seconds", workload.Name, int(remaining.Seconds()))
	}
	return result, err
}

// scheduledStartTime returns the latest start time among the workload's CronStart jobs, or the zero time
// when it has none. The scheduler keeps the workload queued until that time.
func scheduledStartTime(workload *v1.Workload) time.Time {
	var latest time.Time
	for _, job := range workload.Spec.CronJobs {
		if job.Action != v1.CronStart {
			continue
		}
		_, scheduleTime, err := timeutil.CvtTime3339ToCronStandard(job.Schedule)
		if err == nil && scheduleTime.After(latest) {
			latest = scheduleTime
		}
	}
	return latest
}

// deleteWorkload deletes a workload that has exceeded its TTL.
func (r *WorkloadTTLController) deleteWorkload(ctx context.Context, workload *v1.Workload) error {
	err := r.Delete(ctx, workload)
	if err != nil {
		klog.ErrorS(err, "failed to delete workload", "workload", workload.Name)
		return client.IgnoreNotFound(err)
	}
	return nil
}

// timeoutPodsWorkload returns the workload as its pods carrying the timeout were rendered:
// a MonarchJob's client pods are rendered as MonarchClient, which runs to completion.
func timeoutPodsWorkload(workload *v1.Workload) *v1.Workload {
	if workload.SpecKind() != common.MonarchJob {
		return workload
	}
	client := workload.DeepCopy()
	client.Spec.Kind = common.MonarchClient
	return client
}

// startPodTimeoutSync runs syncPodTimeouts for the workload in the background and returns at
// once. A workload has one pass at a time: a call made while its pass runs has the pass repeated
// for the newer state. A workload whose last pass did not complete is reconciled again after
// podTimeoutSyncRetry.
func (r *WorkloadTTLController) startPodTimeoutSync(ctx context.Context, workload *v1.Workload) {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	_, running := r.syncing[workload.Name]
	r.syncing[workload.Name] = workload
	if !running {
		go r.runPodTimeoutSync(context.WithoutCancel(ctx), workload.Name)
	}
}

// runPodTimeoutSync passes over the pods of the named workload until no newer state is left.
func (r *WorkloadTTLController) runPodTimeoutSync(ctx context.Context, name string) {
	r.syncSlots <- struct{}{}
	var last *v1.Workload
	done := true
	for workload := r.takePodTimeoutSync(name); workload != nil; workload = r.takePodTimeoutSync(name) {
		last = workload
		done = r.syncPodTimeouts(ctx, workload)
	}
	<-r.syncSlots
	if !done {
		r.syncRetries <- event.GenericEvent{Object: last}
	}
}

// takePodTimeoutSync returns the state of the named workload that no pass has taken yet. When
// there is none it returns nil and the workload has no background pass any more.
func (r *WorkloadTTLController) takePodTimeoutSync(name string) *v1.Workload {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	workload := r.syncing[name]
	if workload == nil {
		delete(r.syncing, name)
		return nil
	}
	r.syncing[name] = nil
	return workload
}

// syncPodTimeouts rewrites WorkloadTimeoutSecondsAnnotation on the running pods of a
// workload that runs to completion, and in the pod templates of its PyTorchJobs, so
// they state the workload's current timeout; the annotation is removed when the
// workload has none. A cluster whose data-plane client is not valid is not requested.
// It reports whether the pass completed; a failure is logged.
func (r *WorkloadTTLController) syncPodTimeouts(ctx context.Context, workload *v1.Workload) bool {
	rendered := timeoutPodsWorkload(workload)
	if r.clusterClientSets == nil || workload.Status.StartTime == nil || !commonworkload.RunsToCompletion(rendered) {
		return true
	}
	cluster := v1.GetClusterId(workload)
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, cluster)
	if err != nil || clientSets.ClientFactory() == nil || !clientSets.ClientFactory().IsValid() ||
		clientSets.ClientFactory().ClientSet() == nil {
		klog.V(4).InfoS("no valid data-plane client, pod timeouts are not updated",
			"workload", workload.Name, "cluster", cluster)
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, podTimeoutSyncTimeout)
	defer cancel()
	desired, declared := commonworkload.DeclaredTimeoutSeconds(rendered)
	// The templates come first, so a pod created during the pass states the current timeout.
	done := true
	if rendersPyTorchJob(workload) {
		done = r.syncTemplateTimeouts(ctx, clientSets.ClientFactory(), workload, desired, declared)
	}
	clientSet := clientSets.ClientFactory().ClientSet()
	pods, err := clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{v1.WorkloadIdLabel: workload.Name}).String(),
	})
	if err != nil {
		klog.ErrorS(err, "failed to list pods to update the timeout", "workload", workload.Name)
		return false
	}
	for i := range pods.Items {
		if !r.syncPodTimeout(ctx, clientSet, workload, &pods.Items[i], desired, declared) {
			done = false
		}
	}
	return done
}

// syncPodTimeout sets one running pod's WorkloadTimeoutSecondsAnnotation to desired, or
// removes it when the workload declares no timeout. A pod of a previous workload with
// the same id, a MonarchMesh pod and a TorchFT lighthouse pod are left. It reports
// false when the update failed.
func (r *WorkloadTTLController) syncPodTimeout(ctx context.Context, clientSet kubernetes.Interface,
	workload *v1.Workload, pod *corev1.Pod, desired int64, declared bool) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	if pod.Labels[syncer.MonarchMeshLabel] != "" ||
		syncer.IsStaleWorkloadGeneration(workload, pod.Labels[v1.WorkloadUidLabel]) {
		return true
	}
	if workload.SpecKind() == common.TorchFTKind && pod.Labels[v1.GroupIdLabel] == torchFTLighthouseGroupId {
		return true
	}
	current, has := pod.Annotations[v1.WorkloadTimeoutSecondsAnnotation]
	value, changed := timeoutAnnotationValue(current, has, desired, declared)
	if !changed {
		return true
	}
	patch := map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{v1.WorkloadTimeoutSecondsAnnotation: value}}}
	_, err := clientSet.CoreV1().Pods(pod.Namespace).Patch(
		ctx, pod.Name, types.MergePatchType, jsonutils.MarshalSilently(patch), metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		klog.ErrorS(err, "failed to update a pod timeout", "workload", workload.Name, "pod", pod.Name)
		return false
	}
	klog.InfoS("updated a pod timeout", "workload", workload.Name, "pod", pod.Name, "timeout", value)
	return true
}

// timeoutAnnotationValue returns the value WorkloadTimeoutSecondsAnnotation takes in a merge
// patch, nil to remove it, and whether it differs from the current one.
func timeoutAnnotationValue(current string, has bool, desired int64, declared bool) (any, bool) {
	switch {
	case declared && has && current == strconv.FormatInt(desired, 10):
		return nil, false
	case declared:
		return strconv.FormatInt(desired, 10), true
	case has:
		return nil, true
	}
	return nil, false
}

// rendersPyTorchJob reports whether the workload's pods are created from a PyTorchJob.
func rendersPyTorchJob(workload *v1.Workload) bool {
	switch workload.SpecKind() {
	case common.PytorchJobKind, common.AuthoringKind, common.UnifiedJobKind, common.TorchFTKind:
		return true
	}
	return false
}

// syncTemplateTimeouts rewrites WorkloadTimeoutSecondsAnnotation in the pod templates of the
// workload's PyTorchJobs, so a pod created later states the workload's current timeout. A
// PyTorchJob of a previous workload with the same id is left. It reports whether the pass
// completed.
func (r *WorkloadTTLController) syncTemplateTimeouts(ctx context.Context, factory *commonclient.ClientFactory,
	workload *v1.Workload, desired int64, declared bool) bool {
	selector := labels.SelectorFromSet(labels.Set{v1.WorkloadIdLabel: workload.Name}).String()
	jobs, err := jobutils.ListObject(ctx, factory, selector, workload.Spec.Workspace, pyTorchJobGVK)
	if meta.IsNoMatchError(err) {
		return true
	}
	if err != nil {
		klog.ErrorS(err, "failed to list PyTorchJobs to update the timeout", "workload", workload.Name)
		return false
	}
	done := true
	for i := range jobs {
		job := &jobs[i]
		if syncer.IsStaleWorkloadGeneration(workload, job.GetLabels()[v1.WorkloadUidLabel]) {
			continue
		}
		patch := templateTimeoutPatch(job, desired, declared)
		if patch == nil {
			continue
		}
		job.SetGroupVersionKind(pyTorchJobGVK)
		err = jobutils.PatchObject(ctx, factory, job, jsonutils.MarshalSilently(patch))
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			klog.ErrorS(err, "failed to update a pod template timeout", "workload", workload.Name, "job", job.GetName())
			done = false
			continue
		}
		klog.InfoS("updated a pod template timeout", "workload", workload.Name, "job", job.GetName())
	}
	return done
}

// templateTimeoutPatch builds the merge patch that sets WorkloadTimeoutSecondsAnnotation in each
// pod template of a PyTorchJob to desired, or removes it when the workload declares no timeout.
// It returns nil when every template already states it.
func templateTimeoutPatch(job *unstructured.Unstructured, desired int64, declared bool) map[string]any {
	replicaSpecs, _, _ := unstructured.NestedMap(job.Object, "spec", "pytorchReplicaSpecs")
	patched := map[string]any{}
	for replicaType := range replicaSpecs {
		current, has, _ := unstructured.NestedString(job.Object, "spec", "pytorchReplicaSpecs", replicaType,
			"template", "metadata", "annotations", v1.WorkloadTimeoutSecondsAnnotation)
		value, changed := timeoutAnnotationValue(current, has, desired, declared)
		if !changed {
			continue
		}
		patched[replicaType] = map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{v1.WorkloadTimeoutSecondsAnnotation: value}}}}
	}
	if len(patched) == 0 {
		return nil
	}
	return map[string]any{"spec": map[string]any{"pytorchReplicaSpecs": patched}}
}
