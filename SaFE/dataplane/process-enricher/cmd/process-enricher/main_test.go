/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/enrich"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/follow"
)

// noTasks is a node where every target is already gone.
type noTasks struct{}

// Task finds no task.
func (noTasks) Task(int64) (enrich.Task, bool) { return enrich.Task{}, false }

// Container knows no container.
func (noTasks) Container(string) (enrich.Pod, enrich.Container, string, bool) {
	return enrich.Pod{}, enrich.Container{}, "", false
}

const (
	signalRecord = `{"process_tracepoint":{"subsys":"signal","event":"signal_generate","args":[{"int_arg":9},{"int_arg":0},{"int_arg":42},{"int_arg":0}]},"time":"2026-12-23T07:00:00Z"}`
	exitRecord   = `{"process_exit":{"process":{"pid":42,"tid":42,"pod":{"namespace":"team-a","name":"train-0","pod_labels":{"primus-safe.workload.id":"train"}}},"time":"2026-12-23T07:00:00.0005Z"},"time":"2026-12-23T07:00:00.0005Z"}`
)

// testConfig is a configuration with its files in dir.
func testConfig(dir string) config {
	return config{input: filepath.Join(dir, "tetragon.log"), output: filepath.Join(dir, "process-events.log"),
		position: filepath.Join(dir, "enricher.pos"), wait: time.Second, poll: time.Millisecond, maxBytes: 1 << 20,
		maxBackups: 2, maxLine: 1 << 20}
}

// appendLines appends lines to path, each with its newline.
func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		_, _ = f.WriteString(l + "\n")
	}
}

// written is the lines of path.
func written(t *testing.T, path string) []string {
	t.Helper()
	data, _ := os.ReadFile(path)
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// The records go to the output with their targets, in their order; the position is saved after what was written,
// and a runner that starts again writes nothing twice.
func TestRunnerWritesAndSaves(t *testing.T) {
	dir := t.TempDir()
	c := testConfig(dir)
	appendLines(t, c.input, `{"first":1}`, signalRecord, `{"between":1}`, exitRecord, "not json", strings.Repeat("x", 400))
	c.maxLine = 300
	reg := prometheus.NewRegistry()
	r, err := newRunner(c, noTasks{}, reg)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			r.close()
		}
	}()
	now := time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if n, err := r.step(); err != nil || n != 5 {
		t.Fatalf("read %d, %v", n, err)
	}
	got := written(t, c.output)
	if len(got) != 5 || !strings.Contains(got[1], `"resolved_by":"exit_record"`) || !strings.Contains(got[1], `"workload_id":"train"`) ||
		got[0] != `{"first":1}` || got[4] != "not json" {
		t.Errorf("written %q", got)
	}
	// The position is after the last line written; the long line after it is skipped again after a restart.
	pos, _ := follow.LoadPosition(c.position)
	info, _ := os.Stat(c.input)
	if pos == nil || pos.Offset != info.Size()-401 {
		t.Errorf("position %+v, file %d bytes", pos, info.Size())
	}
	if testutil.ToFloat64(r.m.records) != 5 || testutil.ToFloat64(r.m.skipped) != 1 || testutil.ToFloat64(r.m.invalid) != 1 ||
		testutil.ToFloat64(r.m.signals.WithLabelValues(enrich.ResolvedByExitRecord)) != 1 {
		t.Error("metrics")
	}
	r.close()
	closed = true

	appendLines(t, c.input, signalRecord)
	again, err := newRunner(c, noTasks{}, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	again.now = func() time.Time { return now }
	if n, _ := again.step(); n != 1 || len(written(t, c.output)) != 5 {
		t.Errorf("a waiting signal record is not written yet: read %d", n)
	}
	again.now = func() time.Time { return now.Add(time.Second) }
	again.step()
	if got := written(t, c.output); len(got) != 6 || !strings.Contains(got[5], `"resolved_by":"unresolved"`) {
		t.Errorf("written %q", got)
	}
	if _, err := newRunner(c, noTasks{}, reg); err == nil {
		t.Error("metrics registered twice")
	}
}

// A write that fails leaves the lines for the next step, and the position before them.
func TestRunnerRetriesAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	c := testConfig(dir)
	appendLines(t, c.input, `{"a":1}`, `{"b":1}`)
	r, err := newRunner(c, noTasks{}, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	r.out.Path = filepath.Join(dir, "missing", "out.log")
	if _, err := r.step(); err == nil {
		t.Fatal("the write fails")
	}
	if pos, _ := follow.LoadPosition(c.position); pos != nil || len(r.unwritten) != 2 {
		t.Errorf("position %+v, unwritten %d", pos, len(r.unwritten))
	}
	// Nothing more is read while the lines wait.
	appendLines(t, c.input, `{"c":1}`)
	if n, _ := r.step(); n != 0 || len(r.unwritten) != 2 {
		t.Errorf("read %d, unwritten %d", n, len(r.unwritten))
	}
	_ = os.MkdirAll(filepath.Join(dir, "missing"), 0o755)
	if _, err := r.step(); err != nil {
		t.Fatal(err)
	}
	if got := written(t, r.out.Path); len(got) != 2 || r.unwritten != nil {
		t.Errorf("written %q", got)
	}
	if n, err := r.step(); n != 1 || err != nil || len(written(t, r.out.Path)) != 3 {
		t.Errorf("then the new line: read %d, %v", n, err)
	}
	if testutil.ToFloat64(r.m.errors.WithLabelValues("write")) != 2 {
		t.Error("the failed writes are counted")
	}
	r.c.position = filepath.Join(dir, "missing", "x", "pos")
	r.save(follow.Position{})
	if testutil.ToFloat64(r.m.errors.WithLabelValues("position")) != 1 {
		t.Error("the failed save is counted")
	}
}

// A backlog is read readBatch lines a step, and no more while the lines behind a waiting signal record fill the
// batch.
func TestRunnerReadsABacklogInBoundedSteps(t *testing.T) {
	dir := t.TempDir()
	c := testConfig(dir)
	backlog := []string{signalRecord}
	for i := range 2*readBatch + 500 {
		backlog = append(backlog, fmt.Sprintf(`{"n":%d}`, i))
	}
	appendLines(t, c.input, backlog...)
	r, err := newRunner(c, noTasks{}, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	now := time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	for i, want := range []int{readBatch, 0} {
		if n, _ := r.step(); n != want || r.enricher.Held() != readBatch {
			t.Errorf("step %d behind the signal: read %d, held %d", i, n, r.enricher.Held())
		}
	}
	now = now.Add(c.wait)
	for i, want := range []int{0, readBatch, 501, 0} {
		if n, _ := r.step(); n != want {
			t.Errorf("step %d: read %d, want %d", i, n, want)
		}
	}
	if got := written(t, c.output); len(got) != len(backlog) || got[len(got)-1] != backlog[len(backlog)-1] {
		t.Errorf("written %d lines", len(got))
	}
}

// The mode of the output comes in octal, as the chart's exportFilePerm.
func TestParsePerm(t *testing.T) {
	if mode, err := parsePerm("600"); err != nil || mode != 0o600 {
		t.Errorf("%v %v", mode, err)
	}
	if mode, err := parsePerm("0640"); err != nil || mode != 0o640 {
		t.Errorf("%v %v", mode, err)
	}
	for _, bad := range []string{"", "rw", "800", "0", "1777"} {
		if _, err := parsePerm(bad); err == nil {
			t.Errorf("%q", bad)
		}
	}
}

// run serves the metrics and stops with its context; a position that cannot be read starts afresh.
func TestRun(t *testing.T) {
	dir := t.TempDir()
	c := testConfig(dir)
	c.metricsAddr = "127.0.0.1:0"
	_ = os.WriteFile(c.position, []byte("{"), 0o644)
	appendLines(t, c.input, `{"a":1}`)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := run(ctx, c, prometheus.NewRegistry()); err != nil {
		t.Fatal(err)
	}
	if got := written(t, c.output); len(got) != 1 {
		t.Errorf("written %q", got)
	}
	c.criEndpoint = "unix:///no/such.sock"
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if err := run(ctx2, c, prometheus.NewRegistry()); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Body.String() != "ok" {
		t.Errorf("healthz %q", rec.Body.String())
	}
}
