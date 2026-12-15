/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// alertRuleRetry is how soon a rule a cluster does not hold yet is tried again.
	alertRuleRetry = 30 * time.Second
	// alertRuleResync writes a synced rule again, so a VMRule or key changed or deleted on the data plane comes back.
	alertRuleResync = 10 * time.Minute
	// maxClusterMessage bounds the message of a cluster in the status.
	maxClusterMessage = 512
)

// AlertRuleController renders each AlertRule into the data-plane clusters its selector picks: a metric rule as a
// VMRule, which vmalert there runs, a log rule as its key of the ConfigMap dataplane-log-rules, which dataplane-api's
// log rule module runs. Both carry the managed-by label and are not edited by hand there. The result per cluster is
// in status.clusters; a disabled rule, or a cluster the selector no longer picks, has its rendering removed.
type AlertRuleController struct {
	client.Client
	// clients returns what the controller writes through on a cluster.
	clients func(cluster string) (dataPlane, error)
}

// SetupAlertRuleController registers the AlertRuleController with the manager.
func SetupAlertRuleController(mgr manager.Manager) error {
	r := &AlertRuleController{Client: mgr.GetClient(), clients: factoryClients(commonutils.NewObjectManagerSingleton())}
	return ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.AlertRule{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allRules)).
		Complete(r)
}

// factoryClients returns the clients of a cluster from the client factories ClusterReconciler keeps.
func factoryClients(objects *commonutils.ObjectManager) func(string) (dataPlane, error) {
	return func(cluster string) (dataPlane, error) {
		factory, err := commonutils.GetK8sClientFactory(objects, cluster)
		if err != nil {
			return dataPlane{}, err
		}
		d := dataPlane{kube: factory.ClientSet()}
		if dyn := factory.DynamicClient(); dyn != nil {
			d.dynamic = dyn
		}
		return d, nil
	}
}

// allRules enqueues every rule, since a cluster change can add it to or remove it from a selector.
func (r *AlertRuleController) allRules(ctx context.Context, _ client.Object) []reconcile.Request {
	rules := &v1.AlertRuleList{}
	if err := r.List(ctx, rules); err != nil {
		klog.Errorf("[alertrule] list rules: %v", err)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(rules.Items))
	for i := range rules.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: rules.Items[i].Name}})
	}
	return requests
}

// Reconcile renders a rule into the clusters it selects and removes it from the others it was rendered into.
func (r *AlertRuleController) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	rule := &v1.AlertRule{}
	if err := r.Get(ctx, req.NamespacedName, rule); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !rule.DeletionTimestamp.IsZero() {
		return r.delete(ctx, rule)
	}
	if controllerutil.AddFinalizer(rule, v1.AlertRuleFinalizer) {
		if err := r.Update(ctx, rule); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	original := rule.DeepCopy()
	pending, err := r.reconcileRule(ctx, rule)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	rule.Status.ObservedGeneration = rule.Generation
	if !equality.Semantic.DeepEqual(original.Status, rule.Status) {
		if err := r.Status().Patch(ctx, rule, client.MergeFrom(original)); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	if pending {
		return ctrlruntime.Result{RequeueAfter: alertRuleRetry}, nil
	}
	return ctrlruntime.Result{RequeueAfter: alertRuleResync}, nil
}

// reconcileRule writes the clusters' results into rule.Status and reports whether one is not synced.
func (r *AlertRuleController) reconcileRule(ctx context.Context, rule *v1.AlertRule) (bool, error) {
	var clusters []*v1.Cluster
	missing := map[string]bool{}
	if !rule.Spec.Disabled {
		var err error
		if clusters, missing, err = selectedClusters(ctx, r.Client, &rule.Spec.Clusters); err != nil {
			return false, err
		}
	}
	selected := map[string]bool{}
	var statuses []v1.AlertRuleClusterStatus
	pending := false
	for _, cluster := range clusters {
		selected[cluster.Name] = true
		status := v1.AlertRuleClusterStatus{Name: cluster.Name, Synced: true}
		if err := r.sync(ctx, rule, cluster.Name, missing[cluster.Name]); err != nil {
			status.Synced, status.Message = false, clusterMessage(err)
			pending = true
		}
		statuses = append(statuses, status)
	}
	for _, previous := range rule.Status.Clusters {
		if selected[previous.Name] {
			continue
		}
		err := r.removeFrom(ctx, rule.Name, previous.Name)
		if err == nil {
			continue
		}
		statuses = append(statuses, v1.AlertRuleClusterStatus{Name: previous.Name,
			Message: clusterMessage(fmt.Errorf("not selected any more, and the rule cannot be removed: %w", err))})
		pending = true
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	rule.Status.Clusters = statuses
	return pending, nil
}

func (r *AlertRuleController) sync(ctx context.Context, rule *v1.AlertRule, cluster string, missing bool) error {
	if missing {
		return fmt.Errorf("the cluster does not exist")
	}
	d, err := r.clients(cluster)
	if err != nil {
		return err
	}
	return d.sync(ctx, rule, cluster)
}

// removeFrom removes the rule from a cluster; a cluster that no longer exists holds nothing to remove.
func (r *AlertRuleController) removeFrom(ctx context.Context, rule, cluster string) error {
	if err := r.Get(ctx, types.NamespacedName{Name: cluster}, &v1.Cluster{}); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := r.clients(cluster)
	if err != nil {
		return err
	}
	return d.remove(ctx, rule)
}

// delete removes the rule from every cluster it was rendered into, then lets it go.
func (r *AlertRuleController) delete(ctx context.Context, rule *v1.AlertRule) (ctrlruntime.Result, error) {
	if !controllerutil.ContainsFinalizer(rule, v1.AlertRuleFinalizer) {
		return ctrlruntime.Result{}, nil
	}
	for _, c := range rule.Status.Clusters {
		if err := r.removeFrom(ctx, rule.Name, c.Name); err != nil {
			klog.Warningf("[alertrule] remove %s from cluster %s: %v", rule.Name, c.Name, err)
			return ctrlruntime.Result{RequeueAfter: alertRuleRetry}, nil
		}
	}
	controllerutil.RemoveFinalizer(rule, v1.AlertRuleFinalizer)
	return ctrlruntime.Result{}, r.Update(ctx, rule)
}

func clusterMessage(err error) string {
	msg := err.Error()
	if len(msg) > maxClusterMessage {
		msg = msg[:maxClusterMessage]
	}
	return msg
}
