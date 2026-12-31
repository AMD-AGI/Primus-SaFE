/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

import (
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// NodeNotReady is the ID of the fault of a node whose Ready condition is not true.
const NodeNotReady = "NotReady"

// ConditionId is the ID of the fault of a node condition of Kubernetes.
func ConditionId(condition string) string {
	if condition == string(corev1.NodeReady) {
		return NodeNotReady
	}
	return condition
}

// ClaimedIds are the IDs, in lower case, of the node conditions and node checks the FaultRules judge on a cluster, also
// while they are disabled there. The faults of the others are made from the fault ConfigMap.
func ClaimedIds(rules []v1.FaultRule, cluster *v1.Cluster) map[string]bool {
	out := map[string]bool{}
	for i := range rules {
		if !rules[i].DeletionTimestamp.IsZero() || !rules[i].SelectsCluster(cluster) {
			continue
		}
		for _, s := range rules[i].Spec.Sources {
			switch c := s.NodeCondition; {
			case c == nil:
			case c.Check != "":
				out[c.Check] = true
			case c.IsKubernetes():
				out[strings.ToLower(ConditionId(c.Type))] = true
			}
		}
	}
	return out
}

// KindsOf are the kinds of the workloads a rule limited to w is about, sorted; nil when it is not limited.
func KindsOf(w *v1.RuleWorkloads) []string {
	if w == nil || len(w.Scopes) == 0 && len(w.Kinds) == 0 {
		return nil
	}
	var out []string
	for _, kind := range policy.Kinds() {
		if MatchesWorkload(w, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// MatchesWorkload reports whether a rule limited to w is about workloads of a kind: every kind when it is not limited.
func MatchesWorkload(w *v1.RuleWorkloads, kind string) bool {
	if w == nil || len(w.Scopes) == 0 && len(w.Kinds) == 0 {
		return true
	}
	return slices.Contains(w.Kinds, kind) || slices.Contains(w.Scopes, policy.ScopeOfKind(kind))
}

// Detail is what the fault table keeps, as JSON, of a Fault of a FaultRule beyond its columns; the object is deleted
// when the Fault ends.
type Detail struct {
	CheckIds          []string                   `json:"checkIds,omitempty"`
	Workload          *v1.FaultWorkload          `json:"workload,omitempty"`
	NotIsolatedReason string                     `json:"notIsolatedReason,omitempty"`
	IsolationSource   string                     `json:"isolationSource,omitempty"`
	IsolatedAt        *metav1.Time               `json:"isolatedAt,omitempty"`
	ReleasedAt        *metav1.Time               `json:"releasedAt,omitempty"`
	Signals           []v1.FaultSignal           `json:"signals,omitempty"`
	Affected          []v1.FaultAffectedWorkload `json:"affected,omitempty"`
	AffectedCount     int32                      `json:"affectedCount,omitempty"`
	RecoveredAt       *metav1.Time               `json:"recoveredAt,omitempty"`
	StoppedBy         string                     `json:"stoppedBy,omitempty"`
	StoppedAt         *metav1.Time               `json:"stoppedAt,omitempty"`
	EndReason         string                     `json:"endReason,omitempty"`
}

// EncodeDetail is a Fault's detail as the table keeps it, empty for a Fault that is not of a FaultRule.
func EncodeDetail(f *v1.Fault) string {
	if !f.IsFromRule() {
		return ""
	}
	raw, err := json.Marshal(Detail{CheckIds: f.Spec.CheckIds, Workload: f.Spec.Workload, NotIsolatedReason: f.Spec.NotIsolatedReason,
		IsolationSource: f.Status.IsolationSource, IsolatedAt: f.Status.IsolatedAt, ReleasedAt: f.Status.ReleasedAt,
		Signals: f.Status.Signals, Affected: f.Status.Affected, AffectedCount: f.Status.AffectedCount, RecoveredAt: f.Status.RecoveredAt, StoppedBy: f.Spec.StoppedBy, StoppedAt: f.Spec.StoppedAt,
		EndReason: f.Status.EndReason})
	if err != nil {
		return ""
	}
	return string(raw)
}

// DecodeDetail reads a detail of the table; an empty or a broken one is an empty Detail.
func DecodeDetail(s string) Detail {
	var d Detail
	if s != "" && json.Unmarshal([]byte(s), &d) != nil {
		return Detail{}
	}
	return d
}
