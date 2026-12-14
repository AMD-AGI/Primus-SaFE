/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"strings"
	"testing"
)

func TestTransformMapsEachFrameworkAndConvertsUnits(t *testing.T) {
	for _, tc := range []struct {
		fw   Framework
		text string
		want map[string]float64
	}{
		{FrameworkTGI, "# TYPE tgi_queue_size gauge\ntgi_queue_size 4\n# TYPE tgi_request_count counter\ntgi_request_count 9\n",
			map[string]float64{"inference_queue_depth": 4, "inference_requests_total": 9}},
		{FrameworkTriton, "# TYPE nv_inference_queue_duration_us counter\nnv_inference_queue_duration_us 2500000\n",
			map[string]float64{"inference_queue_latency_seconds": 2.5}},
		{FrameworkSGLang, "# TYPE sglang:num_queue_reqs gauge\nsglang:num_queue_reqs 2\n",
			map[string]float64{"inference_queue_depth": 2}},
		{FrameworkInfera, "# TYPE sglang:token_usage gauge\nsglang:token_usage 0.7\n",
			map[string]float64{"inference_kv_cache_utilization": 0.7}},
		{FrameworkTRTLLM, "# TYPE trtllm_request_queue_size gauge\ntrtllm_request_queue_size 1\n",
			map[string]float64{"inference_queue_depth": 1}},
		{FrameworkVLLM, "# TYPE vllm:e2e_request_latency_seconds summary\nvllm:e2e_request_latency_seconds_sum 6\nvllm:e2e_request_latency_seconds_count 3\n" +
			"# TYPE vllm:time_to_first_token_seconds histogram\nvllm:time_to_first_token_seconds_bucket{le=\"+Inf\"} 0\n" +
			"vllm:time_to_first_token_seconds_sum 0\nvllm:time_to_first_token_seconds_count 0\n" +
			"# TYPE other_metric untyped\nother_metric 1\n",
			map[string]float64{"inference_request_latency_seconds": 2}},
		{"unknown", "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3\n", map[string]float64{}},
	} {
		families, err := parsePrometheusMetrics(strings.NewReader(tc.text))
		if err != nil {
			t.Fatalf("%s: %v", tc.fw, err)
		}
		got := transformMetrics(families, tc.fw)
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.fw, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("%s: %s = %v, want %v", tc.fw, k, got[k], v)
			}
		}
	}
}

func TestTransformTakesThePlannedNamesFirst(t *testing.T) {
	families, err := parsePrometheusMetrics(strings.NewReader("# TYPE my_queue gauge\nmy_queue 5\n# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := transformMetricsWithNames(families, FrameworkVLLM, map[string]string{"my_queue": "inference_queue_depth_custom"})
	if got["inference_queue_depth_custom"] != 5.0 || got["inference_queue_depth"] != 1.0 {
		t.Errorf("got %v", got)
	}
	if _, err := parsePrometheusMetrics(strings.NewReader("not { metrics")); err == nil {
		t.Error("garbage parsed")
	}
}
