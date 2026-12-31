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
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

const (
	// noticeInterval is how often the faults are looked over; those of a rule that are due at once are told in one message.
	noticeInterval = 30 * time.Second
	// noticeWindow is how long after its end a fault may still be told of, as after a restart.
	noticeWindow = 24 * time.Hour
	// ownerNoticeDelay is how long a node must have had a fault for the owners of its workloads to be told. Kubernetes
	// removes the pods of a node that is lost after 6 minutes, so by then it is known what became of them.
	ownerNoticeDelay = 10 * time.Minute
	// failureSettles is how long ago a workload must have failed to be told that its node had a fault: by then it is known
	// whether the platform ended it, which is told instead.
	failureSettles = 2 * time.Minute
	maxNoticeRows  = 10000
	// faultFiring is the firing of a fault's deliveries: a fault begins once.
	faultFiring = "fault"
)

// The notices of a fault to the channels.
const (
	noticeOpen = "open"
	noticeLost = "lost"
	noticeEnd  = "end"
)

// runFaultNotices looks over the faults every noticeInterval until ctx ends.
func (d *Dispatcher) runFaultNotices(ctx context.Context) {
	ticker := time.NewTicker(noticeInterval)
	defer ticker.Stop()
	for {
		if err := d.noticeFaults(ctx); err != nil && ctx.Err() == nil {
			klog.Warningf("[fault-notice] %v; the next round tries again", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// faultRecord is a fault as the table has it. The table has the faults that ended too, whose objects are gone.
type faultRecord struct {
	*dbclient.Fault
	commonfaults.Detail
	began, ended time.Time
	// node is the node's name on the cluster.
	node string
	rule *v1.FaultRule
	// spec is the rule's on the cluster; nil when the rule is gone.
	spec *v1.FaultRuleSpec
}

func (f *faultRecord) over() bool { return !f.ended.IsZero() }

func (f *faultRecord) notification() v1.FaultNotification {
	if f.spec == nil || f.spec.Notification == nil {
		return v1.FaultNotification{}
	}
	return *f.spec.Notification
}

// noticeRound is what one look over the faults has read, and the messages to the channels it gathers.
type noticeRound struct {
	now      time.Time
	faults   []*faultRecord
	silences []v1.AlertSilence
	defaults []string
	batches  map[string]*faultBatch
}

// faultBatch is one message to one channel: the faults of a rule on a cluster that are due the same notice.
type faultBatch struct {
	notice  string
	target  target
	members []faultMember
}

type faultMember struct {
	fault *faultRecord
	uid   string
}

// noticeFaults tells of the faults what is due. What is due follows from the row and the time alone, and a delivery is
// stored once under a uid made of the fault, the notice and the destination, so a restart neither repeats a message nor
// loses one.
func (d *Dispatcher) noticeFaults(ctx context.Context) error {
	r, err := d.readFaults(ctx)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	var errs []error
	for _, f := range r.faults {
		current[f.Uid] = true
		var err error
		if f.Workload != nil {
			err = d.noticeWorkloadEnded(ctx, r, f)
		} else {
			err = errors.Join(d.gatherChannelNotices(ctx, r, f), d.noticeStillRunning(ctx, r, f))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("fault %s: %w", f.Uid, err))
		}
	}
	for uid := range d.noticed {
		if !current[uid] {
			delete(d.noticed, uid)
		}
	}
	errs = append(errs, d.noticeFailedOnNode(ctx, r), d.sendBatches(ctx, r), d.noticeRuleLimits(ctx, r))
	return errors.Join(errs...)
}

func (d *Dispatcher) readFaults(ctx context.Context) (*noticeRound, error) {
	r := &noticeRound{now: d.now(), batches: map[string]*faultBatch{}}
	rows, err := d.db.SelectFaults(ctx, sqrl.And{sqrl.Eq{"source": v1.FaultSourceRule},
		sqrl.Or{sqrl.Eq{"deletion_time": nil}, sqrl.Gt{"deletion_time": r.now.Add(-noticeWindow).UTC()}}}, []string{"creation_time asc"}, maxNoticeRows, 0)
	if err != nil {
		return nil, fmt.Errorf("read the faults: %w", err)
	}
	if len(rows) == 0 {
		return r, nil
	}
	if r.silences, err = d.activeSilences(ctx, r.now); err != nil {
		return nil, fmt.Errorf("list the silences: %w", err)
	}
	if r.defaults, err = d.defaultChannels(ctx); err != nil {
		return nil, fmt.Errorf("list the default channels: %w", err)
	}
	rules, nodes := &v1.FaultRuleList{}, &v1.NodeList{}
	if err := d.client.List(ctx, rules); err != nil {
		return nil, fmt.Errorf("list the rules: %w", err)
	}
	if err := d.client.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list the nodes: %w", err)
	}
	byName, hosts := map[string]*v1.FaultRule{}, map[string]string{}
	for i := range rules.Items {
		byName[rules.Items[i].Name] = &rules.Items[i]
	}
	for i := range nodes.Items {
		hosts[nodes.Items[i].Name] = nodes.Items[i].GetK8sNodeName()
	}
	for _, row := range rows {
		f := &faultRecord{Fault: row, Detail: commonfaults.DecodeDetail(row.Detail.String), began: row.CreationTime.Time}
		if row.DeletionTime.Valid {
			f.ended = row.DeletionTime.Time
		}
		// A fault a person stopped is over for everybody, though it stays until its signals are gone.
		if f.StoppedAt != nil {
			f.ended = f.StoppedAt.Time
		}
		f.node = firstOf(hosts[row.Node.String], row.Node.String)
		if f.rule = byName[row.Rule.String]; f.rule != nil {
			f.spec = f.rule.SpecFor(row.Cluster.String)
		}
		r.faults = append(r.faults, f)
	}
	return r, nil
}

func (d *Dispatcher) isNoticed(f *faultRecord, notice string) bool { return d.noticed[f.Uid][notice] }

func (d *Dispatcher) markNoticed(f *faultRecord, notice string) {
	if d.noticed[f.Uid] == nil {
		d.noticed[f.Uid] = map[string]bool{}
	}
	d.noticed[f.Uid][notice] = true
}

func (r *noticeRound) silenced(f *faultRecord) bool {
	set := map[string]string{"rule": f.Rule.String}
	if w := f.Workload; w != nil {
		set["workload_id"], set["workspace"] = w.ID, w.Workspace
	} else {
		set["node"] = f.node
	}
	return silencedBy(r.silences, alerting.SilenceLabels(f.Cluster.String, f.Rule.String, f.Severity.String, set))
}

// gatherChannelNotices adds to the round's messages what the channels are due of a node's fault: that it began, once it
// has lasted as long as the rule says; that a signal of it is lost; and that it ended, to the channels that were told that
// it began.
func (d *Dispatcher) gatherChannelNotices(ctx context.Context, r *noticeRound, f *faultRecord) error {
	if d.isNoticed(f, noticeEnd) || r.silenced(f) {
		return nil
	}
	if f.over() {
		targets, err := d.toldOfFault(ctx, f)
		if err != nil {
			return err
		}
		r.add(f, noticeEnd, targets)
		if len(targets) == 0 {
			d.markNoticed(f, noticeEnd)
		}
		return nil
	}
	n := f.notification()
	if f.spec == nil || n.Silent || f.NotIsolatedReason == v1.FaultVirtualNode {
		return nil
	}
	open := !d.isNoticed(f, noticeOpen) && (n.After == nil || r.now.Sub(f.began) >= n.After.Duration)
	lost := d.isNoticed(f, noticeOpen) && !d.isNoticed(f, noticeLost) &&
		slices.ContainsFunc(f.Signals, func(s v1.FaultSignal) bool { return s.Active && s.Lost })
	if !open && !lost {
		return nil
	}
	names := n.Channels
	if n.UsesDefaultChannels() {
		names = r.defaults
	}
	targets, err := d.channelTargets(ctx, names, n.Template, f.Rule.String)
	if err != nil {
		return err
	}
	if open {
		r.add(f, noticeOpen, targets)
	} else {
		r.add(f, noticeLost, targets)
	}
	return nil
}

// add puts a fault into the messages of a notice to targets. A webhook's consumer reads the fields of one fault, so it gets
// a message for each.
func (r *noticeRound) add(f *faultRecord, notice string, targets []target) {
	for _, t := range targets {
		key := strings.Join([]string{f.Cluster.String, f.Rule.String, notice, t.destination}, "|")
		if t.channelType == v1.NotificationChannelWebhook {
			key += "|" + f.Uid
		}
		b := r.batches[key]
		if b == nil || len(b.members) >= maxGroupMembers {
			if b != nil {
				r.batches[fmt.Sprintf("%s|%d", key, len(r.batches))] = b
			}
			b = &faultBatch{notice: notice, target: t}
			r.batches[key] = b
		}
		b.members = append(b.members, faultMember{fault: f, uid: deliveryUID(f.Uid, faultFiring, notice, t.destination)})
	}
}

// toldOfFault are the destinations that were told that a fault began, from its delivery records.
func (d *Dispatcher) toldOfFault(ctx context.Context, f *faultRecord) ([]target, error) {
	records, err := d.db.ListNotificationsByName(ctx, topicAlert, f.Uid, maxFiringRecords)
	if err != nil {
		return nil, err
	}
	var out []target
	seen := map[string]bool{}
	for _, n := range records {
		del, err := alerttopic.Decode(n.Data)
		if err != nil || del.Kind != alerttopic.KindFault || del.Channel == "" || del.State != v1.AlertStateFiring || seen[del.Destination] {
			continue
		}
		seen[del.Destination] = true
		found, err := d.channelTargets(ctx, []string{del.Channel}, f.notification().Template, f.Rule.String)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].destination < out[j].destination })
	return out, nil
}

// sendBatches stores the messages to the channels. A fault that was told already, as before a restart, is left out of its
// message. A notice is dealt with once every channel has it.
func (d *Dispatcher) sendBatches(ctx context.Context, r *noticeRound) error {
	type notice struct {
		fault *faultRecord
		name  string
	}
	failed := map[notice]bool{}
	var errs []error
	keys := make([]string, 0, len(r.batches))
	for key := range r.batches {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		b := r.batches[key]
		if err := d.sendBatch(ctx, b, r.now); err != nil {
			errs = append(errs, fmt.Errorf("tell %s of %d fault(s): %w", b.target.destination, len(b.members), err))
			for _, m := range b.members {
				failed[notice{m.fault, b.notice}] = true
			}
		}
	}
	for _, b := range r.batches {
		for _, m := range b.members {
			if !failed[notice{m.fault, b.notice}] {
				d.markNoticed(m.fault, b.notice)
			}
		}
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) sendBatch(ctx context.Context, b *faultBatch, now time.Time) error {
	var due []faultMember
	for _, m := range b.members {
		told, err := d.db.NotificationExists(ctx, topicAlert, m.uid)
		if err != nil {
			return err
		}
		if !told {
			due = append(due, m)
		}
	}
	if len(due) == 0 {
		return nil
	}
	members := make([]member, 0, len(due))
	for _, m := range due {
		members = append(members, member{data: faultData(m.fault, b.notice, now)})
	}
	data, first := members[0].data, due[0]
	if len(members) > 1 {
		data = mergeData(members, "faults")
	}
	del := faultDelivery(first.fault, b.notice, b.target)
	if err := d.submitFault(ctx, first.uid, del, b.target, data, now); err != nil {
		return err
	}
	for _, m := range due[1:] {
		merged := faultDelivery(m.fault, b.notice, b.target)
		merged.MergedInto = first.fault.Uid
		if err := alerttopic.SubmitMerged(ctx, d.db, m.uid, merged, now); err != nil {
			return err
		}
	}
	klog.Infof("[fault-notice] told %s of %d fault(s) of %s: %s", b.target.destination, len(due), first.fault.Rule.String, b.notice)
	return nil
}

func faultDelivery(f *faultRecord, notice string, t target) *alerttopic.Delivery {
	state := v1.AlertStateFiring
	if notice == noticeEnd {
		state = v1.AlertStateResolved
	}
	return &alerttopic.Delivery{Kind: alerttopic.KindFault, FaultID: f.Uid, State: state, Firing: faultFiring, Destination: t.destination,
		Channel: t.channel, ChannelType: t.channelType, URLSecret: t.urlSecret, Recipients: t.recipients}
}

// submitFault renders and stores a delivery; a template that does not render falls back to the built-in one.
func (d *Dispatcher) submitFault(ctx context.Context, uid string, del *alerttopic.Delivery, t target, data alerting.TemplateData, now time.Time) error {
	format, body := t.format, t.body
	rendered, err := alerting.Render(format, body, data)
	if err != nil {
		klog.Warningf("[fault-notice] the template of %s does not render (%v); using the built-in one", t.destination, err)
		format, body = alerting.BuiltinTemplate(t.channelType)
		if rendered, err = alerting.Render(format, body, data); err != nil {
			return err
		}
	}
	del.Format, del.Title, del.Body = format, data.Title, rendered
	_, err = alerttopic.SubmitNew(ctx, d.db, uid, del, now)
	return err
}

// faultData is what a notice of a node's fault to a channel renders from.
func faultData(f *faultRecord, notice string, now time.Time) alerting.TemplateData {
	data := baseFaultData(f, now)
	data.SubjectKey, data.SubjectTitle, data.SubjectValue = "node", "Node", f.node
	message := f.Message.String
	switch notice {
	case noticeOpen:
		data.Title = "[FAULT] " + f.Rule.String
		switch {
		case commonfaults.HasTaintAction(f.Action.String):
			message += ". The node is isolated: it takes no new workloads, and those on it go on."
		case f.NotIsolatedReason == v1.FaultObserved:
			message += ". The rule only observes: it would have isolated the node."
		case f.NotIsolatedReason == v1.FaultClusterLimit:
			message += ". The node is NOT isolated, since a fifth of the cluster's nodes are already. It is once one of them is released."
		}
	case noticeLost:
		data.Title = "[SIGNAL LOST] " + f.Rule.String
		message = "The fault stays open, but its signal is not reported any more, which is not a recovery: the data plane of the cluster may not be reached. " + message
	case noticeEnd:
		data.Title, data.Status, data.SeverityColor = "[RESOLVED] "+f.Rule.String, v1.AlertStateResolved, alerting.SeverityColor(data.Severity, v1.AlertStateResolved)
		switch {
		case f.StoppedBy != "":
			message = fmt.Sprintf("Stopped by %s. %s", f.StoppedBy, message)
		case f.EndReason == v1.FaultEndRuleDisabled:
			message = "Ended because its rule no longer applies, which does not say that the node is well. " + message
		default:
			message = "Recovered. " + message
		}
		if f.IsolatedAt != nil {
			message += " The node takes new workloads again."
		}
	}
	data.Message = message
	return data
}

func baseFaultData(f *faultRecord, now time.Time) alerting.TemplateData {
	labels := map[string]string{"rule": f.Rule.String, "cluster": f.Cluster.String, "severity": f.Severity.String}
	if f.node != "" {
		labels["node"] = f.node
	}
	return alerting.TemplateData{AlertName: f.Rule.String, Severity: f.Severity.String, Status: v1.AlertStateFiring,
		SeverityColor: alerting.SeverityColor(f.Severity.String, v1.AlertStateFiring), Source: "fault rule", Cluster: f.Cluster.String, NodeName: f.node,
		FiredAt: f.began.UTC().Format(time.RFC3339), SentAt: now.UTC().Format(time.RFC3339), Labels: labels}
}

// workloadLink is the page of a workload, " " and all, empty when the console's address is not known.
func workloadLink(id string) string {
	if origin := commonconfig.GetConsoleOrigin(); origin != "" {
		return " " + origin + "/training/detail?id=" + id
	}
	return ""
}

// tellOwner tells the owner of a workload, and the managers of its workspace, each once.
func (d *Dispatcher) tellOwner(ctx context.Context, f *faultRecord, w v1.FaultAffectedWorkload, notice, title, message string, now time.Time) error {
	emails, err := d.ownerEmails(ctx, w.OwnerID, w.Workspace, func(u *v1.User) bool { return v1.TakesPlatformNotice(u, d.cfg.PlatformNotice) })
	if err != nil {
		return err
	}
	data := baseFaultData(f, now)
	data.Title, data.Message, data.WorkloadID = title, message, w.ID
	for _, t := range emailTargets(emails) {
		del := faultDelivery(f, notice, t)
		// Nothing ends it, so it has no state, by which the records of what goes on are kept longer.
		del.WorkloadID, del.Notice, del.State = w.ID, notice, ""
		if err := d.submitFault(ctx, ownerUID(f, w, notice, t.destination), del, t, data, now); err != nil {
			return err
		}
	}
	return nil
}

func ownerUID(f *faultRecord, w v1.FaultAffectedWorkload, notice, destination string) string {
	return deliveryUID(f.Uid+"/"+firstOf(w.UID, w.ID), faultFiring, notice, destination)
}

var causeTexts = map[v1.FailureCause]string{
	v1.FailureNodeLost:     "its node was lost",
	v1.FailureNodeShutdown: "its node was shut down",
	v1.FailureEvicted:      "it was evicted from its node",
	v1.FailurePreempted:    "it was preempted",
}

// noticeWorkloadEnded tells the owner that the platform ended a workload. The channels are told only when the rule names
// some: such a fault is for the owner to act on.
func (d *Dispatcher) noticeWorkloadEnded(ctx context.Context, r *noticeRound, f *faultRecord) error {
	if d.isNoticed(f, noticeEnd) || r.silenced(f) {
		return nil
	}
	w, n := f.Workload, f.notification()
	if f.spec == nil || n.Silent {
		return nil
	}
	if n.Owners {
		var b strings.Builder
		fmt.Fprintf(&b, "Your workload %s failed because %s, at %s", firstOf(w.DisplayName, w.ID), causeTexts[w.Cause], w.EndedAt.UTC().Format(time.RFC3339))
		if f.node = w.NodeName; f.node != "" {
			fmt.Fprintf(&b, ", on node %s", f.node)
		}
		b.WriteString(". This was the platform's doing, not the workload's. It is not restarted on its own: submit it again if you need it, from its last checkpoint if it has one.")
		b.WriteString(workloadLink(w.ID))
		title := "[ENDED BY THE PLATFORM] " + firstOf(w.DisplayName, w.ID)
		if err := d.tellOwner(ctx, f, v1.FaultAffectedWorkload{ID: w.ID, UID: w.UID, Workspace: w.Workspace, OwnerID: w.OwnerID}, alerttopic.NoticeEndedByPlatform,
			title, b.String(), r.now); err != nil {
			return err
		}
	}
	targets, err := d.channelTargets(ctx, n.Channels, n.Template, f.Rule.String)
	if err != nil {
		return err
	}
	for _, t := range targets {
		data := baseFaultData(f, r.now)
		data.Title, data.Message, data.WorkloadID = "[FAULT] "+f.Rule.String, f.Message.String, w.ID
		data.SubjectKey, data.SubjectTitle, data.SubjectValue = "workload", "Workload", w.ID
		if err := d.submitFault(ctx, deliveryUID(f.Uid, faultFiring, noticeOpen, t.destination), faultDelivery(f, noticeOpen, t), t, data, r.now); err != nil {
			return err
		}
	}
	d.markNoticed(f, noticeEnd)
	return nil
}

// noticeStillRunning tells, once a node has had a fault for ownerNoticeDelay, the owners of the workloads that still run on
// it. Those that moved, wait or ended are not told, and one on a node with several faults is told once.
func (d *Dispatcher) noticeStillRunning(ctx context.Context, r *noticeRound, f *faultRecord) error {
	if n := f.notification(); f.over() || f.spec == nil || !n.Owners || n.Silent || f.NotIsolatedReason == v1.FaultVirtualNode || f.RecoveredAt != nil ||
		r.now.Sub(f.began) < ownerNoticeDelay || d.isNoticed(f, alerttopic.NoticeStillRunning) || r.silenced(f) {
		return nil
	}
	for _, w := range f.Affected {
		if w.Unattended {
			continue
		}
		live := &v1.Workload{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: w.ID}, live); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if string(live.UID) != w.UID || live.IsEnd() || !commonworkload.RunsOnNode(live, f.Node.String) {
			continue
		}
		told, err := d.toldOfNode(ctx, r, f, w)
		if err != nil {
			return err
		}
		if told {
			continue
		}
		name := firstOf(v1.GetDisplayName(live), w.ID)
		message := fmt.Sprintf("Node %s, which your workload %s runs on, has had a fault since %s: %s. The platform does not move the workload. "+
			"Save a checkpoint, and submit it again if it is stuck or its results look wrong.%s", f.node, name, f.began.UTC().Format(time.RFC3339), f.Message.String, workloadLink(w.ID))
		if err := d.tellOwner(ctx, f, w, alerttopic.NoticeStillRunning, "[NODE FAULT] "+name, message, r.now); err != nil {
			return err
		}
	}
	d.markNoticed(f, alerttopic.NoticeStillRunning)
	return nil
}

// toldOfNode reports whether the owner of a workload was told for another fault of the node that was open at the same time.
func (d *Dispatcher) toldOfNode(ctx context.Context, r *noticeRound, f *faultRecord, w v1.FaultAffectedWorkload) (bool, error) {
	for _, o := range r.faults {
		if o == f || o.Workload != nil || o.Node.String != f.Node.String || o.Cluster.String != f.Cluster.String || o.over() && o.ended.Before(f.began) {
			continue
		}
		records, err := d.db.ListNotificationsByName(ctx, topicAlert, o.Uid, maxFiringRecords)
		if err != nil {
			return false, err
		}
		for _, n := range records {
			if del, err := alerttopic.Decode(n.Data); err == nil && del.WorkloadID == w.ID && del.Notice == alerttopic.NoticeStillRunning {
				return true, nil
			}
		}
	}
	return false, nil
}

// noticeFailedOnNode tells the owners of the workloads that failed on their own while their node had a critical fault that
// the machine may be why. One the platform ended has its own notice.
func (d *Dispatcher) noticeFailedOnNode(ctx context.Context, r *noticeRound) error {
	type candidate struct {
		fault    *faultRecord
		workload v1.FaultAffectedWorkload
	}
	byID := map[string]candidate{}
	endedByPlatform := map[string]bool{}
	for _, f := range r.faults {
		if f.Workload != nil {
			endedByPlatform[f.Workload.ID] = true
			continue
		}
		if n := f.notification(); f.spec == nil || !n.Owners || n.Silent || f.Severity.String != string(v1.AlertSeverityCritical) ||
			f.NotIsolatedReason == v1.FaultVirtualNode || r.silenced(f) {
			continue
		}
		for _, w := range f.Affected {
			if _, ok := byID[w.ID]; !ok && !w.Unattended && !d.isNoticed(f, alerttopic.NoticeFailedOnNode+"/"+w.ID) {
				byID[w.ID] = candidate{f, w}
			}
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		if !endedByPlatform[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	rows, err := d.db.SelectWorkloads(ctx, sqrl.And{sqrl.Eq{"workload_id": ids}, sqrl.Eq{"phase": string(v1.WorkloadFailed)}}, nil, len(ids), 0)
	if err != nil {
		return fmt.Errorf("read the failed workloads: %w", err)
	}
	var errs []error
	for _, row := range rows {
		c := byID[row.WorkloadId]
		end := row.EndTime.Time
		if c.fault == nil || !row.EndTime.Valid || r.now.Sub(end) < failureSettles {
			continue
		}
		key := alerttopic.NoticeFailedOnNode + "/" + row.WorkloadId
		if row.WorkloadUId.String == c.workload.UID && end.After(c.fault.began) && (!c.fault.over() || end.Before(c.fault.ended)) {
			name := firstOf(row.DisplayName, row.WorkloadId)
			message := fmt.Sprintf("Your workload %s failed at %s. Its node %s had a fault then, which may be why: %s. Submit it again if you find nothing wrong with it.%s",
				name, end.UTC().Format(time.RFC3339), c.fault.node, c.fault.Message.String, workloadLink(row.WorkloadId))
			if err := d.tellOwner(ctx, c.fault, c.workload, alerttopic.NoticeFailedOnNode, "[FAILED ON A FAULTY NODE] "+name, message, r.now); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		d.markNoticed(c.fault, key)
	}
	return errors.Join(errs...)
}

// noticeRuleLimits tells the channels of a rule that it has more faults than it may, which means that it is wrong: once for
// each change of the rule.
func (d *Dispatcher) noticeRuleLimits(ctx context.Context, r *noticeRound) error {
	told := map[string]bool{}
	for _, f := range r.faults {
		if f.rule == nil || f.rule.Status.FaultsNotRecorded == 0 || told[f.rule.Name] {
			continue
		}
		told[f.rule.Name] = true
		n := f.notification()
		names := n.Channels
		if len(names) == 0 {
			names = r.defaults
		}
		targets, err := d.channelTargets(ctx, names, "", f.rule.Name)
		if err != nil {
			return err
		}
		for _, t := range targets {
			data := baseFaultData(&faultRecord{Fault: &dbclient.Fault{Rule: f.Rule, Cluster: f.Cluster, Severity: f.Severity}, began: r.now}, r.now)
			data.Title = "[RULE PROBLEM] " + f.rule.Name
			data.Message = fmt.Sprintf("The rule has %d open faults on a cluster, the most it may have, and %d more are not recorded. It probably matches what is not broken: "+
				"correct it or disable it, which ends its faults and releases their nodes.", maxOpenFaults, f.rule.Status.FaultsNotRecorded)
			del := faultDelivery(f, noticeOpen, t)
			del.FaultID, del.Firing, del.State = "", "", ""
			if err := d.submitFault(ctx, deliveryUID("rule/"+string(f.rule.UID), fmt.Sprint(f.rule.Generation), "limit", t.destination), del, t, data, r.now); err != nil {
				return err
			}
		}
	}
	return nil
}
