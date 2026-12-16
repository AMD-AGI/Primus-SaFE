/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

const vllmAnswer = "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3\n"

// What a target answers decides what is stored: an answer over maxScrapeBytes, or of an error
// status, nothing; a value that is not finite only itself; and each replica of a workload a row of its
// own, with its serial and its pod.
func TestScraperStoresOnlyWhatATargetAnswersWithinBounds(t *testing.T) {
	sqlDB := dbtest.Open(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			line := "# TYPE vllm:num_requests_running gauge\n"
			_, _ = fmt.Fprint(w, line+strings.Repeat("vllm:num_requests_running{x=\"y\"} 1\n", maxScrapeBytes/30))
		case "/error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 77\n")
		case "/nan":
			_, _ = fmt.Fprint(w, vllmAnswer+"# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc NaN\n")
		default:
			_, _ = fmt.Fprint(w, vllmAnswer)
		}
	}))
	defer srv.Close()

	targets := map[string]*Target{}
	for _, tc := range []struct{ workload, instance, path string }{
		{"big", "p0", "/big"}, {"error", "p0", "/error"}, {"nan", "p0", "/nan"},
		{"replicas", "pod-b:0", "/ok"}, {"replicas", "pod-a:0", "/ok"},
	} {
		target := &Target{WorkloadUID: tc.workload, InstanceID: tc.instance, Framework: FrameworkVLLM, MetricsURL: srv.URL + tc.path,
			Labels: map[string]string{"instance_name": strings.TrimSuffix(tc.instance, ":0")}}
		targets[targetKey(target)] = target
	}
	assignSerials(targets)
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 5*time.Second)
	for _, target := range targets {
		s.addTarget(target)
	}
	s.scrapeAll(context.Background())

	rows, err := sqlDB.Query(`SELECT workload_id, serial, performance FROM training_performance ORDER BY workload_id, serial`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var workload string
		var serial int
		var raw []byte
		if err := rows.Scan(&workload, &serial, &raw); err != nil {
			t.Fatal(err)
		}
		var perf map[string]any
		_ = json.Unmarshal(raw, &perf)
		got = append(got, fmt.Sprintf("%s/%d batch=%v kv=%v instance=%v", workload, serial, perf["inference_batch_size"],
			perf["inference_kv_cache_utilization"], perf["instance"]))
	}
	want := []string{
		"nan/1 batch=3 kv=<nil> instance=p0",
		"replicas/1 batch=3 kv=<nil> instance=pod-a",
		"replicas/2 batch=3 kv=<nil> instance=pod-b",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("stored:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An answer under the byte bound with a family per line, the shape that made the parse take hundreds of
// MiB, parses only its mapped lines: unmapped families cost the scan alone, and past maxScrapeNames mapped
// names nothing is stored.
func TestScraperParsesOnlyTheMappedFamilies(t *testing.T) {
	sqlDB := dbtest.Open(t)
	var unmapped, mapped strings.Builder
	for i := 0; unmapped.Len() < maxScrapeBytes-200; i++ {
		fmt.Fprintf(&unmapped, "a%d 1\n", i)
	}
	unmapped.WriteString(vllmAnswer)
	for i := 0; i <= maxScrapeNames; i++ {
		fmt.Fprintf(&mapped, "vllm:num_requests_running_%d 1\n", i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unmapped" {
			_, _ = io.WriteString(w, unmapped.String())
			return
		}
		_, _ = io.WriteString(w, mapped.String())
	}))
	defer srv.Close()
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 10*time.Second)
	s.addTarget(&Target{WorkloadUID: "unmapped", InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL + "/unmapped"})
	s.addTarget(&Target{WorkloadUID: "mapped", InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL + "/mapped"})
	s.scrapeAll(context.Background())

	var got []string
	rows, err := sqlDB.Query(`SELECT workload_id, performance->>'inference_batch_size' FROM training_performance ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var workload, batch string
		_ = rows.Scan(&workload, &batch)
		got = append(got, workload+"="+batch)
	}
	if strings.Join(got, ",") != "unmapped=3" {
		t.Errorf("stored %v, want only the unmapped answer's mapped value", got)
	}
}

// What a target answered is served on /metrics also when the database does not take it, so its
// last-scrape timestamp keeps moving.
func TestScraperExportsWhenTheWriteFails(t *testing.T) {
	resetExported()
	sqlDB := dbtest.Open(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, vllmAnswer)
	}))
	defer srv.Close()
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 2*time.Second)
	s.addTarget(&Target{WorkloadUID: "w", InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL})
	_ = sqlDB.Close()
	s.scrapeAll(context.Background())
	body := scrapeMetrics()
	if !strings.Contains(body, `inference_batch_size{workload_uid="w"`) || !strings.Contains(body, `inference_last_scrape_timestamp_seconds{workload_uid="w"`) {
		t.Errorf("exported with the database down:\n%s", body)
	}
}

// A target whose /metrics fails while its PD discovery answers keeps its last-scrape timestamp where it
// was and serves, and stores, the inference_pd_* values alone.
func TestScraperKeepsTheDiscoveryOfATargetWhoseMetricsFail(t *testing.T) {
	resetExported()
	sqlDB := dbtest.Open(t)
	var failing atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workers" {
			_, _ = fmt.Fprint(w, `{"workers":[{"url":"p0","disagg_mode":"prefill","status":"active"},{"url":"d0","disagg_mode":"decode","status":"active"}]}`)
			return
		}
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprint(w, vllmAnswer)
	}))
	defer srv.Close()
	target := &Target{WorkloadUID: "w", InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL + "/metrics",
		Discovery: []DiscoveryCollection{{Kind: DiscoveryKindPDWorkers, Port: mustPort(t, strings.TrimPrefix(srv.URL, "http://"))}}}
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 2*time.Second)
	s.scrapeTarget(context.Background(), target)
	exportedMetrics.RLock()
	stamp := exportedMetrics.values[lastScrapeMetric][targetKey(target)].value
	exportedMetrics.RUnlock()
	if stamp == 0 {
		t.Fatal("no last-scrape timestamp after an answer")
	}

	failing.Store(true)
	time.Sleep(1100 * time.Millisecond)
	s.scrapeTarget(context.Background(), target)
	exportedMetrics.RLock()
	after := exportedMetrics.values[lastScrapeMetric][targetKey(target)].value
	_, batch := exportedMetrics.values["inference_batch_size"][targetKey(target)]
	ready := exportedMetrics.values["inference_pd_ready"][targetKey(target)].value
	exportedMetrics.RUnlock()
	if after != stamp || batch || ready != 1 {
		t.Errorf("after a failed /metrics: timestamp %v (was %v), batch size kept %v, pd ready %v", after, stamp, batch, ready)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_performance WHERE performance ? 'inference_pd_ready' AND NOT performance ? 'inference_batch_size'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("rows of the discovery alone: %d, %v", n, err)
	}
}

// Targets are scraped scrapeConcurrency at a time: slow ones do not add up past the interval.
func TestScraperScrapesTargetsAtOnce(t *testing.T) {
	sqlDB := dbtest.Open(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = fmt.Fprint(w, vllmAnswer)
	}))
	defer srv.Close()
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 2*time.Second)
	for i := 0; i < scrapeConcurrency; i++ {
		s.addTarget(&Target{WorkloadUID: fmt.Sprintf("w%d", i), InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL})
	}
	start := time.Now()
	s.scrapeAll(context.Background())
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("%d slow targets took %s", scrapeConcurrency, took)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_performance`).Scan(&n); err != nil || n != scrapeConcurrency {
		t.Errorf("%d points, %v", n, err)
	}

	// A cancelled scrape starts nothing more.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.scrapeAll(ctx)
}

func TestReadLimited(t *testing.T) {
	if body, err := readLimited(strings.NewReader("abc"), 3); err != nil || string(body) != "abc" {
		t.Errorf("%q, %v", body, err)
	}
	if _, err := readLimited(strings.NewReader("abcd"), 3); err == nil || !strings.Contains(err.Error(), "larger than 3 bytes") {
		t.Errorf("err = %v", err)
	}
	if _, err := readLimited(failingReader{}, 3); err == nil {
		t.Error("a failed read is not an error")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }

// An answer that is not the Prometheus text format gives no metrics.
func TestReadMetricsOfAnAnswerThatDoesNotParse(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("vllm:num_requests_running {"))}
	transformed := map[string]any{}
	err := (&Scraper{}).readMetrics(resp, &Target{Framework: FrameworkVLLM}, transformed)
	if err == nil || !strings.Contains(err.Error(), "parse") || len(transformed) != 0 {
		t.Errorf("err = %v, metrics %v", err, transformed)
	}
}
