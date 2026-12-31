/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package outcome evaluates the outcome rules: it counts how the workloads of each workspace end, and raises an alert where
// too many end for one of a rule's causes. A workload that fails before it is dispatched is on no data plane, and a sandbox
// that was evicted leaves the metrics, so this is counted where every workload is known.
package outcome

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
)

const (
	// maxWindow is the longest window of a rule, and how long an end is kept.
	maxWindow = 24 * time.Hour
	// causeWait is how long the cause of a failure is looked for: the end of a workload and those of its pods come from
	// different events.
	causeWait  = time.Minute
	causeRetry = 5 * time.Second
)

// end is how a workload ended.
type end struct {
	cluster, workspace, kind string
	at                       time.Time
	// cause is empty for one that ended on its own.
	cause v1.OutcomeCause
}

// Tracker keeps how the workloads ended within maxWindow, by uid. It starts empty: what ended before is not counted, but
// for the workloads that are still there.
type Tracker struct {
	client.Client
	now func() time.Time

	mu   sync.Mutex
	ends map[types.UID]end
}

// Setup adds the tracker and the evaluation of the rules to the manager.
func Setup(mgr manager.Manager) error {
	t := &Tracker{Client: mgr.GetClient(), now: time.Now, ends: map[types.UID]end{}}
	if err := ctrlruntime.NewControllerManagedBy(mgr).
		Named("workload-outcome").
		For(&v1.Workload{}, builder.WithPredicates(ended())).
		Complete(t); err != nil {
		return err
	}
	return mgr.Add(newEvaluator(mgr.GetClient(), t, intakeOf(commonutils.NewObjectManagerSingleton())))
}

func ended() predicate.Predicate {
	is := func(o client.Object) bool {
		w, ok := o.(*v1.Workload)
		return ok && v1.IsWorkloadPhaseEnded(w.Status.Phase)
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return is(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool { return !is(e.ObjectOld) && is(e.ObjectNew) },
		DeleteFunc: func(event.DeleteEvent) bool { return false },
	}
}

// Reconcile records how a workload ended, and looks again while the cause of a failure may still come.
func (t *Tracker) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	w := &v1.Workload{}
	if err := t.Get(ctx, req.NamespacedName, w); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !v1.IsWorkloadPhaseEnded(w.Status.Phase) {
		return ctrlruntime.Result{}, nil
	}
	e := end{cluster: v1.GetClusterId(w), workspace: w.Spec.Workspace, kind: w.SpecKind(), at: w.EndTime(), cause: causeOf(w)}
	if e.at.IsZero() {
		e.at = t.now()
	}
	age := t.now().Sub(e.at)
	if age > maxWindow {
		return ctrlruntime.Result{}, nil
	}
	t.mu.Lock()
	t.ends[w.UID] = e
	t.mu.Unlock()
	if w.Status.Phase == v1.WorkloadFailed && e.cause == "" && age < causeWait {
		return ctrlruntime.Result{RequeueAfter: causeRetry}, nil
	}
	return ctrlruntime.Result{}, nil
}

// causeOf is why a workload failed, when it is one an outcome rule may name.
func causeOf(w *v1.Workload) v1.OutcomeCause {
	if w.Status.Phase != v1.WorkloadFailed {
		return ""
	}
	started := false
	for i := range w.Status.Pods {
		p := &w.Status.Pods[i]
		if e, ok := syncer.PlatformEnd(p); ok {
			return v1.OutcomeCause(e.Cause)
		}
		started = started || p.StartTime != ""
	}
	if !started {
		return v1.OutcomeStartFailed
	}
	return ""
}

// since are the ends after a time; it forgets those older than maxWindow.
func (t *Tracker) since(after time.Time) []end {
	t.mu.Lock()
	defer t.mu.Unlock()
	oldest := t.now().Add(-maxWindow)
	var out []end
	for uid, e := range t.ends {
		switch {
		case e.at.Before(oldest):
			delete(t.ends, uid)
		case e.at.After(after):
			out = append(out, e)
		}
	}
	return out
}
