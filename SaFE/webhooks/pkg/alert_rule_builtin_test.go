/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/promql"
)

func builtinAlertRules(t *testing.T) map[string]*v1.AlertRule {
	t.Helper()
	raw, err := os.ReadFile("../../charts/primus-safe-cr/files/alert-rules.yaml")
	assert.NilError(t, err)
	var rules []struct {
		Name string         `json:"name"`
		Spec map[string]any `json:"spec"`
	}
	assert.NilError(t, yaml.UnmarshalStrict(raw, &rules))
	validate := crdValidate(t, "alertrules")
	out := map[string]*v1.AlertRule{}
	for _, r := range rules {
		r.Spec["clusters"] = map[string]any{"selector": map[string]any{}}
		doc, err := yaml.Marshal(map[string]any{"apiVersion": "amd.com/v1", "kind": "AlertRule", "metadata": map[string]any{"name": r.Name}, "spec": r.Spec})
		assert.NilError(t, err)
		assert.NilError(t, validate(string(doc)).ToAggregate(), r.Name)
		rule := &v1.AlertRule{}
		assert.NilError(t, yaml.UnmarshalStrict(doc, rule), r.Name)
		out[r.Name] = rule
	}
	assert.Equal(t, len(out), len(rules), "a name twice")
	return out
}

// The rules of the chart pass the CRD and the webhook, beside the built-in fault rules, name no channel, which a new
// cluster does not have, and tell somebody. Every label a summary names is one the rule's result has.
func TestTheBuiltinAlertRulesAreValid(t *testing.T) {
	raw, err := os.ReadFile("../../charts/primus-safe-cr/files/fault-rules.yaml")
	assert.NilError(t, err)
	var faultRules []v1.FaultRule
	var names []struct {
		Name string `json:"name"`
	}
	assert.NilError(t, yaml.Unmarshal(raw, &names))
	for _, n := range names {
		faultRules = append(faultRules, *nodeFaultRule(n.Name, nil))
	}
	rules := builtinAlertRules(t)
	assert.Equal(t, len(rules), 22)
	c := alertClient(t)
	for i := range faultRules {
		assert.NilError(t, c.Create(context.Background(), &faultRules[i]))
	}
	v := &AlertRuleValidator{Client: c, decoder: newDecoder(t)}
	label := regexp.MustCompile(`\$labels\.(\w+)`)
	for name, rule := range rules {
		resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, rule, nil))
		assert.Assert(t, resp.Allowed, "%s: %v", name, resp.Result)
		n := rule.Spec.Notification
		assert.Assert(t, n == nil || len(n.Channels) == 0, name)
		assert.Assert(t, n.TellsOwners() || n.UsesDefaultChannels(), "%s tells nobody", name)
		assert.Assert(t, rule.Spec.Description != "", name)
		if rule.Spec.Type == v1.AlertRuleOutcome {
			continue
		}
		assert.Assert(t, rule.Spec.Annotations["summary"] != "" && rule.Spec.Subject != nil, name)
		if m := rule.Spec.Metric; m != nil {
			for _, l := range append(label.FindAllStringSubmatch(rule.Spec.Annotations["summary"], -1), []string{"", rule.Spec.Subject.Key}) {
				lacks, err := promql.LacksLabel(m.Expr, l[1])
				assert.NilError(t, err)
				assert.Assert(t, !lacks, "%s has no label %s", name, l[1])
			}
			assert.Equal(t, strings.Contains(m.Expr, "workload_kube") && rule.Spec.Subject.Key != "pod" || strings.Contains(m.Expr, "workload_gpu") || strings.Contains(m.Expr, "workload_container"),
				rule.Spec.Workloads != nil, "%s: the types of workloads", name)
			// A rule that reads its own state names itself.
			for _, self := range regexp.MustCompile(`ALERTS\{alertname="([^"]+)"`).FindAllStringSubmatch(m.Expr, -1) {
				assert.Equal(t, self[1], name)
			}
		}
	}
}

// Each rule is about the workloads it is for: the sandboxes and the ephemeral runners only by workspace.
func TestTheWorkloadsOfTheBuiltinAlertRules(t *testing.T) {
	for name, rule := range builtinAlertRules(t) {
		if rule.Spec.Workloads == nil {
			continue
		}
		kinds := commonfaults.KindsOf(rule.Spec.Workloads)
		byWorkspace := rule.Spec.Type == v1.AlertRuleOutcome || rule.Spec.Subject.Key == "workspace"
		for _, kind := range []string{"Sandbox", "EphemeralRunner"} {
			assert.Assert(t, byWorkspace || !slices.Contains(kinds, kind), "%s: %s", name, kind)
		}
		for prefix, want := range map[string]string{"train-": "PyTorchJob", "infer-": "Deployment", "ci-": "AutoscalingRunnerSet", "sandbox-": "Sandbox", "workload-": "Authoring"} {
			assert.Equal(t, slices.Contains(kinds, want), strings.HasPrefix(name, prefix) || prefix != "sandbox-" && strings.HasPrefix(name, "workload-"), "%s: %s", name, want)
		}
	}
}

// The patterns match what the kernel writes, and not what it writes at every boot.
func TestTheKernelPatternsOfTheBuiltinAlertRules(t *testing.T) {
	rules := builtinAlertRules(t)
	for name, lines := range map[string]map[string]bool{
		"node-memory-corrected-errors": {
			"EDAC MC0: 1 CE on mc#0csrow#2channel#5 (csrow:2 channel:5 page:0x1 offset:0x0 grain:64 syndrome:0x0)": true,
			"EDAC MC0: Giving out device to module amd64_edac":                                                     false,
			"[Hardware Error]: Corrected error, no action required.":                                               false,
		},
		"gpu-reset": {
			"amdgpu 0000:25:00.0: amdgpu: GPU reset begin!. Source:  2":               true,
			"amdgpu 0000:25:00.0: amdgpu: GPU reset succeeded, trying to resume":      false,
			"[drm:amdgpu_job_timedout [amdgpu]] *ERROR* ring sdma0 timeout, signaled": true,
			"amdgpu 0000:25:00.0: amdgpu: ring gfx_0.0.0 uses VM inv eng 0 on hub 0":  false,
		},
	} {
		re := regexp.MustCompile(rules[name].Spec.Log.Pattern)
		for line, want := range lines {
			assert.Equal(t, re.MatchString(line), want, line)
		}
	}
}
