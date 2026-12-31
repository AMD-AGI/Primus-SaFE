/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	mu         sync.Mutex
	requests   [][]ruleLine
	raw        []string
	rules      int
	status     int
	retryAfter string
}

func (s *rulesServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var body struct {
		Logs []ruleLine `json:"logs"`
	}
	_ = json.Unmarshal(data, &body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, body.Logs)
	s.raw = append(s.raw, string(data))
	if s.retryAfter != "" {
		w.Header().Set("Retry-After", s.retryAfter)
	}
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

// Every line goes to the rules, attributed or not, with its pod's identity, from the rule line
// goroutine Run starts.
func TestEveryLineGoesToTheRules(t *testing.T) {
	s := &rulesServer{rules: 1}
	h := newRulesHandler(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)
	post(t, h, `[
		{"log": "NCCL error", "kubernetes": {"pod_name": "train-0", "namespace_name": "team-a", "host": "node-01", "container_name": "main"}},
		{"log": "probe failed", "kubernetes": {"pod_name": "coredns-1", "namespace_name": "kube-system", "host": "node-02", "container_name": "coredns"}},
		{"message": "a line of no pod <&>"}]`)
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
		{Message: "a line of no pod <&>"},
	}
	for i := range want {
		if got[0][i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, got[0][i], want[i])
		}
	}
	if s.mu.Lock(); !strings.Contains(s.raw[0], "<&>") {
		t.Errorf("HTML escaped on the wire: %s", s.raw[0])
	}
	s.mu.Unlock()
}

func entries(n int) []EnrichedLogEntry {
	out := make([]EnrichedLogEntry, n)
	for i := range out {
		out[i] = EnrichedLogEntry{LogEntry: LogEntry{Message: fmt.Sprintf("line %d", i)}}
	}
	return out
}

// sendAll sends the chunks queued for the rules at now, as the rule line goroutine would.
func sendAll(h *Handler, now time.Time) {
	for {
		select {
		case lines := <-h.rulesQueue:
			h.sendRuleLines(lines, now)
		default:
			return
		}
	}
}

// A large batch goes in chunks; with no container rule the rules are not sent to for a minute, and the
// lines passed over in a pause are counted.
func TestRuleLinesChunkAndPause(t *testing.T) {
	s := &rulesServer{rules: 2}
	h := newRulesHandler(t, s)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	h.queueRuleLines(entries(rulesChunk + 1))
	sendAll(h, now)
	if got := s.taken(); len(got) != 2 || len(got[0]) != rulesChunk || len(got[1]) != 1 {
		t.Fatalf("chunks %d", len(got))
	}

	s.rules = 0
	h.queueRuleLines(entries(rulesChunk + 1))
	sendAll(h, now)
	if got := s.taken(); len(got) != 1 || h.rulesSkipped.Load() != 1 {
		t.Errorf("with no rules: %d requests, skipped %d; want the first chunk sent and the second passed over", len(got), h.rulesSkipped.Load())
	}
	h.queueRuleLines(entries(1))
	sendAll(h, now.Add(rulesIdleNoRules-time.Second))
	if got := s.taken(); len(got) != 0 {
		t.Errorf("sent while paused: %d", len(got))
	}
	s.rules = 1
	h.queueRuleLines(entries(1))
	sendAll(h, now.Add(rulesIdleNoRules))
	if got := s.taken(); len(got) != 1 {
		t.Errorf("after the pause: %d requests", len(got))
	}
}

// A busy receiver pauses the path as long as its Retry-After says; one that refuses the chunk fails that
// chunk alone; no answer, or one that is not dataplane-api's, pauses 30 seconds.
func TestRuleLinesFailures(t *testing.T) {
	s := &rulesServer{rules: 1}
	h := newRulesHandler(t, s)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status     int
		retryAfter string
		pause      time.Duration
	}{
		{http.StatusServiceUnavailable, "1", time.Second},
		{http.StatusServiceUnavailable, "", rulesIdleBusy},
		{http.StatusTooManyRequests, "600", rulesIdleNoRules},
		{http.StatusBadRequest, "", 0},
		{http.StatusRequestEntityTooLarge, "", 0},
		{http.StatusNoContent, "", rulesIdleFailed},
	} {
		s.status, s.retryAfter = tc.status, tc.retryAfter
		h.rulesIdleUntil = time.Time{}
		failed := h.rulesFailed.Load()
		h.sendRuleLines([]ruleLine{{Message: "x"}}, now)
		if h.rulesFailed.Load() != failed+1 || h.rulesIdleUntil.Sub(now) != tc.pause && !(tc.pause == 0 && h.rulesIdleUntil.IsZero()) {
			t.Errorf("status %d, Retry-After %q: idle until %s, failed %d", tc.status, tc.retryAfter, h.rulesIdleUntil, h.rulesFailed.Load()-failed)
		}
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer bad.Close()
	h = NewHandler(emptyCache(), "")
	h.SetRulesURL(bad.URL)
	h.sendRuleLines([]ruleLine{{Message: "x"}}, now)
	if !h.rulesIdleUntil.Equal(now.Add(rulesIdleFailed)) {
		t.Errorf("after a bad answer: idle until %s", h.rulesIdleUntil)
	}
	h.SetRulesURL("http://127.0.0.1:1")
	h.rulesIdleUntil = time.Time{}
	h.sendRuleLines([]ruleLine{{Message: "x"}}, now)
	if h.rulesFailed.Load() != 2 || !h.rulesIdleUntil.Equal(now.Add(rulesIdleFailed)) {
		t.Errorf("no answer: failed %d, idle until %s", h.rulesFailed.Load(), h.rulesIdleUntil)
	}

	// A full queue drops the chunk, counted, and the worker goes on.
	for range rulesQueueDepth + 2 {
		h.queueRuleLines(entries(3))
	}
	rec := httptest.NewRecorder()
	h.HandleStats(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/stats", nil))
	if !strings.Contains(rec.Body.String(), "rule_lines_failed_total: 2") || !strings.Contains(rec.Body.String(), "rule_lines_dropped_total: 6") {
		t.Errorf("stats %q", rec.Body.String())
	}
}

// A line of the kernel goes to the rules with its node and kind, and one from before ten minutes, as a node that
// is read for the first time sends them, does not.
func TestKernelLinesGoToTheRules(t *testing.T) {
	s := &rulesServer{rules: 1}
	h := newRulesHandler(t, s)
	now := time.Now()
	at := func(ago time.Duration) float64 { return float64(now.Add(-ago).UnixMilli()) / 1000 }
	var batch []LogEntry
	body := fmt.Sprintf(`[
		{"date": %f, "_TRANSPORT": "kernel", "_HOSTNAME": "node-01", "MESSAGE": "amdgpu: poison is consumed", "PRIORITY": "3"},
		{"date": %f, "_TRANSPORT": "kernel", "_HOSTNAME": "node-01", "MESSAGE": "last week"},
		{"date": %f, "log": "an old container line", "kubernetes": {"pod_name": "p", "host": "node-02"}}]`, at(time.Minute), at(7*24*time.Hour), at(time.Hour))
	if err := json.Unmarshal([]byte(body), &batch); err != nil {
		t.Fatal(err)
	}
	h.process(context.Background(), batch)
	sendAll(h, now)
	got := s.taken()
	if len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("requests %+v", got)
	}
	if want := (ruleLine{Kind: "kernel", NodeName: "node-01", Message: "amdgpu: poison is consumed"}); got[0][0] != want {
		t.Errorf("line %+v, want %+v", got[0][0], want)
	}
	if got[0][1].Kind != "" || got[0][1].PodName != "p" {
		t.Errorf("the container's line: %+v", got[0][1])
	}
}
