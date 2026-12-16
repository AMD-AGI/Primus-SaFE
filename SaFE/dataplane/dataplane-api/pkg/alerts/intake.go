/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"k8s.io/klog/v2"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// AgentTokenHeader carries the token of POST /api/v1/alerts/agent.
const AgentTokenHeader = "X-Robust-Service-Token"

// Handler serves the intake routes, for the Service dataplane-alert-intake, which only the cluster
// reaches: no one is granted its service proxy. Only the agent route takes a credential, so the chart
// offers a NetworkPolicy for the port, and a report cannot change or resolve an alert that fires from
// another source. A sender reports a firing alert at least every StaleAfter: an alert's endsAt is not
// read on a firing report, and one not reported for StaleAfter is resolved.
func (m *Module) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/alerts/webhook", m.handleWebhook)
	// vmalert's notifier posts to the Alertmanager v2 path of its URL.
	mux.HandleFunc("POST /api/v2/alerts", m.handleWebhook)
	mux.HandleFunc("POST /api/v1/alerts/log", m.handleLog)
	mux.HandleFunc("POST /api/v1/alerts/agent", m.handleAgent)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// intakeResult is the body of an intake answer. Failed alerts could not be recorded; the answer is
// then 503, so the sender sends them again.
type intakeResult struct {
	Accepted int `json:"accepted"`
	Rejected int `json:"rejected,omitempty"`
	Failed   int `json:"failed,omitempty"`
	Fired    int `json:"fired,omitempty"`
	Resolved int `json:"resolved,omitempty"`
}

func (r *intakeResult) count(source string, m *metrics, err error) {
	result := resultAccepted
	switch {
	case errors.Is(err, errRejected):
		result = resultRejected
		r.Rejected++
	case err != nil:
		result = resultFailed
		r.Failed++
	default:
		r.Accepted++
	}
	m.received.WithLabelValues(source, result).Inc()
}

func writeResult(w http.ResponseWriter, r *intakeResult) {
	status := http.StatusOK
	if r.Failed > 0 {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(r)
}

// readBody reads a JSON body of at most MaxBodyBytes; false when it answered the request.
func (m *Module) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, m.cfg.MaxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return nil, false
	}
	return body, true
}

var errRejected = errors.New("not an alert")

// alertmanagerAlert is one alert as Alertmanager's webhook and v2 API carry it.
type alertmanagerAlert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// handleWebhook takes alerts from vmalert: Alertmanager's webhook body, {"alerts": [...]}, or its v2
// API's, an array.
func (m *Module) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, ok := m.readBody(w, r)
	if !ok {
		return
	}
	var alerts []alertmanagerAlert
	var err error
	if trimmed := strings.TrimSpace(string(body)); strings.HasPrefix(trimmed, "[") {
		err = json.Unmarshal(body, &alerts)
	} else {
		var payload struct {
			Alerts []alertmanagerAlert `json:"alerts"`
		}
		err = json.Unmarshal(body, &payload)
		alerts = payload.Alerts
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("parse error: %v", err), http.StatusBadRequest)
		return
	}
	res := &intakeResult{}
	events := make([]*Event, len(alerts))
	errs := make([]error, len(alerts))
	firing := map[string]bool{}
	for i, a := range alerts {
		events[i] = m.metricEvent(a)
		if errs[i] = m.prepare(r.Context(), events[i]); errs[i] == nil && events[i].firing() {
			firing[events[i].Fingerprint] = true
		}
	}
	for i, ev := range events {
		err := errs[i]
		// vmalert keeps a resolved alert and sends it with the firing one that replaced it, such as the
		// same condition on a rescheduled exporter's new instance: one fingerprint here, which fires.
		if err == nil && !(firing[ev.Fingerprint] && !ev.firing()) {
			_, err = m.record(r.Context(), ev)
		}
		res.count(SourceMetric, m.metrics, err)
	}
	writeResult(w, res)
}

func (m *Module) metricEvent(a alertmanagerAlert) *Event {
	ev := &Event{
		AlertName:   a.Labels["alertname"],
		Severity:    a.Labels["severity"],
		Status:      a.Status,
		Source:      SourceMetric,
		NodeName:    a.Labels["node"],
		WorkloadID:  a.Labels["workload_uid"],
		Labels:      a.Labels,
		Annotations: a.Annotations,
		Message:     joinMessage(a.Annotations),
		FiredAt:     a.StartsAt,
	}
	if ev.NodeName == "" {
		ev.NodeName = nodeNameFromInstance(a.Labels["instance"])
	}
	// The v2 API carries no status: an alert that ended is resolved.
	if ev.Status == "" {
		ev.Status = amdv1.AlertStateFiring
		if !a.EndsAt.IsZero() && a.EndsAt.Before(m.now()) {
			ev.Status = amdv1.AlertStateResolved
		}
	}
	if !a.EndsAt.IsZero() && a.EndsAt.Before(m.now()) {
		ev.EndsAt = a.EndsAt
	}
	return ev
}

// LogAlert is one alert of a log rule.
type LogAlert struct {
	RuleName   string            `json:"rule_name"`
	Severity   string            `json:"severity"`
	NodeName   string            `json:"node_name"`
	WorkloadID string            `json:"workload_id"`
	Namespace  string            `json:"namespace"`
	Pod        string            `json:"pod"`
	Message    string            `json:"message"`
	Labels     map[string]string `json:"labels"`
}

// handleLog takes the alerts of the log rules, one object or an array; each fires.
func (m *Module) handleLog(w http.ResponseWriter, r *http.Request) {
	body, ok := m.readBody(w, r)
	if !ok {
		return
	}
	var inputs []LogAlert
	var err error
	if trimmed := strings.TrimSpace(string(body)); strings.HasPrefix(trimmed, "[") {
		err = json.Unmarshal(body, &inputs)
	} else {
		var one LogAlert
		err = json.Unmarshal(body, &one)
		inputs = []LogAlert{one}
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("parse error: %v", err), http.StatusBadRequest)
		return
	}
	res := &intakeResult{}
	for _, in := range inputs {
		_, err := m.ingest(r.Context(), m.logEvent(in))
		res.count(SourceLog, m.metrics, err)
	}
	writeResult(w, res)
}

func (m *Module) logEvent(in LogAlert) *Event {
	labels := make(map[string]string, len(in.Labels)+6)
	for k, v := range in.Labels {
		labels[k] = v
	}
	labels["alertname"] = in.RuleName
	labels["source"] = SourceLog
	for k, v := range map[string]string{labelNode: in.NodeName, labelWorkload: in.WorkloadID, "namespace": in.Namespace, "pod": in.Pod} {
		if v != "" {
			labels[k] = v
		}
	}
	return &Event{
		AlertName:  in.RuleName,
		Severity:   in.Severity,
		Status:     amdv1.AlertStateFiring,
		Source:     SourceLog,
		WorkloadID: in.WorkloadID,
		NodeName:   in.NodeName,
		Message:    in.Message,
		Labels:     labels,
		FiredAt:    m.now(),
	}
}

// ingest records one report of an alert: a firing one is refreshed or inserted, a resolved one
// resolves it. It reports whether the alert started or ended. The object is written then, or when
// its lastSeenAt moves.
func (m *Module) ingest(ctx context.Context, ev *Event) (bool, error) {
	if err := m.prepare(ctx, ev); err != nil {
		return false, err
	}
	return m.record(ctx, ev)
}

// prepare gives a report its workload, its entity labels and its fingerprint, and refuses one that is
// not an alert: a status other than firing or resolved, or values the columns do not hold. A failed
// lookup of a pod's workload fails it, as the workload is part of the fingerprint.
func (m *Module) prepare(ctx context.Context, ev *Event) error {
	ev.Status = strings.ToLower(strings.TrimSpace(ev.Status))
	if ev.Status != amdv1.AlertStateFiring && ev.Status != amdv1.AlertStateResolved {
		return errRejected
	}
	if err := m.backfillWorkload(ctx, ev); err != nil {
		m.writeFailed()
		return err
	}
	ev.normalize()
	if !ev.valid() {
		return errRejected
	}
	ev.Fingerprint = ev.fingerprint()
	return nil
}

// record stores a prepared report.
func (m *Module) record(ctx context.Context, ev *Event) (bool, error) {
	if !ev.firing() {
		changed, err := m.store.resolve(ctx, ev.Fingerprint, ev.Source, ev.EndsAt)
		if err != nil {
			klog.Warningf("[alerts] resolve %s: %v", ev.AlertName, err)
			m.writeFailed()
			return false, err
		}
		if changed {
			klog.V(2).Infof("[alerts] %s resolved (%s)", ev.AlertName, ev.Fingerprint)
			m.queue.Add(ev.Fingerprint)
		}
		return changed, nil
	}
	if ev.FiredAt.IsZero() {
		ev.FiredAt = m.now()
	}
	f, err := m.store.fire(ctx, ev)
	if errors.Is(err, errRejected) {
		klog.V(2).Infof("[alerts] %s: %v", ev.AlertName, err)
		return false, err
	}
	if err != nil {
		klog.Warningf("[alerts] record %s: %v", ev.AlertName, err)
		m.writeFailed()
		return false, err
	}
	if f.isNew {
		klog.V(2).Infof("[alerts] %s firing (%s)", ev.AlertName, ev.Fingerprint)
	}
	if f.isNew || !f.prevSeen.Truncate(m.cfg.SeenInterval).Equal(f.seen.Truncate(m.cfg.SeenInterval)) {
		m.queue.Add(ev.Fingerprint)
	}
	return f.isNew, nil
}

// backfillWorkload gives an alert that names a pod and no workload the pod's top workload, so it is
// about the workload. A pod not in the workload tables yet leaves it about the node; a failed query is
// an error, so the report is answered 503 and sent again rather than recorded under another
// fingerprint.
func (m *Module) backfillWorkload(ctx context.Context, ev *Event) error {
	if ev.WorkloadID != "" || ev.Labels == nil || ev.Labels[labelWorkload] != "" {
		return nil
	}
	podUID, pod, ns := ev.Labels["pod_uid"], ev.Labels["pod"], ev.Labels["namespace"]
	if podUID == "" && (pod == "" || ns == "") {
		return nil
	}
	uid, err := m.store.podWorkload(ctx, podUID, ns, pod)
	if err != nil {
		return fmt.Errorf("find the workload of pod %s/%s: %w", ns, pod, err)
	}
	if uid != "" {
		ev.WorkloadID = uid
	}
	return nil
}

// Agent checks: the exit codes of a node agent's check scripts.
const (
	AgentCheckAlertPrefix = "agent-check-"
	// AgentScriptErrorAlert is a check that could not run, apart from the check's own alert: "the GPU
	// is bad" and "we could not tell" call for different responses.
	AgentScriptErrorAlert = "agent-script-error"

	exitPass        = 0
	exitFault       = 1
	exitScriptError = 3
)

// AgentCheckResult is one check's result as an agent reports it.
type AgentCheckResult struct {
	ErrorCode string `json:"error_code"`
	Category  string `json:"category"`
	CheckName string `json:"check_name"`
	Severity  string `json:"severity"`
	ExitCode  int    `json:"exit_code"`
	Output    string `json:"output"`
}

// AgentCheckReport is one agent's round of checks.
type AgentCheckReport struct {
	NodeName string             `json:"node_name"`
	Results  []AgentCheckResult `json:"results"`
}

// handleAgent takes a round of an agent's checks. It is the only source that can name a node faulty
// without a rule, so it needs the token; none configured closes it.
func (m *Module) handleAgent(w http.ResponseWriter, r *http.Request) {
	presented := strings.TrimSpace(r.Header.Get(AgentTokenHeader))
	if m.cfg.AgentToken == "" || presented == "" ||
		subtle.ConstantTimeCompare([]byte(presented), []byte(m.cfg.AgentToken)) != 1 {
		klog.Warningf("[alerts] rejected an agent report without a valid token from %s", r.RemoteAddr)
		http.Error(w, "a valid "+AgentTokenHeader+" is required", http.StatusUnauthorized)
		return
	}
	body, ok := m.readBody(w, r)
	if !ok {
		return
	}
	var report AgentCheckReport
	if err := json.Unmarshal(body, &report); err != nil {
		http.Error(w, fmt.Sprintf("parse error: %v", err), http.StatusBadRequest)
		return
	}
	writeResult(w, m.ingestAgentReport(r.Context(), report))
}

// ingestAgentReport turns a round of checks into alerts. A fault fires the check's alert and a script
// error the script-error alert; a pass resolves both. A skip, or an exit code not known, changes
// nothing: the check reached no conclusion, and resolving on it would call a node healthy without
// having looked.
func (m *Module) ingestAgentReport(ctx context.Context, report AgentCheckReport) *intakeResult {
	res := &intakeResult{}
	node := strings.TrimSpace(report.NodeName)
	if node == "" {
		return res
	}
	for _, result := range report.Results {
		if result.ErrorCode = strings.TrimSpace(result.ErrorCode); result.ErrorCode == "" {
			continue
		}
		var events []*Event
		switch result.ExitCode {
		case exitFault:
			events = []*Event{m.agentEvent(node, result, false)}
		case exitScriptError:
			events = []*Event{m.agentEvent(node, result, true)}
		case exitPass:
			for _, scriptError := range []bool{false, true} {
				ev := m.agentEvent(node, result, scriptError)
				ev.Status = amdv1.AlertStateResolved
				events = append(events, ev)
			}
		default:
			continue
		}
		for _, ev := range events {
			changed, err := m.ingest(ctx, ev)
			res.count(SourceAgent, m.metrics, err)
			switch {
			case err != nil:
			case ev.firing():
				res.Fired++
			case changed:
				res.Resolved++
			}
		}
	}
	return res
}

// agentEvent is the alert of a check's result: named after its error code, the identity remediation
// binds to, or the script-error alert, always a warning since the fault it looks for is not
// confirmed.
func (m *Module) agentEvent(node string, result AgentCheckResult, scriptError bool) *Event {
	name, severity, message := AgentCheckAlertPrefix+result.ErrorCode, result.Severity, result.Output
	if scriptError {
		name, severity = AgentScriptErrorAlert, defaultSeverity
		if message == "" {
			message = fmt.Sprintf("check %s could not run on %s", result.CheckName, node)
		}
	} else if message == "" {
		message = fmt.Sprintf("check %s failed on %s", result.CheckName, node)
	}
	return &Event{
		AlertName: name,
		Severity:  severity,
		Status:    amdv1.AlertStateFiring,
		Source:    SourceAgent,
		NodeName:  node,
		Message:   message,
		Labels: map[string]string{
			"alertname": name, "source": SourceAgent, labelNode: node,
			"error_code": result.ErrorCode, "category": result.Category, "check_name": result.CheckName,
		},
		FiredAt: m.now(),
	}
}
