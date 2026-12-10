/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

// WorkloadMaxNodes returns the ceiling of the nodes one workload takes and the policy it comes
// from: the smallest in allOf. 0 and nil mean no ceiling.
func (e *Effective) WorkloadMaxNodes(user string, teams []string, kind string) (int, *Bound) {
	allOf, _ := e.Matched(user, teams, kind)
	allOf = WithRule(allOf, RuleWorkloadMaxNodes, kind)
	value := func(b *Bound) int { return *b.Policy.Spec.Rules.WorkloadMaxNodes }
	var smallest *Bound
	for i := range allOf {
		if smallest == nil || value(&allOf[i]) < value(smallest) {
			smallest = &allOf[i]
		}
	}
	if smallest == nil {
		return 0, nil
	}
	return value(smallest), smallest
}
