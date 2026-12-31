/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package platformfault records the workloads the platform ended: a workload that failed for good because its node was
// lost or shut down, or because a pod of it was evicted or preempted, gets a Fault of the FaultRule that has the cause.
package platformfault

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
)

const (
	// causeWait is how long the cause is waited for once a workload failed: the workload and its pods come from different
	// events, and the workload is removed after a minute by default. causeRetry is how often it is looked for.
	causeWait  = time.Minute
	causeRetry = 3 * time.Second
	// clockSkew is how much later than the workload's failure, by this clock, the end of a pod may be by the cluster's.
	clockSkew = 5 * time.Second
	// maxAge is how long ago a workload may have failed to be recorded after a restart.
	maxAge = 24 * time.Hour
	// agentSandboxLabel is on the RayJobs that are a sandbox of the Agent Sandbox service.
	agentSandboxLabel = "agent-sandbox.io/sandbox-id"
)

// Reconciler makes the Faults.
type Reconciler struct {
	client.Client
	now func() time.Time
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager) error {
	return ctrlruntime.NewControllerManagedBy(mgr).
		Named("platform-fault").
		For(&v1.Workload{}, builder.WithPredicates(failed())).
		Complete(&Reconciler{Client: mgr.GetClient(), now: time.Now})
}

// failed lets a workload through once it has failed, and, after a restart, those that failed meanwhile.
func failed() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return pending(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool { return !pending(e.ObjectOld) && pending(e.ObjectNew) },
		DeleteFunc: func(event.DeleteEvent) bool { return false },
	}
}

// pending reports whether a workload failed for good and has not been recorded.
func pending(obj client.Object) bool {
	w, ok := obj.(*v1.Workload)
	return ok && w.Status.Phase == v1.WorkloadFailed && v1.GetAnnotation(w, v1.WorkloadPlatformFaultAnnotation) == ""
}

// excluded reports whether whoever made the workload looks after it, rather than its owner: sandboxes, the runners of a
// scale set, and the workloads of an OpsJob.
func excluded(w *v1.Workload) bool {
	return w.SpecKind() == common.SandboxKind || commonworkload.IsCICDEphemeralRunner(w) || commonworkload.IsOpsJob(w) ||
		v1.GetLabel(w, agentSandboxLabel) != ""
}

// Reconcile records a failed workload once the cause is known.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	w := &v1.Workload{}
	if err := r.Get(ctx, req.NamespacedName, w); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !pending(w) || excluded(w) {
		return ctrlruntime.Result{}, nil
	}
	ended := r.now()
	if w.Status.EndTime != nil {
		ended = w.Status.EndTime.Time
	}
	age := r.now().Sub(ended)
	if age > maxAge {
		return ctrlruntime.Result{}, nil
	}
	rules, err := r.rules(ctx, w)
	if err != nil || len(rules) == 0 {
		return ctrlruntime.Result{}, err
	}
	pod, end, ok := platformEnd(w, ended)
	if !ok {
		if age < causeWait {
			return ctrlruntime.Result{RequeueAfter: causeRetry}, nil
		}
		return ctrlruntime.Result{}, nil
	}
	made := ""
	for _, rule := range rules {
		spec := rule.SpecFor(v1.GetClusterId(w))
		i := slices.IndexFunc(spec.Sources, func(s v1.FaultSource) bool {
			return s.FailureCause != nil && slices.Contains(s.FailureCause.Causes, end.Cause)
		})
		if i < 0 {
			continue
		}
		f := newFault(w, rule, spec, spec.Sources[i].Name, pod, end)
		if err := r.Create(ctx, f); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrlruntime.Result{}, err
		}
		klog.Infof("[platform-fault] workload %s of cluster %s was ended by the platform: %s, fault %s", w.Name, v1.GetClusterId(w), end.Cause, f.Name)
		made = f.Name
	}
	if made == "" {
		return ctrlruntime.Result{}, nil
	}
	changed := w.DeepCopy()
	v1.SetAnnotation(changed, v1.WorkloadPlatformFaultAnnotation, made)
	return ctrlruntime.Result{}, client.IgnoreNotFound(r.Patch(ctx, changed, client.MergeFrom(w)))
}

// rules are the enabled FaultRules about failure causes that apply to a workload.
func (r *Reconciler) rules(ctx context.Context, w *v1.Workload) ([]*v1.FaultRule, error) {
	list := &v1.FaultRuleList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	var out []*v1.FaultRule
	cluster := &v1.Cluster{}
	for i := range list.Items {
		rule := &list.Items[i]
		if rule.Spec.Subject.Kind != v1.FaultSubjectWorkload || !rule.DeletionTimestamp.IsZero() ||
			!slices.ContainsFunc(rule.Spec.Sources, func(s v1.FaultSource) bool { return s.FailureCause != nil }) {
			continue
		}
		if cluster.Name == "" {
			if err := r.Get(ctx, client.ObjectKey{Name: v1.GetClusterId(w)}, cluster); err != nil {
				return nil, client.IgnoreNotFound(err)
			}
		}
		if rule.SelectsCluster(cluster) && !rule.SpecFor(cluster.Name).Disabled && commonfaults.MatchesWorkload(rule.Spec.Workloads, w.SpecKind()) {
			out = append(out, rule)
		}
	}
	return out, nil
}

// platformEnd is the first of a workload's pods the platform ended. A pod ended after the workload had failed is not the
// cause of it.
func platformEnd(w *v1.Workload, ended time.Time) (*v1.WorkloadPod, syncer.PodEnd, bool) {
	var pod *v1.WorkloadPod
	var first syncer.PodEnd
	for i := range w.Status.Pods {
		end, ok := syncer.PlatformEnd(&w.Status.Pods[i])
		if !ok || end.Time.After(ended.Add(clockSkew)) {
			continue
		}
		if pod == nil || end.Time.Before(first.Time) {
			pod, first = &w.Status.Pods[i], end
		}
	}
	return pod, first, pod != nil
}

var causeTexts = map[v1.FailureCause]string{
	v1.FailureNodeLost:     "its node was lost",
	v1.FailureNodeShutdown: "its node was shut down",
	v1.FailureEvicted:      "it was evicted from its node",
	v1.FailurePreempted:    "it was preempted",
}

func newFault(w *v1.Workload, rule *v1.FaultRule, spec *v1.FaultRuleSpec, signal string, pod *v1.WorkloadPod, end syncer.PodEnd) *v1.Fault {
	at := end.Time
	if at.IsZero() && w.Status.EndTime != nil {
		at = w.Status.EndTime.Time
	}
	message := fmt.Sprintf("the workload failed because %s", causeTexts[end.Cause])
	if end.Message != "" {
		message += ": " + end.Message
	}
	f := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{Name: commonfaults.GenerateFaultId(w.Name, rule.RuleID())},
		Spec: v1.FaultSpec{MonitorId: rule.RuleID(), Message: truncate(message, 256), Source: v1.FaultSourceRule, Rule: rule.Name,
			Severity: string(spec.Severity), NotIsolatedReason: v1.FaultNotRequested,
			Workload: &v1.FaultWorkload{ClusterName: v1.GetClusterId(w), ID: w.Name, UID: string(w.UID), DisplayName: v1.GetDisplayName(w),
				Kind: w.SpecKind(), Workspace: w.Spec.Workspace, OwnerID: v1.GetUserId(w), Owner: v1.GetUserName(w),
				Signal: signal, Cause: end.Cause, NodeName: pod.AdminNodeName, EndedAt: metav1.NewTime(at)}},
	}
	v1.SetLabel(f, v1.ClusterIdLabel, v1.GetClusterId(w))
	v1.SetLabel(f, v1.WorkspaceIdLabel, w.Spec.Workspace)
	return f
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
