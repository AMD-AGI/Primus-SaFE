/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alertgroup"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

// notificationGroupBy is the scope notifications are gathered by: the alert's definition, so one rule failing on
// many nodes or workloads is one message to each destination rather than one per alert.
const notificationGroupBy = alertgroup.AlertDimension

// maxNamed is how many subjects a merged notification names before it only counts the rest, maxNameLen how long
// each name is at most, and maxGroupMembers how many alerts one notification tells of: a full group is sent at the
// next tick, and the group's next alert starts another.
const (
	maxNamed        = 10
	maxNameLen      = 64
	maxGroupMembers = 100
)

// member is one alert's notification to a destination, waiting in a group: key is the alert's object, firing its
// FiringKey.
type member struct {
	key                         alertKey
	uid, alertID, firing, state string
	data                        alerting.TemplateData
}

// pendingGroup gathers the alerts of one group, in one state, to one destination, until due; seq orders the groups
// that fall due at the same time by their creation.
type pendingGroup struct {
	target  target
	due     time.Time
	seq     uint64
	members []member
}

// groupKey is the group of an alert's notification to a target; "" when it is sent on its own. Firing and resolved
// alerts are kept apart, since the state is what the reader acts on, and so are targets whose recipients or Secret
// differ, as a resolved's target is the one stored with its firing. A webhook's consumer reads one alert's fields,
// so its notifications are not gathered; nor are those to the owner of a workload, who acts on each.
func groupKey(cluster string, alert *v1.Alert, t target) string {
	if t.channelType == v1.NotificationChannelWebhook || t.channel == "" {
		return ""
	}
	st := alert.Status
	key := alertgroup.Key(alertgroup.Subject{AlertName: firstOf(st.Rule, st.Labels["alertname"]), NodeName: st.Subject.Node,
		WorkloadID: st.Subject.ID, Labels: st.Labels}, notificationGroupBy)
	if key == "" {
		return ""
	}
	secret := ""
	if ref := t.urlSecret; ref != nil {
		secret = ref.Namespace + "/" + ref.Name + "/" + ref.Key
	}
	recipients := append([]string(nil), t.recipients...)
	sort.Strings(recipients)
	return strings.Join([]string{cluster, st.State, key, t.destination, secret, strings.Join(recipients, ",")}, "|")
}

// holdsAlert reports whether a notification of the alert is gathering in a group or being stored by the flush.
func (d *Dispatcher) holdsAlert(key alertKey) bool {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	return d.heldAlerts[key] > 0
}

// isHeld reports whether the notification with uid is gathering in a group or being stored by the flush.
func (d *Dispatcher) isHeld(uid string) bool {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	return d.held[uid]
}

// hold adds a notification to its group, which is due GroupWait after its first, or at once when it is full.
func (d *Dispatcher) hold(key string, t target, m member, now time.Time) {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	if d.held[m.uid] {
		return
	}
	g := d.groups[key]
	if g == nil {
		d.groupSeq++
		g = &pendingGroup{target: t, due: now.Add(d.cfg.GroupWait), seq: d.groupSeq}
		d.groups[key] = g
	}
	g.members = append(g.members, m)
	d.held[m.uid] = true
	d.heldAlerts[m.key]++
	if len(g.members) >= maxGroupMembers {
		g.due = now
		delete(d.groups, key)
		d.groups[fmt.Sprintf("%s|%d", key, g.seq)] = g
	}
}

// release lets go of notifications that left their group, stored or not. The caller holds groupMu.
func (d *Dispatcher) release(members []member) {
	for _, m := range members {
		delete(d.held, m.uid)
		if d.heldAlerts[m.key]--; d.heldAlerts[m.key] <= 0 {
			delete(d.heldAlerts, m.key)
		}
	}
}

// runFlush sends the groups as they fall due until ctx ends.
func (d *Dispatcher) runFlush(ctx context.Context) {
	ticker := time.NewTicker(max(d.cfg.GroupWait/6, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.flush(ctx, false)
		}
	}
}

// flush sends the groups that are due, or all of them, in the order they fell due, so a resolved and the next firing
// of an alert reach a destination in that order. A group's notifications stay held until it is stored, so a resolved
// dispatched meanwhile waits for its firing's records. A group that cannot be stored is let go: its alerts are not
// marked submitted, so the next resync gathers them again.
func (d *Dispatcher) flush(ctx context.Context, all bool) {
	now := d.now()
	d.groupMu.Lock()
	var due []*pendingGroup
	for key, g := range d.groups {
		if all || !now.Before(g.due) {
			due = append(due, g)
			delete(d.groups, key)
		}
	}
	d.groupMu.Unlock()
	sort.Slice(due, func(i, j int) bool {
		if !due[i].due.Equal(due[j].due) {
			return due[i].due.Before(due[j].due)
		}
		return due[i].seq < due[j].seq
	})
	view := &flushView{d: d, now: now, clusters: map[string]*clusterView{}}
	for _, g := range due {
		var send, dropped []member
		for _, m := range g.members {
			if d.stillDue(ctx, m, view) {
				send = append(send, m)
			} else {
				dropped = append(dropped, m)
			}
		}
		d.groupMu.Lock()
		d.release(dropped)
		d.groupMu.Unlock()
		if len(send) > 0 {
			if err := d.send(ctx, g.target, send, now); err != nil {
				klog.Warningf("[alert-dispatch] notification of %d alert(s) to %s: %v; the next resync tries again",
					len(send), g.target.destination, err)
			}
		}
		d.groupMu.Lock()
		d.release(send)
		d.groupMu.Unlock()
	}
}

// flushView is what one flush checks the gathered notifications against, each read once: the silences in effect,
// and per cluster its lister and its broken nodes.
type flushView struct {
	d        *Dispatcher
	now      time.Time
	read     bool
	silences []v1.AlertSilence
	err      error
	clusters map[string]*clusterView
}

// clusterView is a cluster's part of a flushView; lister is nil when the cluster is not watched.
type clusterView struct {
	lister amdlisters.AlertNamespaceLister
	read   bool
	broken *brokenNodes
	err    error
}

// activeSilences are the silences in effect at the flush, read at the first call.
func (v *flushView) activeSilences(ctx context.Context) ([]v1.AlertSilence, error) {
	if !v.read {
		v.silences, v.err = v.d.activeSilences(ctx, v.now)
		v.read = true
	}
	return v.silences, v.err
}

// cluster is the view of a cluster, read at the first call.
func (v *flushView) cluster(name string) *clusterView {
	if c, ok := v.clusters[name]; ok {
		return c
	}
	c := &clusterView{}
	if w := v.d.watcherOf(name); w != nil {
		c.lister = w.lister
	}
	v.clusters[name] = c
	return c
}

// brokenNodes are the broken nodes of a cluster, read at the first call.
func (v *flushView) brokenNodes(ctx context.Context, name string) (*brokenNodes, error) {
	c := v.cluster(name)
	if !c.read {
		c.broken, c.err = v.d.brokenNodes(ctx, name, c.lister)
		c.read = true
	}
	return c.broken, c.err
}

// stillDue reports whether a gathered notification is still to be sent at the flush, so the wait also catches what
// changed meanwhile: a firing whose Alert object is gone, a silence that began, and, for a firing, its node
// breaking, which holds it back. A firing that resolved or fired again meanwhile is still sent, so its resolved, which
// goes where the firing went, follows it. One left out is not marked submitted, so a resync looks at it again. An
// alert whose cluster is not watched, as when the dispatcher stops, is sent as gathered.
func (d *Dispatcher) stillDue(ctx context.Context, m member, view *flushView) bool {
	c := view.cluster(m.key.cluster)
	if c.lister == nil {
		return true
	}
	firing := m.state == v1.AlertStateFiring
	alert, err := c.lister.Get(m.key.name)
	if apierrors.IsNotFound(err) {
		return !firing
	}
	if err != nil {
		return true
	}
	if silences, err := view.activeSilences(ctx); err == nil && silencedBy(silences, alertLabels(m.key.cluster, alert)) {
		return false
	}
	if !firing || !d.cfg.Inhibit || !inhibitable(alert) {
		return true
	}
	broken, err := view.brokenNodes(ctx, m.key.cluster)
	if err != nil {
		return true
	}
	held, err := d.heldBackBy(ctx, alert, broken)
	return err != nil || !held
}

// send stores the notification of a group's members to its target. One member is its alert's own notification. More
// are a single notification from the first telling of all of them, and each other alert's delivery is recorded as
// merged into it, so it is known to have been told to the destination. When the first alert's notification was
// stored already, as by another dispatcher over the same table, the group goes out from the next member.
func (d *Dispatcher) send(ctx context.Context, t target, members []member, now time.Time) error {
	sentAt := now.UTC().Format(time.RFC3339)
	for len(members) > 0 {
		first := members[0]
		data, ids := first.data, []string(nil)
		if len(members) > 1 {
			data = mergeData(members, "alerts")
			for _, m := range members {
				ids = append(ids, m.alertID)
			}
		}
		data.SentAt = sentAt
		created, err := d.submit(ctx, first, t, data, now, ids)
		if err != nil {
			return err
		}
		d.markSubmitted(first.key, first.uid)
		members = members[1:]
		if !created {
			continue
		}
		// A merged delivery carries its firing and destination as a sent one does, so its alert's resolved is sent
		// where the merged notification went.
		for _, m := range members {
			if err := alerttopic.SubmitMerged(ctx, d.db, m.uid, &alerttopic.Delivery{Kind: alerttopic.KindAlert, AlertID: m.alertID,
				State: m.state, Firing: m.firing, Destination: t.destination, Channel: t.channel,
				ChannelType: t.channelType, URLSecret: t.urlSecret, Recipients: t.recipients,
				MergedInto: first.alertID}, now); err != nil {
				return err
			}
			d.markSubmitted(m.key, m.uid)
		}
		if len(ids) > 0 {
			klog.Infof("[alert-dispatch] merged %d alerts of %s into one notification to %s", len(ids), first.data.AlertName,
				t.destination)
		}
		return nil
	}
	return nil
}

// mergeData is what a merged notification renders from: its first alert's, with the fields a card shows about the
// subject written for the whole group, so no template presents one member's node or workload as the subject of all. noun is
// what the members are.
func mergeData(members []member, noun string) alerting.TemplateData {
	data := members[0].data
	var nodes, workloads, subjects []string
	for _, m := range members {
		nodes = appendNew(nodes, m.data.NodeName)
		workloads = appendNew(workloads, m.data.WorkloadID)
		subjects = appendNew(subjects, m.data.SubjectValue)
		if alertgroup.SeverityRank(m.data.Severity) > alertgroup.SeverityRank(data.Severity) {
			data.Severity = m.data.Severity
		}
		if m.data.FiredAt < data.FiredAt {
			data.FiredAt = m.data.FiredAt
		}
	}
	data.SeverityColor = alerting.SeverityColor(data.Severity, data.Status)
	data.NodeName, data.WorkloadID = summarise(nodes), summarise(workloads)
	if data.SubjectKey != "" {
		data.SubjectValue = summarise(subjects)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s", len(members), noun)
	if len(subjects) > 0 {
		fmt.Fprintf(&b, " on %d %s(s)", len(subjects), strings.ToLower(firstOf(data.SubjectTitle, "subject")))
	}
	if msg := strings.TrimSpace(data.Message); msg != "" {
		b.WriteString(" — " + msg)
	}
	if len(subjects) > 0 {
		b.WriteString(" [" + summarise(subjects) + "]")
	}
	data.Message = b.String()
	return data
}

// appendNew appends v to values unless it is empty or there already.
func appendNew(values []string, v string) []string {
	if v == "" {
		return values
	}
	for _, x := range values {
		if x == v {
			return values
		}
	}
	return append(values, v)
}

// summarise writes a set of names for a one-line field: sorted, at most maxNamed of them, each cut to maxNameLen,
// and with the total when there is more than one, so a cut is visible.
func summarise(values []string) string {
	if len(values) == 0 {
		return ""
	}
	sorted := append([]string(nil), values...)
	sort.Strings(sorted)
	shown := sorted[:min(len(sorted), maxNamed)]
	for i, v := range shown {
		if cut := alerting.Truncate(v, maxNameLen); cut != v {
			shown[i] = cut + "…"
		}
	}
	if len(sorted) == 1 {
		return shown[0]
	}
	if len(sorted) > maxNamed {
		return fmt.Sprintf("%s (+%d more, %d total)", strings.Join(shown, ", "), len(sorted)-maxNamed, len(sorted))
	}
	return fmt.Sprintf("%s (%d total)", strings.Join(shown, ", "), len(sorted))
}
