/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// LoadErrorsTotal counts failures to read the objects a policy decision needs. The caller
	// skips or refuses the decision, so a non-zero rate means policies are not being applied.
	LoadErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_workload_policy_load_errors_total",
		Help: "Total failures to read the Workspaces, WorkloadPolicyConfigs and WorkloadPolicies a policy decision needs.",
	})

	// MissingPolicyTotal counts resolutions that met a config binding a policy that does not
	// exist; the binding is ignored. Unlabelled because config and policy names come and go;
	// the effective policy query names the missing policies.
	MissingPolicyTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_workload_policy_missing_total",
		Help: "Total resolutions that ignored a WorkloadPolicyConfig binding to a WorkloadPolicy that does not exist.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(LoadErrorsTotal, MissingPolicyTotal)
}
