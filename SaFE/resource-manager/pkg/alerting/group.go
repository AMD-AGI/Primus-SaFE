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

	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alertgroup"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

// notificationGroupBy is the scope notifications are gathered by: the alert's definition, so one rule failing on
// many nodes or workloads is one message to each destination rather than one per alert.
const notificationGroupBy = alertgroup.AlertDimension

// maxNamed is how many subjects a merged notification names before it only counts the rest.
const maxNamed = 10

// member is one alert's notification to a destination, waiting in a group: key is the alert's object, firing its
// FiringKey.
type member struct {
	key                         alertKey
	uid, alertID, firing, state string
	data                        alerting.TemplateData
}

// pendingGroup gathers the alerts of one group, in one state, to one destination, until due.
type pendingGroup struct {
	target  target
	due     time.Time
	members []member
}

// groupKey is the group of an alert's notification to a destination; "" when the alert cannot be grouped. Firing
// and resolved alerts are kept apart, since the state is what the reader acts on.
func groupKey(cluster string, alert *v1.Alert, destination string) string {
	st := alert.Status
	key := alertgroup.Key(alertgroup.Subject{AlertName: firstOf(st.Rule, st.Labels["alertname"]), NodeName: st.Subject.Node,
		WorkloadID: st.Subject.ID, Labels: st.Labels}, notificationGroupBy)
	if key == "" {
		return ""
	}
	return strings.Join([]string{cluster, st.State, key, destination}, "|")
}

// holdsAlert reports whether a notification of the alert is gathering in a group.
func (d *Dispatcher) holdsAlert(key alertKey) bool {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	for _, g := range d.groups {
		for _, m := range g.members {
			if m.key == key {
				return true
			}
		}
	}
	return false
}

// isHeld reports whether the notification with uid is gathering in a group.
func (d *Dispatcher) isHeld(uid string) bool {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	return d.held[uid]
}

// hold adds a notification to its group, which is due GroupWait after its first.
func (d *Dispatcher) hold(key string, t target, m member, now time.Time) {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	if d.held[m.uid] {
		return
	}
	g := d.groups[key]
	if g == nil {
		g = &pendingGroup{target: t, due: now.Add(d.cfg.GroupWait)}
		d.groups[key] = g
	}
	g.members = append(g.members, m)
	d.held[m.uid] = true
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

// flush sends the groups that are due, or all of them. A group that cannot be stored is let go: its alerts are not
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
	for _, g := range due {
		if err := d.send(ctx, g, now); err != nil {
			klog.Warningf("[alert-dispatch] notification of %d alert(s) to %s: %v; the next resync tries again",
				len(g.members), g.target.destination, err)
		}
		d.groupMu.Lock()
		for _, m := range g.members {
			delete(d.held, m.uid)
		}
		d.groupMu.Unlock()
	}
}

// send stores a group's notification. A group of one is its alert's own notification. A larger one is a single
// notification from its first alert telling of all of them, and each other alert's delivery is recorded as merged
// into it, so it is known to have been told to the destination.
func (d *Dispatcher) send(ctx context.Context, g *pendingGroup, now time.Time) error {
	first := g.members[0]
	if len(g.members) == 1 {
		if err := d.submit(ctx, first, g.target, first.data, now, nil); err != nil {
			return err
		}
		d.markSubmitted(first.key, first.uid)
		return nil
	}
	ids := make([]string, 0, len(g.members))
	for _, m := range g.members {
		ids = append(ids, m.alertID)
	}
	if err := d.submit(ctx, first, g.target, mergeData(g.members), now, ids); err != nil {
		return err
	}
	d.markSubmitted(first.key, first.uid)
	// A merged delivery carries its firing and destination as a sent one does, so its alert's resolved is sent where
	// the merged notification went.
	for _, m := range g.members[1:] {
		if err := alerttopic.SubmitMerged(ctx, d.db, m.uid, &alerttopic.Delivery{Kind: alerttopic.KindAlert, AlertID: m.alertID,
			State: m.state, Firing: m.firing, Destination: g.target.destination, Channel: g.target.channel,
			ChannelType: g.target.channelType, URLSecret: g.target.urlSecret, Recipients: g.target.recipients,
			MergedInto: first.alertID}, now); err != nil {
			return err
		}
		d.markSubmitted(m.key, m.uid)
	}
	klog.Infof("[alert-dispatch] merged %d alerts of %s into one notification to %s", len(g.members), first.data.AlertName,
		g.target.destination)
	return nil
}

// mergeData is what a merged notification renders from: its first alert's, with the fields a card shows about the
// subject written for the whole group, so no template presents one member's node or workload as the subject of all.
func mergeData(members []member) alerting.TemplateData {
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
	fmt.Fprintf(&b, "%d alerts", len(members))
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

// summarise writes a set of names for a one-line field: sorted, at most maxNamed of them, and with the total when
// there is more than one, so a cut is visible.
func summarise(values []string) string {
	if len(values) <= 1 {
		return strings.Join(values, "")
	}
	sorted := append([]string(nil), values...)
	sort.Strings(sorted)
	if len(sorted) > maxNamed {
		return fmt.Sprintf("%s (+%d more, %d total)", strings.Join(sorted[:maxNamed], ", "), len(sorted)-maxNamed, len(sorted))
	}
	return fmt.Sprintf("%s (%d total)", strings.Join(sorted, ", "), len(sorted))
}
