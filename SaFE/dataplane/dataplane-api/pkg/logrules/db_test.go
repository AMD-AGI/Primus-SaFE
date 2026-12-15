/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
)

// containerEventDDL is container-event-exporter's table, which the robust migrations do not create.
const containerEventDDL = `
CREATE TABLE IF NOT EXISTS container_event (
    id              BIGSERIAL PRIMARY KEY,
    namespace       VARCHAR(256) NOT NULL,
    pod_name        VARCHAR(256) NOT NULL,
    pod_uid         VARCHAR(128),
    container_name  VARCHAR(256),
    event_type      VARCHAR(32) NOT NULL,
    reason          VARCHAR(128),
    message         TEXT,
    first_timestamp TIMESTAMPTZ NOT NULL,
    last_timestamp  TIMESTAMPTZ NOT NULL,
    count           INT DEFAULT 1,
    source_host     VARCHAR(256),
    source_component VARCHAR(128),
    involved_uid    VARCHAR(128),
    involved_kind   VARCHAR(64),
    involved_name   VARCHAR(256),
    created_at      TIMESTAMPTZ DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_container_event_last_ts ON container_event (last_timestamp);`

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db := dbtest.Open(t)
	if _, err := db.Exec(containerEventDDL); err != nil {
		t.Fatal(err)
	}
	return db
}

func event(t *testing.T, db *sql.DB, ns, pod, uid, kind, name, reason, message string, at time.Time) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO container_event (namespace, pod_name, pod_uid, event_type, reason, message,
		first_timestamp, last_timestamp, involved_kind, involved_name) VALUES ($1, $2, $3, 'Warning', $4, $5, $6, $6, $7, $8)`,
		ns, pod, uid, reason, message, at, kind, name); err != nil {
		t.Fatal(err)
	}
}

// An event rule counts the matching events of its window per pod; a contains rule matches the
// substring in any case, a regex rule in Go.
func TestEventRules(t *testing.T) {
	db := openDB(t)
	now := time.Now()
	event(t, db, "team-a", "p-0", "u-0", "Pod", "p-0", "OOMKilled", "container killed", now.Add(-time.Minute))
	event(t, db, "team-a", "p-0", "u-0", "Pod", "p-0", "oomkilled", "again", now.Add(-2*time.Minute))
	event(t, db, "team-a", "p-1", "u-1", "Pod", "p-1", "OOMKilled", "once", now.Add(-time.Minute))
	event(t, db, "team-a", "p-2", "u-2", "Pod", "p-2", "OOMKilled", "too old", now.Add(-time.Hour))
	event(t, db, "", "", "", "Node", "node-01", "NodeNotReady", "Node node-01 status is now: NodeNotReady", now.Add(-time.Minute))
	event(t, db, "team-a", "p-3", "u-3", "Pod", "p-3", "BackOff", "disk 100% full", now.Add(-time.Minute))
	event(t, db, "team-a", "p-4", "u-4", "Pod", "p-4", "BackOff", "disk 1000 full", now.Add(-time.Minute))

	m, _, rec := newTestModule(t, testConfig(), db, rulesConfigMap("1", map[string]string{
		"oom":     rendered("oom", func(r *amdv1.RenderedLogRule) { r.Threshold = 2 }),
		"oom-any": rendered("oom-any", nil),
		"notready": rendered("notready", func(r *amdv1.RenderedLogRule) {
			r.PatternType, r.Pattern, r.TargetField = amdv1.LogPatternRegex, `^Node \S+ status`, "message"
		}),
		"full": rendered("full", func(r *amdv1.RenderedLogRule) { r.Pattern, r.TargetField = "100%", "message" }),
	}))
	m.reload(context.Background())
	m.evaluate(context.Background())
	got := map[string]map[string]alerts.LogAlert{}
	for _, a := range rec.take() {
		if got[a.RuleName] == nil {
			got[a.RuleName] = map[string]alerts.LogAlert{}
		}
		got[a.RuleName][a.Labels["pod"]+a.Labels["involved_name"]] = a
	}
	keys := func(m map[string]alerts.LogAlert) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	equal(t, keys(got["oom"]), []string{"p-0"}, "oom at threshold 2")
	equal(t, keys(got["oom-any"]), []string{"p-0", "p-1"}, "oom at threshold 1")
	equal(t, keys(got["notready"]), []string{"node-01"}, "node not ready")
	equal(t, keys(got["full"]), []string{"p-3"}, "contains with %")
	oom := got["oom"]["p-0"]
	equal(t, oom.Labels, map[string]string{"namespace": "team-a", "pod": "p-0", "pod_uid": "u-0"}, "labels")
	equal(t, oom.Message, "Log rule oom matched 2 times in 5m0s (threshold 2)", "message")
	equal(t, got["notready"]["node-01"].NodeName, "node-01", "node of a node event")
}

// Two replicas each count part of the lines; the rule sums them over its window.
func TestContainerRulesSumEveryReplica(t *testing.T) {
	db := openDB(t)
	cm := rulesConfigMap("1", map[string]string{"nccl": containerRule("nccl", "nccl error", 3)})
	a, _, rec := newTestModule(t, testConfig(), db, cm)
	b, _, _ := newTestModule(t, testConfig(), db, cm)
	for _, m := range []*Module{a, b} {
		m.reload(context.Background())
	}
	post := func(m *Module, body string) {
		w := httptest.NewRecorder()
		m.HandleLines(w, linesRequest(body))
	}
	post(a, `{"logs": [{"workload_uid": "w-1", "node_name": "n1", "message": "NCCL error 1"}, {"workload_uid": "w-1", "node_name": "n1", "message": "NCCL error 2"}]}`)
	post(b, `{"logs": [{"workload_uid": "w-1", "node_name": "n1", "message": "NCCL error 3"}, {"workload_uid": "w-2", "node_name": "n2", "message": "NCCL error"}]}`)
	a.flush(context.Background())
	a.evaluate(context.Background())
	equal(t, len(rec.take()), 0, "alerts before the second replica flushed")
	b.flush(context.Background())
	a.evaluate(context.Background())
	got := rec.take()
	if len(got) != 1 {
		t.Fatalf("alerts %+v", got)
	}
	equal(t, []any{got[0].WorkloadID, got[0].NodeName, got[0].Labels}, []any{"w-1", "n1", map[string]string{"workload": "w-1", "node": "n1"}}, "alert")
	equal(t, got[0].Message, "Log rule nccl matched 3 times in 5m0s (threshold 3): NCCL error 3", "message")

	// Counts out of the window are not counted, and those older than a day and an hour are deleted.
	if _, err := db.Exec(`UPDATE log_rule_matches SET bucket = bucket - INTERVAL '26 hours'`); err != nil {
		t.Fatal(err)
	}
	a.retentionRan = time.Time{}
	a.evaluate(context.Background())
	equal(t, len(rec.take()), 0, "alerts after the window")
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM log_rule_matches`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	equal(t, n, 0, "counts after retention")
}

// The alerts of a rule go into alert_events through the alerts module: one row while the condition
// holds, across evaluations and across a restart of the module.
func TestAlertsAreRecordedOnceAcrossRestarts(t *testing.T) {
	db := openDB(t)
	cfg := alerts.DefaultConfig()
	cfg.Namespace = testNamespace
	intake, err := alerts.New(cfg, db, amdfake.NewSimpleClientset(), prometheus.NewRegistry()) //nolint:staticcheck
	if err != nil {
		t.Fatal(err)
	}
	event(t, db, "team-a", "p-0", "u-0", "Pod", "p-0", "OOMKilled", "killed", time.Now().Add(-time.Minute))
	cm := rulesConfigMap("1", map[string]string{"oom": rendered("oom", func(r *amdv1.RenderedLogRule) {
		r.Annotations = map[string]string{"summary": "{{ $labels.pod }} was OOMKilled {{ $value }} times"}
	})})
	for range 2 {
		m, _, _ := newTestModule(t, testConfig(), db, cm)
		m.report = intake
		m.reload(context.Background())
		m.evaluate(context.Background())
		m.evaluate(context.Background())
	}
	var rows int
	var source, message string
	if err := db.QueryRow(`SELECT COUNT(*), MAX(source), MAX(message) FROM alert_events WHERE alert_name = 'oom' AND status = 'firing'`).
		Scan(&rows, &source, &message); err != nil {
		t.Fatal(err)
	}
	equal(t, []any{rows, source, message}, []any{1, "log", "p-0 was OOMKilled 1 times"}, "alert_events")
}

// A report that fails is counted; the next evaluation reports again.
func TestFailedReportsAreCounted(t *testing.T) {
	db := openDB(t)
	event(t, db, "team-a", "p-0", "u-0", "Pod", "p-0", "OOMKilled", "killed", time.Now().Add(-time.Minute))
	m, _, rec := newTestModule(t, testConfig(), db, rulesConfigMap("1", map[string]string{"oom": rendered("oom", nil)}))
	rec.err = sql.ErrConnDone
	m.reload(context.Background())
	m.evaluate(context.Background())
	if n := len(rec.take()); n != 1 {
		t.Fatalf("%d reports", n)
	}
	equal(t, testutil.ToFloat64(m.metrics.reports.WithLabelValues("error")), 1.0, "failed reports")
}
