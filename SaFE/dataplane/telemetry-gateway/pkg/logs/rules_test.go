/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logs

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// rulesServer answers like dataplane-api's /api/v1/logs/lines with rules container rules, and keeps the
// lines it is sent.
type rulesServer struct {
	mu       sync.Mutex
	requests [][]ruleLine
	rules    int
	status   int
}

func (s *rulesServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Logs []ruleLine `json:"logs"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, body.Logs)
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	fmt.Fprintf(w, `{"accepted":%d,"rules":%d}`, len(body.Logs), s.rules)
}

func (s *rulesServer) taken() [][]ruleLine {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.requests
	s.requests = nil
	return out
}

func newRulesHandler(t *testing.T, s *rulesServer) *Handler {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	wc := emptyCache()
	wc.byName["train-0"] = &cache.WorkloadInfo{WorkloadName: "train", WorkloadUID: "w-1"}
	h := NewHandler(wc, "")
	h.SetRulesURL(srv.URL)
	return h
}

// Every line goes to the rules, attributed or not, with its pod's identity.
func TestEveryLineGoesToTheRules(t *testing.T) {
	s := &rulesServer{rules: 1}
	h := newRulesHandler(t, s)
	post(t, h, `[
		{"log": "NCCL error", "kubernetes": {"pod_name": "train-0", "namespace_name": "team-a", "host": "node-01", "container_name": "main"}},
		{"log": "probe failed", "kubernetes": {"pod_name": "coredns-1", "namespace_name": "kube-system", "host": "node-02", "container_name": "coredns"}},
		{"message": "a line of no pod"}]`)
	drain(t, h, 3)
	deadline := time.Now().Add(2 * time.Second)
	for h.rulesSent.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got := s.taken()
	if len(got) != 1 || len(got[0]) != 3 {
		t.Fatalf("requests %+v", got)
	}
	want := []ruleLine{
		{WorkloadUID: "w-1", NodeName: "node-01", Namespace: "team-a", PodName: "train-0", ContainerName: "main", Message: "NCCL error"},
		{NodeName: "node-02", Namespace: "kube-system", PodName: "coredns-1", ContainerName: "coredns", Message: "probe failed"},
		{Message: "a line of no pod"},
	}
	for i := range want {
		if got[0][i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, got[0][i], want[i])
		}
	}
}

func entries(n int) []EnrichedLogEntry {
	out := make([]EnrichedLogEntry, n)
	for i := range out {
		out[i] = EnrichedLogEntry{LogEntry: LogEntry{Message: fmt.Sprintf("line %d", i)}}
	}
	return out
}

// A large batch goes in chunks; with no container rule the rules are not sent to for a minute, and when
// they fail, for 30 seconds.
func TestRuleLinesChunkAndPause(t *testing.T) {
	s := &rulesServer{rules: 2}
	h := newRulesHandler(t, s)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	h.forwardRuleLines(entries(rulesChunk+1), now)
	if got := s.taken(); len(got) != 2 || len(got[0]) != rulesChunk || len(got[1]) != 1 {
		t.Fatalf("chunks %d", len(got))
	}

	s.rules = 0
	h.forwardRuleLines(entries(rulesChunk+1), now)
	if got := s.taken(); len(got) != 1 {
		t.Errorf("with no rules: %d requests, want the first chunk only", len(got))
	}
	h.forwardRuleLines(entries(1), now.Add(rulesIdleNoRules-time.Second))
	if got := s.taken(); len(got) != 0 {
		t.Errorf("sent while paused: %d", len(got))
	}
	s.rules = 1
	h.forwardRuleLines(entries(1), now.Add(rulesIdleNoRules))
	if got := s.taken(); len(got) != 1 {
		t.Errorf("after the pause: %d requests", len(got))
	}

	s.status = http.StatusServiceUnavailable
	later := now.Add(time.Hour)
	h.forwardRuleLines(entries(2), later)
	if h.rulesFailed.Load() != 2 || !h.rulesIdleUntil.Equal(later.Add(rulesIdleFailed)) {
		t.Errorf("after a failure: failed %d, idle until %s", h.rulesFailed.Load(), h.rulesIdleUntil)
	}
	s.taken()
}

// An answer that is not JSON, or no answer, pauses too.
func TestRuleLinesPauseOnBadAnswers(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer bad.Close()
	h := NewHandler(emptyCache(), "")
	h.SetRulesURL(bad.URL)
	now := time.Now()
	h.forwardRuleLines(entries(1), now)
	if !h.rulesIdleUntil.Equal(now.Add(rulesIdleFailed)) {
		t.Errorf("after a bad answer: idle until %s", h.rulesIdleUntil)
	}
	h.SetRulesURL("http://127.0.0.1:1")
	h.rulesIdleUntil = time.Time{}
	h.forwardRuleLines(entries(1), now)
	if h.rulesFailed.Load() != 2 {
		t.Errorf("failed %d", h.rulesFailed.Load())
	}

	rec := httptest.NewRecorder()
	h.HandleStats(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/stats", nil))
	if !strings.Contains(rec.Body.String(), "rule_lines_failed_total: 2") {
		t.Errorf("stats %q", rec.Body.String())
	}
}
