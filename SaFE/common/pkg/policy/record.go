/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"encoding/json"
	"slices"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// LowUtilRecord is the low utilization policy a workload was judged under when the controller
// last checked it, stored in v1.WorkloadLowUtilPolicyAnnotation.
type LowUtilRecord struct {
	// The config that applied, "" when it was made up from legacy workspace fields.
	Config string `json:"config,omitempty"`
	Source Source `json:"source"`
	Policy string `json:"policy"`
	Set    Set    `json:"set"`
	// default, team:<id> or user.
	Level        string                  `json:"level"`
	Mode         v1.LowUtilizationMode   `json:"mode,omitempty"`
	Rules        []v1.LowUtilizationRule `json:"rules,omitempty"`
	GracePeriod  string                  `json:"gracePeriod,omitempty"`
	NotifyBefore string                  `json:"notifyBefore,omitempty"`
	Cooldown     string                  `json:"cooldown,omitempty"`
	DryRun       bool                    `json:"dryRun,omitempty"`
	// Indexes into Rules of the rules the workload was last found idle under.
	Matched    []int  `json:"matched,omitempty"`
	ResolvedAt string `json:"resolvedAt,omitempty"`
}

// NewLowUtilRecord records the bound policy a decision was made under.
func NewLowUtilRecord(set *LowUtilSet, b Bound) *LowUtilRecord {
	p := b.Policy.Spec.Rules.LowUtilization
	return &LowUtilRecord{
		Config:       set.Config,
		Source:       set.Source,
		Policy:       b.Name(),
		Set:          b.Set,
		Level:        b.LevelName(),
		Mode:         p.Mode,
		Rules:        slices.Clone(p.EffectiveRules()),
		GracePeriod:  p.GracePeriod,
		NotifyBefore: p.NotifyBefore,
		Cooldown:     p.Cooldown,
		DryRun:       p.DryRun,
	}
}

// LowUtilization returns the recorded low utilization rule.
func (r *LowUtilRecord) LowUtilization() *v1.LowUtilizationPolicy {
	return &v1.LowUtilizationPolicy{
		Mode:         r.Mode,
		Rules:        slices.Clone(r.Rules),
		GracePeriod:  r.GracePeriod,
		NotifyBefore: r.NotifyBefore,
		Cooldown:     r.Cooldown,
		DryRun:       r.DryRun,
	}
}

// SameAs reports whether two records hold the same policy and matches, ignoring the time.
func (r *LowUtilRecord) SameAs(o *LowUtilRecord) bool {
	if r == nil || o == nil {
		return r == nil && o == nil
	}
	a, b := *r, *o
	a.ResolvedAt, b.ResolvedAt = "", ""
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// ReadLowUtilRecord returns the record on a workload, or nil when it has none or it cannot be read.
func ReadLowUtilRecord(w *v1.Workload) *LowUtilRecord {
	raw := v1.GetAnnotation(w, v1.WorkloadLowUtilPolicyAnnotation)
	if raw == "" {
		return nil
	}
	r := &LowUtilRecord{}
	if err := json.Unmarshal([]byte(raw), r); err != nil {
		return nil
	}
	return r
}

// Encode returns the annotation value of the record.
func (r *LowUtilRecord) Encode() string {
	data, _ := json.Marshal(r)
	return string(data)
}
