/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

// addTarget scrapes t from now on, as a sync that found it would.
func (s *Scraper) addTarget(t *Target) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets[targetKey(t)] = t
}

func resetExported() {
	exportedMetrics.Lock()
	exportedMetrics.values = make(map[string]map[string]exportedSample)
	exportedMetrics.Unlock()
}

func scrapeMetrics() string {
	recorder := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	return recorder.Body.String()
}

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
	got := transform(families, FrameworkVLLM)
	if got["inference_request_latency_seconds"] != 5.0 {
		t.Fatalf("latency = %v", got["inference_request_latency_seconds"])
	}
}

func TestMetricsHandlerExportsWorkloadLabels(t *testing.T) {
	resetExported()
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
	exportMetrics(target, map[string]any{"inference_queue_depth": 3.0, "inference_tokens_generated_total": 7.0}, true)

	body := scrapeMetrics()
	want := `inference_queue_depth{workload_uid="uid-1",workload_name="serve-llama",namespace="models",` +
		`framework="vllm",instance="pod-1",instance_name="serve-llama-role2-abc-xyz",role="decode"} 3`
	if !strings.Contains(body, want) {
		t.Fatalf("unexpected metrics output: %s", body)
	}
	for _, typ := range []string{"# TYPE inference_queue_depth gauge", "# TYPE inference_tokens_generated_total counter",
		"# TYPE inference_last_scrape_timestamp_seconds gauge"} {
		if !strings.Contains(body, typ) {
			t.Errorf("no %q in %s", typ, body)
		}
	}
}

// Label values are escaped as the exposition format does: a backslash, a quote and a newline, and
// nothing else (Go's %q would also escape non-ASCII and control characters its own way).
func TestMetricsHandlerEscapesLabelValuesAsTheTextFormat(t *testing.T) {
	resetExported()
	exportMetrics(&Target{WorkloadUID: "uid", InstanceID: "p", Labels: map[string]string{
		"role": "a\\b\"c\nd", "workload_name": "モデル",
	}}, map[string]any{"inference_queue_depth": 1.0}, true)
	body := scrapeMetrics()
	if !strings.Contains(body, `workload_name="モデル"`) || !strings.Contains(body, `role="a\\b\"c\nd"} 1`) {
		t.Errorf("labels not escaped as the text format: %s", body)
	}
}

// An instance whose role could not be derived still has to be exported; the
// dashboard falls back to the instance name for those.
func TestMetricsHandlerExportsInstanceWithoutRole(t *testing.T) {
	resetExported()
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
	exportMetrics(target, map[string]any{"inference_queue_depth": 1.0}, true)
	if body := scrapeMetrics(); !strings.Contains(body, `instance_name="serve-solo-abc-xyz",role=""} 1`) {
		t.Fatalf("unexpected metrics output: %s", body)
	}
}

// An answer replaces what a target exported; a failed one leaves only its last-scrape timestamp, which
// then stops moving.
func TestExportMetricsReplacesATargetsSamples(t *testing.T) {
	resetExported()
	target := &Target{WorkloadUID: "uid", InstanceID: "p"}
	other := &Target{WorkloadUID: "other", InstanceID: "p"}
	exportMetrics(other, map[string]any{"inference_queue_depth": 9.0}, true)
	exportMetrics(target, map[string]any{"inference_queue_depth": 3.0, "inference_batch_size": 2.0}, true)
	exportMetrics(target, map[string]any{"inference_queue_depth": 4.0}, true)
	body := scrapeMetrics()
	if strings.Contains(body, "inference_batch_size") || !strings.Contains(body, `workload_uid="uid"`+",") ||
		!strings.Contains(body, "} 4\n") || !strings.Contains(body, "} 9\n") {
		t.Fatalf("after a second answer: %s", body)
	}

	exportedMetrics.Lock()
	exportedMetrics.values[lastScrapeMetric][targetKey(target)] = exportedSample{target: target, value: 1}
	exportedMetrics.Unlock()
	exportMetrics(target, map[string]any{}, false)
	exportedMetrics.RLock()
	_, depth := exportedMetrics.values["inference_queue_depth"][targetKey(target)]
	stamp := exportedMetrics.values[lastScrapeMetric][targetKey(target)]
	_, otherDepth := exportedMetrics.values["inference_queue_depth"][targetKey(other)]
	exportedMetrics.RUnlock()
	if depth || stamp.value != 1 || !otherDepth {
		t.Errorf("after a failed scrape: depth kept %v, timestamp %v, other target kept %v", depth, stamp.value, otherDepth)
	}
}

// Only the lines of the mapped metrics (and of the counters they divide by) are kept for the parse, with
// their # TYPE and # HELP lines; past the name or line bound the answer fails.
func TestSelectMappedLines(t *testing.T) {
	mappings := targetMappings(FrameworkTriton, map[string]string{"my_metric": "inference_custom"})
	body := "# HELP nv_inference_queue_duration_us Cumulative\n# TYPE nv_inference_queue_duration_us counter\n" +
		"nv_inference_queue_duration_us{model=\"a\"} 10\n" +
		"# A comment\n\n# TYPE unmapped_total counter\nunmapped_total 1\nunmapped_other{x=\"y\"} 2\n" +
		"  my_metric 5\n" +
		"nv_inference_request_success 3"
	got, err := selectMappedLines([]byte(body), mappings)
	want := "# HELP nv_inference_queue_duration_us Cumulative\n# TYPE nv_inference_queue_duration_us counter\n" +
		"nv_inference_queue_duration_us{model=\"a\"} 10\n  my_metric 5\nnv_inference_request_success 3\n"
	if err != nil || string(got) != want {
		t.Errorf("selected %q, %v\nwant %q", got, err, want)
	}

	var many strings.Builder
	for i := 0; i <= maxScrapeNames; i++ {
		fmt.Fprintf(&many, "my_metric_%d 1\n", i)
	}
	if _, err := selectMappedLines([]byte(many.String()), mappings); err == nil || !strings.Contains(err.Error(), "names") {
		t.Errorf("past the name bound: %v", err)
	}
	if _, err := selectMappedLines([]byte(strings.Repeat("my_metric{a=\"b\"} 1\n", maxScrapeLines+1)), mappings); err == nil ||
		!strings.Contains(err.Error(), "lines") {
		t.Errorf("past the line bound: %v", err)
	}
	if got, err := selectMappedLines([]byte(strings.Repeat("unmapped 1\n", maxScrapeLines+1)), mappings); err != nil || len(got) != 0 {
		t.Errorf("unmapped lines count against the bound: %q, %v", got, err)
	}
}

// A collection's host is the pod's address, or another pod of the workload's; never a name, even one in
// the workload's namespace, which an ExternalName or selector-less Service could point anywhere. The
// scheme is http or https, the path one from the root.
func TestCollectionURLKeepsToThePodsOfTheWorkload(t *testing.T) {
	others := map[string]string{"router": "192.0.2.7"}
	for _, tc := range []struct {
		scheme, host string
		port         int
		path, want   string
	}{
		{"", "", 8000, "/metrics", "http://192.0.2.5:8000/metrics"},
		{"https", "192.0.2.5", 8443, "/metrics?format=text", "https://192.0.2.5:8443/metrics?format=text"},
		{"http", "192.0.2.7", 8000, "/v1/workers", "http://192.0.2.7:8000/v1/workers"},
		{"http", "serve-role0.team-a.svc", 8000, "/v1/workers", ""},
		{"http", "evil.example.com", 80, "/metrics", ""},
		{"http", "192.0.2.6", 80, "/metrics", ""},
		{"http", "169.254.169.254", 80, "/latest/meta-data", ""},
		{"file", "", 80, "/etc/passwd", ""},
		{"http", "", 80, "@evil.example.com/metrics", ""},
		{"http", "", 80, "//evil.example.com/metrics", ""},
		{"http", "", 0, "/metrics", ""},
		{"http", "", 70000, "/metrics", ""},
	} {
		got, err := collectionURL(tc.scheme, tc.host, tc.port, tc.path, "192.0.2.5", others)
		if (tc.want == "" && err == nil) || (tc.want != "" && (err != nil || got != tc.want)) {
			t.Errorf("%s %s %d %s: %q, %v; want %q", tc.scheme, tc.host, tc.port, tc.path, got, err, tc.want)
		}
	}
	if _, err := collectionURL("http", "192.0.2.7", 80, "/", "192.0.2.5", nil); err == nil {
		t.Error("another pod's address was allowed for a metrics collection")
	}
	// An IPv6 pod address however the plan writes it, and an IPv4 one mapped into IPv6.
	for _, host := range []string{"2001:db8::5", "[2001:db8::5]", "2001:0db8:0000::0005", "2001:DB8::5"} {
		if got, err := collectionURL("http", host, 8000, "/metrics", "2001:db8::5", nil); err != nil || got != "http://[2001:db8::5]:8000/metrics" {
			t.Errorf("%s: %q, %v", host, got, err)
		}
	}
	if got, err := collectionURL("http", "::ffff:192.0.2.5", 8000, "/m", "192.0.2.5", nil); err != nil || got != "http://192.0.2.5:8000/m" {
		t.Errorf("mapped IPv4: %q, %v", got, err)
	}
	if _, err := collectionURL("http", "[2001:db8::6]", 8000, "/m", "2001:db8::5", nil); err == nil {
		t.Error("another IPv6 address was allowed")
	}
	if _, err := collectionURL("http", "", 80, "/", "", nil); err == nil {
		t.Error("a target without an address was allowed")
	}
}

// A discovery of a role is read from the workload's pod of that role, whatever host the plan gives it;
// one without a role from the host given, or the target's own pod.
func TestDiscoveryHostAsksThePodOfTheRole(t *testing.T) {
	target := &Target{RoleIPs: map[string]string{"router": "192.0.2.7"}}
	if host, err := discoveryHost(target, DiscoveryCollection{Role: "router", Host: "{workload_name}-role0.{namespace}.svc"}); err != nil || host != "192.0.2.7" {
		t.Errorf("router: %q, %v", host, err)
	}
	if _, err := discoveryHost(target, DiscoveryCollection{Role: "decode"}); err == nil {
		t.Error("a role without a pod gave a host")
	}
	if host, err := discoveryHost(target, DiscoveryCollection{Host: "192.0.2.5"}); err != nil || host != "192.0.2.5" {
		t.Errorf("no role: %q, %v", host, err)
	}
	if host, _ := discoveryHost(target, DiscoveryCollection{}); host != "" {
		t.Errorf("no role nor host: %q", host)
	}
}

// A plan's names leave out an empty one, a prefix of every metric, and are tried longest first, so of
// two prefixes the more specific maps its metric on every scrape.
func TestTargetMappingsOrderThePlansNames(t *testing.T) {
	names := map[string]string{"": "inference_x", "app_requests": "inference_requests", "app_requests_failed": "inference_failed"}
	mappings := targetMappings(FrameworkVLLM, names)
	if mappings[0].SourcePrefix != "app_requests_failed" || mappings[1].SourcePrefix != "app_requests" || len(mappings) != 2+len(getMappings(FrameworkVLLM)) {
		t.Fatalf("mappings %+v", mappings[:2])
	}
	families := parse(t, "# TYPE app_requests counter\napp_requests 10\n# TYPE app_requests_failed counter\napp_requests_failed 3\n# TYPE other gauge\nother 1\n")
	for i := 0; i < 50; i++ {
		got, _ := transformFamilies(families, targetMappings(FrameworkVLLM, names), nil)
		if got["inference_requests"] != 10.0 || got["inference_failed"] != 3.0 || got["inference_x"] != nil {
			t.Fatalf("scrape %d: %v", i, got)
		}
	}
	if selected, err := selectMappedLines([]byte("other 1\n"), mappings); err != nil || len(selected) != 0 {
		t.Errorf("an empty name selected %q, %v", selected, err)
	}
}

// A target's redirect is not followed: the 3xx is not 2xx, and the place it points to gets no request.
func TestScrapeDoesNotFollowARedirect(t *testing.T) {
	resetExported()
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		_, _ = fmt.Fprint(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3\n")
	}))
	defer other.Close()
	redirecting := httptest.NewServer(http.RedirectHandler(other.URL+"/metrics", http.StatusFound))
	defer redirecting.Close()

	s := NewScraper(nil, nil, time.Hour, 2*time.Second)
	target := &Target{WorkloadUID: "w", InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: redirecting.URL + "/metrics",
		Discovery: []DiscoveryCollection{{Kind: DiscoveryKindPDWorkers}}}
	parsed := strings.TrimPrefix(redirecting.URL, "http://")
	target.Discovery[0].Port = mustPort(t, parsed)
	s.scrapeTarget(context.Background(), target)
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the redirect was followed %d times", n)
	}
	if body := scrapeMetrics(); strings.Contains(body, `workload_uid="w"`) {
		t.Errorf("a redirected scrape exported: %s", body)
	}
}

func mustPort(t *testing.T, hostport string) int {
	t.Helper()
	var port int
	if _, err := fmt.Sscanf(hostport[strings.LastIndex(hostport, ":")+1:], "%d", &port); err != nil {
		t.Fatal(err)
	}
	return port
}
