/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const (
	// faultInterval is how often the Faults are compared with the alerts.
	faultInterval = 30 * time.Second
	// faultRecoverAfter is how long every alert of a Fault must have been resolved before it ends, so an alert that
	// comes and goes does not isolate and release its node each time.
	faultRecoverAfter = 5 * time.Minute
	// maxFaultAlerts bounds the alerts a Fault lists.
	maxFaultAlerts = 50
	// isolationWindow is the hour the hourly limit counts over.
	isolationWindow = time.Hour
	// maxHourlyRecords bounds the records read for the hourly limit: over it the limit is reached anyway.
	maxHourlyRecords = 1000
)

// hourlyIsolationLimit is how many of n nodes alerts may isolate within an hour: a tenth, but 2 at least and 10 at most.
func hourlyIsolationLimit(n int) int { return min(max(n/10, 2), 10) }

// clusterIsolationLimit is how many of n nodes may be isolated for alerts to isolate another: a fifth, with that one.
func clusterIsolationLimit(n int) int { return n / 5 }

// runFaults compares the Faults with the alerts every faultInterval until ctx ends.
func (d *Dispatcher) runFaults(ctx context.Context) {
	ticker := time.NewTicker(faultInterval)
	defer ticker.Stop()
	for {
		if err := d.syncFaults(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("[alert-fault] %v; the next round tries again", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// syncFaults makes the Faults the alerts of the rules with a fault block ask for, and ends those whose alerts have
// resolved, on every cluster whose alerts are known. While a cluster's informer has not synced its Faults are left as
// they are, and one that lost its cluster keeps the alerts it last saw: not seeing an alert is not its recovery.
func (d *Dispatcher) syncFaults(ctx context.Context) error {
	ruleList := &v1.AlertRuleList{}
	if err := d.client.List(ctx, ruleList); err != nil {
		return fmt.Errorf("list the rules: %w", err)
	}
	faultList := &v1.FaultList{}
	if err := d.client.List(ctx, faultList); err != nil {
		return fmt.Errorf("list the faults: %w", err)
	}
	rules := make(map[string]*v1.AlertRule, len(ruleList.Items))
	wanted := false
	for i := range ruleList.Items {
		r := &ruleList.Items[i]
		rules[r.Name] = r
		wanted = wanted || r.Spec.Fault != nil || r.Status.AlertsWithoutNode != 0
	}
	if !wanted && !slices.ContainsFunc(faultList.Items, func(f v1.Fault) bool { return f.IsFromAlerts() }) {
		return nil
	}
	var errs []string
	withoutNode := map[string]int32{}
	for _, cluster := range d.syncedClusters() {
		if err := d.syncClusterFaults(ctx, cluster, rules, faultList.Items, withoutNode); err != nil {
			errs = append(errs, fmt.Sprintf("cluster %s: %v", cluster, err))
		}
	}
	for name, r := range rules {
		if r.Status.AlertsWithoutNode == withoutNode[name] {
			continue
		}
		changed := r.DeepCopy()
		changed.Status.AlertsWithoutNode = withoutNode[name]
		if err := d.client.Status().Patch(ctx, changed, client.MergeFrom(r)); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Sprintf("status of rule %s: %v", name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("sync the faults: %s", strings.Join(errs, "; "))
	}
	return nil
}

// syncedClusters are the clusters whose alerts are known, by name.
func (d *Dispatcher) syncedClusters() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for name, w := range d.watchers {
		if w.synced == nil || w.synced() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// faultGroup is the alerts of one rule on one node, which make one Fault.
type faultGroup struct {
	rule   string
	node   *v1.Node
	alerts []*v1.Alert
}

// syncClusterFaults does one cluster of syncFaults, and adds to withoutNode, by rule, the firing alerts that name no
// node of the cluster.
func (d *Dispatcher) syncClusterFaults(ctx context.Context, cluster string, rules map[string]*v1.AlertRule, all []v1.Fault,
	withoutNode map[string]int32) error {
	w := d.watcherOf(cluster)
	if w == nil {
		return nil
	}
	alerts, err := w.lister.List(labels.Everything())
	if err != nil {
		return err
	}
	nodeList := &v1.NodeList{}
	if err := d.client.List(ctx, nodeList, client.MatchingLabels{v1.ClusterIdLabel: cluster}); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	nodes := make(map[string]*v1.Node, len(nodeList.Items))
	for i := range nodeList.Items {
		if name := nodeList.Items[i].GetK8sNodeName(); name != "" {
			nodes[name] = &nodeList.Items[i]
		}
	}

	groups := map[string]*faultGroup{}
	for _, a := range alerts {
		st := a.Status
		// Only the alerts of the AlertRule carry its name as the rule label, which other senders cannot be told by.
		if st.Rule == "" || st.Labels["rule"] != st.Rule {
			continue
		}
		node := nodes[nodeOf(a)]
		if node == nil {
			if r := rules[st.Rule]; st.State == v1.AlertStateFiring && runsOn(r, cluster) && r.Spec.Fault != nil {
				withoutNode[st.Rule]++
			}
			continue
		}
		name := commonfaults.GenerateFaultId(node.Name, commonfaults.AlertMonitorId(st.Rule))
		g := groups[name]
		if g == nil {
			g = &faultGroup{rule: st.Rule, node: node}
			groups[name] = g
		}
		g.alerts = append(g.alerts, a)
	}

	var held []heldBack
	var errs []string
	fail := func(name string, err error) { errs = append(errs, fmt.Sprintf("fault %s: %v", name, err)) }
	existing := map[string]bool{}
	for i := range all {
		f := &all[i]
		existing[f.Name] = true
		if !f.IsFromAlerts() || f.Spec.Node == nil || f.Spec.Node.ClusterName != cluster || !f.DeletionTimestamp.IsZero() {
			continue
		}
		var of []*v1.Alert
		if g := groups[f.Name]; g != nil {
			of = g.alerts
		}
		rule := rules[commonfaults.RuleOfMonitorId(f.Spec.MonitorId)]
		updated, err := d.updateFault(ctx, cluster, f, of, rule)
		if err != nil {
			fail(f.Name, err)
			continue
		}
		held = appendHeldBack(held, updated, of, rule)
		held = appendOnlyStale(held, updated, of, rule, nodeList.Items)
	}

	names := make([]string, 0, len(groups))
	for name := range groups {
		if !existing[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	silences, err := d.activeSilences(ctx, d.now())
	if err != nil {
		return fmt.Errorf("list the silences: %w", err)
	}
	var budget *isolationBudget
	for _, name := range names {
		g := groups[name]
		rule := rules[g.rule]
		if !runsOn(rule, cluster) || rule.Spec.Fault == nil {
			continue
		}
		firing := firingUnsilenced(cluster, g.alerts, silences)
		if len(firing) == 0 {
			continue
		}
		if budget == nil && rule.Spec.Fault.Action != "" {
			// Without the count no Fault is made this round: made now, it would never isolate its node.
			if budget, err = d.newIsolationBudget(ctx, cluster, nodeList.Items, all); err != nil {
				fail(name, err)
				continue
			}
		}
		f, err := d.createFault(ctx, cluster, name, g, firing, rule, budget)
		if err != nil {
			fail(name, err)
			continue
		}
		held = appendHeldBack(held, f, firing, rule)
	}
	if err := d.notifyHeldBack(ctx, cluster, held); err != nil {
		errs = append(errs, fmt.Sprintf("tell of the nodes that are not isolated: %v", err))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// runsOn reports whether a rule is evaluated on a cluster now, so its alerts there are kept up to date.
func runsOn(rule *v1.AlertRule, cluster string) bool {
	return rule != nil && rule.DeletionTimestamp.IsZero() && !rule.Spec.Disabled &&
		slices.ContainsFunc(rule.Status.Clusters, func(c v1.AlertRuleClusterStatus) bool { return c.Name == cluster && c.Written })
}

// firingUnsilenced are the alerts that fire and that no silence matches, by name. A silence, mostly for maintenance,
// keeps an alert from making a Fault; one already made is not affected.
func firingUnsilenced(cluster string, alerts []*v1.Alert, silences []v1.AlertSilence) []*v1.Alert {
	var out []*v1.Alert
	for _, a := range alerts {
		if a.Status.State == v1.AlertStateFiring && !silencedBy(silences, alertLabels(cluster, a)) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// createFault makes the Fault of a rule's alerts on a node, with the rule's action unless a limit or the node's kind
// keeps it from being isolated. It returns nil when the Fault was made meanwhile.
func (d *Dispatcher) createFault(ctx context.Context, cluster, name string, g *faultGroup, firing []*v1.Alert, rule *v1.AlertRule,
	budget *isolationBudget) (*v1.Fault, error) {
	spec := v1.FaultSpec{
		MonitorId:           commonfaults.AlertMonitorId(rule.Name),
		Message:             alerting.Truncate(rule.Name+": "+firing[0].Status.Message, 256),
		Node:                &v1.FaultNode{ClusterName: cluster, AdminName: g.node.Name},
		IsAutoRepairEnabled: rule.Spec.Fault.IsAutoRepair(),
		Source:              v1.FaultSourceAlert,
		Severity:            string(rule.Spec.Severity),
	}
	switch {
	case rule.Spec.Fault.Action == "":
		spec.NotIsolatedReason = v1.FaultNoAction
	case isVirtual(g.node):
		spec.NotIsolatedReason = v1.FaultVirtualNode
	default:
		spec.NotIsolatedReason = budget.refuse(g.node.Name)
	}
	if spec.NotIsolatedReason == "" {
		spec.Action = rule.Spec.Fault.Action
	}
	f := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	v1.SetLabel(f, v1.ClusterIdLabel, cluster)
	v1.SetLabel(f, v1.NodeIdLabel, g.node.Name)
	if err := d.client.Create(ctx, f); apierrors.IsAlreadyExists(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if spec.Action != "" {
		budget.isolate(g.node.Name)
	}
	klog.Infof("[alert-fault] created fault %s of rule %s on node %s of cluster %s, action %q, not isolated because %q",
		name, rule.Name, g.node.Name, cluster, spec.Action, spec.NotIsolatedReason)
	return d.updateFault(ctx, cluster, f, g.alerts, rule)
}

// isVirtual reports whether a node is a virtual-kubelet node, whose taints in SaFE do not reach the cluster.
func isVirtual(node *v1.Node) bool {
	return node.IsExternal() || node.Labels[v1.VirtualKubeletTypeLabelKey] == v1.VirtualKubeletTypeLabelValue
}

// updateFault records the alerts of a Fault and deletes one whose alerts have been resolved for faultRecoverAfter, whose
// finalizer then releases the node. One that isolates its node without auto repair stays until it is stopped. It
// returns the Fault as it is now, nil when it is gone.
func (d *Dispatcher) updateFault(ctx context.Context, cluster string, f *v1.Fault, alerts []*v1.Alert, rule *v1.AlertRule) (*v1.Fault, error) {
	now := metav1.NewTime(d.now().UTC().Truncate(time.Second))
	changed := f.DeepCopy()
	open := recordAlerts(&changed.Status, cluster, alerts, runsOn(rule, cluster), now)
	switch {
	case open:
		changed.Status.RecoveredAt = nil
	case changed.Status.RecoveredAt == nil:
		changed.Status.RecoveredAt = &now
	}
	if !equality.Semantic.DeepEqual(f.Status, changed.Status) {
		if err := d.client.Status().Patch(ctx, changed, client.MergeFrom(f)); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
	}
	if open || (f.Spec.Action != "" && !f.Spec.IsAutoRepairEnabled) || now.Sub(changed.Status.RecoveredAt.Time) < faultRecoverAfter {
		return changed, nil
	}
	if err := d.client.Delete(ctx, changed); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	klog.Infof("[alert-fault] deleted fault %s: its alerts have been resolved since %s", f.Name,
		changed.Status.RecoveredAt.UTC().Format(time.RFC3339))
	return nil, nil
}

// recordAlerts brings a Fault's alerts up to date with the cluster's and reports whether one is not over. An alert
// whose source stopped reporting it is not over while its rule runs there: vmalert or the metrics store may be down.
// Nor is one whose object went before it was seen resolved: dataplane-api deletes the objects of firing alerts too, those
// beyond its limit and all of them when its database is rebuilt. Both are over once their source reports them resolved,
// or their rule no longer runs on the cluster.
func recordAlerts(st *v1.FaultStatus, cluster string, alerts []*v1.Alert, running bool, now metav1.Time) bool {
	alerts = slices.Clone(alerts)
	sort.Slice(alerts, func(i, j int) bool { return alerts[i].Name < alerts[j].Name })
	at := make(map[string]int, len(st.Alerts))
	for i, a := range st.Alerts {
		at[a.ID] = i
	}
	seen := map[string]bool{}
	open, more := false, int32(0)
	for _, a := range alerts {
		id := AlertID(cluster, a.Name)
		i, known := at[id]
		if a.Status.State == v1.AlertStateFiring {
			open = true
			entry := v1.FaultAlert{ID: id, StartsAt: a.Status.StartsAt}
			switch {
			case known:
				st.Alerts[i], seen[id] = entry, true
			case len(st.Alerts) < maxFaultAlerts:
				at[id], seen[id] = len(st.Alerts), true
				st.Alerts = append(st.Alerts, entry)
			default:
				more++
			}
			continue
		}
		if !known {
			continue
		}
		seen[id] = true
		e := &st.Alerts[i]
		switch {
		case e.ResolvedAt != nil:
		case running && a.Labels[v1.AlertStaleLabel] == "true":
			e.Stale = true
		default:
			ends := now
			if a.Status.EndsAt != nil {
				ends = *a.Status.EndsAt
			}
			e.ResolvedAt, e.Stale = &ends, false
		}
	}
	for i := range st.Alerts {
		e := &st.Alerts[i]
		if !seen[e.ID] && e.ResolvedAt == nil {
			if e.Stale = running; !running {
				e.ResolvedAt = &now
			}
		}
		open = open || e.ResolvedAt == nil
	}
	st.AlertCount = max(st.AlertCount, int32(len(st.Alerts))+more)
	return open
}

// isolationBudget is how many more nodes of a cluster alerts may isolate.
type isolationBudget struct {
	hourlyLimit, clusterLimit int
	// isolated are the nodes a Fault isolates now, and lastHour those alerts isolated within the hour.
	isolated, lastHour map[string]bool
}

// newIsolationBudget counts the isolated nodes of a cluster. Those the node checks isolate count, since the more of them
// there are the less alerts should add; those of an addon upgrade and the sticky nodes of a workload are planned and do
// not. The last hour is read from the fault table, which has the Faults that ended too, and from the Faults, which it
// may not have yet.
func (d *Dispatcher) newIsolationBudget(ctx context.Context, cluster string, nodes []v1.Node, all []v1.Fault) (*isolationBudget, error) {
	b := &isolationBudget{hourlyLimit: hourlyIsolationLimit(len(nodes)), clusterLimit: clusterIsolationLimit(len(nodes)),
		isolated: map[string]bool{}, lastHour: map[string]bool{}}
	since := d.now().Add(-isolationWindow)
	for i := range all {
		f := &all[i]
		if f.Spec.Node == nil || f.Spec.Node.ClusterName != cluster || !hasTaint(f.Spec.Action) ||
			f.Spec.MonitorId == v1.AddonMonitorId || f.Spec.MonitorId == v1.StickyNodesMonitorId {
			continue
		}
		b.isolated[f.Spec.Node.AdminName] = true
		if f.IsFromAlerts() && f.CreationTimestamp.After(since) {
			b.lastHour[f.Spec.Node.AdminName] = true
		}
	}
	records, err := d.db.SelectFaults(ctx, sqrl.And{sqrl.Eq{"cluster": cluster}, sqrl.Eq{"source": v1.FaultSourceAlert},
		sqrl.Eq{"action": common.TaintAction}, sqrl.GtOrEq{"creation_time": since.UTC()}}, nil, maxHourlyRecords, 0)
	if err != nil {
		return nil, fmt.Errorf("read the nodes isolated within the hour: %w", err)
	}
	for _, r := range records {
		if r.Node.String != "" {
			b.lastHour[r.Node.String] = true
		}
	}
	return b, nil
}

// refuse is why a node may not be isolated, empty when it may. A node isolated already adds nothing to the total, and
// one alerts isolated within the hour nothing to the hour's.
func (b *isolationBudget) refuse(node string) string {
	if !b.lastHour[node] && len(b.lastHour) >= b.hourlyLimit {
		return v1.FaultHourlyLimit
	}
	if !b.isolated[node] && len(b.isolated) >= b.clusterLimit {
		return v1.FaultClusterLimit
	}
	return ""
}

func (b *isolationBudget) isolate(node string) {
	b.isolated[node], b.lastHour[node] = true, true
}

func hasTaint(action string) bool {
	return slices.Contains(strings.Split(action, ","), common.TaintAction)
}

// onlyStale is the reason of a heldBack whose Fault isolates its node for alerts that are all resolved or stale.
const onlyStale = "OnlyStale"

// heldBack is a Fault whose rule's channels are to be told of its node: a limit kept it from being isolated, or it stays
// isolated for alerts nobody reports any more. reason is the Fault's NotIsolatedReason, or onlyStale.
type heldBack struct {
	fault  *v1.Fault
	alert  *v1.Alert
	rule   *v1.AlertRule
	reason string
}

// appendHeldBack appends a Fault whose channels have not been told that a limit kept it from isolating its node.
func appendHeldBack(held []heldBack, f *v1.Fault, alerts []*v1.Alert, rule *v1.AlertRule) []heldBack {
	if f == nil || rule == nil || len(alerts) == 0 || f.Status.NotifiedAt != nil ||
		f.Spec.NotIsolatedReason != v1.FaultHourlyLimit && f.Spec.NotIsolatedReason != v1.FaultClusterLimit {
		return held
	}
	return append(held, heldBack{fault: f, alert: alerts[0], rule: rule, reason: f.Spec.NotIsolatedReason})
}

// appendOnlyStale appends a Fault that would have ended but for its stale alerts, when its channels have not been told: a
// vmalert that restarted no longer knows them, so none may ever report them resolved, and a person has to stop the Fault.
func appendOnlyStale(held []heldBack, f *v1.Fault, alerts []*v1.Alert, rule *v1.AlertRule, nodes []v1.Node) []heldBack {
	if f == nil || rule == nil || f.Spec.Action == "" || !f.Spec.IsAutoRepairEnabled || f.Status.NotifiedAt != nil ||
		slices.ContainsFunc(alerts, func(a *v1.Alert) bool { return a.Status.State == v1.AlertStateFiring }) {
		return held
	}
	var since *metav1.Time
	for i := range f.Status.Alerts {
		switch a := &f.Status.Alerts[i]; {
		case a.ResolvedAt != nil:
		case !a.Stale:
			return held
		case since == nil || a.StartsAt.Before(since):
			since = &a.StartsAt
		}
	}
	if since == nil {
		return held
	}
	name := f.Spec.Node.AdminName
	for i := range nodes {
		if n := nodes[i].GetK8sNodeName(); nodes[i].Name == name && n != "" {
			name = n
			break
		}
	}
	// The alerts may have no object any more, so the notification is of one made from the Fault.
	alert := &v1.Alert{Status: v1.AlertStatus{State: v1.AlertStateFiring, Rule: rule.Name, Severity: f.Spec.Severity, Source: string(rule.Spec.Type),
		Subject: v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: name, Node: name}, StartsAt: *since,
		Labels: map[string]string{"rule": rule.Name, "node": name}}}
	return append(held, heldBack{fault: f, alert: alert, rule: rule, reason: onlyStale})
}

// notifyHeldBack tells the channels of each rule, in one notification a reason, of its nodes a limit kept from being
// isolated, which nothing isolates later on its own, and of those only stale alerts keep isolated. When many nodes fail
// at once, this is one message, not one a node.
func (d *Dispatcher) notifyHeldBack(ctx context.Context, cluster string, held []heldBack) error {
	groups := map[string][]heldBack{}
	var keys []string
	for _, h := range held {
		key := h.rule.Name + "/" + h.reason
		if groups[key] == nil {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], h)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := d.notifyHeldBackGroup(ctx, cluster, groups[key]); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dispatcher) notifyHeldBackGroup(ctx context.Context, cluster string, held []heldBack) error {
	sort.Slice(held, func(i, j int) bool { return held[i].fault.Name < held[j].fault.Name })
	first, now := held[0], d.now()
	targets, err := d.targets(ctx, first.alert, first.rule)
	if err != nil {
		return err
	}
	var nodes []string
	for _, h := range held {
		nodes = appendNew(nodes, nodeOf(h.alert))
	}
	names := summarise(nodes)
	title := "[NOT ISOLATED] "
	var message string
	switch first.reason {
	case onlyStale:
		title = "[STILL ISOLATED] "
		message = fmt.Sprintf("Still isolated: %s. Alerts there are no longer reported, and were not reported resolved. A node is released once "+
			"they are, or when a person stops its fault.", names)
	case v1.FaultClusterLimit:
		message = fmt.Sprintf("Not isolated: %s, since a fifth of the cluster's nodes are isolated. The system does not isolate them later on its own.", names)
	default:
		message = fmt.Sprintf("Not isolated: %s, since alerts have isolated as many nodes of the cluster within an hour as they may. "+
			"The system does not isolate them later on its own.", names)
	}
	data := templateData(cluster, first.alert, first.rule, now)
	data.Title = title + first.rule.Name
	data.NodeName = names
	if data.SubjectKey != "" {
		data.SubjectValue = names
	}
	data.Message = message + " " + first.fault.Spec.Message
	id := string(first.fault.UID)
	for _, t := range targets {
		// The owner of a workload on the node cannot isolate it.
		if t.channel == "" {
			continue
		}
		format, body := t.format, t.body
		rendered, err := alerting.Render(format, body, data)
		if err != nil {
			format, body = alerting.BuiltinTemplate(t.channelType)
			if rendered, err = alerting.Render(format, body, data); err != nil {
				return err
			}
		}
		if _, err := alerttopic.SubmitNew(ctx, d.db, deliveryUID(id, first.reason, alerttopic.KindFault, t.destination), &alerttopic.Delivery{
			Kind: alerttopic.KindFault, FaultID: id, Destination: t.destination, Channel: t.channel, ChannelType: t.channelType,
			URLSecret: t.urlSecret, Recipients: t.recipients, Format: format, Title: data.Title, Body: rendered,
		}, now); err != nil {
			return err
		}
	}
	for _, h := range held {
		told := h.fault.DeepCopy()
		told.Status.NotifiedAt = &metav1.Time{Time: now.UTC().Truncate(time.Second)}
		if err := d.client.Status().Patch(ctx, told, client.MergeFrom(h.fault)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
