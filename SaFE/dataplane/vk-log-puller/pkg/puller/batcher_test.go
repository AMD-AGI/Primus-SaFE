/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/checkpoint"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

// fakeCheckpoints records Set and Flush calls.
type fakeCheckpoints struct {
	mu      sync.Mutex
	set     map[string]time.Time
	sets    int
	flushes int
}

func (c *fakeCheckpoints) Get(key string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ts, ok := c.set[key]
	return ts, ok
}

func (c *fakeCheckpoints) Set(key string, ts time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set == nil {
		c.set = map[string]time.Time{}
	}
	c.set[key] = ts
	c.sets++
}

func (c *fakeCheckpoints) Delete(string) {}

func (c *fakeCheckpoints) Prune(func(string) bool) int { return 0 }

func (c *fakeCheckpoints) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushes++
	return nil
}

func (c *fakeCheckpoints) state() (map[string]time.Time, int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := map[string]time.Time{}
	for k, v := range c.set {
		cp[k] = v
	}
	return cp, c.sets, c.flushes
}

// batchRig runs the batcher alone on a Puller with a fake Sink and
// Checkpoints.
type batchRig struct {
	p    *Puller
	sink *fakeSink
	ck   *fakeCheckpoints
	stop chan struct{}
	done chan struct{}
}

func startBatcher(t *testing.T, cfg config.Config) *batchRig {
	t.Helper()
	r := &batchRig{sink: &fakeSink{}, ck: &fakeCheckpoints{}, stop: make(chan struct{}), done: make(chan struct{})}
	r.p = New(&cfg, nil, r.sink, r.ck, metrics.New(prometheus.NewRegistry()))
	go func() { defer close(r.done); r.p.batch(r.stop) }()
	t.Cleanup(func() { r.shutdown(t) })
	return r
}

// shutdown stops the batcher and waits until it has drained the channel.
func (r *batchRig) shutdown(t *testing.T) {
	t.Helper()
	select {
	case <-r.stop:
	default:
		close(r.stop)
	}
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("batcher did not return")
	}
}

func (r *batchRig) send(key string, ts time.Time, msg string) {
	r.p.lines <- line{entry: doc.Entry{ID: key + msg, Doc: map[string]any{"message": msg}}, ckKey: key, ts: ts}
}

func (r *batchRig) batchSizes() []int {
	var out []int
	for _, b := range r.sink.batchEntries() {
		out = append(out, len(b))
	}
	return out
}

func TestBatchFlushesByLines(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 3, BatchMaxWait: time.Hour})
	for i := 0; i < 7; i++ {
		r.send("k", t0.Add(time.Duration(i)*time.Second), "m")
	}
	eventually(t, "two full batches", func() bool { return len(r.batchSizes()) == 2 })
	if got := r.batchSizes(); got[0] != 3 || got[1] != 3 {
		t.Fatalf("batches = %v, want [3 3] and one line waiting", got)
	}
}

func TestBatchFlushesByWait(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 100, BatchMaxWait: 50 * time.Millisecond})
	start := time.Now()
	r.send("k", t0, "a")
	r.send("k", t0.Add(time.Second), "b")
	eventually(t, "a batch", func() bool { return len(r.batchSizes()) == 1 })
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("flushed after %v, before the wait", d)
	}
	if got := r.batchSizes(); got[0] != 2 {
		t.Fatalf("batches = %v, want [2]", got)
	}
	// The wait runs from the first line of the next batch.
	r.send("k", t0.Add(2*time.Second), "c")
	eventually(t, "a second batch", func() bool { return len(r.batchSizes()) == 2 })
}

func TestBatchFlushesAtShutdown(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 100, BatchMaxWait: time.Hour})
	for i := 0; i < 5; i++ {
		r.send("k", t0.Add(time.Duration(i)*time.Second), "m")
	}
	r.shutdown(t)
	if got := r.batchSizes(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("batches = %v, want [5]", got)
	}
	if ck, _, _ := r.ck.state(); !ck["k"].Equal(t0.Add(4 * time.Second)) {
		t.Fatalf("checkpoints = %v", ck)
	}
}

func TestBatchFlushesByBytes(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 100, BatchMaxBytes: 3000, BatchMaxWait: time.Hour})
	long := strings.Repeat("x", 1000)
	r.send("k", t0, long)
	r.send("k", t0.Add(time.Second), long)
	r.send("k", t0.Add(2*time.Second), "a")
	r.send("k", t0.Add(3*time.Second), "b")
	r.shutdown(t)
	// Two long lines do not fit together; the short ones share the batch after them.
	if got := r.batchSizes(); len(got) != 3 || got[0] != 1 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("batch sizes = %v, want [1 1 2]", got)
	}
}

func TestBatchPutErrorKeepsCheckpoint(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 2, BatchMaxWait: time.Hour})
	var notified int
	var mu sync.Mutex
	r.p.Notify = func() { mu.Lock(); notified++; mu.Unlock() }
	r.sink.mu.Lock()
	r.sink.err = errors.New("disk full")
	r.sink.mu.Unlock()
	r.send("k", t0, "a")
	r.send("k", t0.Add(time.Second), "b")
	eventually(t, "the failed Put", func() bool {
		r.sink.mu.Lock()
		defer r.sink.mu.Unlock()
		return r.sink.puts == 1
	})

	// The batcher keeps going: the next batch is stored and moves the checkpoint.
	r.sink.mu.Lock()
	r.sink.err = nil
	r.sink.mu.Unlock()
	if _, sets, _ := r.ck.state(); sets != 0 {
		t.Fatalf("checkpoint set %d times after a failed Put", sets)
	}
	if got := testutil.ToFloat64(r.p.m.Dropped.WithLabelValues(metrics.DropSpoolError)); got != 2 {
		t.Fatalf("spool_error drops = %v, want the 2 lines of the failed batch", got)
	}
	mu.Lock()
	if notified != 0 {
		t.Fatalf("Notify called %d times after a failed Put", notified)
	}
	mu.Unlock()
	r.send("k", t0.Add(2*time.Second), "c")
	r.send("k", t0.Add(3*time.Second), "d")
	eventually(t, "the next batch", func() bool { return len(r.batchSizes()) == 1 })
	eventually(t, "the checkpoint", func() bool {
		ck, _, _ := r.ck.state()
		return ck["k"].Equal(t0.Add(3 * time.Second))
	})
}

func TestBatchNotifyAfterPut(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 1, BatchMaxWait: time.Hour})
	var mu sync.Mutex
	var stored []int // batches in the sink at each Notify
	r.p.Notify = func() {
		mu.Lock()
		defer mu.Unlock()
		stored = append(stored, len(r.sink.batchEntries()))
	}
	r.send("k", t0, "a")
	eventually(t, "Notify", func() bool { mu.Lock(); defer mu.Unlock(); return len(stored) == 1 })
	if stored[0] != 1 {
		t.Fatalf("Notify saw %d stored batches, want 1", stored[0])
	}
}

func TestBatchSetsLatestCheckpointPerKey(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 5, BatchMaxWait: time.Hour})
	r.send("a", t0.Add(3*time.Second), "a1")
	r.send("b", t0.Add(time.Second), "b1")
	r.send("a", t0.Add(5*time.Second), "a2")
	r.send("b", t0.Add(2*time.Second), "b2")
	r.send("a", t0.Add(4*time.Second), "a3")
	eventually(t, "both checkpoints", func() bool { _, sets, _ := r.ck.state(); return sets == 2 })
	ck, _, _ := r.ck.state()
	if !ck["a"].Equal(t0.Add(5*time.Second)) || !ck["b"].Equal(t0.Add(2*time.Second)) {
		t.Fatalf("checkpoints = %v", ck)
	}
}

func TestRunFlushesBatchAndCheckpointsAtShutdown(t *testing.T) {
	dir := t.TempDir()
	ck, err := checkpoint.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{BatchMaxLines: 100, BatchMaxWait: time.Hour}
	sink := &fakeSink{}
	p := New(&cfg, fake.NewSimpleClientset(), sink, ck, metrics.New(prometheus.NewRegistry()))
	p.lines <- line{entry: doc.Entry{ID: "x", Doc: map[string]any{"message": "m"}}, ckKey: "k", ts: t0}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := sink.batchEntries(); len(got) != 1 || len(got[0]) != 1 {
		t.Fatalf("batches = %v, want the one line flushed", got)
	}
	reopened, err := checkpoint.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ts, ok := reopened.Get("k"); !ok || !ts.Equal(t0) {
		t.Fatalf("checkpoint on disk = %v, %v", ts, ok)
	}
}
