/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
)

func TestTransformHistogramUsesMean(t *testing.T) {
	metricType := dto.MetricType_HISTOGRAM
	count := uint64(4)
	sum := 20.0
	families := map[string]*dto.MetricFamily{
		"vllm:e2e_request_latency_seconds": {
			Type: &metricType,
			Metric: []*dto.Metric{{
				Histogram: &dto.Histogram{SampleCount: &count, SampleSum: &sum},
			}},
		},
	}
	got := transformMetrics(families, FrameworkVLLM)
	if got["inference_request_latency_seconds"] != 5.0 {
		t.Fatalf("latency = %v", got["inference_request_latency_seconds"])
	}
}

func TestMetricsHandlerExportsWorkloadLabels(t *testing.T) {
	exportedMetrics.Lock()
	exportedMetrics.values = make(map[string]map[string]exportedSample)
	exportedMetrics.Unlock()

	target := &Target{
		WorkloadUID: "uid-1",
		InstanceID:  "pod-1",
		Framework:   FrameworkVLLM,
		Labels: map[string]string{
			"workload_name": "serve-llama",
			"namespace":     "models",
			"instance_name": "serve-llama-role2-abc-xyz",
			"role":          "decode",
		},
	}
	exportMetrics(target, map[string]any{"inference_queue_depth": 3.0})

	recorder := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	want := `inference_queue_depth{workload_uid="uid-1",workload_name="serve-llama",namespace="models",` +
		`framework="vllm",instance="pod-1",instance_name="serve-llama-role2-abc-xyz",role="decode"} 3`
	if !strings.Contains(body, want) {
		t.Fatalf("unexpected metrics output: %s", body)
	}
}

// An instance whose role could not be derived still has to be exported; the
// dashboard falls back to the instance name for those.
func TestMetricsHandlerExportsInstanceWithoutRole(t *testing.T) {
	exportedMetrics.Lock()
	exportedMetrics.values = make(map[string]map[string]exportedSample)
	exportedMetrics.Unlock()

	target := &Target{
		WorkloadUID: "uid-2",
		InstanceID:  "pod-2",
		Framework:   FrameworkVLLM,
		Labels: map[string]string{
			"workload_name": "serve-solo",
			"namespace":     "models",
			"instance_name": "serve-solo-abc-xyz",
		},
	}
	exportMetrics(target, map[string]any{"inference_queue_depth": 1.0})

	recorder := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	if !strings.Contains(body, `instance_name="serve-solo-abc-xyz",role=""} 1`) {
		t.Fatalf("unexpected metrics output: %s", body)
	}
}
