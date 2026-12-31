/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package logs receives training logs from Fluent-bit (HTTP output) or
// direct node-agent log streaming. Logs are enriched with workload info
// and optionally forwarded to training-analyzer for pattern matching.
package logs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// slurmFileRe takes the job id from Slurm's default output name, slurm-%j.out, and from named ones such
// as slurm-training-test-280.log.
var slurmFileRe = regexp.MustCompile(`slurm(?:[_-].*?)?[_-](\d+)\.(?:log|out)$`)

// spurLinkRe matches the symlink names the workload-manager's log-link
// reconciler drops into the shallow watch dir that Spur's Fluent-bit tails:
//
//	<source>__<kind>__<uid>__<jobid>__<basename>
//
// The first four fields are sanitized to hold no underscore, so one split
// recovers them. This duplicates what the Lua filter already does, and is here
// for the records that never reach the filter -- a second input, a filter that
// errored -- because the name is right there in the path either way.
var spurLinkRe = regexp.MustCompile(`^([^_]*)__([^_]*)__([^_]*)__([^_]*)__(.+)$`)

// unknownField is the reconciler's placeholder for a field it could not fill.
const unknownField = "na"

// LogEntry represents a log line from Fluent-bit or node-agent.
//
// Two field layouts arrive here. Kubernetes Fluent-bit nests its metadata under
// `kubernetes`, while Spur's tail emits the correlation keys flat, because they
// come from a Lua filter that writes them onto the record rather than from a
// structured input plugin. Both are accepted: a flat key that no sender sets is
// simply empty, whereas rejecting one shape would mean every line from that side
// resolves to no workload at all.
type LogEntry struct {
	Date       float64         `json:"date"`
	Time       time.Time       `json:"time"`
	Stream     string          `json:"stream"`
	Message    string          `json:"message"`
	Log        string          `json:"log"`
	FilePath   string          `json:"filepath,omitempty"`
	Kubernetes *K8sLogFields   `json:"kubernetes,omitempty"`
	Slurm      *SlurmLogFields `json:"slurm,omitempty"`

	// LogPath is Spur's tail `Path_Key`. It carries the same thing as FilePath
	// under the name that side happens to use.
	LogPath string `json:"log_path,omitempty"`

	// ReportedUID and ReportedJobID are what the sender already worked out for
	// itself. They are a claim, not an answer: the lookup below prefers the
	// platform's own view and falls back to these when it has none.
	ReportedUID   string `json:"workload_uid,omitempty"`
	ReportedJobID string `json:"job_id,omitempty"`

	// Transport and Hostname are journald's, on the kernel's lines, which Fluent-bit reads from the
	// journal: the text is in MESSAGE, which decodes into Message.
	Transport string `json:"_TRANSPORT,omitempty"`
	Hostname  string `json:"_HOSTNAME,omitempty"`
}

// kernelTransport is the _TRANSPORT of a line of the kernel.
const kernelTransport = "kernel"

// maxKernelAge is how old a kernel line may be. A node that Fluent-bit reads for the first time sends its
// whole journal, weeks of it, and an error of last week is not one of now.
const maxKernelAge = 10 * time.Minute

func (e *LogEntry) isKernel() bool { return e.Transport == kernelTransport }

// tooOld reports whether a line is a kernel line from before maxKernelAge.
func (e *LogEntry) tooOld(now time.Time) bool {
	return e.isKernel() && e.Date > 0 && now.Sub(time.UnixMilli(int64(e.Date*1000))) > maxKernelAge
}

// path returns whichever of the two path spellings the sender filled in.
func (e *LogEntry) path() string {
	if e.LogPath != "" {
		return e.LogPath
	}
	return e.FilePath
}

// K8sLogFields are Fluent-bit's Kubernetes metadata fields.
type K8sLogFields struct {
	PodName       string `json:"pod_name"`
	NamespaceName string `json:"namespace_name"`
	PodID         string `json:"pod_id"`
	Host          string `json:"host"`
	ContainerName string `json:"container_name"`
}

// SlurmLogFields are metadata for Slurm job logs.
type SlurmLogFields struct {
	JobID    string `json:"job_id"`
	NodeName string `json:"node_name"`
	User     string `json:"user"`
}

// EnrichedLogEntry adds workload context to a log entry.
type EnrichedLogEntry struct {
	LogEntry
	WorkloadName string `json:"workload_name,omitempty"`
	WorkloadUID  string `json:"workload_uid,omitempty"`
	NodeName     string `json:"node_name,omitempty"`
}

// Ingest bounds. A log output that stops being acknowledged is not a slow path,
// it is an outage: Fluent-bit cannot release the chunk, its tail buffer fills,
// and the backpressure reaches the output that feeds OpenSearch, taking the main
// log path down with it. That has already happened once on the Kubernetes side,
// which is why its HTTP output ships disabled. So this receiver answers first
// and works afterwards, and everything it holds in between is bounded.
const (
	// maxBodyBytes caps one POST. Without it a single sender decides how much
	// memory the gateway allocates.
	maxBodyBytes = 8 << 20

	// maxQueuedLines bounds what is waiting to be enriched. The bound counts
	// lines rather than batches because the sender, not this process, chooses
	// how many lines a batch holds.
	maxQueuedLines = 50_000

	// queueDepth is the batch handoff. It only has to cover the gap between an
	// arriving request and the worker picking it up; maxQueuedLines is the bound
	// that matters.
	queueDepth = 64
)

// LineFunc is offered every enriched log line, one line at a time.
//
// This is the seam the line-by-line consumers hang off: the log alert engine's
// sliding-window matcher, and the escort substrate's extract triggers. It is a
// bare function type rather than an interface so that a consumer in another
// module satisfies it by shape, without either side importing the other -- the
// escort session manager lives in workload-manager, and having the log receiver
// depend on it would invert the direction the deployment actually runs in.
//
// Sinks are called on the worker goroutine, which is the right place for the
// work: it is already off the request path, so a sink that takes time delays
// draining rather than the sender's response. It does still delay draining, so a
// sink that blocks indefinitely turns into dropped lines -- visible on
// dropped_total, and the reason matching belongs here rather than inline.
type LineFunc func(ctx context.Context, workloadUID, nodeName, message string)

// WorkloadLookup resolves a workload from the identities a log record carries.
// Implemented by the gateway's WorkloadCache; an interface here so the
// resolution order can be tested without standing up a database.
type WorkloadLookup interface {
	LookupByPodName(podName string) *cache.WorkloadInfo
	LookupByPodUID(podUID string) *cache.WorkloadInfo
	LookupByJobID(jobID string) *cache.WorkloadInfo
}

// Handler receives and processes log entries.
type Handler struct {
	wc         WorkloadLookup
	forwardURL string
	httpClient *http.Client
	queue      chan []LogEntry
	sinks      []LineFunc
	queued     atomic.Int64
	received   atomic.Int64
	enriched   atomic.Int64
	dropped    atomic.Int64
	scanned    atomic.Int64

	// rulesURL receives every line for the container log rules, from a goroutine of its own fed by
	// rulesQueue, so the time the rules take is not taken from the training lines; rulesIdleUntil, read
	// and written by that goroutine only, pauses it while there are no rules or they cannot take lines.
	rulesURL       string
	rulesQueue     chan []ruleLine
	rulesIdleUntil time.Time
	rulesSent      atomic.Int64
	rulesFailed    atomic.Int64
	// rulesDropped are the lines the queue had no room for, rulesSkipped those passed over in a pause.
	rulesDropped atomic.Int64
	rulesSkipped atomic.Int64
}

// SetRulesURL sends every line to url, dataplane-api's container log rules. It must be called before Run.
func (h *Handler) SetRulesURL(url string) {
	h.rulesURL = url
}

// AddLineSink registers a per-line consumer. It must be called before Run; the
// sink list is read without a lock on the worker, and a receiver that could gain
// consumers while running would need one for no reason -- every consumer is
// known at wiring time.
func (h *Handler) AddLineSink(fn LineFunc) {
	if fn != nil {
		h.sinks = append(h.sinks, fn)
	}
}

// NewHandler creates a logs handler. Run must be called for it to make progress;
// until it is, batches queue and then drop, which the dropped counter reports.
func NewHandler(wc WorkloadLookup, forwardURL string) *Handler {
	return &Handler{
		wc:         wc,
		forwardURL: forwardURL,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		queue:      make(chan []LogEntry, queueDepth),
		rulesQueue: make(chan []ruleLine, rulesQueueDepth),
	}
}

// Run enriches and forwards queued batches until ctx is cancelled. It is
// deliberately a single worker: forwarding is ordered and one connection to the
// analyzer is enough, and a pool would only let a slow analyzer consume
// goroutines instead of queue slots. The lines for the log rules go out on a
// second goroutine.
func (h *Handler) Run(ctx context.Context) {
	if h.rulesURL != "" {
		go h.runRules(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case batch := <-h.queue:
			h.queued.Add(-int64(len(batch)))
			h.process(ctx, batch)
		}
	}
}

// enqueue hands a batch to the worker, or drops it whole. Dropping is the
// designed behaviour rather than a failure: extract is best-effort matching and
// does not drive a state machine, so a lost line costs a missed match, while
// blocking here would cost the whole ingest path.
func (h *Handler) enqueue(entries []LogEntry) bool {
	n := int64(len(entries))
	if h.queued.Load()+n > maxQueuedLines {
		h.dropped.Add(n)
		return false
	}

	h.queued.Add(n)
	select {
	case h.queue <- entries:
		return true
	default:
		h.queued.Add(-n)
		h.dropped.Add(n)
		return false
	}
}

func (h *Handler) process(ctx context.Context, entries []LogEntry) {
	now := time.Now()
	enriched := make([]EnrichedLogEntry, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		if entry.Log != "" && entry.Message == "" {
			entry.Message = entry.Log
		}
		if entry.Message == "" || entry.tooOld(now) {
			continue
		}
		enriched = append(enriched, h.enrichLogEntry(&entry))
	}

	h.enriched.Add(int64(len(enriched)))
	h.feedSinks(ctx, enriched)

	if len(enriched) > 0 && h.forwardURL != "" {
		h.forwardLogs(enriched)
	}
	if len(enriched) > 0 && h.rulesURL != "" {
		h.queueRuleLines(enriched)
	}
}

// ruleLine is a line as dataplane-api's container log rules take it.
type ruleLine struct {
	// Kind is kernel for a line of the kernel, and empty for a container's.
	Kind          string `json:"kind,omitempty"`
	WorkloadUID   string `json:"workload_uid,omitempty"`
	NodeName      string `json:"node_name,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	PodName       string `json:"pod_name,omitempty"`
	ContainerName string `json:"container_name,omitempty"`
	Message       string `json:"message"`
}

// Pauses of the rule line path, the lines of one request, and the requests waiting to be sent.
const (
	rulesIdleNoRules = time.Minute
	rulesIdleFailed  = 30 * time.Second
	rulesIdleBusy    = 5 * time.Second
	rulesChunk       = 1000
	rulesQueueDepth  = 16
)

// queueRuleLines hands every line, those of no workload too, to the rule line goroutine in chunks of
// rulesChunk, and drops and counts a chunk the queue has no room for: the training lines' worker never
// waits for the rules.
func (h *Handler) queueRuleLines(entries []EnrichedLogEntry) {
	for start := 0; start < len(entries); start += rulesChunk {
		chunk := entries[start:min(start+rulesChunk, len(entries))]
		lines := make([]ruleLine, 0, len(chunk))
		for i := range chunk {
			e := &chunk[i]
			l := ruleLine{WorkloadUID: e.WorkloadUID, NodeName: e.NodeName, Message: e.Message}
			if e.isKernel() {
				l.Kind = kernelTransport
			}
			if k := e.Kubernetes; k != nil {
				l.Namespace, l.PodName, l.ContainerName = k.NamespaceName, k.PodName, k.ContainerName
			}
			lines = append(lines, l)
		}
		select {
		case h.rulesQueue <- lines:
		default:
			h.rulesDropped.Add(int64(len(lines)))
		}
	}
}

// runRules sends the queued chunks until ctx ends.
func (h *Handler) runRules(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case lines := <-h.rulesQueue:
			h.sendRuleLines(lines, time.Now())
		}
	}
}

// sendRuleLines sends a chunk to the container log rules. With no container rule, which the answer
// says, nothing is sent for a minute; when they cannot be reached, for 30 seconds; when they are busy,
// for as long as their Retry-After says. An answer about the chunk itself (a 400, a 413) fails it alone.
// The lines passed over in a pause are counted.
func (h *Handler) sendRuleLines(lines []ruleLine, now time.Time) {
	n := int64(len(lines))
	if now.Before(h.rulesIdleUntil) {
		h.rulesSkipped.Add(n)
		return
	}
	rules, pause, err := h.postRuleLines(lines)
	if err != nil {
		h.rulesFailed.Add(n)
		if pause > 0 {
			h.rulesIdleUntil = now.Add(pause)
		}
		klog.V(1).Infof("Send log lines to the log rules: %v; pausing %s", err, pause)
		return
	}
	h.rulesSent.Add(n)
	if rules == 0 {
		h.rulesIdleUntil = now.Add(rulesIdleNoRules)
	}
}

// postRuleLines posts a chunk, and returns the rules the answer counts, or the error and how long to
// pause: rulesIdleFailed when no answer, or no answer dataplane-api gives, came back; the Retry-After of
// a 429 or 5xx (rulesIdleBusy without one, at most rulesIdleNoRules); none for another status.
func (h *Handler) postRuleLines(lines []ruleLine) (int, time.Duration, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	// <, > and & as six bytes each could take a chunk past the receiver's body limit.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Logs []ruleLine `json:"logs"`
	}{lines}); err != nil {
		return 0, 0, err
	}
	resp, err := h.httpClient.Post(h.rulesURL, "application/json", &data)
	if err != nil {
		return 0, rulesIdleFailed, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		pause := rulesIdleBusy
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			pause = min(time.Duration(s)*time.Second, rulesIdleNoRules)
		}
		return 0, pause, fmt.Errorf("status %d", resp.StatusCode)
	case resp.StatusCode >= 300:
		return 0, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var out struct {
		Rules *int `json:"rules"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil || out.Rules == nil {
		return 0, rulesIdleFailed, fmt.Errorf("the answer is not dataplane-api's: %v", err)
	}
	return *out.Rules, 0, nil
}

// feedSinks offers each line to every registered consumer.
//
// A sink panic is contained rather than allowed to kill the worker: losing the
// drain loop would stop the whole log path, which is a far worse outcome than
// losing whatever one rule would have matched.
func (h *Handler) feedSinks(ctx context.Context, entries []EnrichedLogEntry) {
	if len(h.sinks) == 0 {
		return
	}
	for i := range entries {
		e := &entries[i]
		for _, sink := range h.sinks {
			h.callSink(ctx, sink, e)
		}
	}
	h.scanned.Add(int64(len(entries)))
}

func (h *Handler) callSink(ctx context.Context, sink LineFunc, e *EnrichedLogEntry) {
	defer func() {
		if r := recover(); r != nil {
			klog.Errorf("log line sink panicked: %v", r)
		}
	}()
	sink(ctx, e.WorkloadUID, e.NodeName, e.Message)
}

// Offer hands already-built entries to the worker, for a caller that does not
// go through HandleFluentbitLogs. It never blocks: a batch the worker has no
// room for is dropped and counted, as on the HTTP path.
func (h *Handler) Offer(entries []LogEntry) bool {
	h.received.Add(int64(len(entries)))
	return len(entries) > 0 && h.enqueue(entries)
}

// HandleFluentbitLogs receives Fluent-bit HTTP output (JSON array of log entries).
// Route: POST /api/v1/logs
func (h *Handler) HandleFluentbitLogs(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	var entries []LogEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		http.Error(w, "parse json: "+err.Error(), http.StatusBadRequest)
		return
	}

	h.received.Add(int64(len(entries)))
	accepted := 0
	if len(entries) > 0 && h.enqueue(entries) {
		accepted = len(entries)
	}

	// A dropped batch still answers 200. The sender cannot do anything useful
	// with a failure -- retrying a batch this receiver had no room for just
	// brings it back -- and a non-2xx would hold the chunk that has to be
	// released. The drop is reported instead, on the counter and in the body.
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"received":%d,"accepted":%d}`, len(entries), accepted)
}

// HandleStats returns handler statistics. dropped_total is here so that a rule
// that never fires can be told apart from a pattern that never appeared: without
// it, a receiver shedding load looks exactly like quiet logs. scanned_total is
// the same question one step further in -- it separates "no sink is wired" from
// "the sinks saw the lines and nothing matched".
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "received_total: %d\nenriched_total: %d\ndropped_total: %d\nscanned_total: %d\nqueued: %d\n"+
		"rule_lines_sent_total: %d\nrule_lines_failed_total: %d\nrule_lines_dropped_total: %d\nrule_lines_skipped_total: %d\n",
		h.received.Load(), h.enriched.Load(), h.dropped.Load(), h.scanned.Load(), h.queued.Load(),
		h.rulesSent.Load(), h.rulesFailed.Load(), h.rulesDropped.Load(), h.rulesSkipped.Load())
}

func (h *Handler) enrichLogEntry(entry *LogEntry) EnrichedLogEntry {
	e := EnrichedLogEntry{LogEntry: *entry}

	// A line of the kernel is about its node.
	if entry.isKernel() {
		e.NodeName = entry.Hostname
		return e
	}

	// K8s mode: lookup by pod name
	if entry.Kubernetes != nil && entry.Kubernetes.PodName != "" {
		e.NodeName = entry.Kubernetes.Host
		if info := h.wc.LookupByPodName(entry.Kubernetes.PodName); info != nil {
			e.WorkloadName = info.WorkloadName
			e.WorkloadUID = info.WorkloadUID
		} else if entry.Kubernetes.PodID != "" {
			if info := h.wc.LookupByPodUID(entry.Kubernetes.PodID); info != nil {
				e.WorkloadName = info.WorkloadName
				e.WorkloadUID = info.WorkloadUID
			}
		}
	}

	// Slurm mode: lookup by explicit job ID
	if entry.Slurm != nil && entry.Slurm.JobID != "" {
		e.NodeName = entry.Slurm.NodeName
		h.resolveJob(&e, entry.Slurm.JobID)
	}

	// Spur: the Lua filter puts the job id on the record flat. Resolving it
	// against the cache is preferred over the uid the sender also sent, because
	// the cache is the platform's live view and carries the workload name too.
	if e.WorkloadUID == "" && entry.ReportedJobID != "" {
		h.resolveJob(&e, entry.ReportedJobID)
	}

	// The cache misses for a job that ended, or that started before the last
	// refresh. The uid on the record still identifies it: the same reconciler
	// that owns the workload wrote that filename.
	if e.WorkloadUID == "" && entry.ReportedUID != "" {
		e.WorkloadUID = entry.ReportedUID
	}

	// Path fallbacks, for records that reached no filter. The current Spur
	// naming is tried before the older one, since a legacy name cannot match the
	// link shape and a link name cannot match the legacy pattern.
	if e.WorkloadUID == "" {
		if p := entry.path(); p != "" {
			h.resolveFromPath(&e, filepath.Base(p))
		}
	}

	return e
}

// resolveFromPath recovers a workload from a log file's name alone.
func (h *Handler) resolveFromPath(e *EnrichedLogEntry, base string) {
	if m := spurLinkRe.FindStringSubmatch(base); m != nil {
		uid, jobID := m[3], m[4]
		if jobID != "" && jobID != unknownField {
			if h.resolveJob(e, jobID); e.WorkloadUID != "" {
				return
			}
		}
		if uid != "" && uid != unknownField {
			e.WorkloadUID = uid
		}
		return
	}

	// Legacy Slurm output, e.g. "/home/user/slurm-training-test-280.log" → "280".
	if m := slurmFileRe.FindStringSubmatch(base); len(m) > 1 {
		jobID := m[1]
		if h.resolveJob(e, jobID); e.WorkloadUID == "" {
			e.WorkloadUID = jobID
		}
	}
}

// resolveJob fills the workload identity from a Slurm/Spur job id.
//
// The job index is tried first and the pod-uid index second: on Slurm and Spur
// only the former is populated, while a K8s sender that puts a pod uid in a job
// field still resolves through the latter.
func (h *Handler) resolveJob(e *EnrichedLogEntry, jobID string) {
	info := h.wc.LookupByJobID(jobID)
	if info == nil {
		info = h.wc.LookupByPodUID(jobID)
	}
	if info != nil {
		e.WorkloadName = info.WorkloadName
		e.WorkloadUID = info.WorkloadUID
	}
}

// trainingLogRequest matches training-analyzer's expected format.
type trainingLogRequest struct {
	WorkloadUID  string  `json:"workload_uid"`
	WorkloadName string  `json:"workload_name,omitempty"`
	NodeName     string  `json:"node_name,omitempty"`
	Message      string  `json:"message"`
	Timestamp    float64 `json:"timestamp"`
}

type trainingBatchRequest struct {
	Logs []trainingLogRequest `json:"logs"`
}

func (h *Handler) forwardLogs(entries []EnrichedLogEntry) {
	batch := trainingBatchRequest{Logs: make([]trainingLogRequest, 0, len(entries))}
	for _, e := range entries {
		if e.WorkloadUID == "" || e.Message == "" {
			continue
		}
		ts := e.Date
		if ts <= 0 && !e.Time.IsZero() {
			ts = float64(e.Time.UnixNano()) / 1e9
		}
		batch.Logs = append(batch.Logs, trainingLogRequest{
			WorkloadUID:  e.WorkloadUID,
			WorkloadName: e.WorkloadName,
			NodeName:     e.NodeName,
			Message:      e.Message,
			Timestamp:    ts,
		})
	}

	if len(batch.Logs) == 0 {
		return
	}

	data, err := json.Marshal(batch)
	if err != nil {
		klog.V(2).Infof("Failed to marshal logs for forward: %v", err)
		return
	}

	resp, err := h.httpClient.Post(h.forwardURL, "application/json", bytes.NewReader(data))
	if err != nil {
		klog.V(2).Infof("Failed to forward logs to training-analyzer: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		klog.V(1).Infof("Log forward returned status %d: %s", resp.StatusCode, string(body))
	}
}
