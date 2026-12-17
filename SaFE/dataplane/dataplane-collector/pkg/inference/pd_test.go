/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"testing"
)

func TestParsePDWorkersFromRouterList(t *testing.T) {
	body := []byte(`{
		"workers": [
			{"url": "http://192.0.2.1:30000", "disagg_mode": "prefill", "status": "active"},
			{"url": "http://192.0.2.2:30000", "disagg_mode": "decode", "status": "active"}
		]
	}`)
	prefill, decode, err := parsePDWorkers(body)
	if err != nil || prefill != 1 || decode != 1 {
		t.Fatalf("prefill=%d decode=%d err=%v", prefill, decode, err)
	}
}

func TestParsePDWorkersIgnoresUnhealthyDecode(t *testing.T) {
	body := []byte(`{
		"workers": [
			{"disagg_mode": "prefill", "status": "active"},
			{"disagg_mode": "decode", "status": "unhealthy"}
		]
	}`)
	prefill, decode, err := parsePDWorkers(body)
	if err != nil || prefill != 1 || decode != 0 {
		t.Fatalf("prefill=%d decode=%d err=%v", prefill, decode, err)
	}
}

func TestParsePDWorkersNamedPools(t *testing.T) {
	body := []byte(`{"prefill": ["http://a:30000"], "decode": ["http://b:30000", "http://c:30000"]}`)
	prefill, decode, err := parsePDWorkers(body)
	if err != nil || prefill != 1 || decode != 2 {
		t.Fatalf("prefill=%d decode=%d err=%v", prefill, decode, err)
	}
}

func TestPlannedDiscoveryUsesProfileOnlyForPD(t *testing.T) {
	infera := &IntentResult{Inference: &InferenceDetail{ServingFramework: "infera"}}
	if got := plannedDiscovery(infera, FrameworkInfera); len(got) != 1 ||
		got[0].Path != "/v1/workers" ||
		got[0].RunOnRole != "prefill" ||
		got[0].Role != "router" || got[0].Host != "" {
		t.Fatalf("infera profile discovery = %+v", got)
	}
	vllm := &IntentResult{Inference: &InferenceDetail{ServingFramework: "vllm"}}
	if got := plannedDiscovery(vllm, FrameworkVLLM); got != nil {
		t.Fatalf("vllm must not get pd discovery: %+v", got)
	}
	colocated := &IntentResult{Inference: &InferenceDetail{ServingFramework: "infera", Topology: "colocated"}}
	if got := plannedDiscovery(colocated, FrameworkInfera); got != nil {
		t.Fatalf("colocated infera must not get pd discovery: %+v", got)
	}
}

func TestDefaultDiscoveryAsksTheRouterPod(t *testing.T) {
	target := &Target{RoleIPs: map[string]string{"router": "192.0.2.7", "prefill": "192.0.2.8"}}
	discovery := defaultDiscovery(FrameworkInfera)[0]
	if got, err := discoveryHost(target, discovery); err != nil || got != "192.0.2.7" {
		t.Fatalf("host = %q, %v", got, err)
	}
}

func TestApplyDiscoverySkippedWithoutPlan(t *testing.T) {
	s := NewScraper(nil, nil, 0, 0)
	target := &Target{Labels: map[string]string{"role": "router"}}
	got := map[string]any{"inference_queue_depth": 1.0}
	s.applyDiscovery(nil, target, got)
	if _, ok := got["inference_pd_ready"]; ok {
		t.Fatal("pd metrics must not be exported without a discovery plan")
	}
}
