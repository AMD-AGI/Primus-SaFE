/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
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
	// alertRuleClusterTimeout bounds the calls to one cluster in a reconcile, so a cluster that hangs does not hold
	// the others or the worker; the data-plane clients set no timeout of their own.
	alertRuleClusterTimeout = 20 * time.Second
	// maxClusterMessage bounds the message of a cluster in the status.
	maxClusterMessage = 512
)

// AlertRuleController renders each AlertRule, and in a second instance each FaultRule, into the data-plane clusters
// its selector picks: a metric rule as a VMRule, which vmalert there runs, a log rule as its key of the ConfigMap
// dataplane-log-rules, which dataplane-api's log rule module runs. Both carry the managed-by label and are not edited by hand there. The result per cluster is
// in status.clusters, which is the only record of where a rule may be: a cluster is recorded there before the rule
// is first written to it. A disabled rule, or a cluster the selector no longer picks, has its rendering removed.
type AlertRuleController struct {
	client.Client
	// hasMetric reports whether the metrics store of a cluster has series of one of names; nil asks none.
	hasMetric func(ctx context.Context, d dataPlane, names []string) (bool, error)
	// view wraps a new rule of the kind this instance renders; AlertRule when nil.
	view func() clusterRule
	// reader reads the rules from the API server rather than the cache, whose status may lag a patch of the last
	// reconcile and so leave out a cluster the rule was written to.
	reader client.Reader
	// clients returns what the controller writes through on a cluster.
	clients func(cluster string) (dataPlane, error)
	now     func() time.Time

	mu sync.Mutex
	// written is when each rule was last written to each cluster, at which generation, so a retry for a failed
	// cluster does not write the healthy ones again before alertRuleResync.
	written map[string]clusterWrite
}

type clusterWrite struct {
	generation int64
	at         time.Time
}

// SetupAlertRuleController registers the AlertRuleController with the manager.
func SetupAlertRuleController(mgr manager.Manager) error {
	r := &AlertRuleController{Client: mgr.GetClient(), hasMetric: queryHasMetric, reader: mgr.GetAPIReader(),
		clients: factoryClients(commonutils.NewObjectManagerSingleton())}
	return ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.AlertRule{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allRules)).
		Complete(r)
}

// SetupFaultRuleController registers the controller that renders the metric and log signals of the FaultRules.
func SetupFaultRuleController(mgr manager.Manager) error {
	r := &AlertRuleController{Client: mgr.GetClient(), hasMetric: queryHasMetric, reader: mgr.GetAPIReader(), view: newFaultRuleView,
		clients: factoryClients(commonutils.NewObjectManagerSingleton())}
	return ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.FaultRule{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allRules)).
		Complete(r)
}

// newRule wraps a new rule of the kind this instance renders.
func (r *AlertRuleController) newRule() clusterRule {
	if r.view != nil {
		return r.view()
	}
	return newAlertRuleView()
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
	names, err := r.newRule().list(ctx, r.Client)
	if err != nil {
		klog.Errorf("[alertrule] list rules: %v", err)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(names))
	for _, name := range names {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return requests
}

// Reconcile renders a rule into the clusters it selects and removes it from the others it was rendered into.
func (r *AlertRuleController) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	rule := r.newRule()
	if err := r.apiReader().Get(ctx, req.NamespacedName, rule.object()); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !rule.object().GetDeletionTimestamp().IsZero() {
		return r.delete(ctx, rule)
	}
	if controllerutil.AddFinalizer(rule.object(), rule.finalizer()) {
		if err := r.Update(ctx, rule.object()); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	original := rule.copy()
	pending, err := r.reconcileRule(ctx, rule)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	rule.observe()
	if err := r.patchStatus(ctx, original, rule); err != nil {
		return ctrlruntime.Result{}, err
	}
	if pending {
		return ctrlruntime.Result{RequeueAfter: alertRuleRetry}, nil
	}
	return ctrlruntime.Result{RequeueAfter: alertRuleResync}, nil
}

func (r *AlertRuleController) apiReader() client.Reader {
	if r.reader != nil {
		return r.reader
	}
	return r.Client
}

// patchStatus writes rule's status when it differs from original's.
func (r *AlertRuleController) patchStatus(ctx context.Context, original, rule clusterRule) error {
	if equality.Semantic.DeepEqual(original.status(), rule.status()) {
		return nil
	}
	return r.Status().Patch(ctx, rule.object(), client.MergeFrom(original.object()))
}

// reconcileRule writes the clusters' results into the rule's status and reports whether one is not synced. A cluster
// the rule has not been written to is recorded first, so a failed status patch afterwards cannot lose it.
func (r *AlertRuleController) reconcileRule(ctx context.Context, rule clusterRule) (bool, error) {
	var clusters []*v1.Cluster
	missing := map[string]bool{}
	if sel := rule.selector(); sel != nil {
		var err error
		if clusters, missing, err = selectedClusters(ctx, r.Client, sel); err != nil {
			return false, err
		}
		clusters = slices.DeleteFunc(clusters, func(c *v1.Cluster) bool { return !rule.runsOn(c.Name) })
	}
	name := rule.object().GetName()
	recorded := *rule.clusters()
	previous := make(map[string]v1.AlertRuleClusterStatus, len(recorded))
	for _, s := range recorded {
		previous[s.Name] = s
	}
	selected := map[string]bool{}
	planes := map[string]dataPlane{}
	var statuses []v1.AlertRuleClusterStatus
	pending, unrecorded := false, false
	for _, cluster := range clusters {
		on := cluster.Name
		selected[on] = true
		status := v1.AlertRuleClusterStatus{Name: on, Written: previous[on].Written}
		d, err := r.dataPlaneOf(on, missing[on])
		if err != nil {
			status.Message, pending = clusterMessage(err), true
		} else {
			planes[on] = d
			unrecorded = unrecorded || !status.Written
			status.Written = true
		}
		statuses = append(statuses, status)
	}
	for _, p := range recorded {
		if !selected[p.Name] && p.Written {
			statuses = append(statuses, p)
		}
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	if unrecorded {
		original := rule.copy()
		*rule.clusters() = recordOnly(statuses, previous)
		if err := r.patchStatus(ctx, original, rule); err != nil {
			return false, fmt.Errorf("record the clusters before writing to them: %w", err)
		}
	}

	out := statuses[:0]
	for _, status := range statuses {
		if !selected[status.Name] {
			if err := r.removeFrom(ctx, name, status.Name); err == nil {
				r.forget(name, status.Name)
				continue
			} else {
				status.Synced, status.Message = false,
					clusterMessage(fmt.Errorf("not selected any more, and the rule cannot be removed: %w", err))
				pending = true
			}
		} else if d, ok := planes[status.Name]; ok {
			prev := previous[status.Name]
			status.HasData = prev.HasData
			if prev.Synced && r.upToDate(rule, status.Name) {
				status.Synced = true
			} else if err := r.write(ctx, d, rule, status.Name); err != nil {
				status.Message, pending = clusterMessage(err), true
			} else {
				status.Synced = true
				status.HasData = r.lookForData(ctx, d, rule, status.Name)
			}
		}
		out = append(out, status)
	}
	*rule.clusters() = out
	return pending, nil
}

// lookForData reports whether a cluster has data for the rule, asked each time the rule is written, which is every
// alertRuleResync; nil when the rule reads no metric or the store does not answer.
func (r *AlertRuleController) lookForData(ctx context.Context, d dataPlane, rule clusterRule, cluster string) *bool {
	names := rule.metrics()
	if r.hasMetric == nil || len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, alertRuleClusterTimeout)
	defer cancel()
	has, err := r.hasMetric(ctx, d, names)
	if err != nil {
		klog.V(2).Infof("[alertrule] ask cluster %s for the metrics of %s: %v", cluster, rule.object().GetName(), err)
		return nil
	}
	return &has
}

// metricsStorePath is the query API of the data plane's metrics store, through the service proxy.
const metricsStorePath = "/api/v1/namespaces/" + v1.AlertNamespace + "/services/vmselect-dataplane:8481/proxy/select/0/prometheus/api/v1/query"

// queryHasMetric asks the metrics store for a series of the last hour.
func queryHasMetric(ctx context.Context, d dataPlane, names []string) (bool, error) {
	quoted := make([]string, 0, len(names))
	for _, n := range names {
		quoted = append(quoted, regexp.QuoteMeta(n))
	}
	query := fmt.Sprintf("count(last_over_time({__name__=~%q}[1h]))", strings.Join(quoted, "|"))
	raw, err := d.kube.CoreV1().RESTClient().Get().AbsPath(metricsStorePath).Param("query", query).DoRaw(ctx)
	if err != nil {
		return false, err
	}
	var out struct {
		Status string `json:"status"`
		Data   struct {
			Result []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Status != "success" {
		return false, fmt.Errorf("the metrics store answers %q: %v", out.Status, err)
	}
	return len(out.Data.Result) > 0, nil
}

// recordOnly is the status that records every cluster of statuses as written while keeping the earlier result of
// each: what is patched before the writes.
func recordOnly(statuses []v1.AlertRuleClusterStatus, previous map[string]v1.AlertRuleClusterStatus) []v1.AlertRuleClusterStatus {
	out := make([]v1.AlertRuleClusterStatus, 0, len(statuses))
	for _, s := range statuses {
		p, ok := previous[s.Name]
		if !ok {
			p = v1.AlertRuleClusterStatus{Name: s.Name, Message: "being written"}
		}
		p.Written = p.Written || s.Written
		out = append(out, p)
	}
	return out
}

// dataPlaneOf returns the clients of a selected cluster, or why the rule cannot be written to it.
func (r *AlertRuleController) dataPlaneOf(cluster string, missing bool) (dataPlane, error) {
	if missing {
		return dataPlane{}, fmt.Errorf("the cluster does not exist")
	}
	return r.clients(cluster)
}

// write writes rule to a cluster within alertRuleClusterTimeout and remembers when it did.
func (r *AlertRuleController) write(ctx context.Context, d dataPlane, rule clusterRule, cluster string) error {
	ctx, cancel := context.WithTimeout(ctx, alertRuleClusterTimeout)
	defer cancel()
	name := rule.object().GetName()
	if err := rule.syncTo(ctx, d, cluster); err != nil {
		r.forget(name, cluster)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.written == nil {
		r.written = map[string]clusterWrite{}
	}
	r.written[name+"/"+cluster] = clusterWrite{generation: rule.object().GetGeneration(), at: r.clock()}
	return nil
}

// upToDate reports whether this process wrote the rule as it is now to the cluster within alertRuleResync.
func (r *AlertRuleController) upToDate(rule clusterRule, cluster string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.written[rule.object().GetName()+"/"+cluster]
	return ok && w.generation == rule.object().GetGeneration() && r.clock().Sub(w.at) < alertRuleResync
}

func (r *AlertRuleController) forget(rule, cluster string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.written, rule+"/"+cluster)
}

func (r *AlertRuleController) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// removeFrom removes the rule from a cluster within alertRuleClusterTimeout; a cluster that no longer exists holds
// nothing to remove.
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
	ctx, cancel := context.WithTimeout(ctx, alertRuleClusterTimeout)
	defer cancel()
	return d.remove(ctx, rule)
}

// delete removes the rule from every cluster it was written to, each on its own: the clusters it is removed from
// leave the status, the others stay with the reason, and the rule goes once none is left. A cluster the rule was
// never written to holds nothing.
func (r *AlertRuleController) delete(ctx context.Context, rule clusterRule) (ctrlruntime.Result, error) {
	name := rule.object().GetName()
	if !controllerutil.ContainsFinalizer(rule.object(), rule.finalizer()) {
		return ctrlruntime.Result{}, nil
	}
	original := rule.copy()
	var left []v1.AlertRuleClusterStatus
	for _, c := range *rule.clusters() {
		if !c.Written {
			continue
		}
		if err := r.removeFrom(ctx, name, c.Name); err != nil {
			klog.Warningf("[alertrule] remove %s from cluster %s: %v", name, c.Name, err)
			left = append(left, v1.AlertRuleClusterStatus{Name: c.Name, Written: true,
				Message: clusterMessage(fmt.Errorf("the rule is deleted and cannot be removed: %w", err))})
			continue
		}
		r.forget(name, c.Name)
	}
	if len(left) > 0 {
		*rule.clusters() = left
		if err := r.patchStatus(ctx, original, rule); err != nil {
			return ctrlruntime.Result{}, err
		}
		return ctrlruntime.Result{RequeueAfter: alertRuleRetry}, nil
	}
	controllerutil.RemoveFinalizer(rule.object(), rule.finalizer())
	return ctrlruntime.Result{}, r.Update(ctx, rule.object())
}

// clusterMessage is err as a cluster's message in the status, bounded to maxClusterMessage bytes.
func clusterMessage(err error) string {
	msg := err.Error()
	if len(msg) > maxClusterMessage {
		msg = msg[:maxClusterMessage]
	}
	return msg
}
