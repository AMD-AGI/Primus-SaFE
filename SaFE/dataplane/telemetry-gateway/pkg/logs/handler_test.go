/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// fakeLookup stands in for the workload cache.
type fakeLookup struct {
	byName map[string]*cache.WorkloadInfo
	byUID  map[string]*cache.WorkloadInfo
	byJob  map[string]*cache.WorkloadInfo
}

func (f *fakeLookup) LookupByPodName(n string) *cache.WorkloadInfo { return f.byName[n] }
func (f *fakeLookup) LookupByPodUID(u string) *cache.WorkloadInfo  { return f.byUID[u] }
func (f *fakeLookup) LookupByJobID(j string) *cache.WorkloadInfo   { return f.byJob[j] }

func emptyCache() *fakeLookup {
	return &fakeLookup{
		byName: map[string]*cache.WorkloadInfo{},
		byUID:  map[string]*cache.WorkloadInfo{},
		byJob:  map[string]*cache.WorkloadInfo{},
	}
}

// post sends a batch and returns the decoded response body.
func post(t *testing.T, h *Handler, body string) map[string]int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/logs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.HandleFluentbitLogs(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %q", rec.Code, rec.Body.String())
	}
	var out map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

// drain runs the worker until it has enriched at least n lines.
func drain(t *testing.T, h *Handler, n int64) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for h.enriched.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("enriched %d lines, want %d", h.enriched.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// A Spur line carries its correlation keys flat on the record, because they come
// from a Lua filter rather than a structured input. Before those keys were
// accepted every one of these lines enriched to an empty workload, which is the
// whole reason the line-by-line path could not route anything.
func TestAFlatWorkloadUIDIsAccepted(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	entry := LogEntry{
		Log:         "step 42 loss 0.31",
		LogPath:     "/shared_nfs/_robust_active_logs/slurm__out__abc-123__280__job.out",
		ReportedUID: "abc-123",
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "abc-123" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "abc-123")
	}
}

// The cache is the platform's live view and carries the workload name, which the
// record does not, so a job id that resolves beats the uid the sender supplied.
func TestTheCacheIsPreferredOverWhatTheSenderClaims(t *testing.T) {
	wc := emptyCache()
	wc.byUID["280"] = &cache.WorkloadInfo{WorkloadName: "bert-pretrain", WorkloadUID: "canonical-uid"}
	h := NewHandler(wc, "")

	entry := LogEntry{
		Message:       "hello",
		ReportedJobID: "280",
		ReportedUID:   "stale-uid",
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "canonical-uid" {
		t.Errorf("WorkloadUID = %q, want the cache's %q", got.WorkloadUID, "canonical-uid")
	}
	if got.WorkloadName != "bert-pretrain" {
		t.Errorf("WorkloadName = %q, want %q", got.WorkloadName, "bert-pretrain")
	}
}

// Slurm and Spur have no pods, so their workloads are only ever indexed by job
// id. Resolving a job against the pod-uid index alone always missed there, which
// left WorkloadUID empty and made forwardLogs drop every Spur line before it
// could reach the analyzer.
func TestASpurJobResolvesThroughTheJobIndex(t *testing.T) {
	wc := emptyCache()
	wc.byJob["115264"] = &cache.WorkloadInfo{WorkloadName: "yxguard", WorkloadUID: "workload-uid-1"}
	h := NewHandler(wc, "")

	entry := LogEntry{Message: "hello", ReportedJobID: "115264"}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "workload-uid-1" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "workload-uid-1")
	}
	if got.WorkloadName != "yxguard" {
		t.Errorf("WorkloadName = %q, want %q", got.WorkloadName, "yxguard")
	}
}

// The Spur link name carries the job id even when the uid field is the "na"
// placeholder, so a record that reached no filter still resolves.
func TestASpurLinkPathResolvesThroughTheJobIndex(t *testing.T) {
	wc := emptyCache()
	wc.byJob["115264"] = &cache.WorkloadInfo{WorkloadName: "yxguard", WorkloadUID: "workload-uid-1"}
	h := NewHandler(wc, "")

	entry := LogEntry{
		Message: "hello",
		LogPath: "/shared_nfs/_robust_active_logs/slurm__na__na__115264__spur-115264.out",
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "workload-uid-1" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "workload-uid-1")
	}
}

// A job that ended, or that started since the last refresh, is not in the cache.
// The uid on the record still identifies it: the reconciler that owns the
// workload is what wrote that name.
func TestAMissingCacheEntryFallsBackToTheReportedUID(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	entry := LogEntry{Message: "hello", ReportedJobID: "280", ReportedUID: "abc-123"}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "abc-123" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "abc-123")
	}
}

// Records that never reached the Lua filter still have the name in the path.
func TestTheLinkNameResolvesAWorkloadOnItsOwn(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	entry := LogEntry{
		Message: "hello",
		LogPath: "/shared_nfs/_robust_active_logs/slurm__out__abc-123__280__job.out",
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "abc-123" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "abc-123")
	}
}

// "na" is the reconciler's placeholder for a field it could not fill. Taken
// literally it would collapse every unidentified job onto one workload.
func TestThePlaceholderIsNotAWorkload(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	entry := LogEntry{
		Message: "hello",
		LogPath: "/shared_nfs/_robust_active_logs/slurm__out__na__na__job.out",
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "" {
		t.Errorf("WorkloadUID = %q, want empty", got.WorkloadUID)
	}
}

// The link name cannot match the legacy pattern and vice versa, so supporting
// the current shape must not cost the old one.
func TestTheLegacySlurmNameStillResolves(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	// Slurm's default output name, slurm-%j.out, and a named one.
	for path, want := range map[string]string{
		"/home/user/slurm-280.out":               "280",
		"/home/user/slurm_281.log":               "281",
		"/home/user/slurm-training-test-282.log": "282",
		"/home/user/slurm-train_283.out":         "283",
		"/home/user/slurm-.out":                  "",
		"/home/user/myslurm-284.txt":             "",
	} {
		entry := LogEntry{Message: "hello", FilePath: path}
		if got := h.enrichLogEntry(&entry); got.WorkloadUID != want {
			t.Errorf("%s: WorkloadUID = %q, want %q", path, got.WorkloadUID, want)
		}
	}
}

func TestTheKubernetesPathStillResolves(t *testing.T) {
	wc := emptyCache()
	wc.byName["trainer-0"] = &cache.WorkloadInfo{WorkloadName: "bert", WorkloadUID: "k8s-uid"}
	h := NewHandler(wc, "")

	entry := LogEntry{
		Message:    "hello",
		Kubernetes: &K8sLogFields{PodName: "trainer-0", Host: "node-a"},
	}
	got := h.enrichLogEntry(&entry)

	if got.WorkloadUID != "k8s-uid" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "k8s-uid")
	}
	if got.NodeName != "node-a" {
		t.Errorf("NodeName = %q, want %q", got.NodeName, "node-a")
	}
}

// Both sides spell the path key differently and neither should be the only one
// that works.
func TestEitherSpellingOfThePathIsRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry LogEntry
	}{
		{"log_path", LogEntry{Message: "x", LogPath: "/l/slurm-a-7.log"}},
		{"filepath", LogEntry{Message: "x", FilePath: "/l/slurm-a-7.log"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler(emptyCache(), "")
			if got := h.enrichLogEntry(&tc.entry); got.WorkloadUID != "7" {
				t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "7")
			}
		})
	}
}

// The receiver must answer without waiting for the work. An output that is not
// acknowledged makes Fluent-bit hold its chunk, which fills the tail buffer and
// stalls the OpenSearch path along with it.
func TestTheResponseDoesNotWaitForEnrichment(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	// No worker is running, so anything the response waited on would never come.
	got := post(t, h, `[{"log":"hello","workload_uid":"abc"}]`)

	if got["accepted"] != 1 {
		t.Fatalf("accepted = %d, want 1", got["accepted"])
	}
	if n := h.enriched.Load(); n != 0 {
		t.Errorf("enriched = %d before the worker ran, want 0", n)
	}
}

// Past the bound the batch is dropped whole, and dropping still answers 200: a
// retry would only bring back a batch there was no room for, while a non-2xx
// holds the chunk that has to be released.
func TestAFloodIsDroppedRatherThanQueued(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	var sent, accepted int
	// Each batch is a tenth of the line bound, so this overruns it well before
	// exhausting the batch channel.
	batch := oneBatch(maxQueuedLines / 10)
	for i := 0; i < 20; i++ {
		got := post(t, h, batch)
		sent += got["received"]
		accepted += got["accepted"]
	}

	if accepted >= sent {
		t.Fatalf("accepted %d of %d lines; the bound never engaged", accepted, sent)
	}
	if want := int64(sent - accepted); h.dropped.Load() != want {
		t.Errorf("dropped = %d, want %d", h.dropped.Load(), want)
	}
	if h.queued.Load() > maxQueuedLines {
		t.Errorf("queued = %d, over the bound of %d", h.queued.Load(), maxQueuedLines)
	}
}

// A rule that never fires and a pattern that never appeared look identical
// unless the drops are reported.
func TestDropsAreVisibleInStats(t *testing.T) {
	h := NewHandler(emptyCache(), "")
	h.dropped.Add(3)

	rec := httptest.NewRecorder()
	h.HandleStats(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/stats", nil))

	if !strings.Contains(rec.Body.String(), "dropped_total: 3") {
		t.Errorf("stats = %q, want a dropped_total of 3", rec.Body.String())
	}
}

// The bound is only a bound if the count comes back down. If a drained batch
// stayed counted, the receiver would shed everything after the first flood.
func TestDrainedLinesStopCountingAgainstTheBound(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	post(t, h, `[{"log":"a","workload_uid":"u"},{"log":"b","workload_uid":"u"}]`)
	drain(t, h, 2)

	deadline := time.Now().Add(time.Second)
	for h.queued.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("queued = %d after draining, want 0", h.queued.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// Without a cap the sender decides how much memory the gateway allocates.
func TestAnOversizedBodyIsRefused(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	body := `[{"log":"` + strings.Repeat("x", maxBodyBytes+1) + `"}]`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/logs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.HandleFluentbitLogs(rec, req)

	if rec.Code == http.StatusOK {
		t.Errorf("status = 200 for a %d byte body, want a refusal", len(body))
	}
	if n := h.received.Load(); n != 0 {
		t.Errorf("received = %d, want 0: nothing should be counted from a refused body", n)
	}
}

// The tests above build a LogEntry in Go, which proves the resolution order but
// says nothing about the JSON names -- and a tag that does not match what the
// sender emits is exactly the defect being fixed here. This one starts from the
// bytes Spur's Fluent-bit actually puts on the wire and follows them all the way
// to what gets forwarded.
func TestASpurRecordSurvivesDecodingAndForwarding(t *testing.T) {
	type forwarded struct {
		Logs []trainingLogRequest `json:"logs"`
	}
	got := make(chan forwarded, 1)
	analyzer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b forwarded
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Errorf("decode forwarded batch: %v", err)
		}
		got <- b
	}))
	defer analyzer.Close()

	h := NewHandler(emptyCache(), analyzer.URL)

	// The record shape the Lua filter produces: the message under "log", the
	// path under "log_path", and the correlation keys flat alongside them.
	post(t, h, `[{
		"log": "iteration 7 | loss 0.42",
		"log_path": "/shared_nfs/_robust_active_logs/slurm__out__abc-123__280__job.out",
		"source": "slurm",
		"kind": "out",
		"workload_uid": "abc-123",
		"claw_session_id": "abc-123",
		"job_id": "280",
		"log_name": "job.out"
	}]`)
	drain(t, h, 1)

	select {
	case batch := <-got:
		if len(batch.Logs) != 1 {
			t.Fatalf("forwarded %d lines, want 1", len(batch.Logs))
		}
		if batch.Logs[0].WorkloadUID != "abc-123" {
			t.Errorf("WorkloadUID = %q, want %q", batch.Logs[0].WorkloadUID, "abc-123")
		}
		if batch.Logs[0].Message != "iteration 7 | loss 0.42" {
			t.Errorf("Message = %q, want the log field", batch.Logs[0].Message)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing was forwarded")
	}
}

// The end-to-end case above is rescued by the path fallback if the flat tags are
// wrong, so it cannot pin them on its own. Here the path is a shape no fallback
// recognises, leaving the flat keys as the only way through.
func TestTheFlatKeysAreReadFromTheWireByName(t *testing.T) {
	wc := emptyCache()
	wc.byUID["280"] = &cache.WorkloadInfo{WorkloadName: "bert", WorkloadUID: "from-cache"}
	h := NewHandler(wc, "")

	var entries []LogEntry
	raw := `[{"log":"x","log_path":"/tmp/opaque.txt","workload_uid":"abc-123","job_id":"280"}]`
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if entries[0].ReportedUID != "abc-123" {
		t.Errorf(`"workload_uid" decoded to %q, want %q`, entries[0].ReportedUID, "abc-123")
	}
	if entries[0].ReportedJobID != "280" {
		t.Errorf(`"job_id" decoded to %q, want %q`, entries[0].ReportedJobID, "280")
	}
	if entries[0].LogPath != "/tmp/opaque.txt" {
		t.Errorf(`"log_path" decoded to %q, want %q`, entries[0].LogPath, "/tmp/opaque.txt")
	}

	if got := h.enrichLogEntry(&entries[0]); got.WorkloadUID != "from-cache" {
		t.Errorf("WorkloadUID = %q, want %q", got.WorkloadUID, "from-cache")
	}
}

// Inbound and outbound both call the field "workload_uid": one is the sender's
// claim, the other is what resolution settled on. The embedded copy is shadowed
// by the outer one, so the resolved uid is what serializes. Pinned because the
// failure is silent -- output that looks right while carrying the claim.
func TestTheResolvedUIDIsWhatSerializes(t *testing.T) {
	e := EnrichedLogEntry{
		LogEntry:    LogEntry{Message: "x", ReportedUID: "claimed"},
		WorkloadUID: "resolved",
	}

	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out["workload_uid"] != "resolved" {
		t.Errorf("workload_uid = %v, want %q", out["workload_uid"], "resolved")
	}
}

// The sink is how the line-by-line consumers -- the log alert engine and the
// escort extract triggers -- see a line at all.
func TestEachLineIsOfferedToTheSinks(t *testing.T) {
	wc := emptyCache()
	wc.byUID["280"] = &cache.WorkloadInfo{WorkloadName: "bert", WorkloadUID: "uid-1"}
	h := NewHandler(wc, "")

	type seen struct{ uid, node, msg string }
	var mu sync.Mutex
	var got []seen
	h.AddLineSink(func(_ context.Context, uid, node, msg string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, seen{uid, node, msg})
	})

	post(t, h, `[
		{"log":"first","job_id":"280"},
		{"log":"second","job_id":"280"}
	]`)
	drain(t, h, 2)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("sink saw %d lines, want 2", len(got))
	}
	if got[0].uid != "uid-1" || got[0].msg != "first" {
		t.Errorf("first line = %+v, want the resolved uid and the message", got[0])
	}
	if n := h.scanned.Load(); n != 2 {
		t.Errorf("scanned = %d, want 2", n)
	}
}

// Losing the drain loop would stop the whole log path, which is far worse than
// losing whatever one rule would have matched.
func TestAPanickingSinkDoesNotStopTheWorker(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	var good atomic.Int64
	h.AddLineSink(func(_ context.Context, _, _, _ string) { panic("sink is broken") })
	h.AddLineSink(func(_ context.Context, _, _, _ string) { good.Add(1) })

	post(t, h, `[{"log":"a","workload_uid":"u"},{"log":"b","workload_uid":"u"}]`)
	drain(t, h, 2)

	deadline := time.Now().Add(2 * time.Second)
	for good.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("healthy sink saw %d lines, want 2: the worker did not survive", good.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// Unattributed lines still reach the sinks. The alert engine has node-scoped
// rules that do not need a workload, and it is the sink's business to decide,
// not the receiver's.
func TestALineWithNoWorkloadStillReachesTheSinks(t *testing.T) {
	h := NewHandler(emptyCache(), "")

	var count atomic.Int64
	h.AddLineSink(func(_ context.Context, uid, _, _ string) {
		if uid == "" {
			count.Add(1)
		}
	})

	post(t, h, `[{"log":"kernel: something happened","filepath":"/var/log/messages"}]`)
	drain(t, h, 1)

	deadline := time.Now().Add(time.Second)
	for count.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("sink never saw the unattributed line")
		}
		time.Sleep(time.Millisecond)
	}
}

func oneBatch(lines int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < lines; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"log":"line %d","workload_uid":"u"}`, i)
	}
	b.WriteByte(']')
	return b.String()
}
