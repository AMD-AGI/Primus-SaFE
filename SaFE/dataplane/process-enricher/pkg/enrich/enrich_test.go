/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package enrich

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/follow"
)

var t0 = time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)

const (
	trainID   = "1111111111111111111111111111111111111111111111111111111111111111"
	sidecarID = "2222222222222222222222222222222222222222222222222222222222222222"
)

type known struct {
	pod      Pod
	c        Container
	workload string
}

// fakeNode is a node whose tasks and runtime the test sets.
type fakeNode struct {
	tasks      map[int64]Task
	containers map[string]known
	asked      []string
}

func (n *fakeNode) Task(tid int64) (Task, bool) {
	t, ok := n.tasks[tid]
	return t, ok
}

func (n *fakeNode) Container(id string) (Pod, Container, string, bool) {
	n.asked = append(n.asked, id)
	k, ok := n.containers[id]
	return k.pod, k.c, k.workload, ok
}

func podJSON(name, containerID, workload string) string {
	return fmt.Sprintf(`{"namespace":"team-a","name":%q,"uid":"uid-%s","workload":%q,"workload_kind":"Pod",`+
		`"container":{"id":"containerd://%s","name":"pytorch"},"pod_labels":{"primus-safe.workload.id":%q,"app":"x"}}`,
		name, name, name, containerID, workload)
}

func signalLine(tid int64, sender string, at time.Time) string {
	return fmt.Sprintf(`{"process_tracepoint":{"process":{"pid":500,"tid":500,"binary":"/usr/bin/bash","pod":%s},`+
		`"subsys":"signal","event":"signal_generate","args":[{"int_arg":9},{"int_arg":0},{"int_arg":%d},{"int_arg":0}],`+
		`"policy_name":"fatal-signals"},"node_name":"node-a","time":%q}`, sender, tid, at.Format(time.RFC3339Nano))
}

func exitLine(pid, tid int64, pod string, at time.Time) string {
	return fmt.Sprintf(`{"process_exit":{"process":{"pid":%d,"tid":%d,"binary":"/usr/bin/python3","pod":%s},`+
		`"signal":"SIGKILL","time":%q},"node_name":"node-a","time":%q}`, pid, tid, pod, at.Format(time.RFC3339Nano),
		at.Format(time.RFC3339Nano))
}

type run struct {
	t      *testing.T
	e      *Enricher
	offset int64
}

func newRun(t *testing.T, node Resolver) *run {
	return &run{t: t, e: New(node, time.Second)}
}

func (r *run) add(line string, now time.Time) {
	r.offset += int64(len(line) + 1)
	r.e.Add(follow.Line{Data: []byte(line), Next: follow.Position{Offset: r.offset}}, now)
}

func (r *run) ready(now time.Time) []Out { return r.e.Ready(now) }

// targetOf is a written record's target and workload_id.
func targetOf(t *testing.T, data []byte) (map[string]any, string) {
	t.Helper()
	var rec struct {
		Target     map[string]any `json:"target"`
		WorkloadID string         `json:"workload_id"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	return rec.Target, rec.WorkloadID
}

func asJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// A target still on the node is read from /proc: its process, and its pod from the records that named its container
// before, or from the runtime, asked once.
func TestTargetFromProc(t *testing.T) {
	node := &fakeNode{
		tasks: map[int64]Task{
			3001: {PID: 3000, ContainerIDs: []string{trainID}},
			4001: {PID: 4000, ContainerIDs: []string{sidecarID}},
			5000: {PID: 5000},
		},
		containers: map[string]known{sidecarID: {pod: Pod{Namespace: "team-a", Name: "train-0", UID: "uid-train-0"},
			c: Container{Name: "sidecar", ID: "containerd://" + sidecarID}, workload: "train"}},
	}
	r := newRun(t, node)
	r.add(exitLine(2000, 2000, podJSON("train-0", trainID, "train"), t0), t0)
	for _, tid := range []int64{3001, 4001, 4001, 5000} {
		r.add(signalLine(tid, podJSON("other-0", sidecarID+"0", "other"), t0), t0)
	}
	out := r.ready(t0)
	if len(out) != 5 {
		t.Fatalf("%d lines ready", len(out))
	}
	target, workload := targetOf(t, out[1].Data)
	if got := asJSON(target); got != `{"container":{"id":"containerd://`+trainID+`","name":"pytorch"},`+
		`"pid":3000,"pod":{"name":"train-0","namespace":"team-a","uid":"uid-train-0","workload":"train-0","workload_kind":"Pod"},`+
		`"resolved_by":"proc","tid":3001}` || workload != "train" {
		t.Errorf("target %s, workload %q", got, workload)
	}
	target, workload = targetOf(t, out[2].Data)
	if target["container"].(map[string]any)["name"] != "sidecar" || workload != "train" {
		t.Errorf("from the runtime: %v %q", target, workload)
	}
	if !slices.Equal(node.asked, []string{sidecarID}) {
		t.Errorf("the runtime is asked once: %v", node.asked)
	}
	target, workload = targetOf(t, out[4].Data)
	if asJSON(target) != `{"pid":5000,"resolved_by":"proc","tid":5000}` || workload != "" {
		t.Errorf("a host process: %v %q", target, workload)
	}
	if string(out[0].Data) != exitLine(2000, 2000, podJSON("train-0", trainID, "train"), t0) {
		t.Errorf("a record without a target is written as it came: %s", out[0].Data)
	}
	if out[4].Next.Offset != r.offset {
		t.Errorf("the position after the last line: %+v", out[4].Next)
	}
	if r.e.Stats.Signals[ResolvedByProc] != 4 || r.e.Stats.Records != 5 {
		t.Errorf("stats %+v", r.e.Stats)
	}
}

// A container neither the records nor the runtime know leaves the target its id and the pod of its cgroup path.
func TestTargetInAnUnknownContainer(t *testing.T) {
	node := &fakeNode{tasks: map[int64]Task{
		7001: {PID: 7000, ContainerIDs: []string{"outer", trainID}, PodUID: "1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901"},
	}}
	r := newRun(t, node)
	r.add(signalLine(7001, podJSON("other-0", sidecarID, "other"), t0), t0)
	target, workload := targetOf(t, r.ready(t0)[0].Data)
	if asJSON(target) != `{"container":{"id":"`+trainID+`"},"pid":7000,"pod":{"uid":"1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901"},`+
		`"resolved_by":"proc","tid":7001}` || workload != "" {
		t.Errorf("%v %q", target, workload)
	}
	if !slices.Equal(node.asked, []string{trainID, "outer"}) {
		t.Errorf("the innermost container is asked first: %v", node.asked)
	}
}

// A target already gone is taken from its exit record, which may come after the signal record or before it; the
// lines after a waiting signal record wait with it, so they are written in their order.
func TestTargetFromTheExitRecord(t *testing.T) {
	r := newRun(t, &fakeNode{})
	victim := podJSON("train-0", trainID, "train")
	r.add(signalLine(3001, podJSON("other-0", sidecarID, "other"), t0), t0)
	r.add(`{"rate_limit_info":{"number_of_dropped_process_events":"7"},"node_name":"node-a","time":"2026-12-23T07:00:00Z"}`, t0)
	if out := r.ready(t0.Add(500 * time.Millisecond)); len(out) != 0 || !r.e.Pending() {
		t.Fatalf("written before the target was found: %d", len(out))
	}
	r.add(exitLine(3000, 3001, victim, t0.Add(400*time.Microsecond)), t0.Add(600*time.Millisecond))
	out := r.ready(t0.Add(600 * time.Millisecond))
	if len(out) != 3 || r.e.Pending() {
		t.Fatalf("%d lines ready", len(out))
	}
	target, workload := targetOf(t, out[0].Data)
	if target["resolved_by"] != ResolvedByExitRecord || target["pid"] != float64(3000) || target["tid"] != float64(3001) ||
		target["pod"].(map[string]any)["name"] != "train-0" || workload != "train" {
		t.Errorf("%v %q", target, workload)
	}
	if !strings.Contains(string(out[1].Data), `"number_of_dropped_process_events":7`) {
		t.Errorf("the count as a number: %s", out[1].Data)
	}

	r.add(exitLine(8000, 8000, victim, t0.Add(2*time.Second)), t0.Add(2*time.Second))
	r.add(signalLine(8000, podJSON("other-0", sidecarID, "other"), t0.Add(2*time.Second)), t0.Add(2*time.Second))
	out = r.ready(t0.Add(2 * time.Second))
	if target, _ := targetOf(t, out[1].Data); len(out) != 2 || target["resolved_by"] != ResolvedByExitRecord {
		t.Errorf("an exit read before its signal: %v", target)
	}
	if r.e.Stats.Signals[ResolvedByExitRecord] != 2 {
		t.Errorf("stats %+v", r.e.Stats)
	}
}

// A signal record whose target is not found within the wait is written with the task id alone; an exit of another
// time does not count.
func TestUnresolvedTarget(t *testing.T) {
	r := newRun(t, &fakeNode{})
	r.add(`{"other":1}`, t0)
	r.add(signalLine(3001, podJSON("other-0", sidecarID, "other"), t0), t0)
	r.add(exitLine(3000, 3001, podJSON("train-0", trainID, "train"), t0.Add(3*time.Second)), t0.Add(100*time.Millisecond))
	if out := r.ready(t0.Add(999 * time.Millisecond)); len(out) != 1 || string(out[0].Data) != `{"other":1}` {
		t.Fatalf("%v", out)
	}
	out := r.ready(t0.Add(time.Second))
	if len(out) != 2 {
		t.Fatalf("%d lines", len(out))
	}
	target, workload := targetOf(t, out[0].Data)
	if asJSON(target) != `{"resolved_by":"unresolved","tid":3001}` || workload != "" {
		t.Errorf("%v %q", target, workload)
	}
}

// Lines that are not JSON, other tracepoints and other counts are written as they came.
func TestLinesWrittenAsTheyCame(t *testing.T) {
	r := newRun(t, &fakeNode{})
	lines := []string{
		`not json`,
		`{"process_tracepoint":{"subsys":"sched","event":"x","args":[{"int_arg":1},{"int_arg":2},{"int_arg":3}]},"time":"2026-12-23T07:00:00Z"}`,
		`{"process_tracepoint":{"subsys":"signal","event":"signal_generate","args":[{"int_arg":9}]},"time":"2026-12-23T07:00:00Z"}`,
		`{"rate_limit_info":{"number_of_dropped_process_events":12},"time":"2026-12-23T07:00:00Z"}`,
		`{"rate_limit_info":{"number_of_dropped_process_events":"many"},"time":"2026-12-23T07:00:00Z"}`,
		`{"rate_limit_info":[],"time":"2026-12-23T07:00:00Z"}`,
		`{"process_exit":{"process":{"pid":0}},"time":"2026-12-23T07:00:00Z"}`,
	}
	for _, l := range lines {
		r.add(l, t0)
	}
	out := r.ready(t0)
	for i, o := range out {
		if string(o.Data) != lines[i] {
			t.Errorf("line %d: %s", i, o.Data)
		}
	}
	if r.e.Stats.Invalid != 1 || len(r.e.Stats.Signals) != 0 {
		t.Errorf("stats %+v", r.e.Stats)
	}
}

// What is kept for later records is dropped once it is old, and bounded.
func TestForgets(t *testing.T) {
	e := New(&fakeNode{}, time.Second)
	e.exited(event{Process: &process{PID: 1, TID: 1}, Time: t0.Format(time.RFC3339Nano)}, t0)
	e.remember("old", Pod{}, Container{}, "", t0)
	e.Ready(t0.Add(6 * time.Second))
	if len(e.exits) != 0 || len(e.containers) != 1 {
		t.Errorf("exits %d, containers %d", len(e.exits), len(e.containers))
	}
	e.Ready(t0.Add(2 * time.Hour))
	if len(e.containers) != 0 {
		t.Errorf("containers %d", len(e.containers))
	}
	for i := range maxContainers + 1 {
		e.remember(fmt.Sprint(i), Pod{}, Container{}, "", t0.Add(time.Duration(i)*time.Millisecond))
	}
	if _, ok := e.containers["0"]; ok || len(e.containers) != maxContainers {
		t.Errorf("the oldest is evicted: %d", len(e.containers))
	}
	e.remember("1", Pod{Name: "again"}, Container{}, "", t0)
	if e.containers["1"].pod.Name != "again" {
		t.Error("a known container is updated")
	}
	for i := range maxExits + 1 {
		e.exited(event{Process: &process{PID: int64(i + 1)}}, t0)
	}
	if len(e.exits) != maxExits {
		t.Errorf("exits %d", len(e.exits))
	}
	if near(time.Time{}, t0) {
		t.Error("a record without a time is near nothing")
	}
	if containerID("abc") != "abc" {
		t.Error("an id without a runtime")
	}
}
