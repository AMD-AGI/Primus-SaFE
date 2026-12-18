/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package enrich adds to Tetragon's records what Tetragon does not know. A signal record names the process that
// sent the signal, and the target only by its kernel task id; enrich adds the target's process id, container and
// pod, and the target's workload id, as target and workload_id. It also writes the count of a rate_limit_info record
// as a number, so the drops can be added up.
//
// The target is read from the node's /proc as the record arrives, when the task there started before the record: a
// record read late, after a restart, may name a task id that another task has taken since. A target that is already
// gone, as one a SIGKILL ended usually is, is taken from its exit record, which Tetragon writes just after the
// signal; the signal record waits for it at most Wait. target.resolved_by says which way the target was found.
package enrich

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/follow"
)

// Ways a target is found.
const (
	ResolvedByProc       = "proc"
	ResolvedByExitRecord = "exit_record"
	Unresolved           = "unresolved"
)

const (
	// exitMatchWindow is how far apart a signal and the exit of its target may be.
	exitMatchWindow = time.Second
	// exitKeep is how long an exit is kept for a signal that comes after it.
	exitKeep = 5 * time.Second
	// maxExits and maxContainers bound what is kept.
	maxExits      = 10000
	maxContainers = 5000
	containerKeep = time.Hour
	// unknownKeep is how long a container the runtime did not know is not asked for again.
	unknownKeep = 30 * time.Second
	// startSlack is how much later than a record its task may seem to have started: /proc gives the boot time in
	// whole seconds.
	startSlack = time.Second
	// procMaxAge is how old a record may be when read for its target to be taken from /proc when the task's start
	// is not known.
	procMaxAge = 5 * time.Second
)

// Pod is a pod as a record names it.
type Pod struct {
	Namespace    string `json:"namespace,omitempty"`
	Name         string `json:"name,omitempty"`
	UID          string `json:"uid,omitempty"`
	Workload     string `json:"workload,omitempty"`
	WorkloadKind string `json:"workload_kind,omitempty"`
}

// Container is a container as a record names it.
type Container struct {
	Name string `json:"name,omitempty"`
	ID   string `json:"id,omitempty"`
}

// Target is who a signal was sent to.
type Target struct {
	PID        int64      `json:"pid,omitempty"`
	TID        int64      `json:"tid"`
	ResolvedBy string     `json:"resolved_by"`
	Pod        *Pod       `json:"pod,omitempty"`
	Container  *Container `json:"container,omitempty"`
	// workloadID is the target pod's primus-safe.workload.id, written as the record's workload_id.
	workloadID string
}

// Task is what /proc says of a task.
type Task struct {
	// PID is the task's process id, its thread group.
	PID int64
	// ContainerIDs are the container ids of its cgroup path, outermost first; none for a host process.
	ContainerIDs []string
	// PodUID is the pod of its cgroup path.
	PodUID string
	// Started is when the task started; zero when it is not known.
	Started time.Time
}

// Resolver finds a task on the node and the pod of a container.
type Resolver interface {
	// Task is the task with the kernel id tid, false when it is gone.
	Task(tid int64) (Task, bool)
	// Container is the pod and container of a container id, the workload id of the pod, false when it is unknown.
	Container(id string) (Pod, Container, string, bool)
}

// Stats counts what was done.
type Stats struct {
	Records int
	Signals map[string]int
	Invalid int
}

// Out is a line ready to be written, and the position after the input line it came from.
type Out struct {
	Data []byte
	Next follow.Position
}

type entry struct {
	out      Out
	signal   map[string]json.RawMessage
	tid      int64
	at       time.Time
	deadline time.Time
}

type exitRecord struct {
	pid, tid  int64
	at        time.Time
	seen      time.Time
	pod       *Pod
	container *Container
	workload  string
}

type knownContainer struct {
	pod       Pod
	container Container
	workload  string
	seen      time.Time
}

// Enricher adds the targets to the records of one node, in their order.
type Enricher struct {
	Resolver Resolver
	// Wait is how long a signal record whose target is gone waits for the target's exit record.
	Wait  time.Duration
	Stats Stats

	queue      []*entry
	exits      []exitRecord
	containers map[string]*knownContainer
	// unknown are the containers the runtime did not know, by when it was asked.
	unknown map[string]time.Time
}

// New returns an Enricher.
func New(r Resolver, wait time.Duration) *Enricher {
	return &Enricher{Resolver: r, Wait: wait, containers: map[string]*knownContainer{}, unknown: map[string]time.Time{},
		Stats: Stats{Signals: map[string]int{}}}
}

// Add takes the next input line, read at now.
func (e *Enricher) Add(line follow.Line, now time.Time) {
	e.Stats.Records++
	en := &entry{out: Out{Data: line.Data, Next: line.Next}}
	e.queue = append(e.queue, en)
	var record map[string]json.RawMessage
	if json.Unmarshal(line.Data, &record) != nil {
		e.Stats.Invalid++
		return
	}
	switch {
	case record["rate_limit_info"] != nil:
		if data, ok := countAsNumber(record); ok {
			en.out.Data = data
		}
	case record["process_exit"] != nil:
		var ev event
		_ = json.Unmarshal(record["process_exit"], &ev)
		e.learn(ev, now)
		e.exited(ev, now)
	case record["process_tracepoint"] != nil:
		var ev event
		_ = json.Unmarshal(record["process_tracepoint"], &ev)
		e.learn(ev, now)
		if ev.Subsys != "signal" || ev.Event != "signal_generate" || len(ev.Args) < 3 || ev.Args[2].Int == 0 {
			return
		}
		en.signal, en.tid, en.at = record, ev.Args[2].Int, recordTime(record)
		if t, ok := e.fromProc(en.tid, en.at, now); ok {
			e.finish(en, t)
			return
		}
		if t, ok := e.fromExits(en.tid, en.at); ok {
			e.finish(en, t)
			return
		}
		en.deadline = now.Add(e.Wait)
	}
}

// Ready returns the lines that can be written at now, in their order: those up to the first signal record still
// waiting for its target. A signal record whose wait is over goes out without a target's pod.
func (e *Enricher) Ready(now time.Time) []Out {
	var out []Out
	for len(e.queue) > 0 {
		en := e.queue[0]
		if en.signal != nil {
			if now.Before(en.deadline) {
				break
			}
			e.finish(en, Target{TID: en.tid, ResolvedBy: Unresolved})
		}
		out = append(out, en.out)
		e.queue = e.queue[1:]
	}
	e.forget(now)
	return out
}

// Pending reports whether lines wait behind a signal record that waits for its target.
func (e *Enricher) Pending() bool {
	return len(e.queue) > 0
}

// Held is how many lines wait behind a signal record that waits for its target.
func (e *Enricher) Held() int {
	return len(e.queue)
}

// finish writes the target into a signal record.
func (e *Enricher) finish(en *entry, t Target) {
	e.Stats.Signals[t.ResolvedBy]++
	target, _ := json.Marshal(t)
	en.signal["target"] = target
	if t.workloadID != "" {
		id, _ := json.Marshal(t.workloadID)
		en.signal["workload_id"] = id
	}
	if data, err := json.Marshal(en.signal); err == nil {
		en.out.Data = data
	}
	en.signal = nil
}

// fromProc finds a target that is still on the node, for a record of the time at read at now: the task with the id,
// unless it started after the record, when the id is another task's now. A task whose start is not known is taken
// only for a record read within procMaxAge.
func (e *Enricher) fromProc(tid int64, at, now time.Time) (Target, bool) {
	if at.IsZero() {
		return Target{}, false
	}
	task, ok := e.Resolver.Task(tid)
	if !ok {
		return Target{}, false
	}
	if task.Started.IsZero() && now.Sub(at) > procMaxAge || task.Started.After(at.Add(startSlack)) {
		return Target{}, false
	}
	t := Target{PID: task.PID, TID: tid, ResolvedBy: ResolvedByProc}
	// The innermost container the node knows is the one the pod runs; an outer one is the node's own, when the node
	// is itself a container.
	for i := len(task.ContainerIDs) - 1; i >= 0; i-- {
		id := task.ContainerIDs[i]
		if k, ok := e.containers[id]; ok {
			pod, c := k.pod, k.container
			t.Pod, t.Container, t.workloadID = &pod, &c, k.workload
			return t, true
		}
		if asked, ok := e.unknown[id]; ok && now.Sub(asked) <= unknownKeep {
			continue
		}
		if pod, c, workload, ok := e.Resolver.Container(id); ok {
			e.remember(id, pod, c, workload, now)
			t.Pod, t.Container, t.workloadID = &pod, &c, workload
			return t, true
		}
		if len(e.unknown) < maxContainers {
			e.unknown[id] = now
		}
	}
	if len(task.ContainerIDs) > 0 {
		t.Container = &Container{ID: task.ContainerIDs[len(task.ContainerIDs)-1]}
		if task.PodUID != "" {
			t.Pod = &Pod{UID: task.PodUID}
		}
	}
	return t, true
}

// fromExits finds a target whose exit came before the signal record.
func (e *Enricher) fromExits(tid int64, at time.Time) (Target, bool) {
	for i := len(e.exits) - 1; i >= 0; i-- {
		x := e.exits[i]
		if (x.tid == tid || x.pid == tid) && near(x.at, at) {
			return Target{PID: x.pid, TID: tid, ResolvedBy: ResolvedByExitRecord, Pod: x.pod, Container: x.container,
				workloadID: x.workload}, true
		}
	}
	return Target{}, false
}

// exited keeps an exit, and gives it to the signal records that wait for it.
func (e *Enricher) exited(ev event, now time.Time) {
	if ev.Process == nil || ev.Process.PID == 0 {
		return
	}
	x := exitRecord{pid: ev.Process.PID, tid: ev.Process.TID, at: parseTime(ev.Time), seen: now}
	if p := ev.Process.Pod; p != nil {
		x.pod = &Pod{Namespace: p.Namespace, Name: p.Name, UID: p.UID, Workload: p.Workload, WorkloadKind: p.WorkloadKind}
		if p.Container != nil {
			x.container = &Container{Name: p.Container.Name, ID: p.Container.ID}
		}
		x.workload = p.Labels["primus-safe.workload.id"]
	}
	for _, en := range e.queue {
		if en.signal != nil && (en.tid == x.tid || en.tid == x.pid) && near(x.at, en.at) {
			e.finish(en, Target{PID: x.pid, TID: en.tid, ResolvedBy: ResolvedByExitRecord, Pod: x.pod,
				Container: x.container, workloadID: x.workload})
		}
	}
	e.exits = append(e.exits, x)
	if len(e.exits) > maxExits {
		e.exits = e.exits[len(e.exits)-maxExits:]
	}
}

// learn keeps the pods of the processes a record names, by their container.
func (e *Enricher) learn(ev event, now time.Time) {
	for _, p := range []*process{ev.Process, ev.Parent} {
		if p == nil || p.Pod == nil || p.Pod.Container == nil || p.Pod.Container.ID == "" {
			continue
		}
		pod := p.Pod
		e.remember(containerID(pod.Container.ID),
			Pod{Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID, Workload: pod.Workload, WorkloadKind: pod.WorkloadKind},
			Container{Name: pod.Container.Name, ID: pod.Container.ID}, pod.Labels["primus-safe.workload.id"], now)
	}
}

// remember keeps the pod, container and workload id of a container id, seen at now.
func (e *Enricher) remember(id string, pod Pod, c Container, workload string, now time.Time) {
	if k, ok := e.containers[id]; ok {
		k.pod, k.container, k.workload, k.seen = pod, c, workload, now
		return
	}
	if len(e.containers) >= maxContainers {
		e.evictOldest()
	}
	e.containers[id] = &knownContainer{pod: pod, container: c, workload: workload, seen: now}
}

// evictOldest drops the container seen longest ago.
func (e *Enricher) evictOldest() {
	var oldest string
	var at time.Time
	for id, k := range e.containers {
		if oldest == "" || k.seen.Before(at) {
			oldest, at = id, k.seen
		}
	}
	delete(e.containers, oldest)
}

// forget drops the exits and containers kept long enough.
func (e *Enricher) forget(now time.Time) {
	i := 0
	for i < len(e.exits) && now.Sub(e.exits[i].seen) > exitKeep {
		i++
	}
	e.exits = e.exits[i:]
	for id, k := range e.containers {
		if now.Sub(k.seen) > containerKeep {
			delete(e.containers, id)
		}
	}
	for id, asked := range e.unknown {
		if now.Sub(asked) > unknownKeep {
			delete(e.unknown, id)
		}
	}
}

// near reports whether a and b, both known, are at most exitMatchWindow apart.
func near(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return false
	}
	d := a.Sub(b)
	return d <= exitMatchWindow && d >= -exitMatchWindow
}

// containerID is a container id without its runtime (containerd://).
func containerID(id string) string {
	if _, rest, ok := strings.Cut(id, "://"); ok {
		return rest
	}
	return id
}

// countAsNumber rewrites rate_limit_info's count, which Tetragon writes as a string (a 64-bit integer in protobuf's
// JSON), as a number.
func countAsNumber(record map[string]json.RawMessage) ([]byte, bool) {
	var info map[string]json.RawMessage
	if json.Unmarshal(record["rate_limit_info"], &info) != nil {
		return nil, false
	}
	raw := info["number_of_dropped_process_events"]
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return nil, false
	}
	info["number_of_dropped_process_events"] = json.RawMessage(strconv.FormatUint(n, 10))
	record["rate_limit_info"], _ = json.Marshal(info)
	data, err := json.Marshal(record)
	return data, err == nil
}

// recordTime is a record's time; zero when it has none.
func recordTime(record map[string]json.RawMessage) time.Time {
	var s string
	_ = json.Unmarshal(record["time"], &s)
	return parseTime(s)
}

// parseTime reads a time as Tetragon writes it, RFC 3339; zero when it does not parse.
func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// event is the part of a process_exit or process_tracepoint record enrich reads.
type event struct {
	Process *process `json:"process"`
	Parent  *process `json:"parent"`
	Time    string   `json:"time"`
	Subsys  string   `json:"subsys"`
	Event   string   `json:"event"`
	Args    []struct {
		Int int64 `json:"int_arg"`
	} `json:"args"`
}

type process struct {
	PID int64 `json:"pid"`
	TID int64 `json:"tid"`
	Pod *struct {
		Namespace    string            `json:"namespace"`
		Name         string            `json:"name"`
		UID          string            `json:"uid"`
		Workload     string            `json:"workload"`
		WorkloadKind string            `json:"workload_kind"`
		Labels       map[string]string `json:"pod_labels"`
		Container    *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"container"`
	} `json:"pod"`
}
