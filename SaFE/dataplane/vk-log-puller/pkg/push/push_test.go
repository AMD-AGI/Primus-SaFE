/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package push

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

type fakeQueue struct {
	mu    sync.Mutex
	items []string // batch ids, oldest first
	data  map[string]string
	acked []string
}

func newFakeQueue(batches ...string) *fakeQueue {
	q := &fakeQueue{data: map[string]string{}}
	for i, b := range batches {
		id := string(rune('a' + i))
		q.items = append(q.items, id)
		q.data[id] = b
	}
	return q
}

func (q *fakeQueue) Peek() (string, []byte, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return "", nil, false, nil
	}
	return q.items[0], []byte(q.data[q.items[0]]), true, nil
}

func (q *fakeQueue) Ack(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = q.items[1:]
	q.acked = append(q.acked, id)
	return nil
}

func (q *fakeQueue) ackedIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.acked...)
}

type request struct {
	path, auth, ctype, body string
}

// server answers with the given statuses in order, then 200, and records requests.
type server struct {
	*httptest.Server
	mu         sync.Mutex
	reqs       []request
	statuses   []int
	retryAfter string
}

func newServer(statuses ...int) *server {
	s := &server{statuses: statuses}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reqs = append(s.reqs, request{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)})
		code := http.StatusOK
		if len(s.statuses) > 0 {
			code, s.statuses = s.statuses[0], s.statuses[1:]
		}
		if code == http.StatusTooManyRequests && s.retryAfter != "" {
			w.Header().Set("Retry-After", s.retryAfter)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte("body of " + http.StatusText(code)))
	}))
	return s
}

func (s *server) requests() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.reqs...)
}

func writeToken(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// start runs a pusher with short backoffs and returns a stop function.
func start(t *testing.T, srv *server, tokenFile string, q Queue, m *metrics.Metrics) (*Pusher, func()) {
	return startPoll(t, srv, tokenFile, q, m, 5*time.Millisecond)
}

func startPoll(t *testing.T, srv *server, tokenFile string, q Queue, m *metrics.Metrics, poll time.Duration) (*Pusher, func()) {
	t.Helper()
	p := New(srv.URL, tokenFile, srv.Client(), q, m)
	p.minBackoff, p.maxBackoff, p.poll = 5*time.Millisecond, 20*time.Millisecond, poll
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	return p, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not stop")
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSuccessAcksAndCounts(t *testing.T) {
	srv := newServer()
	defer srv.Close()
	q := newFakeQueue("l1\nl2\nl3\n", "l4\n")
	m := metrics.New(prometheus.NewRegistry())
	_, stop := start(t, srv, writeToken(t, "tok\n"), q, m)
	defer stop()

	waitFor(t, "both batches acked", func() bool { return len(q.ackedIDs()) == 2 })
	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	r := reqs[0]
	if r.path != "/api/v1/logs/store" || r.auth != "Bearer tok" || r.ctype != "application/x-ndjson" || r.body != "l1\nl2\nl3\n" {
		t.Errorf("unexpected request %+v", r)
	}
	if got := testutil.ToFloat64(m.Shipped); got != 4 {
		t.Errorf("shipped = %v, want 4", got)
	}
}

func TestRetryAfterThenSameBatch(t *testing.T) {
	srv := newServer(http.StatusTooManyRequests)
	srv.retryAfter = "1"
	defer srv.Close()
	q := newFakeQueue("l1\nl2\n")
	m := metrics.New(prometheus.NewRegistry())
	start0 := time.Now()
	_, stop := start(t, srv, writeToken(t, "tok"), q, m)
	defer stop()

	waitFor(t, "batch acked", func() bool { return len(q.ackedIDs()) == 1 })
	if d := time.Since(start0); d < time.Second {
		t.Errorf("retried after %v, want at least the 1s Retry-After", d)
	}
	reqs := srv.requests()
	if len(reqs) != 2 || reqs[0].body != reqs[1].body {
		t.Errorf("want the same batch sent twice, got %+v", reqs)
	}
	if got := testutil.ToFloat64(m.PushErrors); got != 1 {
		t.Errorf("push errors = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.Shipped); got != 2 {
		t.Errorf("shipped = %v, want 2", got)
	}
}

func TestServerErrorsBackOff(t *testing.T) {
	srv := newServer(http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusUnauthorized)
	defer srv.Close()
	q := newFakeQueue("l1\n")
	m := metrics.New(prometheus.NewRegistry())
	_, stop := start(t, srv, writeToken(t, "tok"), q, m)
	defer stop()

	waitFor(t, "batch acked", func() bool { return len(q.ackedIDs()) == 1 })
	if n := len(srv.requests()); n != 4 {
		t.Errorf("requests = %d, want 4", n)
	}
	if got := testutil.ToFloat64(m.PushErrors); got != 3 {
		t.Errorf("push errors = %v, want 3", got)
	}
	if got := testutil.ToFloat64(m.Shipped); got != 1 {
		t.Errorf("shipped = %v, want 1", got)
	}
}

func TestBackoffGrowsToCap(t *testing.T) {
	p := New("http://x", "", nil, nil, nil)
	d := p.minBackoff
	if d != time.Second {
		t.Fatalf("start = %v, want 1s", d)
	}
	for i := 0; i < 10; i++ {
		d = p.next(d)
	}
	if d != 60*time.Second {
		t.Errorf("cap = %v, want 60s", d)
	}
	for i := 0; i < 100; i++ {
		if j := jitter(8 * time.Second); j < 4*time.Second || j > 8*time.Second {
			t.Fatalf("jitter = %v out of range", j)
		}
	}
}

func TestBadRequestDrops(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusBadGateway} {
		srv := newServer(code)
		q := newFakeQueue("l1\nl2\n", "l3\n")
		m := metrics.New(prometheus.NewRegistry())
		_, stop := start(t, srv, writeToken(t, "tok"), q, m)

		waitFor(t, "both batches acked", func() bool { return len(q.ackedIDs()) == 2 })
		stop()
		srv.Close()
		if got := testutil.ToFloat64(m.Dropped.WithLabelValues(metrics.DropBadRequest)); got != 2 {
			t.Errorf("%d: dropped = %v, want 2", code, got)
		}
		if got := testutil.ToFloat64(m.Shipped); got != 1 {
			t.Errorf("%d: shipped = %v, want 1", code, got)
		}
		if got := testutil.ToFloat64(m.PushErrors); got != 0 {
			t.Errorf("%d: push errors = %v, want 0", code, got)
		}
	}
}

func TestBadGatewayDropsWithoutRetry(t *testing.T) {
	srv := newServer(http.StatusBadGateway)
	defer srv.Close()
	q := newFakeQueue("l1\nl2\n", "l3\n")
	m := metrics.New(prometheus.NewRegistry())
	_, stop := start(t, srv, writeToken(t, "tok"), q, m)
	defer stop()

	waitFor(t, "both batches acked", func() bool { return len(q.ackedIDs()) == 2 })
	reqs := srv.requests()
	if len(reqs) != 2 || reqs[0].body != "l1\nl2\n" || reqs[1].body != "l3\n" {
		t.Errorf("requests = %+v, want each batch once", reqs)
	}
	if got := testutil.ToFloat64(m.Dropped.WithLabelValues(metrics.DropBadRequest)); got != 2 {
		t.Errorf("dropped = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.PushErrors); got != 0 {
		t.Errorf("push errors = %v, want 0", got)
	}
}

func TestRetryableStatusKeepsSameBatch(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError} {
		srv := newServer(code)
		q := newFakeQueue("l1\nl2\n", "l3\n")
		m := metrics.New(prometheus.NewRegistry())
		_, stop := start(t, srv, writeToken(t, "tok"), q, m)

		waitFor(t, "both batches acked", func() bool { return len(q.ackedIDs()) == 2 })
		stop()
		srv.Close()
		reqs := srv.requests()
		if len(reqs) != 3 || reqs[0].body != "l1\nl2\n" || reqs[1].body != "l1\nl2\n" || reqs[2].body != "l3\n" {
			t.Errorf("%d: requests = %+v, want the first batch twice, then the second", code, reqs)
		}
		if got := testutil.ToFloat64(m.Dropped.WithLabelValues(metrics.DropBadRequest)); got != 0 {
			t.Errorf("%d: dropped = %v, want 0", code, got)
		}
		if got := testutil.ToFloat64(m.PushErrors); got != 1 {
			t.Errorf("%d: push errors = %v, want 1", code, got)
		}
	}
}

func TestTokenReReadEachRequest(t *testing.T) {
	srv := newServer()
	defer srv.Close()
	file := writeToken(t, " one \n")
	q := newFakeQueue("l1\n")
	p, stop := start(t, srv, file, q, metrics.New(prometheus.NewRegistry()))
	defer stop()
	waitFor(t, "first ack", func() bool { return len(q.ackedIDs()) == 1 })

	if err := os.WriteFile(file, []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.items = append(q.items, "z")
	q.data["z"] = "l2\n"
	q.mu.Unlock()
	p.Notify()
	waitFor(t, "second ack", func() bool { return len(q.ackedIDs()) == 2 })

	reqs := srv.requests()
	if reqs[0].auth != "Bearer one" || reqs[1].auth != "Bearer two" {
		t.Errorf("auth headers = %q, %q", reqs[0].auth, reqs[1].auth)
	}
}

func TestMissingTokenKeepsBatch(t *testing.T) {
	srv := newServer()
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	q := newFakeQueue("l1\n")
	m := metrics.New(prometheus.NewRegistry())
	_, stop := start(t, srv, file, q, m)
	defer stop()

	waitFor(t, "push error", func() bool { return testutil.ToFloat64(m.PushErrors) >= 1 })
	if err := os.WriteFile(file, []byte("late"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "batch acked", func() bool { return len(q.ackedIDs()) == 1 })
	if a := srv.requests()[0].auth; a != "Bearer late" {
		t.Errorf("auth = %q", a)
	}
}

func TestNotifyWakesEmptyQueue(t *testing.T) {
	srv := newServer()
	defer srv.Close()
	q := newFakeQueue()
	// With a long poll only Notify can wake the loop.
	p, stop := startPoll(t, srv, writeToken(t, "tok"), q, metrics.New(prometheus.NewRegistry()), time.Hour)
	defer stop()
	time.Sleep(50 * time.Millisecond)

	q.mu.Lock()
	q.items = append(q.items, "n")
	q.data["n"] = "l1\n"
	q.mu.Unlock()
	p.Notify()
	waitFor(t, "ack after notify", func() bool { return len(q.ackedIDs()) == 1 })
}

func TestContextCancelStopsLoop(t *testing.T) {
	srv := newServer(http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	defer srv.Close()
	q := newFakeQueue("l1\n")
	p := New(srv.URL, writeToken(t, "tok"), srv.Client(), q, metrics.New(prometheus.NewRegistry()))
	p.minBackoff, p.maxBackoff = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	waitFor(t, "first request", func() bool { return len(srv.requests()) == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop while backing off")
	}
	if len(q.ackedIDs()) != 0 {
		t.Error("batch must stay queued")
	}
}
