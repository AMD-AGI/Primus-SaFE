/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
)

const testNamespace = "primus-safe-dataplane"

// recorder is a Reporter that keeps what it is given.
type recorder struct {
	mu     sync.Mutex
	alerts []alerts.LogAlert
	err    error
}

func (r *recorder) FireLogAlert(_ context.Context, a alerts.LogAlert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, a)
	return r.err
}

func (r *recorder) take() []alerts.LogAlert {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.alerts
	r.alerts = nil
	return out
}

func testConfig() Config {
	cfg := DefaultConfig()
	cfg.Namespace = testNamespace
	return cfg
}

func rulesConfigMap(version string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: amdv1.LogRulesConfigMap, Namespace: testNamespace,
		ResourceVersion: version}, Data: data}
}

func newTestModule(t *testing.T, cfg Config, db *sql.DB, objects ...runtime.Object) (*Module, *kubefake.Clientset, *recorder) {
	t.Helper()
	kube := kubefake.NewClientset(objects...)
	rec := &recorder{}
	m, err := New(cfg, db, kube, rec, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	return m, kube, rec
}

func containerRule(name, pattern string, threshold int32) string {
	return rendered(name, func(r *amdv1.RenderedLogRule) {
		r.Source, r.TargetField, r.Pattern, r.Threshold = amdv1.LogRuleContainer, "", pattern, threshold
	})
}

func TestReload(t *testing.T) {
	m, kube, _ := newTestModule(t, testConfig(), nil)
	ctx := context.Background()
	m.reload(ctx)
	equal(t, m.rules.Load().version, absentVersion, "without the ConfigMap")

	cm := rulesConfigMap("1", map[string]string{"oom": rendered("oom", nil), "nccl": containerRule("nccl", "NCCL", 1), "bad": "{"})
	if _, err := kube.CoreV1().ConfigMaps(testNamespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m.reload(ctx)
	s := m.rules.Load()
	equal(t, []int{len(s.events), len(s.lines), len(s.invalid)}, []int{1, 1, 1}, "rules")
	equal(t, testutil.ToFloat64(m.metrics.invalidRules), 1.0, "invalid rules")
	equal(t, testutil.ToFloat64(m.metrics.rules.WithLabelValues("container")), 1.0, "container rules")

	// The same version is not read again; a failed read keeps the rules.
	m.reload(ctx)
	equal(t, m.rules.Load() == s, true, "rules after reading the same version")
	kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	m.reload(ctx)
	equal(t, m.rules.Load() == s, true, "rules after a failed read")
	equal(t, testutil.ToFloat64(m.metrics.reloadErrors), 1.0, "reload errors")
}

func linesRequest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, LinesPath, strings.NewReader(body))
}

func TestHandleLines(t *testing.T) {
	cfg := testConfig()
	cfg.MaxGroups = 2
	m, _, _ := newTestModule(t, cfg, nil,
		rulesConfigMap("1", map[string]string{"nccl": containerRule("nccl", "nccl error", 1), "oom": containerRule("oom", "out of memory", 1)}))
	m.reload(context.Background())

	rec := httptest.NewRecorder()
	m.HandleLines(rec, linesRequest(`{"logs": [
		{"workload_uid": "w-1", "node_name": "n1", "message": "rank 0: NCCL ERROR"},
		{"workload_uid": "w-1", "node_name": "n1", "message": "rank 1: NCCL error, CUDA out of memory"},
		{"namespace": "kube-system", "pod_name": "p", "container_name": "c", "message": "nccl error"},
		{"workload_uid": "w-2", "node_name": "n2", "message": "nccl error"},
		{"workload_uid": "w-1", "message": "fine"}]}`))
	equal(t, rec.Code, http.StatusOK, "status")
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":5,"rules":2}`, "body")
	equal(t, len(m.pending), 2, "groups")
	ids := map[string]string{}
	for _, r := range m.rules.Load().lines {
		ids[r.name] = r.id
	}
	g := m.pending[pendingKey{rule: ids["nccl"], group: groupKey(map[string]string{"workload": "w-1", "node": "n1"})}]
	if g == nil || g.count != 2 || g.message != "rank 1: NCCL error, CUDA out of memory" {
		t.Fatalf("w-1 on n1: %+v", g)
	}
	equal(t, testutil.ToFloat64(m.metrics.droppedGroups), 2.0, "dropped lines")
	equal(t, testutil.ToFloat64(m.metrics.matches.WithLabelValues("nccl")), 4.0, "nccl matches")

	// A NUL is dropped, and only the end of a long line is kept with the count.
	m.pending = map[pendingKey]*pendingGroup{}
	rec = httptest.NewRecorder()
	m.HandleLines(rec, linesRequest(`{"logs": [{"workload_uid": "w\u0000-1", "node_name": "n1", "message": "`+strings.Repeat("x", 2*maxLastLine)+` nccl error\u0000"}]}`))
	equal(t, rec.Code, http.StatusOK, "status of a line with a NUL")
	g = m.pending[pendingKey{rule: ids["nccl"], group: groupKey(map[string]string{"workload": "w-1", "node": "n1"})}]
	if g == nil || strings.ContainsRune(g.message, 0) || len(g.message) != maxLastLine {
		t.Fatalf("a long line with a NUL: %+v", g)
	}

	many := `{"logs": [` + strings.TrimSuffix(strings.Repeat(`{"message": "x"},`, maxLinesPerRequest+1), ",") + `]}`
	for body, status := range map[string]int{`{"logs": [`: http.StatusBadRequest, `{"logs": [` + strings.Repeat(" ", 8<<20) + `]}`: http.StatusRequestEntityTooLarge,
		many: http.StatusRequestEntityTooLarge, `{"logs": {}}`: http.StatusBadRequest} {
		rec := httptest.NewRecorder()
		m.HandleLines(rec, linesRequest(body))
		equal(t, rec.Code, status, "status of a bad body")
	}
	for _, body := range []string{`{}`, `{"logs": null}`} {
		rec := httptest.NewRecorder()
		m.HandleLines(rec, linesRequest(body))
		equal(t, rec.Code, http.StatusOK, "status of "+body)
	}
}

// The counts are written in batches, and a failed write is counted and dropped.
func TestFlush(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, _, _ := newTestModule(t, testConfig(), db)
	for i := range flushBatch + 1 {
		m.pending[pendingKey{rule: "r", group: string(rune('a'+i%26)) + strings.Repeat("x", i)}] = &pendingGroup{labels: map[string]string{"node": "n"}, count: 1}
	}
	mock.ExpectExec(`INSERT INTO log_rule_matches`).WillReturnResult(sqlmock.NewResult(0, flushBatch))
	mock.ExpectExec(`INSERT INTO log_rule_matches`).WillReturnError(errors.New("connection refused"))
	m.flush(context.Background())
	equal(t, len(m.pending), 0, "pending after a flush")
	equal(t, testutil.ToFloat64(m.metrics.flushErrors), 1.0, "flush errors")
	m.flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
	equal(t, lastLine(strings.Repeat("a", maxLastLine-1)+"é"), strings.Repeat("a", maxLastLine-1), "a long line cut in a rune")
}

// A failed evaluation is counted per source and leaves the last evaluation time alone.
func TestEvaluateFailures(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, _, _ := newTestModule(t, testConfig(), db,
		rulesConfigMap("1", map[string]string{"oom": rendered("oom", nil), "nccl": containerRule("nccl", "NCCL", 1)}))
	m.reload(context.Background())
	mock.ExpectQuery(`FROM container_event`).WillReturnError(errors.New("down"))
	mock.ExpectQuery(`FROM log_rule_matches`).WillReturnError(errors.New("down"))
	mock.ExpectExec(`DELETE FROM log_rule_matches`).WillReturnError(errors.New("down"))
	m.evaluate(context.Background())
	equal(t, testutil.ToFloat64(m.metrics.evaluationErrors.WithLabelValues("event")), 1.0, "event errors")
	equal(t, testutil.ToFloat64(m.metrics.evaluationErrors.WithLabelValues("container")), 1.0, "container errors")
	equal(t, testutil.ToFloat64(m.metrics.lastEvaluation), 0.0, "last evaluation")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Run reads the rules, evaluates and flushes until stopped, and flushes once more then.
func TestRun(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	cfg := testConfig()
	cfg.ReloadInterval, cfg.Interval, cfg.FlushInterval = 20*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
	m, _, _ := newTestModule(t, cfg, db, rulesConfigMap("1", map[string]string{"nccl": containerRule("nccl", "NCCL", 1)}))
	mock.ExpectExec(`DELETE FROM log_rule_matches`).WillReturnResult(sqlmock.NewResult(0, 0))
	for range 50 {
		mock.ExpectQuery(`FROM log_rule_matches`).WillReturnRows(sqlmock.NewRows([]string{"labels", "sum", "message"}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(m.metrics.lastEvaluation) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no evaluation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.mu.Lock()
	m.pending[pendingKey{rule: "nccl", group: "g"}] = &pendingGroup{labels: map[string]string{}, count: 1}
	m.mu.Unlock()
	mock.ExpectExec(`INSERT INTO log_rule_matches`).WillReturnResult(sqlmock.NewResult(0, 1))
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	equal(t, len(m.pending), 0, "pending after Run")
}

func TestNewRejectsABadConfig(t *testing.T) {
	if _, err := New(Config{}, nil, nil, nil, nil); err == nil {
		t.Error("an empty config was accepted")
	}
}

// A rule reads the lines of its source only: a kernel rule the kernel's, by node, a container rule the containers'.
func TestKernelRules(t *testing.T) {
	kernel := rendered("poison", func(r *amdv1.RenderedLogRule) {
		r.Source, r.TargetField, r.Pattern, r.Threshold = amdv1.LogRuleKernel, "", "poison", 1
	})
	m, _, _ := newTestModule(t, testConfig(), nil, rulesConfigMap("1", map[string]string{"poison": kernel, "container": containerRule("container", "poison", 1)}))
	m.reload(context.Background())
	equal(t, testutil.ToFloat64(m.metrics.rules.WithLabelValues("kernel")), 1.0, "kernel rules")
	equal(t, testutil.ToFloat64(m.metrics.rules.WithLabelValues("container")), 1.0, "container rules")
	rec := httptest.NewRecorder()
	m.HandleLines(rec, linesRequest(`{"logs": [{"kind": "kernel", "node_name": "n1", "message": "poison is consumed"},
		{"workload_uid": "w-1", "node_name": "n1", "message": "poison pill"}]}`))
	equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":2,"rules":2}`, "body")
	groups := map[string]map[string]string{}
	for k, g := range m.pending {
		groups[strings.Split(k.rule, "@")[0]] = g.labels
	}
	equal(t, groups, map[string]map[string]string{"poison": {"node": "n1"}, "container": {"node": "n1", "workload": "w-1"}}, "groups")
}
