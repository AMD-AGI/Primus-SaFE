/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policytest

import (
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// Rejections returns safe_policy_rejections_total of a workspace and check.
func Rejections(workspace, check string) float64 {
	return testutil.ToFloat64(policy.RejectionsTotal.WithLabelValues(workspace, check))
}
