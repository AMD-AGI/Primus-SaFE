/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// The message of a stop event, as job-manager writes it before and after it named the actor: the
// fields up to the first ": " outside a value, then the AdminStopped condition's message.
func TestParseStopMessage(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		want          stopMessage
		ok            bool
	}{
		{"no actor, no message", "workload=w-1 stopReason=deleted",
			stopMessage{workload: "w-1", stopReason: "deleted"}, true},
		{"no actor, a message", "workload=w-1 stopReason=manual: the workload is stopped by alice",
			stopMessage{workload: "w-1", stopReason: "manual", message: "the workload is stopped by alice"}, true},
		{"a user", "workload=w-1 stopReason=manual actor=user:alice: the workload is stopped by alice",
			stopMessage{workload: "w-1", stopReason: "manual", actor: "user:alice", message: "the workload is stopped by alice"}, true},
		{"a quoted user", `workload=w-1 stopReason=manual actor="user:Doe, Jane": the workload is deleted by Doe, Jane`,
			stopMessage{workload: "w-1", stopReason: "manual", actor: "user:Doe, Jane", message: "the workload is deleted by Doe, Jane"}, true},
		{"a quoted user without a message", `workload=w-1 stopReason=manual actor="user:Doe, Jane"`,
			stopMessage{workload: "w-1", stopReason: "manual", actor: "user:Doe, Jane"}, true},
		{"a quoted value holding a colon and a space, and an escaped quote", `workload=w-1 stopReason=manual actor="user:a: \"b\"": stopped`,
			stopMessage{workload: "w-1", stopReason: "manual", actor: `user:a: "b"`, message: "stopped"}, true},
		{"a user name ending with a colon", "workload=w-1 stopReason=manual actor=user:bob:: stopped",
			stopMessage{workload: "w-1", stopReason: "manual", actor: "user:bob:", message: "stopped"}, true},
		{"the platform", "workload=w-1 stopReason=timeout actor=platform: ran for more than 24h",
			stopMessage{workload: "w-1", stopReason: "timeout", actor: "platform", message: "ran for more than 24h"}, true},
		{"a message holding colons", "workload=w-1 stopReason=low_utilization: reclaimed: gpu utilization 0% for 2h",
			stopMessage{workload: "w-1", stopReason: "low_utilization", message: "reclaimed: gpu utilization 0% for 2h"}, true},
		{"an unknown key", "workload=w-1 stopReason=ended by=x actor=platform",
			stopMessage{workload: "w-1", stopReason: "ended", actor: "platform"}, true},
		{"no stopReason", "workload=w-1: stopped", stopMessage{workload: "w-1", message: "stopped"}, false},
		{"not a stop event", "Back-off restarting failed container", stopMessage{}, false},
		{"a broken quote", `workload=w-1 stopReason=manual actor="user:x`, stopMessage{workload: "w-1", stopReason: "manual"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseStopMessage(tc.message)
			if got != tc.want || ok != tc.ok {
				t.Errorf("parseStopMessage(%q) = %+v, %v; want %+v, %v", tc.message, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func strPtr(s string) *string { return &s }

// Each stopReason job-manager writes maps to its kind; the actor is the event's, else platform for
// the kinds SaFE decides, else empty.
func TestStopFromEvent(t *testing.T) {
	first := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	ts := strPtr("2026-12-09T07:00:00.000Z")
	for _, tc := range []struct {
		message string
		want    *Stop
	}{
		{"workload=w stopReason=manual actor=user:alice: the workload is stopped by alice",
			&Stop{Kind: StopManual, Actor: "user:alice", Time: ts, Message: "the workload is stopped by alice"}},
		{"workload=w stopReason=manual: the workload is stopped by alice",
			&Stop{Kind: StopManual, Time: ts, Message: "the workload is stopped by alice"}},
		{"workload=w stopReason=timeout: ran too long", &Stop{Kind: StopTimeout, Actor: ActorPlatform, Time: ts, Message: "ran too long"}},
		{"workload=w stopReason=timeout actor=platform", &Stop{Kind: StopTimeout, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=low_utilization", &Stop{Kind: StopLowUtilization, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=owner_cascade actor=platform: the owner stopped", &Stop{Kind: StopOwnerEnded, Actor: ActorPlatform, Time: ts, Message: "the owner stopped"}},
		{"workload=w stopReason=owner_cascade", &Stop{Kind: StopOwnerEnded, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=deleted", &Stop{Kind: StopDeleted, Time: ts}},
		{"workload=w stopReason=ended actor=platform", &Stop{Kind: StopEnded, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=ended", &Stop{Kind: StopEnded, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=unspecified actor=platform", &Stop{Kind: StopUnspecified, Actor: ActorPlatform, Time: ts}},
		{"workload=w stopReason=quota_exceeded", &Stop{Kind: "quota_exceeded", Time: ts}},
		{"workload=w stopReason=quota_exceeded actor=platform", &Stop{Kind: "quota_exceeded", Actor: ActorPlatform, Time: ts}},
		{"probe timed out", nil},
	} {
		if got := stopFromEvent(tc.message, first); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %s, want %s", tc.message, mustJSON(got), mustJSON(tc.want))
		}
	}
}

// Each reason of the DisruptionTarget condition maps to a kind and an actor as in Robust's
// workload-manager; a condition that is not True or has no reason is no stop.
func TestDisruptionStop(t *testing.T) {
	since := time.Date(2026, 12, 9, 6, 30, 0, 0, time.UTC)
	cond := func(status, reason string) *podCondition {
		return &podCondition{Type: "DisruptionTarget", Status: status, Reason: reason, Message: "m", LastTransitionTime: &since}
	}
	ts := strPtr("2026-12-09T06:30:00.000Z")
	for _, tc := range []struct {
		reason, podReason string
		kind, actor       string
	}{
		{"PreemptionByScheduler", "", StopPreempted, ActorScheduler},
		{"PreemptionByKubeScheduler", "", StopPreempted, ActorScheduler},
		{"EvictionByEvictionAPI", "", StopEvicted, ActorEvictionAPI},
		{"DeletionByTaintManager", "", StopTaintEviction, ActorTaintManager},
		{"DeletionByPodGC", "", StopNodeLost, ActorPodGC},
		{"TerminationByKubelet", "Evicted", StopEvicted, ActorKubelet},
		{"TerminationByKubelet", "Terminated", StopNodeShutdown, ActorKubelet},
		{"SomethingNew", "", "SomethingNew", ""},
	} {
		want := &Stop{Kind: tc.kind, Actor: tc.actor, Time: ts, Message: "m"}
		if got := disruptionStop(cond("True", tc.reason), tc.podReason); !reflect.DeepEqual(got, want) {
			t.Errorf("%s (pod reason %q) = %s, want %s", tc.reason, tc.podReason, mustJSON(got), mustJSON(want))
		}
	}
	for _, c := range []*podCondition{nil, cond("False", "PreemptionByScheduler"), cond("True", "")} {
		if got := disruptionStop(c, ""); got != nil {
			t.Errorf("%+v = %s, want none", c, mustJSON(got))
		}
	}
}

// What is recorded of a pod's ending is read from telemetry-gateway's pod_status, and from Robust's
// fail_reason and fail_detail for what pod_status lacks.
func TestDecodePodSignals(t *testing.T) {
	requested := time.Date(2026, 12, 9, 6, 40, 0, 0, time.UTC)
	robustDeleted := time.Date(2026, 12, 9, 6, 50, 0, 0, time.UTC)
	since := time.Date(2026, 12, 9, 6, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                   string
		podStatus              string
		failReason, failDetail string
		want                   podSignals
	}{
		{"nothing", "", "", "", podSignals{}},
		{"deleted while running", `{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Running"}}`, "", "",
			podSignals{deletedBeforeEnd: true, deletedAt: &requested}},
		{"deleted while pending", `{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Pending"}}`, "", "",
			podSignals{deletedBeforeEnd: true, deletedAt: &requested}},
		{"deleted after it succeeded", `{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Succeeded"}}`, "", "",
			podSignals{deletedAt: &requested}},
		{"deleted after it failed", `{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Failed"}}`, "", "",
			podSignals{deletedAt: &requested}},
		{"a reason and a condition", `{"reason":"Evicted","disruption_target":{"type":"DisruptionTarget","status":"True","reason":"TerminationByKubelet","message":"m","last_transition_time":"2026-12-09T06:30:00Z"}}`, "", "",
			podSignals{reason: "Evicted", disruption: &podCondition{Type: "DisruptionTarget", Status: "True", Reason: "TerminationByKubelet", Message: "m", LastTransitionTime: &since}}},
		{"Robust's deletion", "", "Deleted", `{"deleted_at":"2026-12-09T06:50:00Z"}`,
			podSignals{deletedBeforeEnd: true, deletedAt: &robustDeleted}},
		{"Robust's deletion without detail", "", "Deleted", "", podSignals{deletedBeforeEnd: true}},
		{"Robust's disruption", "", "Preempted", `{"pod_reason":"Preempted","disruption":{"reason":"PreemptionByScheduler","message":"m","since":"2026-12-09T06:30:00Z"}}`,
			podSignals{reason: "Preempted", disruption: &podCondition{Type: "DisruptionTarget", Status: "True", Reason: "PreemptionByScheduler", Message: "m", LastTransitionTime: &since}}},
		{"pod_status's deletion wins over Robust's", `{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Succeeded"}}`, "Deleted", `{"deleted_at":"2026-12-09T06:50:00Z"}`,
			podSignals{deletedAt: &requested}},
		{"pod_status's condition wins over Robust's", `{"disruption_target":{"type":"DisruptionTarget","status":"True","reason":"DeletionByPodGC"}}`, "Preempted",
			`{"disruption":{"reason":"PreemptionByScheduler"}}`,
			podSignals{disruption: &podCondition{Type: "DisruptionTarget", Status: "True", Reason: "DeletionByPodGC"}}},
		{"unreadable JSON", `{"deletion":`, "", `not json`, podSignals{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodePodSignals([]byte(tc.podStatus), tc.failReason, tc.failDetail); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The stop event wins over the DisruptionTarget condition, which wins over the pod's reason
// Evicted or DeadlineExceeded, which wins over a deletion before the end; with none of them there
// is no stop.
func TestInstanceStopPrecedence(t *testing.T) {
	since := time.Date(2026, 12, 9, 6, 30, 0, 0, time.UTC)
	deleted := time.Date(2026, 12, 9, 6, 40, 0, 0, time.UTC)
	end := time.Date(2026, 12, 9, 6, 45, 0, 0, time.UTC)
	event := &Stop{Kind: StopManual, Actor: "user:alice", Time: strPtr("2026-12-09T06:20:00.000Z")}
	preempted := &podCondition{Type: "DisruptionTarget", Status: "True", Reason: "PreemptionByScheduler", Message: "m", LastTransitionTime: &since}
	all := podSignals{reason: "Evicted", disruption: preempted, deletedBeforeEnd: true, deletedAt: &deleted}

	if got := instanceStop(event, all, &end); got != event {
		t.Errorf("with an event = %s", mustJSON(got))
	}
	want := &Stop{Kind: StopPreempted, Actor: ActorScheduler, Time: strPtr("2026-12-09T06:30:00.000Z"), Message: "m"}
	if got := instanceStop(nil, all, &end); !reflect.DeepEqual(got, want) {
		t.Errorf("with a condition = %s", mustJSON(got))
	}
	noCondition := all
	noCondition.disruption = nil
	want = &Stop{Kind: StopEvicted, Actor: ActorKubelet, Time: strPtr("2026-12-09T06:45:00.000Z")}
	if got := instanceStop(nil, noCondition, &end); !reflect.DeepEqual(got, want) {
		t.Errorf("with the reason Evicted = %s", mustJSON(got))
	}
	deadline := podSignals{reason: "DeadlineExceeded", message: "Pod was active on the node longer than the specified deadline",
		deletedBeforeEnd: true, deletedAt: &deleted}
	want = &Stop{Kind: StopTimeout, Actor: ActorKubelet, Time: strPtr("2026-12-09T06:45:00.000Z"),
		Message: "Pod was active on the node longer than the specified deadline"}
	if got := instanceStop(nil, deadline, &end); !reflect.DeepEqual(got, want) {
		t.Errorf("with the reason DeadlineExceeded = %s", mustJSON(got))
	}
	deletion := podSignals{reason: "UnexpectedAdmissionError", deletedBeforeEnd: true, deletedAt: &deleted}
	want = &Stop{Kind: StopDeleted, Time: strPtr("2026-12-09T06:40:00.000Z")}
	if got := instanceStop(nil, deletion, &end); !reflect.DeepEqual(got, want) {
		t.Errorf("with a deletion = %s", mustJSON(got))
	}
	if got := instanceStop(nil, podSignals{deletedBeforeEnd: true}, nil); !reflect.DeepEqual(got, &Stop{Kind: StopDeleted}) {
		t.Errorf("with a deletion at no known time = %s", mustJSON(got))
	}
	if got := instanceStop(nil, podSignals{reason: "UnexpectedAdmissionError", deletedAt: &deleted}, &end); got != nil {
		t.Errorf("deleted after it ended = %s, want none", mustJSON(got))
	}
	// A condition that is not True is passed over.
	notTrue := podSignals{disruption: &podCondition{Status: "False", Reason: "PreemptionByScheduler"}, deletedBeforeEnd: true, deletedAt: &deleted}
	if got := instanceStop(nil, notTrue, nil); got == nil || got.Kind != StopDeleted {
		t.Errorf("with a condition that is not True = %s", mustJSON(got))
	}
}

// Every instance of a workload gets its stop: its stop event, else its condition, else its
// deletion, else null; and the stop events are read for the listed pods only.
func TestWorkloadInstanceStops(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
	expectSchema(mock, allSchema)
	preempted := []byte(`{"disruption_target":{"type":"DisruptionTarget","status":"True","reason":"PreemptionByScheduler","message":"preempted","last_transition_time":"2026-12-09T06:30:00Z"},` +
		`"deletion":{"requested_at":"2026-12-09T06:30:00Z","phase":"Running"}}`)
	mock.ExpectQuery(`FROM workload_instance_reference r`).WithArgs("k-1", MaxInstances+1).WillReturnRows(sqlmock.NewRows(instanceColumnNames).
		AddRow("p-event", "w-0", "ns", "", "", "COMPLETED", "", nil, t0, nil, t0.Add(time.Hour), nil, nil, preempted, "", "").
		AddRow("p-cond", "w-1", "ns", "", "", "FAILED", "", nil, t0, nil, t0.Add(time.Hour), nil, nil, preempted, "", "").
		AddRow("p-del", "w-2", "ns", "", "", "COMPLETED", "", nil, t0, nil, t0.Add(time.Hour), nil, nil,
			[]byte(`{"deletion":{"requested_at":"2026-12-09T06:50:00Z","phase":"Running"}}`), "", "").
		AddRow("p-robust", "w-3", "ns", "", "", "CANCELLED", "", nil, t0, nil, t0.Add(time.Hour), nil, nil, nil,
			"Deleted", `{"deleted_at":"2026-12-09T06:55:00Z"}`).
		AddRow("p-done", "w-4", "ns", "", "", "COMPLETED", "", 0, t0, nil, t0.Add(time.Hour), nil, nil,
			[]byte(`{"deletion":{"requested_at":"2026-12-09T07:10:00Z","phase":"Succeeded"}}`), "", ""))
	mock.ExpectQuery(`^SELECT DISTINCT ON \(pod_uid\)`).WithArgs(pgArray("p-event", "p-cond", "p-del", "p-robust", "p-done"), pgArray(stopEventReasons...)).
		WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "message", "first_timestamp"}).
			AddRow("p-event", `workload=w stopReason=manual actor="user:Doe, Jane": the workload is stopped by Doe, Jane`, t0.Add(20*time.Minute)))
	expectNoImagePulls(mock, "p-event", "p-cond", "p-del", "p-robust", "p-done")

	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1/instances", CallerDebugAgent, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	stops := map[string]any{}
	for _, it := range decode(t, rec)["items"].([]any) {
		item := it.(map[string]any)
		stop, ok := item["stop"]
		if !ok {
			t.Errorf("%s has no stop field", item["pod_uid"])
		}
		stops[item["pod_uid"].(string)] = stop
	}
	jsonEqual(t, mustJSON(stops), map[string]any{
		"p-event":  map[string]any{"kind": "manual", "actor": "user:Doe, Jane", "time": "2026-12-09T06:20:00.000Z", "message": "the workload is stopped by Doe, Jane"},
		"p-cond":   map[string]any{"kind": "preempted", "actor": "scheduler", "time": "2026-12-09T06:30:00.000Z", "message": "preempted"},
		"p-del":    map[string]any{"kind": "deleted", "actor": "", "time": "2026-12-09T06:50:00.000Z", "message": ""},
		"p-robust": map[string]any{"kind": "deleted", "actor": "", "time": "2026-12-09T06:55:00.000Z", "message": ""},
		"p-done":   nil,
	})
}

// Without container_event the instances' stops come from their own record, and no event is read.
func TestWorkloadInstanceStopsWithoutContainerEvent(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
	expectSchema(mock, storeSchema{containers: true, podStatus: true, failDetail: true})
	mock.ExpectQuery(`FROM workload_instance_reference r`).WillReturnRows(sqlmock.NewRows(instanceColumnNames).
		AddRow("p-1", "w-0", "ns", "", "", "COMPLETED", "", nil, t0, nil, nil, nil, nil,
			[]byte(`{"deletion":{"requested_at":"2026-12-09T06:50:00Z","phase":"Running"}}`), "", ""))
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1/instances", CallerDebugAgent, "")
	item := decode(t, rec)["items"].([]any)[0].(map[string]any)
	jsonEqual(t, mustJSON(item["stop"]), map[string]any{"kind": "deleted", "actor": "", "time": "2026-12-09T06:50:00.000Z", "message": ""})

	// Nor are stop events read for the workload's stop; the pods' deadlines are.
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
	expectSchema(mock, storeSchema{containers: true, podStatus: true, failDetail: true})
	expectWorkloadDeadlines(mock, []string{"k-1"})
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	if stop, ok := body["stop"]; !ok || stop != nil {
		t.Errorf("stop = %v (present %v), want null", stop, ok)
	}
}

// A workload with no stop event whose pod the kubelet ended at its own activeDeadlineSeconds was stopped by timeout,
// at the first such pod's end; a stop event wins, and no deadline is read for a workload it stopped.
func TestWorkloadStopFromTheKubeletsDeadline(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 12, 3, 9, 51, 0, time.UTC)
	resolve := func() {
		mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
	}
	resolve()
	expectSchema(mock, allSchema)
	mock.ExpectQuery(`^SELECT DISTINCT ON \(r\.workload_uid\) r\.workload_uid, COALESCE\(ce\.message`).
		WillReturnRows(sqlmock.NewRows([]string{"workload_uid", "message", "first_timestamp"}))
	expectWorkloadDeadlines(mock, []string{"k-1"},
		[]any{"k-1", t0.Add(10 * time.Minute), "Pod was active on the node longer than the specified deadline"})
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-12T03:19:51.000Z",
		"message": "Pod was active on the node longer than the specified deadline"})

	resolve()
	expectWorkloadStops(mock, []string{"k-1"}, []any{"k-1", "workload=w stopReason=timeout actor=platform", t0.Add(9 * time.Minute)})
	body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "platform", "time": "2026-12-12T03:18:51.000Z", "message": ""})

	resolve()
	mock.ExpectQuery(`^SELECT DISTINCT ON \(r\.workload_uid\) r\.workload_uid, COALESCE\(ce\.message`).
		WillReturnRows(sqlmock.NewRows([]string{"workload_uid", "message", "first_timestamp"}))
	mock.ExpectQuery(workloadDeadlinesPattern).WillReturnRows(
		sqlmock.NewRows(workloadDeadlineColumns).AddRow("k-1", nil, []byte(`{"reason":"DeadlineExceeded"}`), "", ""))
	body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "kubelet", "time": nil, "message": ""})

	// Before the cutover the reason is Robust's fail_detail's, as for the instances; a pod_status with
	// another reason wins over it, and the first pod that reads DeadlineExceeded gives the time.
	resolve()
	mock.ExpectQuery(`^SELECT DISTINCT ON \(r\.workload_uid\) r\.workload_uid, COALESCE\(ce\.message`).
		WillReturnRows(sqlmock.NewRows([]string{"workload_uid", "message", "first_timestamp"}))
	mock.ExpectQuery(workloadDeadlinesPattern).WillReturnRows(sqlmock.NewRows(workloadDeadlineColumns).
		AddRow("k-1", t0.Add(5*time.Minute), []byte(`{"reason":"Error"}`), "", `{"pod_reason":"DeadlineExceeded"}`).
		AddRow("k-1", t0.Add(7*time.Minute), nil, "", `{"pod_reason":"DeadlineExceeded"}`).
		AddRow("k-1", t0.Add(8*time.Minute), nil, "", `{"pod_reason":"DeadlineExceeded"}`))
	body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-12T03:16:51.000Z", "message": ""})

	// A store that fails the query answers 503, as for the stop events.
	resolve()
	mock.ExpectQuery(`^SELECT DISTINCT ON \(r\.workload_uid\) r\.workload_uid, COALESCE\(ce\.message`).
		WillReturnRows(sqlmock.NewRows([]string{"workload_uid", "message", "first_timestamp"}))
	mock.ExpectQuery(workloadDeadlinesPattern).WillReturnError(errors.New("connection refused"))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""),
		http.StatusServiceUnavailable, CodeStoreUnavailable, "postgres")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// The query of the workloads' deadlines reads the columns the database has, and narrows by each.
func TestWorkloadDeadlinesQueryReadsTheColumnsThereAre(t *testing.T) {
	for _, c := range []struct {
		name         string
		schema       storeSchema
		want, refuse []string
	}{
		{"both", storeSchema{podStatus: true, failDetail: true},
			[]string{"wi.pod_status, COALESCE(wi.fail_reason, ''), COALESCE(wi.fail_detail, '')", "wi.pod_status->>'reason' = 'DeadlineExceeded' OR wi.fail_detail LIKE '%DeadlineExceeded%'"}, nil},
		{"pod_status only", storeSchema{podStatus: true},
			[]string{"wi.pod_status, COALESCE(NULL::text, ''), COALESCE(NULL::text, '')", "AND (wi.pod_status->>'reason' = 'DeadlineExceeded')"}, []string{"fail_detail"}},
		{"Robust's columns only", storeSchema{failDetail: true},
			[]string{"NULL::jsonb, COALESCE(wi.fail_reason, ''), COALESCE(wi.fail_detail, '')", "AND (wi.fail_detail LIKE '%DeadlineExceeded%')"}, []string{"pod_status"}},
	} {
		q := workloadDeadlinesQuery(c.schema)
		for _, w := range c.want {
			if !strings.Contains(q, w) {
				t.Errorf("%s: query lacks %q:\n%s", c.name, w, q)
			}
		}
		for _, r := range c.refuse {
			if strings.Contains(q, r) {
				t.Errorf("%s: query reads %s:\n%s", c.name, r, q)
			}
		}
	}
}

// The workload's stop is the earliest user or SaFE stop event of its pods, from the query; one
// that does not read as a stop event, or is the clean-up after the workload ended, is none.
func TestWorkloadStop(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	resolve := func() {
		mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
	}
	resolve()
	expectSchema(mock, allSchema)
	expectWorkloadStops(mock, []string{"k-1"}, []any{"k-1", "workload=w stopReason=low_utilization actor=platform: idle for 2h", t0.Add(time.Hour)})
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "low_utilization", "actor": "platform", "time": "2026-12-09T07:00:00.000Z", "message": "idle for 2h"})

	for _, message := range []string{"workload=w stopReason=ended actor=platform", "workload=w"} {
		resolve()
		expectWorkloadStops(mock, []string{"k-1"}, []any{"k-1", message, t0})
		body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1", CallerDebugAgent, ""))
		if stop, ok := body["stop"]; !ok || stop != nil {
			t.Errorf("%q: stop = %v (present %v), want null", message, stop, ok)
		}
	}
}
