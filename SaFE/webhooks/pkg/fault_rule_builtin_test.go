/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"os"
	"slices"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

// The rules of the chart pass the CRD and the webhook, one after the other as Helm creates them, name no channel, which
// a new cluster does not have, and only checks that exist.
func TestTheBuiltinFaultRulesAreValid(t *testing.T) {
	raw, err := os.ReadFile("../../charts/primus-safe-cr/files/fault-rules.yaml")
	assert.NilError(t, err)
	var rules []struct {
		Name     string         `json:"name"`
		Hardware bool           `json:"hardware"`
		Spec     map[string]any `json:"spec"`
	}
	assert.NilError(t, yaml.UnmarshalStrict(raw, &rules))
	assert.Equal(t, len(rules), 10)
	validate := crdValidate(t, "faultrules")
	v := &FaultRuleValidator{Client: alertClient(t), decoder: newDecoder(t)}
	ids := map[string]string{}
	for _, r := range rules {
		r.Spec["clusters"] = map[string]any{"selector": map[string]any{}}
		doc, err := yaml.Marshal(map[string]any{"apiVersion": "amd.com/v1", "kind": "FaultRule", "metadata": map[string]any{"name": r.Name}, "spec": r.Spec})
		assert.NilError(t, err)
		assert.NilError(t, validate(string(doc)).ToAggregate(), r.Name)
		rule := &v1.FaultRule{}
		assert.NilError(t, yaml.UnmarshalStrict(doc, rule), r.Name)
		resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, rule, nil))
		assert.Assert(t, resp.Allowed, "%s: %v", r.Name, resp.Result)
		assert.NilError(t, v.Create(context.Background(), &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: rule.Name}, Spec: rule.Spec}))
		ids[rule.Name] = rule.RuleID()

		assert.Assert(t, rule.Spec.Notification != nil && len(rule.Spec.Notification.Channels) == 0, r.Name)
		judgedOnDataPlane := rule.Spec.HasRendered()
		for _, s := range rule.Spec.Sources {
			if c := s.NodeCondition; c != nil && c.Check != "" {
				assert.Assert(t, slices.ContainsFunc(commonfaults.NodeChecks, func(n commonfaults.NodeCheck) bool { return n.ID == c.Check }), "%s: check %s", r.Name, c.Check)
			}
		}
		assert.Assert(t, r.Hardware || !judgedOnDataPlane, "%s needs the data plane", r.Name)
	}
	// The failover list and the taints on the nodes name these.
	for name, id := range map[string]string{"node-not-ready": "NotReady", "node-disk-pressure": "DiskPressure", "node-memory-pressure": "MemoryPressure",
		"node-pid-pressure": "PIDPressure", "node-network-unavailable": "NetworkUnavailable", "gpu-lost": "gpu-lost"} {
		assert.Equal(t, ids[name], id)
	}
}
