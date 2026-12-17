/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
)

const (
	testNamespace = "primus-safe-dataplane"
	testToken     = "agent-token"
)

func testConfig() Config {
	cfg := DefaultConfig()
	cfg.Namespace = testNamespace
	cfg.AgentToken = testToken
	return cfg
}

// newAMDFake is a clientset whose server-side apply replaces the object: every apply of the module
// carries the whole object. The generated fake cannot apply a kind it has no schema for.
func newAMDFake(objects ...runtime.Object) *amdfake.Clientset {
	amd := amdfake.NewSimpleClientset(objects...) //nolint:staticcheck
	gvr := amdv1.SchemeGroupVersion.WithResource("alerts")
	amd.PrependReactor("patch", "alerts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		if patch.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		obj := &amdv1.Alert{}
		if err := json.Unmarshal(patch.GetPatch(), obj); err != nil {
			return true, nil, err
		}
		obj.Namespace = patch.GetNamespace()
		if _, err := amd.Tracker().Get(gvr, obj.Namespace, obj.Name); apierrors.IsNotFound(err) {
			return true, obj, amd.Tracker().Create(gvr, obj, obj.Namespace)
		}
		return true, obj, amd.Tracker().Update(gvr, obj, obj.Namespace)
	})
	return amd
}

func newTestModule(t *testing.T, cfg Config, db *sql.DB) (*Module, *amdfake.Clientset) {
	t.Helper()
	amd := newAMDFake()
	m, err := New(cfg, db, amd, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.queue.ShutDown)
	return m, amd
}

func post(t *testing.T, h http.Handler, path, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestIntakeRejectsBadRequests(t *testing.T) {
	cfg := testConfig()
	cfg.MaxBodyBytes = 64
	m, _ := newTestModule(t, cfg, nil)
	h := m.Handler()
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api/v1/alerts/webhook", `{"alerts": [`, http.StatusBadRequest},
		{"/api/v2/alerts", `[{"labels": 1}]`, http.StatusBadRequest},
		{"/api/v1/alerts/log", `{"rule_name": `, http.StatusBadRequest},
		{"/api/v1/alerts/webhook", `{"alerts": [` + strings.Repeat(" ", 64) + `]}`, http.StatusRequestEntityTooLarge},
	} {
		if rec := post(t, h, tc.path, tc.body); rec.Code != tc.status {
			t.Errorf("%s %q: status %d, want %d", tc.path, tc.body, rec.Code, tc.status)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	equal(t, rec.Code, http.StatusOK, "healthz")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/alerts/webhook", nil))
	equal(t, rec.Code, http.StatusMethodNotAllowed, "GET on the webhook")
}

// An alert without a name, or a value too long for its column, is counted and not recorded.
func TestIntakeRejectsAlertsThatAreNot(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook",
		`{"alerts": [{"labels": {"severity": "critical"}}, {"labels": {"alertname": "`+strings.Repeat("a", 300)+`"}}]}`)
	equal(t, rec.Code, http.StatusOK, "status")
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":2}`, "body")
	equal(t, testutil.ToFloat64(m.metrics.received.WithLabelValues(SourceMetric, resultRejected)), 2.0, "rejected")

	rec = post(t, m.Handler(), "/api/v1/alerts/log", `[{"severity": "warning"}]`)
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":1}`, "log body")
}

// An alert the store could not record is answered 503, so the sender sends it again.
func TestIntakeAnswers503WhenTheStoreFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin().WillReturnError(errors.New("connection refused"))
	mock.ExpectExec(`UPDATE alert_events SET status = 'resolved'`).WillReturnError(errors.New("connection refused"))
	m, _ := newTestModule(t, testConfig(), db)
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook",
		`{"alerts": [{"status": "firing", "labels": {"alertname": "A", "node": "n1"}}, {"status": "resolved", "labels": {"alertname": "B"}}]}`)
	equal(t, rec.Code, http.StatusServiceUnavailable, "status")
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"failed":2}`, "body")
	equal(t, rec.Header().Get("Connection"), "close", "the 503 closes the connection")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// More than maxAlertsPerRequest alerts in one body are refused with 413 before they are held, on both
// routes that take a list.
func TestIntakeRefusesTooManyAlerts(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	many := "[" + strings.TrimSuffix(strings.Repeat("{},", maxAlertsPerRequest+1), ",") + "]"
	for _, tc := range []struct{ path, body string }{
		{"/api/v2/alerts", many},
		{"/api/v1/alerts/webhook", `{"alerts": ` + many + `}`},
		{"/api/v1/alerts/log", many},
	} {
		if rec := post(t, m.Handler(), tc.path, tc.body); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: status %d", tc.path, rec.Code)
		}
	}
	atLimit := "[" + strings.TrimSuffix(strings.Repeat(`{"labels": {"severity": "x"}},`, 3), ",") + "]"
	rec := post(t, m.Handler(), "/api/v2/alerts", atLimit)
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":3}`, "a short list")
	for _, body := range []string{`null`, `{"alerts": null}`, `{}`} {
		if rec := post(t, m.Handler(), "/api/v1/alerts/webhook", body); rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", body, rec.Code)
		}
	}
	if _, err := decodeArray[LogAlert]([]byte(`{"a": 1}`)); err == nil {
		t.Error("an object decoded as an array")
	}
	if _, err := decodeArray[LogAlert]([]byte(`[{}`)); err == nil {
		t.Error("an unterminated array decoded")
	}
}

// The routes without a credential refuse the names and the source of the agent's alerts and
// dataplane-api's own, which they could otherwise hold the fingerprint of first.
func TestIntakeRefusesAnotherSourcesAlerts(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook", `{"alerts": [
		{"status": "firing", "labels": {"alertname": "agent-check-G1", "node": "n1"}},
		{"status": "firing", "labels": {"alertname": "agent-script-error", "node": "n1"}},
		{"status": "firing", "labels": {"alertname": "DataplaneAlertObjectsOverflow", "source": "dataplane-api"}},
		{"status": "resolved", "labels": {"alertname": "Other", "source": "agent", "node": "n1"}}]}`)
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":4}`, "webhook")
	rec = post(t, m.Handler(), "/api/v1/alerts/log", `[{"rule_name": "agent-check-G1", "node_name": "n1"}, {"rule_name": "DataplaneAlertObjectsOverflow"}]`)
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":2}`, "log")
}

// A startsAt in the future, or before 2000, is taken as now; one in the past is kept.
func TestPrepareTakesAnImpossibleStartAsNow(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	for in, want := range map[time.Time]time.Time{
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC): now,
		now.Add(time.Hour):                           now,
		now.Add(30 * time.Second):                    now.Add(30 * time.Second),
		time.Unix(0, 0):                              now,
		{}:                                           now,
		now.Add(-time.Hour):                          now.Add(-time.Hour),
	} {
		ev := &Event{AlertName: "A", Status: "firing", Source: SourceMetric, NodeName: "n1", FiredAt: in}
		if err := m.prepare(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		equal(t, ev.FiredAt, want, in.String())
	}
}

// The NULs of a pod's labels are dropped before the lookup, whose answer is kept a minute; a request
// its sender abandoned, or a statement the database refused, does not hold the stale alerts back.
func TestPodLookupAndWhatCountsAsAFailedWrite(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`workload_instance_reference`).WithArgs("ns", "train").
		WillReturnRows(sqlmock.NewRows([]string{"uid"}).AddRow("w-1"))
	m, _ := newTestModule(t, testConfig(), db)
	for range 2 {
		ev := &Event{AlertName: "A", Status: "firing", Source: SourceMetric, Labels: map[string]string{"pod": "tr\x00ain", "namespace": "ns"}}
		if err := m.prepare(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		equal(t, ev.WorkloadID, "w-1", "workload")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}

	for err, want := range map[error]bool{
		nil:                      false,
		context.Canceled:         false,
		errOtherSource:           false,
		&pq.Error{Code: "22021"}: false,
		&pq.Error{Code: "08006"}: true,
		&pq.Error{Code: "57P01"}: true,
		context.DeadlineExceeded: true,
		errors.New("dial tcp: connection refused"): true,
	} {
		equal(t, unreachable(err), want, fmt.Sprint(err))
	}
	m.recordingSince = time.Time{}
	m.storeFailed(context.Canceled)
	equal(t, m.mayResolveStale(), true, "after a cancelled request")
	m.storeFailed(errors.New("connection refused"))
	equal(t, m.mayResolveStale(), false, "after an unreachable database")
}

// A report is stored as bounded as its object, its fingerprint taken over all its labels first.
func TestPrepareBoundsWhatIsStored(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	report := func(last string) *Event {
		labels := map[string]string{}
		for i := range maxMapEntries + 10 {
			labels[fmt.Sprintf("l%03d", i)] = strings.Repeat("v", 512)
		}
		labels["zz"] = last
		ev := &Event{AlertName: "A", Status: "firing", Source: SourceMetric, NodeName: "n1", Labels: labels,
			Annotations: map[string]string{"description": strings.Repeat("d", 4<<20)}, Message: strings.Repeat("m", 4<<20)}
		if err := m.prepare(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	a, b := report("1"), report("2")
	equal(t, a.Fingerprint != b.Fingerprint, true, "alerts that differ beyond the bound")
	labelBytes := 0
	for k, v := range a.Labels {
		labelBytes += len(k) + len(v)
	}
	equal(t, []bool{len(a.Labels) <= maxMapEntries, labelBytes <= maxMapBytes}, []bool{true, true}, "labels bounded")
	equal(t, []int{len(a.Annotations["description"]), len(a.Message)}, []int{maxTextBytes, maxTextBytes}, "annotation and message")
}

// A pod reference longer than a Kubernetes name is refused before the lookup and leaves no cache entry;
// expired entries are dropped when an answer is kept a TTL after the last pruning.
func TestPodCacheKeysAreBoundedAndExpire(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	for _, labels := range []map[string]string{
		{"pod_uid": strings.Repeat("u", maxObjectNameLen+1)},
		{"pod": strings.Repeat("p", maxObjectNameLen+1), "namespace": "ns"},
		{"pod": "p", "namespace": strings.Repeat("n", maxObjectNameLen+1)},
	} {
		ev := &Event{AlertName: "A", Status: "firing", Source: SourceMetric, Labels: labels}
		if err := m.prepare(context.Background(), ev); !errors.Is(err, errRejected) {
			t.Errorf("%v: %v", labels, err)
		}
	}
	equal(t, len(m.podCache), 0, "entries after the refused reports")

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	m.cachePodWorkload("old", "w-1")
	now = now.Add(podCacheTTL / 2)
	m.cachePodWorkload("newer", "w-2")
	now = now.Add(podCacheTTL / 2)
	m.cachePodWorkload("new", "w-3")
	_, oldKept := m.podCache["old"]
	_, newerKept := m.podCache["newer"]
	equal(t, []bool{oldKept, newerKept, len(m.podCache) == 2}, []bool{false, true, true}, "after a TTL")
}

// A status other than firing or resolved, in any case, is refused rather than taken for resolved.
func TestIntakeRefusesAStatusThatIsNeither(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook", `{"alerts": [
		{"status": "suppressed", "labels": {"alertname": "A", "node": "n1"}},
		{"status": "pending", "labels": {"alertname": "A", "node": "n1"}},
		{"status": "resolvd", "labels": {"alertname": "A", "node": "n1"}}]}`)
	equal(t, rec.Code, http.StatusOK, "status")
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":0,"rejected":3}`, "body")
}

// A failed lookup of a pod's workload, which is part of the fingerprint, is answered 503 instead of
// recording the alert under another fingerprint, and holds back the stale alerts.
func TestIntakeAnswers503WhenThePodLookupFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`workload_instance_reference`).WillReturnError(errors.New("connection refused"))
	m, _ := newTestModule(t, testConfig(), db)
	m.recordingSince = time.Time{}
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook",
		`{"alerts": [{"status": "firing", "labels": {"alertname": "A", "pod": "p", "namespace": "ns"}}]}`)
	equal(t, rec.Code, http.StatusServiceUnavailable, "status")
	equal(t, m.mayResolveStale(), false, "stale alerts resolvable after a failed lookup")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestAgentNeedsTheToken(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	body := `{"node_name": "n1", "results": []}`
	for _, header := range [][]string{nil, {AgentTokenHeader, "wrong"}, {AgentTokenHeader, " "}} {
		if rec := post(t, m.Handler(), "/api/v1/alerts/agent", body, header...); rec.Code != http.StatusUnauthorized {
			t.Errorf("token %v: status %d", header, rec.Code)
		}
	}
	rec := post(t, m.Handler(), "/api/v1/alerts/agent", body, AgentTokenHeader, testToken)
	equal(t, rec.Code, http.StatusOK, "with the token")

	closed := testConfig()
	closed.AgentToken = ""
	m, _ = newTestModule(t, closed, nil)
	rec = post(t, m.Handler(), "/api/v1/alerts/agent", body, AgentTokenHeader, "")
	equal(t, rec.Code, http.StatusUnauthorized, "no token configured")
}

func TestMetricEvent(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	now := time.Now()
	m.now = func() time.Time { return now }
	base := alertmanagerAlert{
		Labels:      map[string]string{"alertname": "A", "instance": "node-01:9100", "workload_uid": "w-1"},
		Annotations: map[string]string{"summary": "s", "description": "d"},
		StartsAt:    now.Add(-time.Minute),
	}
	ev := m.metricEvent(base)
	equal(t, []string{ev.Status, ev.NodeName, ev.WorkloadID, ev.Message, ev.Source}, []string{"firing", "node-01", "w-1", "s — d", "metric"}, "event")

	ended := base
	ended.EndsAt = now.Add(-time.Second)
	equal(t, m.metricEvent(ended).Status, "resolved", "ended in the past")
	equal(t, m.metricEvent(ended).EndsAt, ended.EndsAt, "the end of a resolved report")
	ending := base
	ending.EndsAt = now.Add(time.Minute)
	equal(t, m.metricEvent(ending).Status, "firing", "ends in the future")
	equal(t, m.metricEvent(ending).EndsAt.IsZero(), true, "the end of a firing report")
	explicit := ended
	explicit.Status = "firing"
	equal(t, m.metricEvent(explicit).Status, "firing", "explicit status")
	labelled := base
	labelled.Labels = map[string]string{"alertname": "A", "node": "n2", "instance": "node-01:9100"}
	equal(t, m.metricEvent(labelled).NodeName, "n2", "node label over instance")
}

func TestLogEvent(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	ev := m.logEvent(LogAlert{RuleName: "OOMKilled", NodeName: "n1", WorkloadID: "w", Namespace: "ns", Pod: "p",
		Labels: map[string]string{"reason": "OOMKilled", "source": "spoofed"}})
	equal(t, ev.Labels, map[string]string{"alertname": "OOMKilled", "source": "log", "node": "n1", "workload": "w",
		"namespace": "ns", "pod": "p", "reason": "OOMKilled"}, "labels")
	equal(t, ev.Status, "firing", "status")
}

// A log rule's alert without a message takes its summary and description; one without a name is
// rejected before the store.
func TestFireLogAlert(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	ev := m.logEvent(LogAlert{RuleName: "r", Annotations: map[string]string{"summary": "s", "description": "d"}})
	equal(t, []any{ev.Message, ev.Annotations}, []any{"s — d", map[string]string{"summary": "s", "description": "d"}}, "event")
	equal(t, m.logEvent(LogAlert{RuleName: "r", Message: "m", Annotations: map[string]string{"summary": "s"}}).Message, "m", "message")
	if err := m.FireLogAlert(context.Background(), LogAlert{}); !errors.Is(err, errRejected) {
		t.Errorf("FireLogAlert without a name: %v", err)
	}
	equal(t, testutil.ToFloat64(m.metrics.received.WithLabelValues(SourceLog, resultRejected)), 1.0, "rejected")
}

func TestAgentEvent(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	r := AgentCheckResult{ErrorCode: "GPU-001", Category: "gpu", CheckName: "xgmi", Severity: "critical"}
	ev := m.agentEvent("n1", r, false)
	equal(t, []string{ev.AlertName, ev.Severity, ev.Message}, []string{"agent-check-GPU-001", "critical", "check xgmi failed on n1"}, "fault")
	ev = m.agentEvent("n1", r, true)
	equal(t, []string{ev.AlertName, ev.Severity, ev.Message}, []string{AgentScriptErrorAlert, "warning", "check xgmi could not run on n1"}, "script error")
	r.Output = "xgmi link 3 down"
	equal(t, m.agentEvent("n1", r, false).Message, "xgmi link 3 down", "output")
}
