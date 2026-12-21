/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// contractDir holds one request and response sample per exchange. SaFE's dataplaneclient decodes
// the same files in its own tests, so a change here that the client does not follow fails there.
const contractDir = "../../testdata/contract"

type contractSample struct {
	Description string `json:"description"`
	Request     struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Query  string          `json:"query"`
		Caller string          `json:"caller"`
		Body   json.RawMessage `json:"body"`
	} `json:"request"`
	Response struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"response"`
}

// contractFixture builds the API that answers a sample: its stores hold what the response says.
type contractFixture func(t *testing.T, s *contractSample) http.Handler

var contractFixtures = map[string]contractFixture{
	"workloads_list":            workloadsListFixture,
	"workload_get":              workloadGetFixture,
	"workload_instances":        workloadInstancesFixture,
	"training_metrics":          trainingMetricsFixture,
	"training_points":           trainingPointsFixture,
	"events_list":               eventsListFixture,
	"events_workload":           eventsWorkloadFixture,
	"alerts_list":               alertsListFixture,
	"alert_get":                 alertGetFixture,
	"alerts_latest":             alertsLatestFixture,
	"logs_search":               logsSearchFixture,
	"retention":                 retentionFixture,
	"prometheus_query":          prometheusFixture,
	"gpu_hourly_stats_workload": hourlyWorkloadFixture,
	"gpu_hourly_stats_node":     hourlyNodeFixture,
	"gpu_overview":              overviewFixture,
	"error_store_unavailable":   storeUnavailableFixture,
	"error_invalid_argument":    func(t *testing.T, _ *contractSample) http.Handler { return newTestAPI(t, testConfig(), Stores{}) },
	"error_overloaded":          overloadedFixture,
}

func TestContractSamples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(contractDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no samples in %s: %v", contractDir, err)
	}
	seen := map[string]bool{}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var s contractSample
			if err := json.Unmarshal(data, &s); err != nil {
				t.Fatalf("decode sample: %v", err)
			}
			fixture := contractFixtures[name]
			if fixture == nil {
				t.Fatalf("no fixture for sample %s", name)
			}
			handler := fixture(t, &s)

			target := s.Request.Path
			if s.Request.Query != "" {
				target += "?" + s.Request.Query
			}
			var body io.Reader
			if len(s.Request.Body) > 0 {
				body = bytes.NewReader(s.Request.Body)
			}
			req := httptest.NewRequest(s.Request.Method, target, body)
			if s.Request.Caller != "" {
				req.Header.Set(CallerHeader, s.Request.Caller)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != s.Response.Status {
				t.Errorf("status = %d, want %d; body %s", rec.Code, s.Response.Status, rec.Body.String())
			}
			for k, v := range s.Response.Headers {
				if got := rec.Header().Get(k); got != v {
					t.Errorf("header %s = %q, want %q", k, got, v)
				}
			}
			var got, want any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("response %q is not JSON: %v", rec.Body.String(), err)
			}
			_ = json.Unmarshal(s.Response.Body, &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("response does not match the sample\n got  %s\n want %s", rec.Body.String(), compact(s.Response.Body))
			}
		})
	}
	for name := range contractFixtures {
		if !seen[name] {
			t.Errorf("fixture %s has no sample", name)
		}
	}
}

func compact(b []byte) string {
	var buf bytes.Buffer
	_ = json.Compact(&buf, b)
	return buf.String()
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// sampleObject stores no phase; "Running" is what its pods give (derivedLateral).
var (
	sampleObject = workloadRow{id: "train-x7k2p", safeUID: "5b8e2a10-3c4d-4e5f-8a9b-0c1d2e3f4a5b", uid: "c41b7e2a-58d3-4f0a-9b6e-3a2d1f0e9c84",
		name: "train-x7k2p", namespace: "team-a", workspace: "team-a", kind: "PyTorchJob", user: "alice", phase: "Running",
		created: at("2026-12-09T06:00:00Z")}
	samplePushed = workloadRow{id: "train-x7k2p", safeUID: "5b8e2a10-3c4d-4e5f-8a9b-0c1d2e3f4a5b", uid: "5b8e2a10-3c4d-4e5f-8a9b-0c1d2e3f4a5b",
		name: "train-x7k2p", namespace: "team-a", workspace: "team-a", kind: "Workload", user: "alice", phase: "Running", gpus: 16, origin: originSaFE,
		created: at("2026-12-09T05:59:30Z")}
)

var sampleNotebook = workloadRow{uid: "9f2d6c31-7a4b-4c8e-b1d0-5e6f7a8b9c0d", name: "notebook", namespace: "team-a", kind: "Deployment",
	user: "bob", phase: "Succeeded", created: at("2026-12-08T09:00:00.123456Z"), finished: at("2026-12-08T11:30:00Z"), deleted: at("2026-12-08T11:30:00Z")}

// sampleStopped is a SaFE workload its user stopped.
var sampleStopped = workloadRow{id: "eval-q4m8n", safeUID: "7d3f9b21-4e5a-4b6c-8d7e-9f0a1b2c3d4e", uid: "e2a4c6d8-1357-4a9b-8cde-f02468ace135",
	name: "eval-q4m8n", namespace: "team-a", workspace: "team-a", kind: "PyTorchJob", user: "carol", phase: "Stopped",
	created: at("2026-12-08T20:00:00Z"), finished: at("2026-12-08T21:05:12Z")}

// sampleUpdated are the updated_at times of the samples; a row not listed was updated when created.
var sampleUpdated = map[string]time.Time{
	sampleObject.uid:   at("2026-12-09T06:01:00Z"),
	sampleNotebook.uid: at("2026-12-08T12:00:00Z"),
	sampleStopped.uid:  at("2026-12-08T21:05:12Z"),
}

// expectWorkloadStops expects the stop events of the workloads uids, answered with rows of
// (workload uid, message, first_timestamp).
func expectWorkloadStops(mock sqlmock.Sqlmock, uids []string, rows ...[]any) {
	r := sqlmock.NewRows([]string{"workload_uid", "message", "first_timestamp"})
	for _, row := range rows {
		values := make([]driver.Value, len(row))
		for i, v := range row {
			values[i] = v
		}
		r.AddRow(values...)
	}
	mock.ExpectQuery(`^SELECT DISTINCT ON \(r\.workload_uid\)`).WithArgs(pgArray(uids...), pgArray(workloadStopEventReasons...)).WillReturnRows(r)
	stopped := map[string]bool{}
	for _, row := range rows {
		if stop := stopFromEvent(row[1].(string), time.Time{}); stop != nil && stop.Kind != StopEnded {
			stopped[row[0].(string)] = true
		}
	}
	var rest []string
	for _, uid := range uids {
		if !stopped[uid] {
			rest = append(rest, uid)
		}
	}
	if len(rest) > 0 {
		expectWorkloadDeadlines(mock, rest)
	}
}

// expectWorkloadDeadlines expects the query of the workloads' pods that may have ended at their
// activeDeadlineSeconds; each row is workload_uid, end_time, message, for a pod_status with the
// reason DeadlineExceeded.
func expectWorkloadDeadlines(mock sqlmock.Sqlmock, uids []string, rows ...[]any) {
	r := sqlmock.NewRows(workloadDeadlineColumns)
	for _, row := range rows {
		status, _ := json.Marshal(map[string]any{"reason": podReasonDeadlineExceeded, "message": row[2]})
		r.AddRow(row[0], row[1], status, "", "")
	}
	mock.ExpectQuery(workloadDeadlinesPattern).WithArgs(pgArray(uids...)).WillReturnRows(r)
}

var workloadDeadlineColumns = []string{"workload_uid", "end_time", "pod_status", "fail_reason", "fail_detail"}

const workloadDeadlinesPattern = `^SELECT r\.workload_uid, wi\.end_time`

// pgArray is how lib/pq sends a text array.
func pgArray(s ...string) string { return `{"` + strings.Join(s, `","`) + `"}` }

func sampleRows(items ...workloadRow) *sqlmock.Rows {
	r := sqlmock.NewRows(workloadColumnNames)
	for _, w := range items {
		u, ok := sampleUpdated[w.uid]
		if !ok {
			u = w.created
		}
		r.AddRow(w.id, w.safeUID, w.uid, w.name, w.namespace, w.workspace, w.kind, w.user, "kubernetes", w.phase, w.gpus, "",
			w.origin, w.created, u, w.finished, w.deleted)
	}
	return r
}

func workloadsListFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`^SELECT COUNT\(\*\) FROM workload w WHERE w\.namespace = \$1$`).WithArgs("team-a").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(5))
	third := workloadRow{uid: "1c2d3e4f-0000-4a5b-8c9d-0e1f2a3b4c5d", name: "older", namespace: "team-a", created: at("2026-12-08T08:00:00Z")}
	mock.ExpectQuery(`LIMIT 4\) w`).WithArgs("team-a").WillReturnRows(sampleRows(sampleObject, sampleStopped, sampleNotebook, third))
	expectSchema(mock, storeSchema{true, true, true, true})
	expectWorkloadStops(mock, []string{sampleObject.uid, sampleStopped.uid, sampleNotebook.uid},
		[]any{sampleStopped.uid, "workload=eval-q4m8n stopReason=manual actor=user:carol: the workload is stopped by carol", at("2026-12-08T21:05:10Z")})
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func expectResolve(mock sqlmock.Sqlmock, key string) {
	mock.ExpectQuery(`FROM workload w WHERE w\.uid = \$1 OR`).WithArgs(key).WillReturnRows(sampleRows(samplePushed, sampleObject))
}

// expectTrainingRoot expects the root of sampleObject, the row SaFE pushed, so its training points
// are read under its uid and its SaFE uid (sampleTrainingUIDs).
func expectTrainingRoot(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`^SELECT COALESCE\(NULLIF\(root_uid, ''\), uid\) FROM workload WHERE uid = \$1$`).WithArgs(sampleObject.uid).
		WillReturnRows(sqlmock.NewRows([]string{"root"}).AddRow(sampleObject.safeUID))
}

var sampleTrainingUIDs = pgArray(sampleObject.uid, sampleObject.safeUID)

func trainingMetricsFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleTrainingUIDs).WillReturnRows(
		sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
			AddRow("log", 120, 1, 120, at("2026-12-09T06:05:00Z"), at("2026-12-09T07:15:00Z")).
			AddRow("tensorflow", 12, 10, 120, at("2026-12-09T06:10:00Z"), at("2026-12-09T07:15:00Z")))
	mock.ExpectQuery(`^SELECT DISTINCT tp\.data_source, e\.key`).WithArgs(sampleTrainingUIDs, MaxTrainingMetricNames+1).WillReturnRows(
		sqlmock.NewRows([]string{"data_source", "key"}).
			AddRow("log", "iteration_time_ms").AddRow("log", "lm_loss").AddRow("log", "tflops").
			AddRow("tensorflow", "learning/loss").AddRow("tensorflow", "perf/step_time_seconds"))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

// trainingPointColumns are the columns of a training points query.
var trainingPointColumns = []string{"id", "data_source", "serial", "iteration", "node_name", "created_at", "performance"}

func trainingPointsFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`WHERE workload_id = u\.uid AND lower\(data_source\) = lower\(\$2\) ORDER BY iteration, id LIMIT \$3\) t`).
		WithArgs(sampleTrainingUIDs, "log", 3).WillReturnRows(sqlmock.NewRows(trainingPointColumns).
		AddRow(41, "log", 0, 1, "node-01", at("2026-12-09T06:05:00Z"), []byte(`{"lm_loss":2.41,"tflops":301.5,"iteration_time_ms":1210,"file":"x"}`)).
		AddRow(42, "log", 0, 2, "node-01", at("2026-12-09T06:05:36Z"), []byte(`{"lm_loss":2.37,"tflops":302,"iteration_time_ms":1195}`)).
		AddRow(43, "log", 0, 3, "node-01", at("2026-12-09T06:06:12Z"), []byte(`{"lm_loss":2.33}`)))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func workloadGetFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	expectSchema(mock, storeSchema{true, true, true, true})
	expectWorkloadStops(mock, []string{sampleObject.uid})
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func workloadInstancesFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	pods := []string{"0a1b2c3d-1111-4a2b-8c3d-4e5f6a7b8c9d", "0a1b2c3d-2222-4a2b-8c3d-4e5f6a7b8c9d", "0a1b2c3d-3333-4a2b-8c3d-4e5f6a7b8c9d"}
	expectResolve(mock, "train-x7k2p")
	expectSchema(mock, storeSchema{true, true, true, true})
	mock.ExpectQuery(`FROM workload_instance_reference r`).WithArgs(sampleObject.uid, MaxInstances+1).WillReturnRows(
		sqlmock.NewRows(instanceColumnNames).
			AddRow(pods[0], "train-x7k2p-master-0", "team-a", "node-01", "198.51.100.11", "RUNNING",
				"registry.example/train:1.0", nil, at("2026-12-09T06:00:05Z"), at("2026-12-09T06:00:40Z"), nil, at("2026-12-09T07:19:30Z"),
				[]byte(`[{"name":"pytorch","image":"registry.example/train:1.0","current":{"state":"running","started_at":"2026-12-09T06:00:40Z"}}]`),
				[]byte(`{"scheduled":{"reason":"Scheduled","time":"2026-12-09T06:00:06Z"},"role":"master","replica_index":0,`+
					`"first_running_at":"2026-12-09T06:00:40Z","waiting":[{"reason":"ContainerCreating","since":"2026-12-09T06:00:07Z"}]}`), "", "").
			AddRow(pods[1], "train-x7k2p-worker-0", "team-a", "node-02", "198.51.100.12", "FAILED",
				"registry.example/train:1.0", 137, at("2026-12-09T06:00:05Z"), at("2026-12-09T06:00:42Z"), at("2026-12-09T07:02:13Z"),
				at("2026-12-09T07:02:14Z"),
				[]byte(`[{"name":"pytorch","image":"registry.example/train:1.0","restart_count":1,`+
					`"current":{"state":"terminated","reason":"OOMKilled","exit_code":137,"started_at":"2026-12-09T06:41:05Z","finished_at":"2026-12-09T07:02:13Z"},`+
					`"last_termination":{"exit_code":1,"reason":"Error","started_at":"2026-12-09T06:00:42Z","finished_at":"2026-12-09T06:40:58Z"}}]`),
				[]byte(`{"scheduled":{"reason":"Scheduled","time":"2026-12-09T06:00:06Z"},"role":"worker","replica_index":0,"waiting":[`+
					`{"reason":"ErrImagePull","message":"rpc error: code = Unknown desc = failed to pull image","since":"2026-12-09T06:00:09Z"},`+
					`{"reason":"ImagePullBackOff","message":"Back-off pulling image \"registry.example/train:1.0\"","since":"2026-12-09T06:00:20Z"}]}`), "", "").
			AddRow(pods[2], "train-x7k2p-worker-1", "team-a", "node-03", "198.51.100.13", "FAILED",
				"registry.example/train:1.0", 143, at("2026-12-09T06:00:05Z"), at("2026-12-09T06:00:41Z"), at("2026-12-09T06:30:31Z"),
				at("2026-12-09T06:30:32Z"),
				[]byte(`[{"name":"pytorch","image":"registry.example/train:1.0",`+
					`"current":{"state":"terminated","reason":"Error","exit_code":143,"started_at":"2026-12-09T06:00:41Z","finished_at":"2026-12-09T06:30:31Z"}}]`),
				[]byte(`{"disruption_target":{"type":"DisruptionTarget","status":"True","reason":"PreemptionByScheduler",`+
					`"message":"default-scheduler: preempting to accommodate a higher priority pod","last_transition_time":"2026-12-09T06:30:00Z"},`+
					`"deletion":{"requested_at":"2026-12-09T06:30:00Z","phase":"Running"},`+
					`"scheduled":{"reason":"Scheduled","time":"2026-12-09T06:00:06Z"},"role":"worker","replica_index":1,"first_running_at":"2026-12-09T06:00:41Z"}`),
				"", ""))
	mock.ExpectQuery(`^SELECT DISTINCT ON \(pod_uid\)`).WithArgs(pgArray(pods...), pgArray(stopEventReasons...)).
		WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "message", "first_timestamp"}))
	mock.ExpectQuery(imagePullsPattern).WithArgs(pgArray(pods...), sqlmock.AnyArg()).WillReturnRows(
		sqlmock.NewRows([]string{"pod_uid", "pulling", "pulled"}).
			AddRow(pods[0], at("2026-12-09T06:00:08Z"), at("2026-12-09T06:00:38Z")).
			AddRow(pods[1], at("2026-12-09T06:00:08Z"), at("2026-12-09T06:00:41Z")).
			AddRow(pods[2], nil, at("2026-12-09T06:00:39Z")))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func eventsListFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	pod, uid := "train-x7k2p-worker-0", "0a1b2c3d-2222-4a2b-8c3d-4e5f6a7b8c9d"
	mock.ExpectQuery(`WHERE namespace = \$1 AND pod_name = \$2 AND first_timestamp <= \$3 AND last_timestamp >= \$4 ORDER BY last_timestamp DESC, id DESC LIMIT 51$`).
		WithArgs("team-a", pod, at("2026-12-09T08:00:00Z"), at("2026-12-09T00:00:00Z")).
		WillReturnRows(sqlmock.NewRows(eventColumnNames).
			AddRow(9, "7e6d5c4b-aaaa-4b3c-9d2e-1f0a9b8c7d6e", "team-a", pod, uid, "pytorch", "Pod", pod, uid, "Warning", "BackOff",
				"Back-off restarting failed container pytorch in pod "+pod, at("2026-12-09T07:02:20Z"), at("2026-12-09T07:15:02Z"), 12, "kubelet", "node-02").
			AddRow(3, "7e6d5c4b-bbbb-4b3c-9d2e-1f0a9b8c7d6e", "team-a", pod, uid, "", "Pod", pod, uid, "Normal", "Scheduled",
				"Successfully assigned team-a/"+pod+" to node-02", at("2026-12-09T06:00:05Z"), at("2026-12-09T06:00:05Z"), 1, "default-scheduler", ""))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func eventsWorkloadFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	pod, uid := "train-x7k2p-worker-0", "0a1b2c3d-2222-4a2b-8c3d-4e5f6a7b8c9d"
	expectResolve(mock, "train-x7k2p")
	array := pgArray
	mock.ExpectQuery(`^WITH RECURSIVE own`).WithArgs(array(sampleObject.uid, sampleObject.safeUID), sampleObject.safeUID, sampleObject.id, MaxEventObjects+1).
		WillReturnRows(sqlmock.NewRows([]string{"uid", "kind", "name", "namespace"}).
			AddRow(samplePushed.uid, "Workload", "train-x7k2p", "team-a").
			AddRow(sampleObject.uid, "PyTorchJob", "train-x7k2p", "team-a"))
	mock.ExpectQuery(`FROM workload_instance_reference r`).WithArgs(array(samplePushed.uid, sampleObject.uid), MaxEventPods+1).
		WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow(uid).AddRow("0a1b2c3d-1111-4a2b-8c3d-4e5f6a7b8c9d"))
	mock.ExpectQuery(`FROM container_event WHERE \(pod_uid = ANY\(\$1\) OR \(involved_kind, involved_name, namespace\) IN \(\(\$2, \$3, \$4\), \(\$5, \$6, \$7\)\)\) AND last_timestamp >= \$8 ORDER BY last_timestamp DESC, id DESC LIMIT 101$`).
		WithArgs(array(uid, "0a1b2c3d-1111-4a2b-8c3d-4e5f6a7b8c9d"), "Workload", "train-x7k2p", "team-a", "PyTorchJob", "train-x7k2p", "team-a",
			at("2026-12-09T00:00:00Z")).
		WillReturnRows(sqlmock.NewRows(eventColumnNames).
			AddRow(9, "7e6d5c4b-aaaa-4b3c-9d2e-1f0a9b8c7d6e", "team-a", pod, uid, "pytorch", "Pod", pod, uid, "Warning", "BackOff",
				"Back-off restarting failed container pytorch in pod "+pod, at("2026-12-09T07:02:20Z"), at("2026-12-09T07:15:02Z"), 12, "kubelet", "node-02").
			AddRow(2, "7e6d5c4b-cccc-4b3c-9d2e-1f0a9b8c7d6e", "team-a", pod, "", "", "PyTorchJob", "train-x7k2p", sampleObject.uid, "Normal",
				"SuccessfulCreatePod", "Created pod: "+pod, at("2026-12-09T06:00:04Z"), at("2026-12-09T06:00:04Z"), 1, "pytorchjob-controller", ""))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func logsSearchFixture(t *testing.T, s *contractSample) http.Handler {
	var resp struct {
		Result json.RawMessage `json:"result"`
	}
	var req struct {
		Body json.RawMessage `json:"body"`
	}
	_ = json.Unmarshal(s.Response.Body, &resp)
	_ = json.Unmarshal(s.Request.Body, &req)
	os := fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/dmesg-2026.12.08,dmesg-2026.12.09/_search" || canonicalJSON(got) != canonicalJSON(req.Body) {
			http.Error(w, `{"error":"unexpected search `+r.URL.Path+`"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write(resp.Result)
	})
	return newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch(os)})
}

const sampleDialError = "dial tcp 192.0.2.10:5432: connect: connection refused"

func retentionFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`container_event`).WillReturnError(errors.New(sampleDialError))
	mock.ExpectQuery(`FROM workload`).WillReturnError(errors.New(sampleDialError))
	os := newOpenSearch(fakeStore(t, retentionStore(map[string][]string{
		"node-":           {"node-2026.12.09", "node-2026.11.10"},
		"dmesg-":          {"dmesg-2026.11.10", "dmesg-2026.11.11"},
		"process-events-": {"process-events-2026.11.26"},
	}, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, processNodesAnswer) })))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg, OpenSearch: os})
}

func prometheusFixture(t *testing.T, s *contractSample) http.Handler {
	vm := fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" || r.URL.RawQuery != s.Request.Query {
			http.Error(w, "unexpected "+r.URL.String(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.Response.Body)
	})
	return newTestAPI(t, testConfig(), Stores{VM: newVM(vm)})
}

func storeUnavailableFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`FROM container_event`).WillReturnError(errors.New(sampleDialError))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

// overloadedFixture is an API serving as many requests as it takes.
func overloadedFixture(t *testing.T, _ *contractSample) http.Handler {
	a := newTestAPI(t, testConfig(), Stores{})
	for range cap(a.inFlight) {
		a.inFlight <- struct{}{}
	}
	return a
}

func TestContractSamplesAreCanonical(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(contractDir, "*.json"))
	for _, f := range files {
		data, _ := os.ReadFile(f)
		var s contractSample
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if s.Response.Status == 0 || len(s.Response.Body) == 0 || s.Description == "" {
			t.Errorf("%s: needs a description, a status and a body", f)
		}
		if c := s.Request.Caller; c != "" && !knownCallers[c] {
			t.Errorf("%s: caller %q is not a known caller", f, c)
		}
	}
}
