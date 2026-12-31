/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package promql_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/promql"
)

// The built-in metric rules run over a problem of 48 hours, from began to ended, with a sample a minute: a problem that
// lasts must not look as if it were over.
const (
	began   = 3 * 60
	ended   = began + 48*60
	samples = ended + 30*60
)

// at writes a series with the value of each minute.
func at(value func(minute int) float64) string {
	values := make([]string, samples)
	for i := range values {
		values[i] = fmt.Sprint(value(i))
	}
	return strings.Join(values, " ")
}

// during is one value in the problem and another out of it.
func during(in, out float64) string {
	return at(func(m int) float64 {
		if m >= began && m < ended {
			return in
		}
		return out
	})
}

func always(v float64) string { return at(func(int) float64 { return v }) }

// counting goes up by one every so many minutes of the problem.
func counting(every int) string {
	return at(func(m int) float64 { return float64(max(min(m, ended-1)-began+every, 0) / every) })
}

// builtinMetricRules are the metric rules of the chart as they are written to a cluster, by name, those of a fault rule by
// its name and its signal's.
func builtinMetricRules(t *testing.T) map[string]*v1.MetricRule {
	t.Helper()
	out := map[string]*v1.MetricRule{}
	read := func(file string, into any) {
		raw, err := os.ReadFile("../../../charts/primus-safe-cr/files/" + file)
		require.NoError(t, err)
		require.NoError(t, yaml.Unmarshal(raw, into))
	}
	var alertRules []struct {
		Name string           `json:"name"`
		Spec v1.AlertRuleSpec `json:"spec"`
	}
	read("alert-rules.yaml", &alertRules)
	for _, r := range alertRules {
		m := r.Spec.Metric
		if m == nil {
			continue
		}
		if kinds := faults.KindsOf(r.Spec.Workloads); kinds != nil {
			expr, found, err := promql.LimitToKinds(m.Expr, kinds)
			require.NoError(t, err)
			require.True(t, found, r.Name)
			m.Expr = expr
		}
		out[r.Name] = m
	}
	var faultRules []struct {
		Name string           `json:"name"`
		Spec v1.FaultRuleSpec `json:"spec"`
	}
	read("fault-rules.yaml", &faultRules)
	for _, r := range faultRules {
		for _, s := range r.Spec.Sources {
			if s.Metric != nil {
				out[r.Name+"/"+s.Name] = s.Metric
			}
		}
	}
	return out
}

type ruleCase struct {
	// series are those of what has the problem, and of what must not raise the alert.
	series map[string]string
	// after is how many minutes into the problem the alert fires at the latest, and clears how many after its end it is over.
	after, clears int
}

// TestTheBuiltinMetricRulesHold runs vmalert-tool, whose path VMALERT_TOOL is, on each rule.
func TestTheBuiltinMetricRulesHold(t *testing.T) {
	pod := func(metric, id, kind, pod, more string) string {
		return fmt.Sprintf(`%s{workload_id="%s",workspace="w",workload_type="%s",namespace="w",pod="%s"%s}`, metric, id, kind, pod, more)
	}
	gpu := func(id, kind, n string) string {
		return pod("workload_gpu_utilization", id, kind, id+"-0", `,node="n1",gpu_id="`+n+`"`)
	}
	ready := func(id, kind, p string) string {
		return pod("workload_kube_pod_status_ready", id, kind, p, `,condition="true"`)
	}
	pending := func(id, kind, p string) string {
		return pod("workload_kube_pod_status_phase", id, kind, p, `,phase="Pending"`)
	}
	restarts := func(id, kind string) string {
		return pod("workload_kube_pod_container_status_restarts_total", id, kind, id+"-0", `,container="main"`)
	}
	engine := `{workload_uid="u",workload_name="svc",instance="i"}`

	sandboxes := map[string]string{}
	for i := range 6 {
		id := fmt.Sprintf("sb-%d", i)
		sandboxes[pending(id, "Sandbox", id)] = during(1, 0)
		sandboxes[pod("workload_kube_pod_created", id, "Sandbox", id, "")] = always(began * 60)
	}
	cases := map[string]ruleCase{
		// Five minutes under pressure every four hours.
		"node-disk-pressure-recurring": {map[string]string{
			`kube_node_status_condition{node="n1",condition="DiskPressure",status="true"}`: at(func(m int) float64 {
				if m >= began && m < ended && (m-began)%240 < 5 {
					return 1
				}
				return 0
			}),
			`kube_node_status_condition{node="n2",condition="DiskPressure",status="true"}`: always(0),
		}, 9 * 60, 25 * 60},
		"node-memory-high": {map[string]string{
			`node_memory_working_set_bytes{node="n1"}`:               during(90, 50),
			`kube_node_status_capacity{node="n1",resource="memory"}`: always(100),
			`node_memory_working_set_bytes{node="n2"}`:               always(80),
			`kube_node_status_capacity{node="n2",resource="memory"}`: always(100),
		}, 15, 5},
		"platform-pod-crashloop": {map[string]string{
			`kube_pod_container_status_restarts_total{namespace="p",pod="a",container="c"}`: counting(10),
			`kube_pod_container_status_restarts_total{namespace="w",pod="b",container="c"}`: counting(10),
			pod("workload_kube_pod_info", "job", "PyTorchJob", "b", ""):                     always(1),
		}, 40, 26 * 60},
		// Killed every 20 minutes.
		"platform-pod-oom": {map[string]string{
			`kube_pod_container_status_last_terminated_reason{namespace="p",pod="a",container="c",reason="OOMKilled"}`: at(func(m int) float64 {
				if m >= began {
					return 1
				}
				return 0
			}),
			`kube_pod_container_status_last_terminated_timestamp{namespace="p",pod="a",container="c"}`: at(func(m int) float64 {
				return float64(max(began+(min(m, ended)-began)/20*20, 0) * 60)
			}),
		}, 5, 25 * 60},
		"workload-image-pull-failed": {map[string]string{
			pod("workload_kube_pod_container_status_waiting_reason", "a", "PyTorchJob", "a-0", `,reason="ImagePullBackOff"`): during(1, 0),
			pod("workload_kube_pod_container_status_waiting_reason", "b", "Sandbox", "b-0", `,reason="ImagePullBackOff"`):    during(1, 0),
		}, 15, 5},
		"workload-memory-near-limit": {map[string]string{
			pod("workload_container_memory_rss", "a", "Authoring", "a-0", `,container="main"`):              during(97, 50),
			pod("workload_container_spec_memory_limit_bytes", "a", "Authoring", "a-0", `,container="main"`): always(100),
			// Without a limit.
			pod("workload_container_memory_rss", "b", "Authoring", "b-0", `,container="main"`):              always(97),
			pod("workload_container_spec_memory_limit_bytes", "b", "Authoring", "b-0", `,container="main"`): always(0),
		}, 15, 5},
		"train-gpu-stalled": {map[string]string{
			gpu("a", "PyTorchJob", "0"): during(0, 90), gpu("a", "PyTorchJob", "1"): during(0, 90),
			// One that never used its GPU, one with a busy GPU left, and a development machine.
			gpu("b", "PyTorchJob", "0"): always(0),
			gpu("c", "PyTorchJob", "0"): during(0, 90), gpu("c", "PyTorchJob", "1"): always(90),
			gpu("d", "Authoring", "0"): during(0, 90),
		}, 35, 5},
		"train-one-gpu-idle": {map[string]string{
			gpu("a", "RayJob", "0"): during(0, 90), gpu("a", "RayJob", "1"): always(90),
			gpu("b", "RayJob", "0"): always(0), gpu("b", "RayJob", "1"): always(0),
		}, 25, 5},
		"train-not-started": {map[string]string{
			pending("a", "PyTorchJob", "a-0"): during(1, 0), pending("a", "PyTorchJob", "a-1"): always(0), pending("b", "Deployment", "b-0"): during(1, 0),
		}, 35, 5},
		"infer-unavailable": {map[string]string{
			ready("a", "Deployment", "a-0"): during(0, 1), ready("a", "Deployment", "a-1"): during(0, 1),
			// One that was never ready, and one with a replica left.
			ready("b", "Deployment", "b-0"): always(0),
			ready("c", "Deployment", "c-0"): during(0, 1), ready("c", "Deployment", "c-1"): always(1),
		}, 10, 5},
		"infer-degraded": {map[string]string{
			ready("a", "StatefulSet", "a-0"): during(0, 1), ready("a", "StatefulSet", "a-1"): during(0, 1), ready("a", "StatefulSet", "a-2"): always(1),
			ready("b", "StatefulSet", "b-0"): during(0, 1), ready("b", "StatefulSet", "b-1"): always(1),
		}, 20, 5},
		"infer-crashloop":        {map[string]string{restarts("a", "Deployment"): counting(10), restarts("b", "PyTorchJob"): counting(10)}, 40, 65},
		"infer-queue-long":       {map[string]string{"inference_queue_depth" + engine: during(20, 1)}, 10, 5},
		"infer-kv-cache-high":    {map[string]string{"inference_kv_cache_utilization" + engine: during(0.95, 0.5)}, 10, 5},
		"infer-latency-high":     {map[string]string{"inference_request_latency_seconds" + engine: during(20, 1)}, 10, 5},
		"infer-request-failures": {map[string]string{"inference_requests_failure_total" + engine: at(func(m int) float64 { return float64(max(min(m, ended)-began, 0) * 60) })}, 10, 10},
		"ci-runner-offline":      {map[string]string{ready("a", "GithubRunner", "a-0"): during(0, 1), ready("b", "EphemeralRunner", "b-0"): during(0, 1)}, 15, 5},
		"sandbox-start-slow":     {sandboxes, 5, 5},

		// An error every ten minutes; the engine keeps the fault open for a day after the last.
		"gpu-memory-error/deferred": {map[string]string{`gpu_ecc_deferred_count{node="n1",gpu_id="0"}`: counting(10), `gpu_ecc_dbe_count{node="n2",gpu_id="0"}`: always(4)}, 5, 20},
		"gpu-memory-error/repeated": {map[string]string{`gpu_ecc_deferred_count{node="n1",gpu_id="0"}`: counting(10)}, 30, 20},
		"nic-link-down/downed":      {map[string]string{`rdma_port_link_downed{node="n1",device="d0"}`: counting(5)}, 5, 15},
	}

	rules := builtinMetricRules(t)
	for name := range rules {
		assert.Contains(t, cases, name, "a rule without a case")
	}
	tool := os.Getenv("VMALERT_TOOL")
	if tool == "" {
		t.Skip("VMALERT_TOOL is not set")
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rule := rules[name]
			require.NotNil(t, rule)
			alertname := strings.Split(name, "/")[0]
			r := map[string]any{"alert": alertname, "expr": rule.Expr}
			if rule.For != nil {
				r["for"] = rule.For.Duration.String()
			}
			if rule.KeepFiringFor != nil {
				r["keep_firing_for"] = rule.KeepFiringFor.Duration.String()
			}
			var series []map[string]string
			for s, values := range tc.series {
				series = append(series, map[string]string{"series": s, "values": values})
			}
			var checks []map[string]any
			firing := func(minute int, want float64) {
				checks = append(checks, map[string]any{
					"expr":        fmt.Sprintf(`count(ALERTS{alertname="%s",alertstate="firing"}) or vector(0)`, alertname),
					"eval_time":   (time.Duration(minute) * time.Minute).String(),
					"exp_samples": []map[string]any{{"labels": "{}", "value": want}},
				})
			}
			firing(began-1, 0)
			for m := began + tc.after; m < ended; m += 97 {
				firing(m, 1)
			}
			firing(ended-1, 1)
			firing(ended+tc.clears, 0)
			dir := t.TempDir()
			write := func(file string, content any) {
				raw, err := yaml.Marshal(content)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, file), raw, 0o600))
			}
			write("rules.yaml", map[string]any{"groups": []any{map[string]any{"name": "g", "interval": "1m", "rules": []any{r}}}})
			write("test.yaml", map[string]any{"rule_files": []string{"rules.yaml"}, "evaluation_interval": "1m",
				"tests": []any{map[string]any{"interval": "1m", "input_series": series, "metricsql_expr_test": checks}}})
			cmd := exec.Command(tool, "unittest", "--files="+filepath.Join(dir, "test.yaml"))
			cmd.Env = append(os.Environ(), "TMPDIR="+dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("%v\n%s", err, tail(string(out), 4000))
			}
		})
	}
}

func tail(s string, n int) string { return s[max(len(s)-n, 0):] }
