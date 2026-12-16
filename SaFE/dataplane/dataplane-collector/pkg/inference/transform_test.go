/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
)

// transform is the first answer of a target of fw.
func transform(families map[string]*dto.MetricFamily, fw Framework) map[string]any {
	values, _ := transformFamilies(families, targetMappings(fw, nil), nil)
	return values
}

func parse(t *testing.T, text string) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := parsePrometheusMetrics(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return families
}

func TestTransformMapsEachFrameworkAndConvertsUnits(t *testing.T) {
	for _, tc := range []struct {
		fw   Framework
		text string
		want map[string]float64
	}{
		{FrameworkTGI, "# TYPE tgi_queue_size gauge\ntgi_queue_size 4\n# TYPE tgi_request_count counter\ntgi_request_count 9\n",
			map[string]float64{"inference_queue_depth": 4, "inference_requests_total": 9}},
		// Triton's durations are cumulative microseconds, over its successful requests.
		{FrameworkTriton, "# TYPE nv_inference_queue_duration_us counter\nnv_inference_queue_duration_us 2500000\n" +
			"# TYPE nv_inference_request_success counter\nnv_inference_request_success 5\n",
			map[string]float64{"inference_queue_latency_seconds": 0.5, "inference_requests_success_total": 5}},
		{FrameworkSGLang, "# TYPE sglang:num_queue_reqs gauge\nsglang:num_queue_reqs 2\n",
			map[string]float64{"inference_queue_depth": 2}},
		{FrameworkInfera, "# TYPE sglang:token_usage gauge\nsglang:token_usage 0.7\n",
			map[string]float64{"inference_kv_cache_utilization": 0.7}},
		{FrameworkTRTLLM, "# TYPE trtllm_request_queue_size gauge\ntrtllm_request_queue_size 1\n",
			map[string]float64{"inference_queue_depth": 1}},
		{FrameworkVLLM, "# TYPE vllm:e2e_request_latency_seconds summary\nvllm:e2e_request_latency_seconds_sum 6\nvllm:e2e_request_latency_seconds_count 3\n" +
			"# TYPE vllm:time_to_first_token_seconds histogram\nvllm:time_to_first_token_seconds_bucket{le=\"+Inf\"} 0\n" +
			"vllm:time_to_first_token_seconds_sum 0\nvllm:time_to_first_token_seconds_count 0\n" +
			"# TYPE other_metric untyped\nother_metric 1\n" +
			// A fraction of 1, as vLLM reports it.
			"# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc 0.95\n",
			map[string]float64{"inference_request_latency_seconds": 2, "inference_kv_cache_utilization": 0.95}},
		{"unknown", "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3\n", map[string]float64{}},
	} {
		got := transform(parse(t, tc.text), tc.fw)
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
	families := parse(t, "# TYPE my_queue gauge\nmy_queue 5\n# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 1\n")
	got, _ := transformFamilies(families, targetMappings(FrameworkVLLM, map[string]string{"my_queue": "inference_queue_depth_custom"}), nil)
	if got["inference_queue_depth_custom"] != 5.0 || got["inference_queue_depth"] != 1.0 {
		t.Errorf("got %v", got)
	}
	if _, err := parsePrometheusMetrics(strings.NewReader("not { metrics")); err == nil {
		t.Error("garbage parsed")
	}
}

// Of the planned names the longest prefix of a family maps it, the same on every call, and a name with an
// empty source maps nothing.
func TestTransformTakesTheLongestPlannedPrefix(t *testing.T) {
	body := "# TYPE app_requests counter\napp_requests 10\n# TYPE app_requests_failed counter\napp_requests_failed 3\n" +
		"# TYPE other_metric gauge\nother_metric 7\n"
	names := map[string]string{"app_requests": "inference_requests", "app_requests_failed": "inference_failed", "": "inference_any"}
	for i := 0; i < 100; i++ {
		mappings := targetMappings("no-such-framework", names)
		selected, err := selectMappedLines([]byte(body), mappings)
		if err != nil || strings.Contains(string(selected), "other_metric") {
			t.Fatalf("selected %q, %v", selected, err)
		}
		got, _ := transformFamilies(parse(t, string(selected)), mappings, nil)
		if len(got) != 2 || got["inference_requests"] != 10.0 || got["inference_failed"] != 3.0 {
			t.Fatalf("call %d: got %v", i, got)
		}
	}
}

// The samples of a family are added up (several models, several GPUs); a KV cache usage takes the largest.
func TestTransformAddsUpTheSamplesOfAFamily(t *testing.T) {
	got := transform(parse(t, "# TYPE nv_inference_pending_request_count gauge\n"+
		"nv_inference_pending_request_count{model=\"a\"} 2\nnv_inference_pending_request_count{model=\"b\"} 3\n"+
		"# TYPE nv_gpu_memory_used_bytes gauge\nnv_gpu_memory_used_bytes{gpu=\"0\"} 10\nnv_gpu_memory_used_bytes{gpu=\"1\"} 20\n"), FrameworkTriton)
	if got["inference_queue_depth"] != 5.0 || got["inference_gpu_memory_bytes"] != 30.0 {
		t.Errorf("triton %v", got)
	}
	got = transform(parse(t, "# TYPE vllm:gpu_cache_usage_perc gauge\n"+
		"vllm:gpu_cache_usage_perc{engine=\"0\"} 0.4\nvllm:gpu_cache_usage_perc{engine=\"1\"} 0.9\nvllm:gpu_cache_usage_perc{engine=\"2\"} NaN\n"), FrameworkVLLM)
	if got["inference_kv_cache_utilization"] != 0.9 {
		t.Errorf("vllm %v", got)
	}
	got = transform(parse(t, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0.3\n"), FrameworkVLLM)
	if got["inference_kv_cache_utilization"] != 0.3 {
		t.Errorf("vllm's newer name %v", got)
	}
}

// A histogram or summary, and a Triton duration over its requests, give their mean over the interval
// since the previous answer: since the start on the first answer and after a reset, none when nothing was
// served, and an answer without a usable value keeps the previous pair.
func TestTransformTakesTheMeanOverTheInterval(t *testing.T) {
	vllm := func(sum, count string) map[string]*dto.MetricFamily {
		return parse(t, "# TYPE vllm:e2e_request_latency_seconds histogram\n"+
			"vllm:e2e_request_latency_seconds_bucket{le=\"+Inf\"} "+count+"\n"+
			"vllm:e2e_request_latency_seconds_sum "+sum+"\nvllm:e2e_request_latency_seconds_count "+count+"\n")
	}
	triton := func(durationUs, success string) map[string]*dto.MetricFamily {
		return parse(t, "# TYPE nv_inference_request_duration_us counter\nnv_inference_request_duration_us "+durationUs+"\n"+
			"# TYPE nv_inference_request_success counter\nnv_inference_request_success "+success+"\n")
	}
	for _, tc := range []struct {
		name    string
		fw      Framework
		answers []map[string]*dto.MetricFamily
		want    []float64 // -1: no value
	}{
		{"vllm", FrameworkVLLM, []map[string]*dto.MetricFamily{
			vllm("100", "50"), // since the start
			vllm("130", "60"), // 30 s over 10 requests
			vllm("130", "60"), // nothing served
			vllm("NaN", "70"), // not finite: nothing, the pair before is kept
			vllm("150", "70"), // 20 s over the 10 requests since the pair kept
			vllm("4", "2"),    // a restart: since the start again
			vllm("0", "0"),    // another, before any request
		}, []float64{2, 3, -1, -1, 2, 2, -1}},
		{"triton", FrameworkTriton, []map[string]*dto.MetricFamily{
			triton("4000000", "10"),  // since the start
			triton("10000000", "20"), // 6 s over 10 requests
			triton("10000000", "20"), // nothing served
			triton("1000000", "1"),   // a restart
		}, []float64{0.4, 0.6, -1, 1}},
	} {
		var state map[string]cumulativePair
		for i, answer := range tc.answers {
			values, next := transformFamilies(answer, targetMappings(tc.fw, nil), state)
			state = next
			got, ok := values["inference_request_latency_seconds"]
			if want := tc.want[i]; (want < 0 && ok) || (want >= 0 && got != want) {
				t.Errorf("%s answer %d: latency %v (%v), want %v", tc.name, i, got, ok, want)
			}
		}
	}
	if _, ok := transform(parse(t, "# TYPE nv_inference_request_duration_us counter\nnv_inference_request_duration_us 5\n"), FrameworkTriton)["inference_request_latency_seconds"]; ok {
		t.Error("a Triton duration without its request count gave a latency")
	}
}
