/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// likeEscaper escapes a pattern for ILIKE ... ESCAPE '\', so it matches as the substring it is.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// eventGroup is what an event is about: its pod, or the object it involves when it is about no pod.
type eventGroup struct {
	namespace, pod, podUID, kind, name string
}

func (g eventGroup) labels() map[string]string {
	out := map[string]string{}
	for k, v := range map[string]string{"namespace": g.namespace, "pod": g.pod, "pod_uid": g.podUID} {
		if v != "" {
			out[k] = v
		}
	}
	if g.kind != "" && g.kind != "Pod" {
		out["involved_kind"], out["involved_name"] = g.kind, g.name
	}
	// The templates see the labels: a Node event's node is one of them, so $labels.node names it.
	if node := g.node(); node != "" {
		out["node"] = node
	}
	return out
}

// node is the node an event about a Node is about.
func (g eventGroup) node() string {
	if g.kind == "Node" {
		return g.name
	}
	return ""
}

// evaluateEvents counts the events of the rule's window whose field matches, per group, and reports
// the groups at or above the threshold. The pattern is matched here, so it means what the webhook
// checked; a contains rule also narrows the rows in the query, where ILIKE is the same match.
func (m *Module) evaluateEvents(ctx context.Context, r *rule, now time.Time) error {
	if !slices.Contains(amdv1.LogRuleFields[amdv1.LogRuleEvent], r.field) {
		return fmt.Errorf("field %q is not a column of container_event", r.field)
	}
	query := fmt.Sprintf(`SELECT namespace, pod_name, COALESCE(pod_uid, ''), COALESCE(involved_kind, ''),
		COALESCE(involved_name, ''), COALESCE(%s, '') FROM container_event WHERE last_timestamp >= $1`, r.field)
	args := []any{now.Add(-r.window)}
	if r.regex == nil {
		query += fmt.Sprintf(` AND %s ILIKE $2 ESCAPE '\'`, r.field)
		args = append(args, "%"+likeEscaper.Replace(r.pattern)+"%")
	}
	query += fmt.Sprintf(" ORDER BY last_timestamp DESC LIMIT %d", m.cfg.MaxEventRows)
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	counts := map[eventGroup]int{}
	var order []eventGroup
	read := 0
	for rows.Next() {
		var g eventGroup
		var value string
		if err := rows.Scan(&g.namespace, &g.pod, &g.podUID, &g.kind, &g.name, &value); err != nil {
			return err
		}
		read++
		if !r.matches(value, "") {
			continue
		}
		if counts[g] == 0 {
			order = append(order, g)
		}
		counts[g]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if read == m.cfg.MaxEventRows {
		m.metrics.eventRowsCapped.Inc()
		klog.Warningf("[logrules] %q read the newest %d events of its window only", r.name, read)
	}
	for _, g := range order {
		if n := counts[g]; n >= r.threshold {
			m.fire(ctx, r, r.alert(g.labels(), "", g.node(), n, ""))
		}
	}
	return nil
}
