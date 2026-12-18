/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alertgroup derives the key that decides which alerts are treated as
// one thing.
//
// It is shared because everything that groups alerts has to agree on it: the
// alert dispatcher uses the key to decide which alerts collapse into one
// notification, and escalating alerts to faults must collapse the same set. If
// their readings of a scope diverged the operator would get a fault covering
// 39 nodes alongside 39 notifications, or the reverse — the aggregation would
// look done on one side and be undone on the other.
package alertgroup

import "strings"

// AlertDimension is the group scope selecting the alert-definition dimension,
// optionally suffixed as "alert:<label>[,<label>...]" to subdivide the
// definition by label.
//
// The suffix is what makes the dimension usable on a rule covering more than one
// subject. A component-down rule is a single definition standing for "a
// component is not up", and which component it is about lives in a label — so
// grouping on the bare definition would file "the rdma exporter is down on 39
// nodes" and "the node agent is down on 2" as one group describing neither.
// Naming the label carrying the subject keeps one group per component while
// still collapsing the nodes.
const AlertDimension = "alert"

// Subject is the part of an alert a group key is derived from. It is a plain
// struct rather than an interface because both callers already hold these
// fields in their own alert types, and the mapping is a field copy.
type Subject struct {
	AlertName  string
	NodeName   string
	WorkloadID string
	Labels     map[string]string
}

// SeverityRank orders severities so thresholds can be compared. Shared because
// it is a vocabulary, not a computation: the spellings that count as critical
// decide which alerts a min_severity admits, and a service that recognised only
// "critical" would silently ignore rules written against "fatal".
//
// Unknown ranks as warning rather than 0, so an alert with a severity nobody
// anticipated is still admitted by a warning threshold instead of being dropped.
func SeverityRank(s string) int {
	switch strings.ToLower(s) {
	case "critical", "crit", "fatal":
		return 2
	case "info", "informational":
		return 0
	default: // warning and unknown
		return 1
	}
}

// NameAllowed reports whether an alert name passes a rule's name filter, where
// an empty filter means "any name". Shared for the same reason as the rank: the
// empty-means-any convention is what makes a catch-all rule possible, and a
// caller reading it as "matches nothing" would disable that rule instead.
func NameAllowed(name string, allow []string) bool {
	if len(allow) == 0 {
		return true
	}
	for _, n := range allow {
		if n == name {
			return true
		}
	}
	return false
}

// IsAlertDimension reports whether a group scope is the alert-definition
// dimension, in either its bare or label-subdivided spelling. Callers test this
// to decide things that follow from the dimension being non-entity — fault scope,
// whether a node name applies, which aggregation path serves it — and a copy of
// the prefix test per call site would be a chance for those to disagree.
func IsAlertDimension(groupBy string) bool {
	return groupBy == AlertDimension || strings.HasPrefix(groupBy, AlertDimension+":")
}

// Dimensions returns the label names a group scope discriminates on, in the
// order Key consumes them.
//
// It exists so callers can reason about a scope without re-deriving what Key
// already encodes. The notification layer uses it to check that a rule's
// declared display subject is a subset of what its group actually separates: a
// subject naming a label the group collapses over would label a merged
// notification with one member's value while describing all of them.
func Dimensions(groupBy string) []string {
	if IsAlertDimension(groupBy) {
		suffix := strings.TrimPrefix(groupBy, AlertDimension+":")
		if suffix == groupBy {
			return nil // bare "alert" separates on the definition alone
		}
		var out []string
		for _, label := range strings.Split(suffix, ",") {
			if label = strings.TrimSpace(label); label != "" {
				out = append(out, label)
			}
		}
		return out
	}
	switch groupBy {
	case "node_gpu":
		return []string{"node", "gpu_id"}
	case "node_rdma":
		return []string{"node", "rdma_dev"}
	case "workload":
		return []string{"workload"}
	default: // node
		return []string{"node"}
	}
}

// Key renders the group key for a subject under a group scope, or "" when the
// scope needs an entity dimension the subject does not carry. An empty key means
// "this alert cannot be grouped this way", and callers skip the alert rather
// than inventing a key for it — grouping alerts that share only a missing field
// would merge unrelated failures.
func Key(s Subject, groupBy string) string {
	if IsAlertDimension(groupBy) {
		return alertKey(s, groupBy)
	}
	switch groupBy {
	case "node_gpu":
		if s.NodeName == "" || s.Labels["gpu_id"] == "" {
			return ""
		}
		return "node/" + s.NodeName + "/gpu/" + s.Labels["gpu_id"]
	case "node_rdma":
		if s.NodeName == "" || s.Labels["rdma_dev"] == "" {
			return ""
		}
		return "node/" + s.NodeName + "/rdma/" + s.Labels["rdma_dev"]
	case "workload":
		w := s.Labels["workload"]
		if w == "" {
			w = s.WorkloadID
		}
		if w == "" {
			return ""
		}
		return "workload/" + w
	default: // node
		if s.NodeName == "" {
			return ""
		}
		return "node/" + s.NodeName
	}
}

// alertKey renders the alert-definition key, appending the values of any labels
// named in the group_by suffix. A label the alert does not carry contributes an
// empty value rather than disqualifying the alert: alerts missing it do share a
// group, and dropping them would silently stop grouping them at all.
func alertKey(s Subject, groupBy string) string {
	if s.AlertName == "" {
		return ""
	}
	key := AlertDimension + "/" + s.AlertName
	suffix := strings.TrimPrefix(groupBy, AlertDimension+":")
	if suffix == groupBy {
		return key // bare "alert", no label subdivision
	}
	for _, label := range strings.Split(suffix, ",") {
		if label = strings.TrimSpace(label); label != "" {
			key += "/" + label + "/" + s.Labels[label]
		}
	}
	return key
}
