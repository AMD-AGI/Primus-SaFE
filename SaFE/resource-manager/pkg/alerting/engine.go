/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

const (
	// faultInterval is how often the Faults are compared with the signals, and faultDelay how soon after a node or a rule
	// changed, so that the changes of a moment are looked at once.
	faultInterval = 30 * time.Second
	faultDelay    = time.Second
	// maxOpenFaults bounds the open Faults of a rule on a cluster: a rule that has more is wrong.
	maxOpenFaults = 200
	// maxAffected bounds the workloads a Fault lists.
	maxAffected = 100
)

// FaultEngine makes the Faults of the FaultRules about nodes: one per rule and node, open while a signal of the rule
// holds and until every one has been gone for the rule's recoverAfter. It decides which of them isolate their node, and
// works that out anew every round, so a changed rule takes effect on the open Faults too. The FaultReconciler sets and
// removes the taints. Everything it knows is in the Fault objects, so a restart goes on where it was.
type FaultEngine struct {
	*alertWatchers
	now  func() time.Time
	wake chan struct{}
	// gpusMissing is since when each node has had fewer GPUs than its flavor.
	gpusMissing map[string]time.Time
}

// NewFaultEngine builds an engine; c reads and writes the management cluster's objects.
func NewFaultEngine(c client.Client, clients clusterClients) *FaultEngine {
	return &FaultEngine{alertWatchers: newAlertWatchers(c, clients, 0), now: time.Now, wake: make(chan struct{}, 1),
		gpusMissing: map[string]time.Time{}}
}

// SetupFaultEngine adds the engine to the manager. It does not depend on the database or on notifications, since the
// isolation of a node must not.
func SetupFaultEngine(ctx context.Context, mgr manager.Manager) error {
	e := NewFaultEngine(mgr.GetClient(), factoryClients(commonutils.NewObjectManagerSingleton()))
	for obj, changed := range map[client.Object]func(old, new any) bool{
		// A virtual node may be gone within a round, and failover starts from the Fault of a node that is not ready.
		&v1.Node{}:      nodeConditionsChanged,
		&v1.FaultRule{}: func(old, new any) bool { return old.(*v1.FaultRule).Generation != new.(*v1.FaultRule).Generation },
	} {
		informer, err := mgr.GetCache().GetInformer(ctx, obj)
		if err != nil {
			return err
		}
		if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{UpdateFunc: func(old, new any) {
			if changed(old, new) {
				e.Wake()
			}
		}}); err != nil {
			return err
		}
	}
	return mgr.Add(e)
}

// nodeConditionsChanged reports whether a condition of a node came, went or changed its status.
func nodeConditionsChanged(old, new any) bool {
	a, b := old.(*v1.Node).Status.Conditions, new.(*v1.Node).Status.Conditions
	return !slices.EqualFunc(a, b, func(x, y corev1.NodeCondition) bool { return x.Type == y.Type && x.Status == y.Status })
}

// NeedLeaderElection makes the manager run the engine on the leader only.
func (e *FaultEngine) NeedLeaderElection() bool { return true }

// Wake asks for a round before the next tick.
func (e *FaultEngine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Start runs the rounds until ctx ends.
func (e *FaultEngine) Start(ctx context.Context) error {
	defer e.stopAll()
	ticker := time.NewTicker(faultInterval)
	defer ticker.Stop()
	for {
		e.syncWatchers(ctx)
		if err := e.round(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("[fault-engine] %v; the next round tries again", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-e.wake:
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(faultDelay):
			}
		}
	}
}

// openFault is a Fault as this round leaves it: a new one while fault has no UID.
type openFault struct {
	rule *v1.FaultRule
	// spec is the rule's on the cluster, with its overrides.
	spec *v1.FaultRuleSpec
	node *v1.Node
	// fault is the object as it is stored, status what it becomes.
	fault  *v1.Fault
	status *v1.FaultStatus
	// end is why the Fault ends now.
	end string
	// isolate and reason are what decideIsolation decided.
	isolate bool
	reason  string
}

// began is when the Fault began.
func (f *openFault) began() time.Time {
	if !f.fault.CreationTimestamp.IsZero() {
		return f.fault.CreationTimestamp.Time
	}
	var first time.Time
	for _, s := range f.status.Signals {
		if first.IsZero() || s.StartsAt.Time.Before(first) {
			first = s.StartsAt.Time
		}
	}
	return first
}

// round compares the Faults of every cluster with the signals. A cluster that fails does not hold up the others.
func (e *FaultEngine) round(ctx context.Context) error {
	rules, faults := &v1.FaultRuleList{}, &v1.FaultList{}
	if err := e.client.List(ctx, rules); err != nil {
		return fmt.Errorf("list the rules: %w", err)
	}
	if err := e.client.List(ctx, faults); err != nil {
		return fmt.Errorf("list the faults: %w", err)
	}
	if len(rules.Items) == 0 && !slices.ContainsFunc(faults.Items, func(f v1.Fault) bool { return f.IsFromRule() }) {
		return nil
	}
	clusters, nodes := &v1.ClusterList{}, &v1.NodeList{}
	if err := e.client.List(ctx, clusters); err != nil {
		return fmt.Errorf("list the clusters: %w", err)
	}
	if err := e.client.List(ctx, nodes); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	silences, err := e.activeSilences(ctx, e.now())
	if err != nil {
		return fmt.Errorf("list the silences: %w", err)
	}
	nodesOf := map[string][]v1.Node{}
	known := map[string]bool{}
	for _, n := range nodes.Items {
		known[n.Name] = true
		if cluster := n.GetSpecCluster(); cluster != "" && n.DeletionTimestamp.IsZero() {
			nodesOf[cluster] = append(nodesOf[cluster], n)
		}
	}
	for name := range e.gpusMissing {
		if !known[name] {
			delete(e.gpusMissing, name)
		}
	}
	var errs []error
	for i := range faults.Items {
		if err := e.recordWorkload(ctx, &faults.Items[i]); err != nil {
			errs = append(errs, fmt.Errorf("fault %s: %w", faults.Items[i].Name, err))
		}
	}
	withoutSubject, notRecorded := map[string]int32{}, map[string]int32{}
	for i := range clusters.Items {
		c := &clusters.Items[i]
		if !c.DeletionTimestamp.IsZero() || c.IsInDeletion() {
			continue
		}
		if err := e.syncCluster(ctx, c, rules.Items, faults.Items, nodesOf[c.Name], silences, withoutSubject, notRecorded); err != nil {
			errs = append(errs, fmt.Errorf("cluster %s: %w", c.Name, err))
		}
	}
	for i := range rules.Items {
		r := &rules.Items[i]
		if r.Status.SignalsWithoutSubject == withoutSubject[r.Name] && r.Status.FaultsNotRecorded == notRecorded[r.Name] {
			continue
		}
		changed := r.DeepCopy()
		changed.Status.SignalsWithoutSubject, changed.Status.FaultsNotRecorded = withoutSubject[r.Name], notRecorded[r.Name]
		if err := e.client.Status().Patch(ctx, changed, client.MergeFrom(r)); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("status of rule %s: %w", r.Name, err))
		}
	}
	return errors.Join(errs...)
}

// recordWorkload ends the Fault of a workload the platform ended, which the job-manager made: it is a record from the
// start.
func (e *FaultEngine) recordWorkload(ctx context.Context, f *v1.Fault) error {
	w := f.Spec.Workload
	if w == nil || !f.IsFromRule() || !f.DeletionTimestamp.IsZero() {
		return nil
	}
	status := f.Status.DeepCopy()
	status.EndReason = v1.FaultEndWorkloadEnded
	status.Signals = []v1.FaultSignal{{Source: w.Signal, Kind: v1.FaultSignalFailureCause, StartsAt: w.EndedAt, EndsAt: &w.EndedAt, Message: string(w.Cause)}}
	if err := e.saveStatus(ctx, f, status); err != nil {
		return client.IgnoreNotFound(err)
	}
	return client.IgnoreNotFound(e.client.Delete(ctx, f))
}

// signalAlerts are the alerts of the FaultRules on a cluster, by rule, signal and node. seen is false while the alerts
// of the cluster are not known.
type signalAlerts struct {
	seen bool
	at   map[string][]*v1.Alert
}

func signalKey(rule, source, node string) string { return rule + "/" + source + "/" + node }

// clusterAlerts reads the alerts of a cluster, and adds to withoutSubject, by rule, the firing ones that name no node of
// it.
func (e *FaultEngine) clusterAlerts(cluster string, rules []v1.FaultRule, nodes []v1.Node, withoutSubject map[string]int32) (signalAlerts, error) {
	w := e.watcherOf(cluster)
	if w == nil || w.synced != nil && !w.synced() {
		return signalAlerts{}, nil
	}
	alerts, err := w.lister.List(labels.Everything())
	if err != nil {
		return signalAlerts{}, err
	}
	names, aboutNodes := map[string]bool{}, map[string]bool{}
	for i := range nodes {
		names[nodes[i].GetK8sNodeName()] = true
	}
	for i := range rules {
		aboutNodes[rules[i].Name] = rules[i].Spec.Subject.Kind == v1.FaultSubjectNode
	}
	out := signalAlerts{seen: true, at: map[string][]*v1.Alert{}}
	for _, a := range alerts {
		if !isFaultSignal(a) || !aboutNodes[a.Status.Rule] {
			continue
		}
		node := nodeOf(a)
		if node == "" || !names[node] {
			if a.Status.State == v1.AlertStateFiring {
				withoutSubject[a.Status.Rule]++
			}
			continue
		}
		key := signalKey(a.Status.Rule, a.Status.Labels[v1.FaultSourceLabel], node)
		out.at[key] = append(out.at[key], a)
	}
	return out, nil
}

func (e *FaultEngine) syncCluster(ctx context.Context, cluster *v1.Cluster, rules []v1.FaultRule, faults []v1.Fault, nodes []v1.Node,
	silences []v1.AlertSilence, withoutSubject, notRecorded map[string]int32) error {
	alerts, err := e.clusterAlerts(cluster.Name, rules, nodes, withoutSubject)
	if err != nil {
		return fmt.Errorf("list the alerts: %w", err)
	}
	now := metav1.NewTime(e.now().UTC().Truncate(time.Second))
	stored, byName := map[string]*v1.Fault{}, map[string]*v1.Node{}
	for i := range faults {
		if f := &faults[i]; f.Spec.Node != nil && f.Spec.Node.ClusterName == cluster.Name {
			stored[f.Name] = f
		}
	}
	for i := range nodes {
		byName[nodes[i].Name] = &nodes[i]
	}

	var open []*openFault
	current := map[string]bool{}
	for i := range rules {
		rule := &rules[i]
		if rule.Spec.Subject.Kind != v1.FaultSubjectNode || !rule.DeletionTimestamp.IsZero() || !rule.SelectsCluster(cluster) {
			continue
		}
		spec := rule.SpecFor(cluster.Name)
		if spec.Disabled {
			continue
		}
		var added []*openFault
		count := 0
		for j := range nodes {
			node := &nodes[j]
			name := commonfaults.GenerateFaultId(node.Name, rule.RuleID())
			f := stored[name]
			if f != nil && !f.DeletionTimestamp.IsZero() {
				continue
			}
			o := e.judge(rule, spec, node, f, alerts, now)
			switch {
			case o == nil:
			case f == nil:
				o.fault.Name = name
				added = append(added, o)
			default:
				current[name] = true
				open = append(open, o)
				count++
			}
		}
		if over := count + len(added) - maxOpenFaults; over > 0 && len(added) > 0 {
			keep := max(len(added)-over, 0)
			klog.Warningf("[fault-engine] rule %s has %d open faults on cluster %s, the most it may have: %d more are not recorded",
				rule.Name, maxOpenFaults, cluster.Name, len(added)-keep)
			notRecorded[rule.Name] += int32(len(added) - keep)
			added = added[:keep]
		}
		open = append(open, added...)
	}
	// The Faults whose rule is gone, is disabled, or no longer applies to the cluster.
	for name, f := range stored {
		if f.IsFromRule() && !current[name] && f.DeletionTimestamp.IsZero() {
			if node := byName[f.Spec.Node.AdminName]; node != nil {
				open = append(open, &openFault{rule: &v1.FaultRule{Spec: v1.FaultRuleSpec{ID: f.Spec.MonitorId}}, spec: &v1.FaultRuleSpec{}, node: node,
					fault: f, status: f.Status.DeepCopy(), end: v1.FaultEndRuleDisabled})
			}
		}
	}
	sort.SliceStable(open, func(i, j int) bool { return open[i].fault.Name < open[j].fault.Name })
	decideIsolation(cluster.Name, nodes, open, silences)
	if err := e.recordAffected(ctx, cluster.Name, open); err != nil {
		return fmt.Errorf("list the workloads: %w", err)
	}
	var errs []error
	for _, o := range open {
		if err := e.save(ctx, cluster.Name, o, now); err != nil {
			errs = append(errs, fmt.Errorf("fault %s: %w", o.fault.Name, err))
		}
	}
	return errors.Join(errs...)
}

// recordAffected notes, in each new Fault, the workloads that run on its node now. Whoever tells the owners looks at them
// again, when it is known whether the node came back.
func (e *FaultEngine) recordAffected(ctx context.Context, cluster string, open []*openFault) error {
	on := map[string][]*openFault{}
	for _, o := range open {
		if o.fault.UID == "" && o.end == "" {
			on[o.node.Name] = append(on[o.node.Name], o)
		}
	}
	if len(on) == 0 {
		return nil
	}
	workloads := &v1.WorkloadList{}
	if err := e.client.List(ctx, workloads); err != nil {
		return err
	}
	sort.Slice(workloads.Items, func(i, j int) bool { return workloads.Items[i].Name < workloads.Items[j].Name })
	for i := range workloads.Items {
		w := &workloads.Items[i]
		if w.IsEnd() || v1.GetClusterId(w) != cluster {
			continue
		}
		for node, faults := range on {
			if !commonworkload.RunsOnNode(w, node) {
				continue
			}
			for _, o := range faults {
				if o.status.AffectedCount++; len(o.status.Affected) < maxAffected {
					o.status.Affected = append(o.status.Affected, v1.FaultAffectedWorkload{ID: w.Name, UID: string(w.UID), Kind: w.SpecKind(),
						Workspace: w.Spec.Workspace, OwnerID: v1.GetUserId(w), Owner: v1.GetUserName(w), Unattended: commonworkload.IsUnattended(w)})
				}
			}
		}
	}
	return nil
}

// judge reads the signals of a rule on a node and returns its Fault as they leave it, nil when there is none. A Fault
// that was made from the fault ConfigMap before the rule judged its condition is taken over as it is, so its node is not
// released in between.
func (e *FaultEngine) judge(rule *v1.FaultRule, spec *v1.FaultRuleSpec, node *v1.Node, f *v1.Fault, alerts signalAlerts, now metav1.Time) *openFault {
	o := &openFault{rule: rule, spec: spec, node: node, fault: f, status: &v1.FaultStatus{}}
	if f == nil {
		o.fault = &v1.Fault{}
	} else {
		o.status = f.Status.DeepCopy()
	}
	readings := map[string]reading{}
	for i := range spec.Sources {
		s := &spec.Sources[i]
		// Only that it is not ready is recorded of a virtual node, which failover starts from.
		if commonfaults.IsVirtual(node) && (s.NodeCondition == nil || s.NodeCondition.Type != string(corev1.NodeReady)) {
			continue
		}
		prev := signalOf(o.status, s.Name)
		switch {
		case s.NodeCondition != nil && s.NodeCondition.Type == v1.NodeConditionGPUMissing:
			readings[s.Name] = readGPUs(s.NodeCondition, node, prev, e.gpusMissing, now.Time)
		case s.NodeCondition != nil:
			readings[s.Name] = readCondition(s.NodeCondition, node, prev, now.Time)
		case !alerts.seen:
			readings[s.Name] = reading{state: signalLost}
		default:
			readings[s.Name] = readAlerts(s, alerts.at[signalKey(rule.Name, s.Name, node.GetK8sNodeName())], prev, now.Time)
		}
	}
	active := applyReadings(o.status, spec, readings, now)
	if active {
		o.status.RecoveredAt = nil
		return o
	}
	if f == nil {
		return nil
	}
	if o.status.RecoveredAt == nil {
		o.status.RecoveredAt = &now
	}
	wait, ends := spec.RecoverWait()
	switch {
	case f.Spec.StoppedBy != "":
		o.end = v1.FaultEndStopped
	case ends && now.Sub(o.status.RecoveredAt.Time) >= wait:
		o.end = v1.FaultEndRecovered
	}
	return o
}

// save writes a Fault: a new one, what changed of another, or its end.
func (e *FaultEngine) save(ctx context.Context, cluster string, o *openFault, now metav1.Time) error {
	wasIsolated := commonfaults.HasTaintAction(o.fault.Spec.Action)
	if o.end != "" {
		o.status.EndReason = o.end
		if wasIsolated || o.status.IsolatedAt != nil && o.status.ReleasedAt == nil {
			o.status.ReleasedAt = &now
		}
		if err := e.saveStatus(ctx, o.fault, o.status); err != nil {
			return client.IgnoreNotFound(err)
		}
		if err := e.client.Delete(ctx, o.fault); err != nil {
			return client.IgnoreNotFound(err)
		}
		klog.Infof("[fault-engine] fault %s of cluster %s ended: %s", o.fault.Name, cluster, o.end)
		return nil
	}
	switch {
	case o.isolate && !wasIsolated:
		o.status.IsolatedAt, o.status.ReleasedAt = &now, nil
	case o.isolate && o.status.IsolatedAt == nil:
		o.status.IsolatedAt = o.fault.CreationTimestamp.DeepCopy()
	// Stopping a Fault takes its action away before the engine sees it.
	case !o.isolate && (wasIsolated || o.status.IsolatedAt != nil && o.status.ReleasedAt == nil):
		o.status.ReleasedAt = &now
	}
	spec := o.newSpec(cluster)
	if o.fault.UID == "" {
		f := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: o.fault.Name}, Spec: spec}
		v1.SetLabel(f, v1.ClusterIdLabel, cluster)
		v1.SetLabel(f, v1.NodeIdLabel, o.node.Name)
		if err := e.client.Create(ctx, f); apierrors.IsAlreadyExists(err) {
			return nil
		} else if err != nil {
			return err
		}
		rmmetrics.FaultCreatedTotal.WithLabelValues(spec.MonitorId).Inc()
		klog.Infof("[fault-engine] created fault %s of rule %s on cluster %s, action %q, not isolated because %q", f.Name, o.rule.Name, cluster,
			spec.Action, spec.NotIsolatedReason)
		return e.saveStatus(ctx, f, o.status)
	}
	stored := o.fault
	if !equality.Semantic.DeepEqual(stored.Spec, spec) {
		changed := stored.DeepCopy()
		changed.Spec = spec
		if err := e.client.Patch(ctx, changed, client.MergeFrom(stored)); err != nil {
			return client.IgnoreNotFound(err)
		}
		if stored.Spec.Action != spec.Action || stored.Spec.NotIsolatedReason != spec.NotIsolatedReason {
			klog.Infof("[fault-engine] fault %s of cluster %s: action %q, not isolated because %q", stored.Name, cluster, spec.Action, spec.NotIsolatedReason)
		}
		stored = changed
	}
	return client.IgnoreNotFound(e.saveStatus(ctx, stored, o.status))
}

// saveStatus writes a Fault's status when it changed. The phase and its time are the FaultReconciler's.
func (e *FaultEngine) saveStatus(ctx context.Context, stored *v1.Fault, status *v1.FaultStatus) error {
	changed := stored.DeepCopy()
	changed.Status = *status.DeepCopy()
	changed.Status.Phase, changed.Status.UpdateTime = stored.Status.Phase, stored.Status.UpdateTime
	if equality.Semantic.DeepEqual(stored.Status, changed.Status) {
		return nil
	}
	return e.client.Status().Patch(ctx, changed, client.MergeFrom(stored))
}

// newSpec is the spec of the Fault after the round.
func (o *openFault) newSpec(cluster string) v1.FaultSpec {
	_, ends := o.spec.RecoverWait()
	spec := v1.FaultSpec{
		MonitorId: o.rule.RuleID(), Message: o.message(), Node: &v1.FaultNode{ClusterName: cluster, AdminName: o.node.Name},
		IsAutoRepairEnabled: ends, Source: v1.FaultSourceRule, Rule: o.rule.Name, Severity: string(o.spec.Severity),
		CheckIds: slices.Clone(o.fault.Spec.CheckIds), NotIsolatedReason: o.reason,
		StoppedBy: o.fault.Spec.StoppedBy, StoppedAt: o.fault.Spec.StoppedAt,
	}
	if o.isolate {
		spec.Action = common.TaintAction
	}
	for _, sig := range o.status.Signals {
		if s := o.spec.Source(sig.Source); s != nil && s.NodeCondition != nil && s.NodeCondition.Check != "" && !slices.Contains(spec.CheckIds, s.NodeCondition.Check) {
			spec.CheckIds = append(spec.CheckIds, s.NodeCondition.Check)
		}
	}
	return spec
}

// message says what is broken: the rule's description, and the signal the node is isolated for, else the first.
func (o *openFault) message() string {
	title := o.spec.Description
	if title == "" {
		title = o.rule.Name
	}
	sig := signalOf(o.status, o.status.IsolationSource)
	if sig == nil && len(o.status.Signals) > 0 {
		sig = &o.status.Signals[0]
	}
	switch {
	case sig != nil && sig.Message != "":
		return alerting.Truncate(title+": "+sig.Message, 256)
	case sig == nil && o.fault.Spec.Message != "":
		return o.fault.Spec.Message
	}
	return alerting.Truncate(title, 256)
}
