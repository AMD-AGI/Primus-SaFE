/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

// podDeadlineSyncTimeout bounds one pass over a workload's pods, so a stalled
// data-plane request cannot hold the timeout reconcile.
const podDeadlineSyncTimeout = 10 * time.Second

type WorkloadTTLController struct {
	client.Client
	clusterClientSets *commonutils.ObjectManager
}

// SetupWorkloadTTLController initializes and registers the WorkloadTTLController with the controller manager.
func SetupWorkloadTTLController(mgr manager.Manager) error {
	r := &WorkloadTTLController{
		Client:            mgr.GetClient(),
		clusterClientSets: commonutils.NewObjectManagerSingleton(),
	}
	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Workload{}, builder.WithPredicates(WorkloadTTLChangePredicate{})).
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
	if workload.IsEnd() || workload.GetTimeout() > 0 {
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
	if oldWorkload.GetTimeout() != newWorkload.GetTimeout() {
		return true
	}
	if newWorkload.GetTimeout() > 0 && oldWorkload.Status.StartTime == nil && newWorkload.Status.StartTime != nil {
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
	nowTime := time.Now().UTC()
	var err error
	result := ctrlruntime.Result{}

	// Ended workloads are being removed; their pods keep the deadline they have.
	if !workload.IsEnd() {
		r.syncPodDeadlines(ctx, workload)
	}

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
	case workload.Status.StartTime == nil:
		break
	case workload.GetTimeout() > 0:
		timeoutStamp := workload.Status.StartTime.Add(time.Duration(workload.GetTimeout()) * time.Second)
		result.RequeueAfter = timeoutStamp.Sub(nowTime)
		klog.Infof("the workload %s will time out in %d seconds", workload.Name, int(result.RequeueAfter.Seconds()))
	}
	return result, err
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

// syncPodDeadlines lowers activeDeadlineSeconds on the running pods of a workload
// that runs to completion, so the kubelet ends each pod at the workload's start
// plus its timeout. The kubelet counts the field from the pod's own start.
// Kubernetes rejects raising or clearing the field, so a longer timeout, or no
// timeout, leaves a deadline the pods already have. A failure is logged and does
// not block the timeout.
func (r *WorkloadTTLController) syncPodDeadlines(ctx context.Context, workload *v1.Workload) {
	if r.clusterClientSets == nil || workload.GetTimeout() <= 0 {
		return
	}
	if _, ok := commonworkload.ExternalActiveDeadlineSeconds(workload); !ok {
		return
	}
	cluster := v1.GetClusterId(workload)
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, cluster)
	if err != nil || clientSets.ClientFactory() == nil || clientSets.ClientFactory().ClientSet() == nil {
		klog.V(4).InfoS("no data-plane client, pod deadlines are not updated",
			"workload", workload.Name, "cluster", cluster)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, podDeadlineSyncTimeout)
	defer cancel()
	clientSet := clientSets.ClientFactory().ClientSet()
	pods, err := clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{v1.WorkloadIdLabel: workload.Name}).String(),
	})
	if err != nil {
		klog.ErrorS(err, "failed to list pods to update the deadline", "workload", workload.Name)
		return
	}
	for i := range pods.Items {
		r.syncPodDeadline(ctx, clientSet, workload, &pods.Items[i])
	}
}

// syncPodDeadline sets one pod's activeDeadlineSeconds when the workload's timeout
// ends it sooner than the deadline the pod already has.
func (r *WorkloadTTLController) syncPodDeadline(ctx context.Context, clientSet kubernetes.Interface,
	workload *v1.Workload, pod *corev1.Pod) {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return
	}
	desired := podActiveDeadlineSeconds(workload, pod)
	if pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds <= desired {
		return
	}
	patch := map[string]any{"spec": map[string]any{"activeDeadlineSeconds": desired}}
	_, err := clientSet.CoreV1().Pods(pod.Namespace).Patch(
		ctx, pod.Name, types.MergePatchType, jsonutils.MarshalSilently(patch), metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		klog.ErrorS(err, "failed to update a pod deadline", "workload", workload.Name, "pod", pod.Name)
		return
	}
	klog.InfoS("updated a pod deadline", "workload", workload.Name, "pod", pod.Name,
		"activeDeadlineSeconds", desired)
}

// podActiveDeadlineSeconds is the activeDeadlineSeconds that ends the pod when the
// workload's timeout, counted from the workload's start, is reached. Without either
// start it is the timeout itself. The result is at least 1, which Kubernetes requires.
func podActiveDeadlineSeconds(workload *v1.Workload, pod *corev1.Pod) int64 {
	timeout := int64(workload.GetTimeout())
	if timeout < 1 {
		return 1
	}
	if workload.Status.StartTime == nil || pod.Status.StartTime == nil {
		return timeout
	}
	end := workload.Status.StartTime.Time.Add(time.Duration(timeout) * time.Second)
	seconds := int64(end.Sub(pod.Status.StartTime.Time).Seconds())
	if seconds < 1 {
		return 1
	}
	return seconds
}
