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
		s.RegisterTarget(target)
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
		s.RegisterTarget(&Target{WorkloadUID: fmt.Sprintf("w%d", i), InstanceID: "p", Framework: FrameworkVLLM, MetricsURL: srv.URL})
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
