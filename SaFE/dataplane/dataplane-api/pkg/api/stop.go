/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Stop says what stopped an instance or a workload. Kind is one of the Stop* kinds, or a stop
// reason SaFE added since, as SaFE wrote it. Actor is who stopped it: user:<name>, platform,
// scheduler, kubelet, eviction-api, taint-manager or pod-gc; empty when it is not known. Time is
// when it was stopped, null when it is not known: a stop event's first_timestamp (job-manager's
// clock), or the time of the Pod's condition or deletion (the control plane's). Message is the
// message that came with the stop: the AdminStopped condition's for a SaFE stop, the
// DisruptionTarget condition's for the control plane's, the Pod's status.message for the end at its
// own activeDeadlineSeconds.
//
// Where it comes from, first match wins:
//
//  1. the newest stop event job-manager wrote on the pod before deleting it (container_event);
//  2. the pod's DisruptionTarget condition, or its status.reason Evicted without one, or its
//     status.reason DeadlineExceeded: the kubelet ended it at the pod's own activeDeadlineSeconds,
//     so its kind is timeout and its actor kubelet;
//  3. deleted: the pod's deletion was requested before it ended, and nothing above says why.
//
// An instance none of them applies to was not stopped, and its stop is null.
type Stop struct {
	Kind    string  `json:"kind"`
	Actor   string  `json:"actor"`
	Time    *string `json:"time"`
	Message string  `json:"message"`
}

// Kinds of stop. The first six come from job-manager's stop events, the others from the Pod's
// DisruptionTarget condition.
const (
	StopManual         = "manual"
	StopTimeout        = "timeout"
	StopLowUtilization = "low_utilization"
	StopOwnerEnded     = "owner_ended"
	// StopDeleted is a workload or a pod deleted before it ended, without a reason.
	StopDeleted = "deleted"
	// StopEnded is the platform's clean-up of the pods left after the workload ended.
	StopEnded = "ended"
	// StopUnspecified is a stop SaFE decided without saying why.
	StopUnspecified   = "unspecified"
	StopPreempted     = "preempted"
	StopEvicted       = "evicted"
	StopTaintEviction = "taint_eviction"
	StopNodeLost      = "node_lost"
	// StopNodeShutdown is the kubelet's termination of a pod for its node's shutdown.
	StopNodeShutdown = "node_shutdown"
)

// Actors of a stop.
const (
	ActorPlatform     = "platform"
	ActorScheduler    = "scheduler"
	ActorKubelet      = "kubelet"
	ActorEvictionAPI  = "eviction-api"
	ActorTaintManager = "taint-manager"
	ActorPodGC        = "pod-gc"
	// ActorUserPrefix prefixes the user's name in the actor of a manual stop.
	ActorUserPrefix = "user:"
)

// stopKinds maps the stopReason of job-manager's stop events (job-manager's StopReason, and the
// deleted and ended it infers) to a kind. A stopReason not listed is its own kind.
var stopKinds = map[string]string{
	"manual":          StopManual,
	"timeout":         StopTimeout,
	"low_utilization": StopLowUtilization,
	"owner_cascade":   StopOwnerEnded,
	"deleted":         StopDeleted,
	"ended":           StopEnded,
	"unspecified":     StopUnspecified,
}

// platformKinds are the kinds SaFE decides: their actor is platform when the event names none, as
// the events job-manager wrote before it named the actor do.
var platformKinds = map[string]bool{
	StopTimeout: true, StopLowUtilization: true, StopOwnerEnded: true, StopEnded: true, StopUnspecified: true,
}

// Reasons of the events job-manager writes on each pod of a workload it removes, by stop reason:
// LowUtilizationReclaimed (low_utilization), TimedOut (timeout), StoppedByUser (manual),
// OwnerEnded (owner_cascade), WorkloadDeleted (deleted), WorkloadEnded (ended), and
// WorkloadStopped for any other. Their message is
//
//	workload=<id> stopReason=<reason>[ actor=<actor>][: <message of the AdminStopped condition>]
const (
	eventWorkloadEnded = "WorkloadEnded"
	// stopMessagePattern is what every stop event's message matches, in LIKE's syntax.
	stopMessagePattern = "workload=% stopReason=%"
)

var stopEventReasons = []string{
	"LowUtilizationReclaimed", "TimedOut", "StoppedByUser", "OwnerEnded", "WorkloadDeleted", eventWorkloadEnded, "WorkloadStopped",
}

// workloadStopEventReasons are the stop events that stop a workload: all but the clean-up after
// it ended on its own.
var workloadStopEventReasons = func() []string {
	var out []string
	for _, r := range stopEventReasons {
		if r != eventWorkloadEnded {
			out = append(out, r)
		}
	}
	return out
}()

// stopMessage is a stop event's message, read.
type stopMessage struct {
	workload   string
	stopReason string
	actor      string
	// message is the AdminStopped condition's message, after the first ": " that follows the fields.
	message string
}

// parseStopMessage reads a stop event's message: space separated key=value fields up to the first
// ": " that is not inside a value, then the condition's message. A value is a Go quoted string
// when it holds a space, a quote or a character that is not printable (actor="user:Doe, Jane").
// Unknown keys are skipped. It fails without workload and stopReason.
func parseStopMessage(s string) (stopMessage, bool) {
	var m stopMessage
	i := 0
	for i < len(s) {
		if strings.HasPrefix(s[i:], ": ") {
			m.message = s[i+2:]
			break
		}
		if s[i] == ' ' {
			i++
			continue
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq <= 0 || strings.ContainsAny(s[i:i+eq], " :") {
			break
		}
		key := s[i : i+eq]
		i += eq + 1
		var value string
		if i < len(s) && s[i] == '"' {
			quoted, err := strconv.QuotedPrefix(s[i:])
			if err != nil {
				break
			}
			value, _ = strconv.Unquote(quoted)
			i += len(quoted)
		} else {
			j := i
			for j < len(s) && s[j] != ' ' && !strings.HasPrefix(s[j:], ": ") {
				j++
			}
			value = s[i:j]
			i = j
		}
		switch key {
		case "workload":
			m.workload = value
		case "stopReason":
			m.stopReason = value
		case "actor":
			m.actor = value
		}
	}
	return m, m.workload != "" && m.stopReason != ""
}

// stopFromEvent is the stop a stop event tells, nil when its message is not one.
func stopFromEvent(message string, first time.Time) *Stop {
	m, ok := parseStopMessage(message)
	if !ok {
		return nil
	}
	kind, known := stopKinds[m.stopReason]
	if !known {
		kind = m.stopReason
	}
	actor := m.actor
	if actor == "" && platformKinds[kind] {
		actor = ActorPlatform
	}
	return &Stop{Kind: kind, Actor: actor, Time: formatTimePtr(&first), Message: m.message}
}

// podSignals is what is recorded of a pod's own ending: telemetry-gateway's pod_status, else what
// Robust's workload-manager kept in fail_reason and fail_detail before the cluster's cutover.
type podSignals struct {
	reason     string
	message    string
	disruption *podCondition
	// deletedBeforeEnd says the pod's deletion was requested before it ended, at deletedAt.
	deletedBeforeEnd bool
	deletedAt        *time.Time
}

type podCondition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason"`
	Message            string     `json:"message"`
	LastTransitionTime *time.Time `json:"last_transition_time"`
}

// storedPodStatus is workload_instances.pod_status as telemetry-gateway's Pod informer writes it.
type storedPodStatus struct {
	Reason           string        `json:"reason"`
	Message          string        `json:"message"`
	DisruptionTarget *podCondition `json:"disruption_target"`
	Deletion         *struct {
		RequestedAt *time.Time `json:"requested_at"`
		Phase       string     `json:"phase"`
	} `json:"deletion"`
}

// robustFailDetail is the part of Robust's workload_instances.fail_detail a stop is read from.
// Robust keeps the DisruptionTarget condition only while its status is True.
type robustFailDetail struct {
	PodReason  string `json:"pod_reason"`
	Disruption *struct {
		Reason  string     `json:"reason"`
		Message string     `json:"message"`
		Since   *time.Time `json:"since"`
	} `json:"disruption"`
	DeletedAt *time.Time `json:"deleted_at"`
}

// robustFailReasonDeleted is Robust's fail_reason of a pod deleted before it ended on its own.
const robustFailReasonDeleted = "Deleted"

// podReasonDeadlineExceeded is the status.reason of a pod the kubelet ended at its own
// activeDeadlineSeconds.
const podReasonDeadlineExceeded = "DeadlineExceeded"

// decodePodSignals reads pod_status, and Robust's fail_reason and fail_detail for what it lacks.
// What cannot be read is left out.
func decodePodSignals(podStatus []byte, failReason, failDetail string) podSignals {
	var s podSignals
	var ps storedPodStatus
	deletionRecorded := false
	if len(podStatus) > 0 && json.Unmarshal(podStatus, &ps) == nil {
		s.reason, s.message = ps.Reason, ps.Message
		s.disruption = ps.DisruptionTarget
		if d := ps.Deletion; d != nil && d.RequestedAt != nil {
			deletionRecorded = true
			s.deletedBeforeEnd = d.Phase != "Succeeded" && d.Phase != "Failed"
			s.deletedAt = d.RequestedAt
		}
	}
	var fd robustFailDetail
	if failDetail != "" && json.Unmarshal([]byte(failDetail), &fd) == nil {
		if s.reason == "" {
			s.reason = fd.PodReason
		}
		if s.disruption == nil && fd.Disruption != nil {
			s.disruption = &podCondition{Type: "DisruptionTarget", Status: "True", Reason: fd.Disruption.Reason,
				Message: fd.Disruption.Message, LastTransitionTime: fd.Disruption.Since}
		}
	}
	if !deletionRecorded && failReason == robustFailReasonDeleted {
		s.deletedBeforeEnd, s.deletedAt = true, fd.DeletedAt
	}
	return s
}

// disruptionStop maps a DisruptionTarget condition as Robust's workload-manager does
// (k8s_pod_outcome.go): the kind and actor of each reason the control plane sets, kubelet's
// termination as an eviction when the pod's reason is Evicted and as a node shutdown otherwise, and
// any other reason as itself with no actor. A condition that is not True, or has no reason, is
// none.
func disruptionStop(c *podCondition, podReason string) *Stop {
	if c == nil || c.Status != "True" || c.Reason == "" {
		return nil
	}
	var kind, actor string
	switch c.Reason {
	case "PreemptionByScheduler", "PreemptionByKubeScheduler":
		kind, actor = StopPreempted, ActorScheduler
	case "EvictionByEvictionAPI":
		kind, actor = StopEvicted, ActorEvictionAPI
	case "DeletionByTaintManager":
		kind, actor = StopTaintEviction, ActorTaintManager
	case "DeletionByPodGC":
		kind, actor = StopNodeLost, ActorPodGC
	case "TerminationByKubelet":
		kind, actor = StopNodeShutdown, ActorKubelet
		if podReason == "Evicted" {
			kind = StopEvicted
		}
	default:
		kind = c.Reason
	}
	return &Stop{Kind: kind, Actor: actor, Time: formatTimePtr(c.LastTransitionTime), Message: c.Message}
}

// instanceStop is an instance's stop: its stop event, else its DisruptionTarget condition, else its
// status.reason Evicted (a kubelet eviction on a node that sets no condition; at the instance's
// end) or DeadlineExceeded, else deleted when its deletion was requested before it ended; nil when
// none applies.
func instanceStop(event *Stop, s podSignals, end *time.Time) *Stop {
	if event != nil {
		return event
	}
	if stop := disruptionStop(s.disruption, s.reason); stop != nil {
		return stop
	}
	switch s.reason {
	case "Evicted":
		return &Stop{Kind: StopEvicted, Actor: ActorKubelet, Time: formatTimePtr(end)}
	case podReasonDeadlineExceeded:
		return &Stop{Kind: StopTimeout, Actor: ActorKubelet, Time: formatTimePtr(end), Message: s.message}
	}
	if s.deletedBeforeEnd {
		return &Stop{Kind: StopDeleted, Time: formatTimePtr(s.deletedAt)}
	}
	return nil
}

// instanceStopEventsQuery finds the newest stop event of each pod, on the (pod_uid, last_timestamp)
// index; stop events are written once, so first_timestamp is last_timestamp.
const instanceStopEventsQuery = `SELECT DISTINCT ON (pod_uid) pod_uid, COALESCE(message, ''), first_timestamp
FROM container_event
WHERE pod_uid = ANY($1) AND reason = ANY($2) AND message LIKE '` + stopMessagePattern + `'
ORDER BY pod_uid, first_timestamp DESC, id DESC`

// instanceStopEvents returns the stop of each pod that has a stop event, by pod uid.
func instanceStopEvents(ctx context.Context, db *sql.DB, pods []string) (map[string]*Stop, error) {
	out := map[string]*Stop{}
	if len(pods) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, instanceStopEventsQuery, pq.Array(pods), pq.Array(stopEventReasons))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			pod, message string
			first        time.Time
		)
		if err := rows.Scan(&pod, &message, &first); err != nil {
			return nil, err
		}
		if stop := stopFromEvent(message, first); stop != nil {
			out[pod] = stop
		}
	}
	return out, rows.Err()
}

// workloadStopsQuery finds the earliest stop event, but for the clean-up after a workload ended,
// among the pods of each workload.
const workloadStopsQuery = `SELECT DISTINCT ON (r.workload_uid) r.workload_uid, COALESCE(ce.message, ''), ce.first_timestamp
FROM workload_instance_reference r
JOIN container_event ce ON ce.pod_uid = r.instance_id
WHERE r.infra_type = 'kubernetes' AND r.workload_uid = ANY($1) AND ce.reason = ANY($2) AND ce.message LIKE '` + stopMessagePattern + `'
ORDER BY r.workload_uid, ce.first_timestamp ASC, ce.id ASC`

// workloadDeadlinesQuery lists, among the pods of each workload, those whose record may say they
// ended at their activeDeadlineSeconds, in pod_status or in Robust's fail_detail, earliest end first.
// fail_detail is text and not always JSON, so it is only narrowed here; decodePodSignals reads both,
// as for the instances. A column the database lacks reads NULL.
func workloadDeadlinesQuery(s storeSchema) string {
	podStatus, failReason, failDetail := "NULL::jsonb", "NULL::text", "NULL::text"
	var may []string
	if s.podStatus {
		podStatus = "wi.pod_status"
		may = append(may, `wi.pod_status->>'reason' = '`+podReasonDeadlineExceeded+`'`)
	}
	if s.failDetail {
		failReason, failDetail = "wi.fail_reason", "wi.fail_detail"
		may = append(may, `wi.fail_detail LIKE '%`+podReasonDeadlineExceeded+`%'`)
	}
	return `SELECT r.workload_uid, wi.end_time, ` + podStatus + `, COALESCE(` + failReason + `, ''), COALESCE(` + failDetail + `, '')
FROM workload_instance_reference r
JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
WHERE r.infra_type = 'kubernetes' AND r.workload_uid = ANY($1) AND (` + strings.Join(may, " OR ") + `)
ORDER BY r.workload_uid, wi.end_time ASC NULLS LAST`
}

// fillWorkloadStops sets the stop of each workload from its pods' stop events: the earliest one a
// user or SaFE stopped it with, the pods' own disruptions and deletions aside. A workload without
// one whose pod the kubelet ended at the pod's own activeDeadlineSeconds was stopped by timeout,
// with the kubelet as actor, when the first such pod ended; the pod's reason is read from pod_status,
// else Robust's fail_detail, as an instance's is. A workload whose pods have neither keeps a null
// stop. SaFE's apiserver fills a null stop from the Workload's own record (its stop reason
// annotation or AdminStopped condition), pending the approval of SaFE's owners; so here null reads
// as unknown, not as not stopped.
func (a *API) fillWorkloadStops(ctx context.Context, db *sql.DB, items []Workload) error {
	if len(items) == 0 {
		return nil
	}
	schema, err := a.storeSchema(ctx, db)
	if err != nil {
		return err
	}
	uids := make([]string, len(items))
	for i := range items {
		uids[i] = items[i].UID
	}
	stops := map[string]*Stop{}
	if schema.containerEvent {
		if err := scanWorkloadStops(ctx, db, uids, stops); err != nil {
			return err
		}
	}
	if schema.podStatus || schema.failDetail {
		if err := scanWorkloadDeadlines(ctx, db, schema, uids, stops); err != nil {
			return err
		}
	}
	for i := range items {
		items[i].Stop = stops[items[i].UID]
	}
	return nil
}

func scanWorkloadStops(ctx context.Context, db *sql.DB, uids []string, stops map[string]*Stop) error {
	rows, err := db.QueryContext(ctx, workloadStopsQuery, pq.Array(uids), pq.Array(workloadStopEventReasons))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			uid, message string
			first        time.Time
		)
		if err := rows.Scan(&uid, &message, &first); err != nil {
			return err
		}
		if stop := stopFromEvent(message, first); stop != nil && stop.Kind != StopEnded {
			stops[uid] = stop
		}
	}
	return rows.Err()
}

// scanWorkloadDeadlines sets the timeout of the workloads in uids that have no stop yet.
func scanWorkloadDeadlines(ctx context.Context, db *sql.DB, schema storeSchema, uids []string, stops map[string]*Stop) error {
	var rest []string
	for _, uid := range uids {
		if stops[uid] == nil {
			rest = append(rest, uid)
		}
	}
	if len(rest) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, workloadDeadlinesQuery(schema), pq.Array(rest))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			uid, failReason, failDetail string
			end                         sql.NullTime
			podStatus                   []byte
		)
		if err := rows.Scan(&uid, &end, &podStatus, &failReason, &failDetail); err != nil {
			return err
		}
		if stops[uid] != nil {
			continue
		}
		sig := decodePodSignals(podStatus, failReason, failDetail)
		if sig.reason != podReasonDeadlineExceeded {
			continue
		}
		var at *time.Time
		if end.Valid {
			at = &end.Time
		}
		stops[uid] = &Stop{Kind: StopTimeout, Actor: ActorKubelet, Time: formatTimePtr(at), Message: sig.message}
	}
	return rows.Err()
}
