/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	nmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const (
	// faultHistory bounds the times a signal began and ended in a detail.
	faultHistory = 50
	// maxFaultDeliveries bounds the delivery records of a detail: two to each channel, and those to the owners.
	maxFaultDeliveries = 500
	// maxFaultSummary bounds the open faults a summary counts.
	maxFaultSummary = 10000
	// ownerNoticeWait is how long after a fault began it is known what the owners are told: the resource-manager looks
	// after ten minutes, and has a round to do so.
	ownerNoticeWait = 11 * time.Minute
)

// The state and the isolation of a fault, worked out in SQL so that a list can be filtered and paged by them. A fault
// that a person stopped is closed though its object stays until its signals are gone. faultState and faultIsolation work
// out the same from a row.
const (
	faultStateSql = `CASE WHEN detail::jsonb->>'stoppedBy' IS NOT NULL THEN 'Closed' WHEN deletion_time IS NOT NULL THEN 'Resolved' ` +
		`WHEN detail::jsonb->>'recoveredAt' IS NOT NULL THEN 'Recovering' ELSE 'Open' END`
	faultIsolationSql = `CASE WHEN deletion_time IS NULL AND action LIKE '%taint%' THEN 'Isolated' ` +
		`WHEN action LIKE '%taint%' OR detail::jsonb->>'isolatedAt' IS NOT NULL THEN 'Released' ` +
		`WHEN detail::jsonb->>'notIsolatedReason' = 'Observed' THEN 'Observed' ` +
		`WHEN deletion_time IS NULL AND detail::jsonb->>'notIsolatedReason' = 'ClusterLimit' THEN 'Waiting' ELSE 'None' END`
	faultLostSql = `(deletion_time IS NULL AND COALESCE(detail::jsonb->'signals' @> '[{"active":true,"lost":true}]', false))`
)

func faultState(f *dbclient.Fault, d *commonfaults.Detail) string {
	switch {
	case d.StoppedBy != "":
		return view.FaultStateClosed
	case f.DeletionTime.Valid:
		return view.FaultStateResolved
	case d.RecoveredAt != nil:
		return view.FaultStateRecovering
	}
	return view.FaultStateOpen
}

func faultIsolation(f *dbclient.Fault, d *commonfaults.Detail) string {
	taints := commonfaults.HasTaintAction(f.Action.String)
	switch {
	case taints && !f.DeletionTime.Valid:
		return view.FaultIsolated
	case taints || d.IsolatedAt != nil:
		return view.FaultIsolationReleased
	case d.NotIsolatedReason == v1.FaultObserved:
		return view.FaultIsolationObserved
	case d.NotIsolatedReason == v1.FaultClusterLimit && !f.DeletionTime.Valid:
		return view.FaultIsolationWaiting
	}
	return view.FaultIsolationNone
}

// faultEnded reports whether a state is that of a fault that is over.
func faultEnded(state string) bool {
	return state == view.FaultStateResolved || state == view.FaultStateClosed
}

// faultNames is what the faults are shown with: the nodes, by their name in SaFE, and the silences in effect.
type faultNames struct {
	nodes    map[string]*v1.Node
	silences []v1.AlertSilence
}

func (h *Handler) faultNames(ctx context.Context) (*faultNames, error) {
	nodes := &v1.NodeList{}
	if err := h.List(ctx, nodes); err != nil {
		return nil, err
	}
	silences, err := h.activeSilences(ctx)
	if err != nil {
		return nil, err
	}
	out := &faultNames{nodes: map[string]*v1.Node{}, silences: silences}
	for i := range nodes.Items {
		out.nodes[nodes.Items[i].Name] = &nodes.Items[i]
	}
	return out, nil
}

// nodesWhere are the names in SaFE of the nodes keep keeps.
func (n *faultNames) nodesWhere(keep func(*v1.Node) bool) []string {
	out := []string{}
	for name, node := range n.nodes {
		if keep(node) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// faultOf is a row as the API shows it, with its detail and the labels silences match.
func faultOf(f *dbclient.Fault, names *faultNames) (view.FaultResponseItem, commonfaults.Detail, map[string]string) {
	d := commonfaults.DecodeDetail(f.Detail.String)
	cluster, admin := dbutils.ParseNullString(f.Cluster), dbutils.ParseNullString(f.Node)
	created, deleted := dbutils.ParseNullTimeToString(f.CreationTime), dbutils.ParseNullTimeToString(f.DeletionTime)
	item := view.FaultResponseItem{
		ID: f.Uid, NodeId: admin, MonitorId: f.MonitorId, Message: dbutils.ParseNullString(f.Message), Action: dbutils.ParseNullString(f.Action),
		Phase: dbutils.ParseNullString(f.Phase), ClusterId: cluster, CreationTime: created, DeletionTime: deleted,
		Cluster: cluster, Rule: dbutils.ParseNullString(f.Rule), Severity: dbutils.ParseNullString(f.Severity),
		State: faultState(f, &d), Isolation: faultIsolation(f, &d), StartTime: created, EndReason: d.EndReason, Silences: []string{},
	}
	labels := map[string]string{"rule": item.Rule}
	if w := d.Workload; w != nil {
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectWorkload, Name: w.ID, Cluster: cluster, WorkloadID: w.ID, WorkloadKind: w.Kind,
			Workspace: w.Workspace, Owner: w.OwnerID}
		labels["workload_id"], labels["workspace"] = w.ID, w.Workspace
	} else {
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectNode, Name: admin, Cluster: cluster}
		if n := names.nodes[admin]; n != nil {
			item.Subject.Workspace = n.GetSpecWorkspace()
			if name := n.GetK8sNodeName(); name != "" {
				item.Subject.Name = name
			}
		}
		labels["node"] = item.Subject.Name
	}
	switch {
	case faultEnded(item.State):
		item.EndTime = deleted
		if d.StoppedBy != "" {
			item.EndReason = v1.FaultEndStopped
			if d.StoppedAt != nil {
				item.EndTime = formatTime(d.StoppedAt.Time)
			}
		}
	default:
		item.SignalLost = slices.ContainsFunc(d.Signals, func(s v1.FaultSignal) bool { return s.Active && s.Lost })
		if item.State == view.FaultStateRecovering {
			item.RecoveringSince = formatTime(d.RecoveredAt.Time)
		}
	}
	set := alerting.SilenceLabels(cluster, item.Rule, item.Severity, labels)
	for i := range names.silences {
		if item.Rule != "" && alerting.SilenceMatches(names.silences[i].Spec.Matchers, set) {
			item.Silences = append(item.Silences, names.silences[i].Name)
		}
	}
	item.Silenced = len(item.Silences) > 0
	labels["cluster"], labels["severity"] = cluster, item.Severity
	return item, d, labels
}

// affectedFor are the affected workloads a user may see, and how many there are of them: a member's are those of the
// member's workspaces.
func affectedFor(d *commonfaults.Detail, v *alertViewer) ([]v1.FaultAffectedWorkload, int) {
	if v.admin {
		return d.Affected, int(d.AffectedCount)
	}
	var out []v1.FaultAffectedWorkload
	for _, w := range d.Affected {
		if v.workspaces[w.Workspace] && (v.own == "" || v.own == w.OwnerID) {
			out = append(out, w)
		}
	}
	return out, len(out)
}

// affectedWorkloads shows the affected workloads with what their owners were told, from the delivery records of the fault.
func (h *Handler) affectedWorkloads(ctx context.Context, item *view.FaultResponseItem, d *commonfaults.Detail, rule *v1.FaultRule, workloads []v1.FaultAffectedWorkload,
	deliveries []view.NotificationDeliveryItem) []view.AffectedWorkload {
	told := map[string]view.NotificationDeliveryItem{}
	for _, x := range deliveries {
		// The newest first: what the owner was told last.
		if _, ok := told[x.WorkloadID]; x.WorkloadID != "" && !ok {
			told[x.WorkloadID] = x
		}
	}
	tells := commonconfig.IsFaultNotificationEnable() && rule != nil
	if tells {
		n := rule.SpecFor(item.Cluster).Notification
		tells = n != nil && n.Owners && !n.Silent && d.NotIsolatedReason != v1.FaultVirtualNode
	}
	began, _ := parseTime("startTime", item.StartTime)
	out := []view.AffectedWorkload{}
	for _, w := range workloads {
		x := view.AffectedWorkload{WorkloadID: w.ID, WorkloadKind: w.Kind, Workspace: w.Workspace, Owner: w.Owner}
		del, ok := told[w.ID]
		switch {
		case ok:
			x.OwnerNotice, x.OwnerNoticeTime = del.Notice, del.Time
		case !tells:
		case w.Unattended:
			x.OwnerNotice = view.OwnerNoticeNotNeeded
		case !h.takesPlatformNotice(ctx, w.OwnerID):
			x.OwnerNotice = view.OwnerNoticeOptedOut
		case !faultEnded(item.State) && alertCenterNow().Sub(began) < ownerNoticeWait:
			x.OwnerNotice = view.OwnerNoticePending
		default:
			x.OwnerNotice = view.OwnerNoticeNotNeeded
		}
		out = append(out, x)
	}
	return out
}

func (h *Handler) takesPlatformNotice(ctx context.Context, id string) bool {
	user := &v1.User{}
	if err := h.Get(ctx, client.ObjectKey{Name: id}, user); err != nil {
		return true
	}
	return v1.TakesPlatformNotice(user, commonconfig.GetPlatformNoticeDefault())
}

// workspaceSql selects the faults of workloads of the workspaces, and those of the nodes that belong to them now.
func (n *faultNames) workspaceSql(in func(string) bool, workspaces []string) sqrl.Sqlizer {
	return sqrl.Or{
		sqrl.And{sqrl.Eq{"subject_kind": string(v1.FaultSubjectWorkload)}, sqrl.Eq{"detail::jsonb->'workload'->>'workspace'": workspaces}},
		sqrl.Eq{"node": n.nodesWhere(func(x *v1.Node) bool { return x.GetSpecWorkspace() != "" && in(x.GetSpecWorkspace()) })},
	}
}

// visibleFaults selects what a user may see: an administrator every fault, a member those of the workloads of the
// member's workspaces and of the nodes that belong to them now, and one who reads their own workloads only those of these.
func (n *faultNames) visibleFaults(v *alertViewer) sqrl.Sqlizer {
	if v.admin {
		return nil
	}
	if v.own != "" {
		return sqrl.And{sqrl.Eq{"subject_kind": string(v1.FaultSubjectWorkload)}, sqrl.Eq{"detail::jsonb->'workload'->>'ownerId'": v.own}}
	}
	names := make([]string, 0, len(v.workspaces))
	for ws := range v.workspaces {
		names = append(names, ws)
	}
	sort.Strings(names)
	return n.workspaceSql(func(ws string) bool { return v.workspaces[ws] }, names)
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// faultFilters are the conditions of a list beyond those of the first interface (cvtToListFaultSql).
func (n *faultNames) faultFilters(q *view.ListFaultRequest) (sqrl.And, error) {
	out := sqrl.And{}
	if q.Cluster != "" {
		out = append(out, sqrl.Eq{"cluster": q.Cluster})
	}
	for expr, values := range map[string][]string{faultStateSql: splitList(q.State), faultIsolationSql: splitList(q.Isolation), "severity": splitList(q.Severity)} {
		if len(values) > 0 {
			out = append(out, sqrl.Eq{"(" + expr + ")": values})
		}
	}
	if q.OnlyOpen {
		out = append(out, sqrl.Expr("detail::jsonb->>'stoppedBy' IS NULL"))
	}
	if q.Rule != "" {
		out = append(out, sqrl.Eq{"rule": q.Rule})
	}
	switch v1.FaultSubjectKind(q.SubjectKind) {
	case v1.FaultSubjectWorkload:
		out = append(out, sqrl.Eq{"subject_kind": q.SubjectKind})
	case v1.FaultSubjectNode:
		// The faults from before the rules have no kind, and are of nodes.
		out = append(out, sqrl.NotEq{"node": nil})
	}
	if q.Node != "" {
		out = append(out, sqrl.Eq{"node": append(n.nodesWhere(func(x *v1.Node) bool { return x.GetK8sNodeName() == q.Node }), q.Node)})
	}
	if q.WorkloadId != "" {
		affected, err := json.Marshal([]map[string]string{{"id": q.WorkloadId}})
		if err != nil {
			return nil, err
		}
		out = append(out, sqrl.Or{sqrl.Eq{"subject_kind": string(v1.FaultSubjectWorkload), "subject_name": q.WorkloadId},
			sqrl.Expr("detail::jsonb->'affected' @> ?::jsonb", string(affected))})
	}
	if q.Workspace != "" {
		out = append(out, n.workspaceSql(func(ws string) bool { return ws == q.Workspace }, []string{q.Workspace}))
	}
	if q.SignalLost != nil {
		if *q.SignalLost {
			out = append(out, sqrl.Expr(faultLostSql))
		} else {
			out = append(out, sqrl.Expr("NOT "+faultLostSql))
		}
	}
	if q.Since != "" {
		t, err := parseTime("since", q.Since)
		if err != nil {
			return nil, err
		}
		out = append(out, sqrl.Or{sqrl.Eq{"deletion_time": nil}, sqrl.GtOrEq{"deletion_time": t}})
	}
	if q.Until != "" {
		t, err := parseTime("until", q.Until)
		if err != nil {
			return nil, err
		}
		out = append(out, sqrl.LtOrEq{"creation_time": t})
	}
	return out, nil
}

// SummarizeFault counts the faults that have not ended.
func (h *Handler) SummarizeFault(c *gin.Context) { handle(c, h.summarizeFault) }

// GetFault returns one fault, with its signals.
func (h *Handler) GetFault(c *gin.Context) { handle(c, h.getFault) }

func (h *Handler) summarizeFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	resp := view.FaultSummaryResponse{Open: severityCounts(), Recovering: severityCounts(),
		Isolation: map[string]int{view.FaultIsolated: 0, view.FaultIsolationObserved: 0, view.FaultIsolationWaiting: 0}}
	if v.empty() {
		return resp, nil
	}
	ctx := c.Request.Context()
	names, err := h.faultNames(ctx)
	if err != nil {
		return nil, err
	}
	cluster := c.Query("cluster")
	query, err := names.faultFilters(&view.ListFaultRequest{Cluster: cluster, Workspace: c.Query("workspace"), OnlyOpen: true})
	if err != nil {
		return nil, err
	}
	query = append(query, sqrl.Eq{"deletion_time": nil}, sqrl.NotLike{"monitor_id": "5%"})
	if visible := names.visibleFaults(v); visible != nil {
		query = append(query, visible)
	}
	rows, err := h.dbClient.SelectFaults(ctx, query, nil, maxFaultSummary, 0)
	if err != nil {
		return nil, err
	}
	lost := map[string]bool{}
	for _, row := range rows {
		item, _, _ := faultOf(row, names)
		if item.State == view.FaultStateRecovering {
			resp.Recovering[summarySeverity(item.Severity)]++
		} else {
			resp.Open[summarySeverity(item.Severity)]++
		}
		if _, ok := resp.Isolation[item.Isolation]; ok {
			resp.Isolation[item.Isolation]++
		}
		if item.SignalLost {
			resp.SignalLost++
			lost[item.Cluster] = true
		}
		if item.Silenced {
			resp.Silenced++
		}
	}
	if !v.admin {
		return resp, nil
	}
	clusters := &v1.ClusterList{}
	if err := h.List(ctx, clusters); err != nil {
		return nil, err
	}
	sort.Slice(clusters.Items, func(i, j int) bool { return clusters.Items[i].Name < clusters.Items[j].Name })
	for i := range clusters.Items {
		name := clusters.Items[i].Name
		if cluster != "" && name != cluster {
			continue
		}
		s, total := view.FaultClusterSummary{Cluster: name, SignalLost: lost[name]}, 0
		for _, n := range names.nodes {
			if n.GetSpecCluster() != name || commonfaults.IsVirtual(n) {
				continue
			}
			total++
			if commonfaults.IsIsolated(n, nil) {
				s.IsolatedNodes++
			}
		}
		s.IsolationLimit = commonfaults.IsolationLimit(total)
		resp.Clusters = append(resp.Clusters, s)
	}
	return resp, nil
}

// getFault returns a fault the user may see. One the user may not is not found, as one that does not exist.
func (h *Handler) getFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	ctx, id := c.Request.Context(), c.GetString(common.Name)
	missing := commonerrors.NewNotFoundWithMessage(fmt.Sprintf("fault %s is not found", id))
	if v.empty() {
		return nil, missing
	}
	names, err := h.faultNames(ctx)
	if err != nil {
		return nil, err
	}
	query := sqrl.And{sqrl.Eq{"uid": id}}
	if visible := names.visibleFaults(v); visible != nil {
		query = append(query, visible)
	}
	rows, err := h.dbClient.SelectFaults(ctx, query, nil, 1, 0)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, missing
	}
	item, d, labels := faultOf(rows[0], names)
	out := view.FaultDetail{FaultResponseItem: item, Signals: []view.FaultSignalItem{}, CheckIds: append([]string{}, d.CheckIds...),
		IsolationReason: d.IsolationSource, IsolationTime: optionalTime(d.IsolatedAt), ReleaseTime: optionalTime(d.ReleasedAt),
		AffectedWorkloads: []view.AffectedWorkload{}, StoppedBy: d.StoppedBy, StoppedTime: optionalTime(d.StoppedAt), SilenceLabels: labels}
	if item.Isolation == view.FaultIsolationNone {
		out.IsolationReason = d.NotIsolatedReason
	}
	if d.Workload != nil {
		out.FailureCause = string(d.Workload.Cause)
	}
	var rule *v1.FaultRule
	if item.Rule != "" {
		if rule, err = h.faultRule(ctx, item.Rule); err != nil {
			rule = nil
		} else {
			out.RecoverAfter = rule.SpecFor(item.Cluster).RecoverAfter
			if out.RecoverAfter == "" {
				out.RecoverAfter = shortDuration(v1.DefaultRecoverAfter)
			}
		}
	}
	deliveries := []view.NotificationDeliveryItem{}
	records, _, err := h.dbClient.ListDeliveries(ctx, nmodel.TopicAlert, dbclient.DeliveryFilter{Name: id, Kind: alerttopic.KindFault, Limit: maxFaultDeliveries})
	if err != nil {
		klog.ErrorS(err, "failed to list the deliveries of a fault", "fault", id)
	}
	for _, n := range records {
		deliveries = append(deliveries, cvtToDeliveryItem(n))
	}
	workloads, count := affectedFor(&d, v)
	out.AffectedWorkloadCount, out.AffectedWorkloads = count, h.affectedWorkloads(ctx, &item, &d, rule, workloads, deliveries)
	// They name the channels and their failures, which are for administrators, as the delivery list is.
	if v.admin {
		out.Deliveries = deliveries
	}
	history, known := map[string][]dataplaneclient.Alert(nil), true
	if slices.ContainsFunc(d.Signals, fromDataplane) {
		history, known = h.signalHistory(ctx, &item)
	}
	for _, s := range d.Signals {
		x := view.FaultSignalItem{Source: s.Source, Kind: s.Kind, Active: s.Active, Lost: s.Lost, StartTime: formatTime(s.StartsAt.Time),
			EndTime: optionalTime(s.EndsAt), Message: s.Message}
		if fromDataplane(s) {
			x.HistoryUnavailable = !known
			alerts := history[s.Source]
			x.History = signalEvents(alerts)
			if v.admin && len(alerts) > 0 {
				x.Labels = alerts[0].Labels
			}
		}
		out.Signals = append(out.Signals, x)
	}
	return out, nil
}

func optionalTime(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(t.Time)
}

// fromDataplane reports whether a signal is one the data plane judges, which keeps its history.
func fromDataplane(s v1.FaultSignal) bool {
	return s.Kind == v1.FaultSignalMetric || s.Kind == v1.FaultSignalLog
}

// signalHistory reads the alerts of a fault's signals from its data plane, by signal and newest first, for the last
// alertMaxRange of the fault; false when it cannot be read.
func (h *Handler) signalHistory(ctx context.Context, item *view.FaultResponseItem) (map[string][]dataplaneclient.Alert, bool) {
	end := alertCenterNow().UTC()
	if t, err := parseTime("endTime", item.EndTime); item.EndTime != "" && err == nil {
		end = t.Add(time.Minute)
	}
	start := end.Add(-alertMaxRange)
	// A signal began before its fault was made.
	if t, err := parseTime("startTime", item.StartTime); err == nil && t.Add(-time.Hour).After(start) {
		start = t.Add(-time.Hour)
	}
	ctx, cancel := context.WithTimeout(ctx, alertClusterTimeout)
	defer cancel()
	reader, err := newAlertReader(h, item.Cluster)
	var list *dataplaneclient.AlertList
	if err == nil {
		list, err = reader.ListAlerts(ctx, dataplaneclient.ListAlertsOptions{AlertName: item.Rule, Node: item.Subject.Name, Start: start, End: end, Limit: alertPageSize})
	}
	if err != nil {
		klog.Warningf("read the history of fault %s from cluster %s: %v", item.ID, item.Cluster, err)
		return nil, false
	}
	out := map[string][]dataplaneclient.Alert{}
	for _, a := range list.Items {
		if isFaultSignal(&a) {
			source := a.Labels[v1.FaultSourceLabel]
			out[source] = append(out[source], a)
		}
	}
	return out, true
}

// signalEvents are the latest times alerts began and ended, newest first.
func signalEvents(alerts []dataplaneclient.Alert) []view.AlertEvent {
	type event struct {
		at    time.Time
		state string
	}
	var events []event
	for _, a := range alerts {
		events = append(events, event{a.FiredAt, v1.AlertStateFiring})
		if a.ResolvedAt != nil {
			events = append(events, event{*a.ResolvedAt, v1.AlertStateResolved})
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.After(events[j].at) })
	var out []view.AlertEvent
	for _, e := range events[:min(len(events), faultHistory)] {
		out = append(out, view.AlertEvent{State: e.state, Time: formatTime(e.at)})
	}
	return out
}

// isFaultSignal reports whether an alert of a data plane is a signal of a FaultRule, which the faults show, not the alerts.
func isFaultSignal(a *dataplaneclient.Alert) bool {
	return a.Labels["rule"] == a.AlertName && a.Labels[v1.FaultSourceLabel] != ""
}

// endFault ends a fault on a person's word. One of a FaultRule stays, without its action, until its signals are gone, so
// that they do not make another; the FaultEngine then removes it. Any other is deleted.
func (h *Handler) endFault(ctx context.Context, f *v1.Fault, user string) error {
	if !f.IsFromRule() {
		return client.IgnoreNotFound(h.Delete(ctx, f))
	}
	if f.Spec.Workload != nil || f.Spec.StoppedBy != "" || !f.DeletionTimestamp.IsZero() {
		return nil
	}
	if user == "" {
		user = "unknown"
	}
	changed := f.DeepCopy()
	changed.Spec.Action, changed.Spec.NotIsolatedReason = "", v1.FaultStopped
	changed.Spec.StoppedBy, changed.Spec.StoppedAt = user, &metav1.Time{Time: alertCenterNow().UTC().Truncate(time.Second)}
	return client.IgnoreNotFound(h.Patch(ctx, changed, client.MergeFrom(f)))
}

// faultStillOpen is the 409 of deleting the record of a fault whose object is still there.
func faultStillOpen(f *v1.Fault) error {
	message := "the fault is still open; stop it first"
	if f.Spec.StoppedBy != "" {
		message = "the fault is stopped, and its record can be deleted once its signals are gone"
	}
	return &apiutils.PrimusApiError{HttpCode: http.StatusConflict, ErrorCode: commonerrors.StatusConflict, ErrorMessage: message}
}
