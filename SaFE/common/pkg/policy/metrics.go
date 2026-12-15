/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// RejectCreate is a create whose own request is above the user ceiling or a team total.
	RejectCreate = "create"
	// RejectScale is a scale that grows past the user ceiling or a team total.
	RejectScale = "scale"
	// RejectTimeout is a timeout above the maxRuntime ceiling.
	RejectTimeout = "timeout"
)

var (
	// LoadErrorsTotal counts failures to read the objects a policy decision needs, by workspace;
	// the workspace is empty for a read of every workspace. The caller skips or refuses the
	// decision, so a non-zero rate means policies are not being applied.
	LoadErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_policy_load_errors_total",
		Help: "Total failures to read the Workspaces, PolicyConfigs and Policies a policy decision needs.",
	}, []string{"workspace"})

	// MissingPolicyTotal counts resolutions that met a config binding a policy that does not
	// exist, by workspace; the binding is ignored. The effective policy query names the missing
	// policies.
	MissingPolicyTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_policy_missing_total",
		Help: "Total resolutions that ignored a PolicyConfig binding to a Policy that does not exist.",
	}, []string{"workspace"})

	// UnmigratedTotal counts quota and timeout decisions in a workspace whose config is not marked
	// migrated (phase b) while its Qos, or the user's own Qos in it, would still set a ceiling, by
	// workspace. The Qos no longer applies, so such a workspace runs without those ceilings until
	// policy-migrate --quota moves them.
	UnmigratedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_policy_unmigrated_total",
		Help: "Total quota and timeout decisions that ignored Qos ceilings of a workspace not migrated to Policies.",
	}, []string{"workspace"})

	// RejectionsTotal counts workload creates and updates refused by the quota or timeout ceilings
	// of the policies, by workspace and check (RejectCreate, RejectScale, RejectTimeout). A jump
	// in one workspace points at a wrong tier or binding.
	RejectionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_policy_rejections_total",
		Help: "Total workload creates and updates refused by the quota or timeout ceilings of Policies.",
	}, []string{"workspace", "check"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(LoadErrorsTotal, MissingPolicyTotal, UnmigratedTotal, RejectionsTotal)
}
