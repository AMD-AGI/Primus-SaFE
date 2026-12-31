/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
)

// startedModule is a module on a migrated schema whose informer has synced.
func startedModule(t *testing.T, cfg Config) (*Module, *amdfake.Clientset, *sql.DB) {
	t.Helper()
	db := dbtest.Open(t)
	m, amd := newTestModule(t, cfg, db)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), m.synced) {
		t.Fatal("the informer did not sync")
	}
	return m, amd, db
}

// drain writes the objects of every alert queued.
func drain(t *testing.T, m *Module) {
	t.Helper()
	for m.queue.Len() > 0 {
		m.processNext(context.Background())
	}
}

// objects are the Alert objects by rule.
func objects(t *testing.T, amd *amdfake.Clientset) map[string]amdv1.Alert {
	t.Helper()
	list, err := amd.AmdV1().Alerts(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]amdv1.Alert{}
	for _, obj := range list.Items {
		out[obj.Status.Rule] = obj
	}
	return out
}

// waitListed waits until the informer has n objects.
func waitListed(t *testing.T, m *Module, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		all, _ := m.lister.List(labels.Everything())
		if len(all) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the informer has %d objects, want %d", len(all), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type row struct {
	status   string
	resolved bool
}

func rows(t *testing.T, db *sql.DB, name string) []row {
	t.Helper()
	r, err := db.Query(`SELECT status, resolved_at IS NOT NULL FROM alert_events WHERE alert_name = $1 ORDER BY id`, name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out []row
	for r.Next() {
		var x row
		if err := r.Scan(&x.status, &x.resolved); err != nil {
			t.Fatal(err)
		}
		out = append(out, x)
	}
	return out
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

const gpuHang = `{"status": "firing", "labels": {"alertname": "GPUHang", "severity": "critical", "node": "node-02", "gpu_id": "3",
	"instance": "192.0.2.7:9400", "job": "device-exporter"}, "annotations": {"summary": "GPU 3 on node-02 is hung"},
	"startsAt": "2026-12-09T07:02:30.5Z"}`

// One alert reported again and again is one row and one object; it resolves, and firing again is a
// second firing of the same object.
func TestWebhookFiresRefreshesAndResolves(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	h := m.Handler()
	for range 3 {
		rec := post(t, h, "/api/v1/alerts/webhook", `{"alerts": [`+gpuHang+`]}`)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"accepted":1}` {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
	}
	equal(t, rows(t, db, "GPUHang"), []row{{"firing", false}}, "rows")
	drain(t, m)
	obj, ok := objects(t, amd)["GPUHang"]
	if !ok {
		t.Fatal("no object")
	}
	ev := &Event{AlertName: "GPUHang", NodeName: "node-02", Labels: map[string]string{"gpu_id": "3", "instance": "x"}}
	ev.normalize()
	fp := ev.fingerprint()
	equal(t, obj.Name, amdv1.AlertName(fp), "name")
	equal(t, obj.Labels, map[string]string{managedByLabel: FieldManager, amdv1.AlertRuleLabel: "GPUHang", amdv1.AlertSeverityLabel: "critical"}, "labels")
	st := obj.Status
	equal(t, []string{st.Fingerprint, st.State, st.Severity, st.Source, st.Message}, []string{fp, "firing", "critical", "metric", "GPU 3 on node-02 is hung"}, "status")
	equal(t, st.Subject, amdv1.AlertSubject{Kind: "Node", Name: "node-02", Node: "node-02"}, "subject")
	equal(t, st.Labels["entity_scope"], "gpu", "entity_scope")
	equal(t, st.Annotations, map[string]string{"summary": "GPU 3 on node-02 is hung"}, "annotations")
	equal(t, st.StartsAt.UTC(), time.Date(2026, 12, 9, 7, 2, 30, 0, time.UTC), "startsAt")
	equal(t, st.Count, int64(1), "count")
	if st.EndsAt != nil || st.LastSeenAt.Before(&st.StartsAt) {
		t.Errorf("endsAt %v, lastSeenAt %v", st.EndsAt, st.LastSeenAt)
	}

	// Alertmanager's v2 body has no status: an alert whose end has passed is resolved, here since its
	// last firing report (the database's clock may run ahead of this one by up to StaleAfter).
	resolved := strings.Replace(gpuHang, `"status": "firing", `, ``, 1)
	resolved = strings.Replace(resolved, `"startsAt"`, `"endsAt": "`+time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)+`", "startsAt"`, 1)
	rec := post(t, h, "/api/v2/alerts", `[`+resolved+`]`)
	equal(t, rec.Code, http.StatusOK, "resolve status")
	equal(t, rows(t, db, "GPUHang"), []row{{"resolved", true}}, "rows after resolving")
	drain(t, m)
	st = objects(t, amd)["GPUHang"].Status
	if st.State != "resolved" || st.EndsAt == nil {
		t.Fatalf("after resolving: state %s, endsAt %v", st.State, st.EndsAt)
	}
	// Resolving again changes nothing.
	post(t, h, "/api/v2/alerts", `[`+resolved+`]`)
	equal(t, m.queue.Len(), 0, "queued after a second resolve")

	post(t, h, "/api/v1/alerts/webhook", `{"alerts": [`+gpuHang+`]}`)
	equal(t, rows(t, db, "GPUHang"), []row{{"resolved", true}, {"firing", false}}, "rows after firing again")
	drain(t, m)
	st = objects(t, amd)["GPUHang"].Status
	if st.State != "firing" || st.EndsAt != nil || st.Count != 2 {
		t.Errorf("firing again: state %s, endsAt %v, count %d", st.State, st.EndsAt, st.Count)
	}
}

// The sweep resolves an alert no source reported for StaleAfter and deletes the rows of the alerts
// that ended longer than Retention ago, and no firing one.
func TestSweepResolvesStaleAlertsAndDeletesOldRows(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	rec := post(t, m.Handler(), "/api/v1/alerts/log", `{"rule_name": "OOMKilled", "node_name": "node-03", "message": "killed"}`)
	equal(t, rec.Code, http.StatusOK, "status")
	post(t, m.Handler(), "/api/v1/alerts/log", `{"rule_name": "Fresh", "node_name": "node-03"}`)
	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '10 minutes' WHERE alert_name = 'OOMKilled'`)
	exec(t, db, `INSERT INTO alert_events (alert_name, status, fingerprint, fired_at, resolved_at, last_seen)
		VALUES ('Old', 'resolved', 'fp-old', NOW() - INTERVAL '200 days', NOW() - INTERVAL '199 days', NOW() - INTERVAL '199 days'),
		       ('OldFiring', 'firing', 'fp-old-firing', NOW() - INTERVAL '200 days', NULL, NOW())`)

	m.sweep(context.Background())
	equal(t, rows(t, db, "OOMKilled"), []row{{"resolved", true}}, "stale alert")
	equal(t, rows(t, db, "Fresh"), []row{{"firing", false}}, "fresh alert")
	equal(t, len(rows(t, db, "Old")), 0, "old resolved rows")
	equal(t, len(rows(t, db, "OldFiring")), 1, "old firing rows")
	got := objects(t, amd)
	equal(t, got["OOMKilled"].Status.State, "resolved", "stale alert's object")
	equal(t, got["Fresh"].Status.State, "firing", "fresh alert's object")
	equal(t, got["OOMKilled"].Status.Source, "log", "source")
	equal(t, got["OOMKilled"].Labels[amdv1.AlertStaleLabel], "", "a log rule's alert resolves so: stale label")
	if _, ok := got["Old"]; ok {
		t.Error("an object for a deleted row")
	}

	// Retention runs once an hour.
	exec(t, db, `INSERT INTO alert_events (alert_name, status, fingerprint, fired_at, resolved_at, last_seen)
		VALUES ('Old', 'resolved', 'fp-old', NOW() - INTERVAL '200 days', NOW() - INTERVAL '199 days', NOW() - INTERVAL '199 days')`)
	m.sweep(context.Background())
	equal(t, len(rows(t, db, "Old")), 1, "old rows within the hour")
	m.retentionRan = m.retentionRan.Add(-retentionInterval)
	m.sweep(context.Background())
	equal(t, len(rows(t, db, "Old")), 0, "old rows an hour later")
}

// The object of a metric alert says whether its source reported it resolved or stopped reporting it.
func TestObjectTellsAnAlertWhoseSourceWentQuiet(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	fire(t, m, "Quiet", "critical", "node-01")
	fire(t, m, "Reported", "critical", "node-01")
	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '10 minutes' WHERE alert_name = 'Quiet'`)
	post(t, m.Handler(), "/api/v1/alerts/webhook", `{"alerts": [{"status": "resolved", "labels": {"alertname": "Reported", "severity": "critical", "node": "node-01"}}]}`)
	m.sweep(context.Background())
	drain(t, m)
	got := objects(t, amd)
	equal(t, []string{got["Quiet"].Status.State, got["Quiet"].Labels[amdv1.AlertStaleLabel]}, []string{"resolved", "true"}, "went quiet")
	equal(t, []string{got["Reported"].Status.State, got["Reported"].Labels[amdv1.AlertStaleLabel]}, []string{"resolved", ""}, "reported")

	// Firing again, it is not stale any more.
	fire(t, m, "Quiet", "critical", "node-01")
	drain(t, m)
	got = objects(t, amd)
	equal(t, []string{got["Quiet"].Status.State, got["Quiet"].Labels[amdv1.AlertStaleLabel]}, []string{"firing", ""}, "fires again")
}

// A source that comes back and reports a stale alert resolved ends it then: the alert is not stale any more, and has its
// object back when that was deleted a day after the stale end.
func TestAStaleAlertItsSourceReportsResolved(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	resolved := func(name, more string) int {
		t.Helper()
		before := m.queue.Len()
		post(t, m.Handler(), "/api/v1/alerts/webhook", fmt.Sprintf(
			`{"alerts": [{"status": "resolved", "labels": {"alertname": %q, "severity": "critical", "node": "node-01"%s}]}`, name, "}"+more))
		return m.queue.Len() - before
	}
	state := func(name string) []string {
		t.Helper()
		drain(t, m)
		o := objects(t, amd)[name]
		return []string{o.Status.State, o.Labels[amdv1.AlertStaleLabel]}
	}
	for _, name := range []string{"Back", "BackLate"} {
		fire(t, m, name, "critical", "node-01")
	}
	drain(t, m)
	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '10 minutes'`)
	m.sweep(context.Background())
	equal(t, state("Back"), []string{"resolved", "true"}, "went quiet")

	// A report overtaken by the last firing one does not count.
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	equal(t, resolved("Back", `, "endsAt": "`+old+`"`), 0, "queued by an old report")
	equal(t, state("Back"), []string{"resolved", "true"}, "after an old report")

	equal(t, resolved("Back", ""), 1, "queued")
	equal(t, state("Back"), []string{"resolved", ""}, "reported resolved")
	equal(t, rows(t, db, "Back"), []row{{"resolved", true}}, "rows")
	equal(t, resolved("Back", ""), 0, "queued by the same report again")

	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '49 hours', resolved_at = NOW() - INTERVAL '48 hours'
		WHERE alert_name = 'BackLate'`)
	m.sweep(context.Background())
	if _, ok := objects(t, amd)["BackLate"]; ok {
		t.Fatal("the object of an alert that ended two days ago")
	}
	waitListed(t, m, 1)
	resolved("BackLate", "")
	equal(t, state("BackLate"), []string{"resolved", ""}, "reported resolved two days later")

	// While the alert fires again its earlier stale row stays as it was.
	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '10 minutes' WHERE alert_name = 'Back'`)
	fire(t, m, "Back", "critical", "node-01")
	equal(t, resolved("Back", `, "endsAt": "`+old+`"`), 0, "queued by an old report while it fires")
	equal(t, rows(t, db, "Back"), []row{{"resolved", true}, {"firing", false}}, "rows while it fires again")
}

func fire(t *testing.T, m *Module, name, severity, node string) {
	t.Helper()
	rec := post(t, m.Handler(), "/api/v1/alerts/webhook", fmt.Sprintf(
		`{"alerts": [{"status": "firing", "labels": {"alertname": %q, "severity": %q, "node": %q}}]}`, name, severity, node))
	if rec.Code != http.StatusOK {
		t.Fatalf("fire %s: %d %s", name, rec.Code, rec.Body.String())
	}
}

// Beyond MaxObjects the firing and more severe alerts keep an object, the overflow alert fires, and it
// resolves once they fit again; an object resolved longer than ResolvedTTL ago is deleted.
func TestReconcileKeepsMaxObjectsAndRaisesOverflow(t *testing.T) {
	cfg := testConfig()
	cfg.MaxObjects = 2
	m, amd, db := startedModule(t, cfg)
	fire(t, m, "Info", "info", "n1")
	fire(t, m, "Critical", "critical", "n2")
	fire(t, m, "Warning", "warning", "n3")
	m.queue.ShutDown()

	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := objects(t, amd)
	if len(got) != 3 || got["Critical"].Name == "" || got["Warning"].Name == "" || got[OverflowAlert].Name == "" {
		t.Fatalf("objects %v", keys(got))
	}
	overflow := got[OverflowAlert].Status
	equal(t, []string{overflow.State, overflow.Source, overflow.Subject.Kind}, []string{"firing", SourceSelf, amdv1.AlertSubjectCluster}, "overflow")
	equal(t, rows(t, db, OverflowAlert), []row{{"firing", false}}, "overflow rows")
	equal(t, testutil.ToFloat64(m.metrics.overflow), 1.0, "overflow metric")

	// The critical alert resolved a day and more ago: two alerts left, which fit.
	exec(t, db, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW() - INTERVAL '25 hours',
		last_seen = NOW() - INTERVAL '25 hours' WHERE alert_name = 'Critical'`)
	waitListed(t, m, 3)
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = objects(t, amd)
	equal(t, keys(got), []string{OverflowAlert, "Info", "Warning"}, "objects after the critical alert expired")
	equal(t, got[OverflowAlert].Status.State, "resolved", "overflow state")
	equal(t, rows(t, db, OverflowAlert), []row{{"resolved", true}}, "overflow rows")
	equal(t, testutil.ToFloat64(m.metrics.overflow), 0.0, "overflow metric")

	// Nothing changed: no write.
	waitListed(t, m, 3)
	before := len(amd.Actions())
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, a := range amd.Actions()[before:] {
		if a.GetVerb() != "list" && a.GetVerb() != "watch" {
			t.Errorf("a reconcile without changes did %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

// sync does not create an object beyond MaxObjects; the next sweep raises the overflow alert.
func TestSyncStopsAtMaxObjects(t *testing.T) {
	cfg := testConfig()
	cfg.MaxObjects = 1
	m, amd, _ := startedModule(t, cfg)
	fire(t, m, "First", "warning", "n1")
	drain(t, m)
	waitListed(t, m, 1)
	fire(t, m, "Second", "critical", "n2")
	drain(t, m)
	equal(t, keys(objects(t, amd)), []string{"First"}, "objects")
}

func keys(m map[string]amdv1.Alert) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// An alert naming only a pod is about the pod's top workload, named by its SaFE identity.
func TestWorkloadSubjectAndPodBackfill(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	exec(t, db, `INSERT INTO workload (uid, infra_type, kind, name, namespace, origin) VALUES ('safe-1', 'kubernetes', 'Workload', 'train-a', 'team-a', 'primus-safe')`)
	exec(t, db, `INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid) VALUES ('job-1', 'kubernetes', 'PyTorchJob', 'train-a', 'team-a', 'safe-1', 'safe-1')`)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'pod-1', 'safe-1'), ('kubernetes', 'pod-1', 'job-1')`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state) VALUES ('pod-1', 'kubernetes', 'train-a-worker-0', 'team-a', 'RUNNING')`)

	// The row telemetry-gateway writes for a SaFE Workload that SaFE did not push.
	exec(t, db, `INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid) VALUES
		('safe-2', 'kubernetes', 'PyTorchJob', 'eval-1', 'team-a', NULL, 'safe-2'), ('job-2', 'kubernetes', 'PyTorchJob', 'eval-1', 'team-a', 'safe-2', 'safe-2')`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, labels) VALUES
		('pod-2', 'kubernetes', 'eval-1-master-0', 'team-a', 'RUNNING', '{"primus-safe.workload.id": "eval-1", "primus-safe.workload.uid": "safe-2"}')`)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'pod-2', 'safe-2'), ('kubernetes', 'pod-2', 'job-2')`)

	post(t, m.Handler(), "/api/v1/alerts/webhook", `{"alerts": [
		{"status": "firing", "labels": {"alertname": "NotPushed", "pod_uid": "pod-2"}},
		{"status": "firing", "labels": {"alertname": "ByName", "pod": "train-a-worker-0", "namespace": "team-a", "node": "n1"}},
		{"status": "firing", "labels": {"alertname": "ByUID", "pod_uid": "pod-1"}},
		{"status": "firing", "labels": {"alertname": "Unknown", "pod": "other", "namespace": "team-a"}}]}`)
	drain(t, m)
	got := objects(t, amd)
	want := amdv1.AlertSubject{Kind: "Workload", Node: "n1", SafeUID: "safe-1", ID: "train-a", Name: "train-a", UID: "job-1", Namespace: "team-a"}
	equal(t, got["ByName"].Status.Subject, want, "by name")
	want.Node = ""
	equal(t, got["ByUID"].Status.Subject, want, "by uid")
	equal(t, got["ByUID"].Status.Labels["workload"], "safe-1", "workload label")
	equal(t, got["NotPushed"].Status.Subject, amdv1.AlertSubject{Kind: "Workload", SafeUID: "safe-2", ID: "eval-1", Name: "eval-1", UID: "job-2",
		Namespace: "team-a"}, "a SaFE Workload that was not pushed")
	equal(t, got["Unknown"].Status.Subject, amdv1.AlertSubject{Kind: "Cluster"}, "unknown pod")

	// job-2 is above the same Pod, whose label names safe-2: it is the object on the cluster, not a SaFE Workload.
	refs, err := m.store.workloads(context.Background(), []string{"safe-2", "job-2"})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, refs, map[string]workloadRef{
		"safe-2": {name: "eval-1", namespace: "team-a", safe: true, child: "job-2"},
		"job-2":  {name: "eval-1", namespace: "team-a"},
	}, "the SaFE Workload and the object under it")
}

// A fault fires the check's alert, a script error the script-error alert, a pass resolves both and a
// skip changes nothing.
func TestAgentReports(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	report := func(body string) string {
		rec := post(t, m.Handler(), "/api/v1/alerts/agent", body, AgentTokenHeader, testToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
		return strings.TrimSpace(rec.Body.String())
	}
	equal(t, report(`{"node_name": "n1", "results": [
		{"error_code": "G1", "check_name": "xgmi", "severity": "critical", "exit_code": 1},
		{"error_code": "G2", "check_name": "pcie", "exit_code": 3},
		{"error_code": "G3", "check_name": "ras", "exit_code": 2},
		{"error_code": "", "exit_code": 1}]}`), `{"accepted":2,"fired":2}`, "faults")
	equal(t, rows(t, db, "agent-check-G1"), []row{{"firing", false}}, "fault rows")
	equal(t, rows(t, db, AgentScriptErrorAlert), []row{{"firing", false}}, "script error rows")
	equal(t, len(rows(t, db, "agent-check-G3")), 0, "skip rows")

	equal(t, report(`{"node_name": "n1", "results": [{"error_code": "G1", "check_name": "xgmi", "exit_code": 0}]}`),
		`{"accepted":2,"resolved":1}`, "G1 passes")
	equal(t, rows(t, db, "agent-check-G1"), []row{{"resolved", true}}, "fault rows after the pass")
	equal(t, report(`{"node_name": "n1", "results": [{"error_code": "G2", "check_name": "pcie", "exit_code": 0}]}`),
		`{"accepted":2,"resolved":1}`, "G2 passes")
	equal(t, rows(t, db, AgentScriptErrorAlert), []row{{"resolved", true}}, "script error rows after the pass")
	equal(t, report(`{"node_name": " ", "results": [{"error_code": "G1", "exit_code": 1}]}`), `{"accepted":0}`, "no node")
}

// Run writes the objects of the alerts that change and sweeps until its context ends.
func TestRunWritesObjectsUntilStopped(t *testing.T) {
	cfg := testConfig()
	cfg.SweepInterval = 50 * time.Millisecond
	db := dbtest.Open(t)
	m, amd := newTestModule(t, cfg, db)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	fire(t, m, "Running", "warning", "n1")
	deadline := time.Now().Add(10 * time.Second)
	for objects(t, amd)["Running"].Name == "" {
		if time.Now().After(deadline) {
			t.Fatal("no object written")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for testutil.ToFloat64(m.metrics.lastSweep) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no sweep completed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
}

// The object of an alert whose rows are gone is deleted.
func TestSyncDeletesTheObjectOfAnAlertWithoutRows(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	fire(t, m, "Gone", "warning", "n1")
	drain(t, m)
	waitListed(t, m, 1)
	fp := objects(t, amd)["Gone"].Status.Fingerprint
	exec(t, db, `DELETE FROM alert_events WHERE alert_name = 'Gone'`)
	m.queue.Add(fp)
	drain(t, m)
	equal(t, len(objects(t, amd)), 0, "objects")
	// Nothing to delete twice.
	waitListed(t, m, 0)
	m.queue.Add(fp)
	drain(t, m)
}

// Two reports of a new alert at once insert one row.
func TestConcurrentReportsInsertOneRow(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			post(t, m.Handler(), "/api/v1/alerts/webhook", `{"alerts": [`+gpuHang+`]}`)
		}()
	}
	for range 8 {
		<-done
	}
	equal(t, rows(t, db, "GPUHang"), []row{{"firing", false}}, "rows")
}

// vmalert sends an alert it keeps resolved with the firing one that replaced it, such as the same
// condition on a rescheduled exporter's new instance: one fingerprint here, which stays one firing
// row. A resolved report whose end is more than StaleAfter before a newer firing report does not
// resolve it either; one whose end is after the last report does.
func TestAResolvedSiblingDoesNotResolveTheFiringAlert(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	h := m.Handler()
	old := `{"status": "resolved", "labels": {"alertname": "ExporterDown", "node": "n1", "instance": "192.0.2.1:9100"},
		"endsAt": "` + time.Now().Add(-5*time.Minute).UTC().Format(time.RFC3339Nano) + `"}`
	current := `{"status": "firing", "labels": {"alertname": "ExporterDown", "node": "n1", "instance": "192.0.2.2:9100"}}`
	for range 3 {
		rec := post(t, h, "/api/v1/alerts/webhook", `{"alerts": [`+old+`, `+current+`]}`)
		equal(t, strings.TrimSpace(rec.Body.String()), `{"accepted":2}`, "body")
	}
	equal(t, rows(t, db, "ExporterDown"), []row{{"firing", false}}, "rows of one request")

	// The resolved report alone, ended before the last firing report: still firing.
	post(t, h, "/api/v1/alerts/webhook", `{"alerts": [`+old+`]}`)
	equal(t, rows(t, db, "ExporterDown"), []row{{"firing", false}}, "rows after an overtaken resolve")

	ended := `{"status": "resolved", "labels": {"alertname": "ExporterDown", "node": "n1"}, "endsAt": "` +
		time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano) + `"}`
	post(t, h, "/api/v1/alerts/webhook", `{"alerts": [`+ended+`]}`)
	equal(t, rows(t, db, "ExporterDown"), []row{{"resolved", true}}, "rows after the end")
}

// A source cannot change or resolve an alert that fires from another: a webhook report with an agent
// check's name and labels is refused, and the agent's alert is left as it is.
func TestAnotherSourceCannotChangeOrResolveAnAlert(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	rec := post(t, m.Handler(), "/api/v1/alerts/agent", `{"node_name": "n1", "results": [
		{"error_code": "G1", "check_name": "xgmi", "category": "gpu", "severity": "critical", "exit_code": 1}]}`, AgentTokenHeader, testToken)
	equal(t, rec.Code, http.StatusOK, "agent report")
	spoof := `{"alertname": "agent-check-G1", "source": "agent", "node": "n1", "error_code": "G1", "category": "gpu", "check_name": "xgmi"}`
	for _, status := range []string{"firing", "resolved"} {
		rec = post(t, m.Handler(), "/api/v1/alerts/webhook",
			`{"alerts": [{"status": "`+status+`", "labels": `+spoof+`, "annotations": {"summary": "spoofed"}}]}`)
		equal(t, rec.Code, http.StatusOK, status)
	}
	equal(t, rows(t, db, "agent-check-G1"), []row{{"firing", false}}, "the agent's alert")
	var message, severity string
	if err := db.QueryRow(`SELECT message, severity FROM alert_events WHERE alert_name = 'agent-check-G1'`).Scan(&message, &severity); err != nil {
		t.Fatal(err)
	}
	equal(t, []string{message, severity}, []string{"check xgmi failed on n1", "critical"}, "the agent's alert's message and severity")
}

// After a start, or a failed write, the stale alerts wait StaleAfter: the sources may not have been able
// to report.
func TestStaleAlertsWaitUntilTheReplicaCouldRecordReports(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	fire(t, m, "Quiet", "warning", "n1")
	exec(t, db, `UPDATE alert_events SET last_seen = NOW() - INTERVAL '10 minutes' WHERE alert_name = 'Quiet'`)
	now := time.Now()
	m.now = func() time.Time { return now }

	m.recordingSince = now
	m.sweep(context.Background())
	equal(t, rows(t, db, "Quiet"), []row{{"firing", false}}, "just after the start")
	m.recordingSince = now.Add(-m.cfg.StaleAfter)
	m.writeFailed()
	m.sweep(context.Background())
	equal(t, rows(t, db, "Quiet"), []row{{"firing", false}}, "just after a failed write")
	m.recordingSince = now.Add(-m.cfg.StaleAfter)
	m.sweep(context.Background())
	equal(t, rows(t, db, "Quiet"), []row{{"resolved", true}}, "StaleAfter later")
}

// The rows of an alert that started more than Retention ago are kept until it has been over that long.
func TestRetentionKeepsAnAlertThatEndedRecently(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	exec(t, db, `INSERT INTO alert_events (alert_name, status, fingerprint, fired_at, resolved_at, last_seen)
		VALUES ('LongRunning', 'resolved', 'fp-long', NOW() - INTERVAL '200 days', NOW() - INTERVAL '1 hour', NOW() - INTERVAL '1 hour')`)
	m.sweep(context.Background())
	equal(t, len(rows(t, db, "LongRunning")), 1, "rows of an alert that ended an hour ago")
}

// Two alerts of one fingerprint firing at once at two severities keep the more severe one's values; a
// less severe report only refreshes the row.
func TestTheMoreSevereReportKeepsTheRow(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	report := func(severity, job string) {
		t.Helper()
		rec := post(t, m.Handler(), "/api/v1/alerts/webhook", fmt.Sprintf(`{"alerts": [{"status": "firing",
			"labels": {"alertname": "TargetDown", "node": "n1", "severity": %q, "job": %q}, "annotations": {"summary": %q}}]}`,
			severity, job, job+" is down"))
		equal(t, rec.Code, http.StatusOK, "report")
	}
	report("critical", "kubelet")
	report("warning", "node-exporter")
	var severity, message string
	if err := db.QueryRow(`SELECT severity, message FROM alert_events WHERE alert_name = 'TargetDown'`).Scan(&severity, &message); err != nil {
		t.Fatal(err)
	}
	equal(t, []string{severity, message}, []string{"critical", "kubelet is down"}, "after a less severe report")
	report("critical", "kubelet")
	report("Critical", "kubelet-2")
	if err := db.QueryRow(`SELECT severity, message FROM alert_events WHERE alert_name = 'TargetDown'`).Scan(&severity, &message); err != nil {
		t.Fatal(err)
	}
	equal(t, []string{severity, message}, []string{"Critical", "kubelet-2 is down"}, "after a report as severe")
	equal(t, rows(t, db, "TargetDown"), []row{{"firing", false}}, "rows")
}

// A row of another source with the overflow alert's fingerprint, written before the intake refused the
// name, does not stop the reconcile: the objects are written, without the overflow alert.
func TestReconcileGoesOnWhenAnotherSourceHoldsTheOverflowAlert(t *testing.T) {
	cfg := testConfig()
	cfg.MaxObjects = 2
	m, amd, db := startedModule(t, cfg)
	ev := m.overflowEvent()
	exec(t, db, `INSERT INTO alert_events (alert_name, status, source, fingerprint, fired_at, last_seen)
		VALUES ($1, 'firing', 'metric', $2, NOW(), NOW())`, OverflowAlert, ev.Fingerprint)
	for _, name := range []string{"A", "B", "C"} {
		fire(t, m, name, "warning", "n1")
	}
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := objects(t, amd)
	equal(t, len(got) >= 2, true, "objects written")
}

// current returns each alert once, its newest row with the count of all its firings.
func TestCurrentCountsOncePerAlert(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	for range 3 {
		fire(t, m, "Repeated", "warning", "n1")
		exec(t, db, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW() WHERE alert_name = 'Repeated' AND status = 'firing'`)
	}
	fire(t, m, "Repeated", "warning", "n1")
	records, err := m.store.current(context.Background(), m.cfg.ResolvedTTL, 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %v, %v", records, err)
	}
	equal(t, []any{records[0].Status, records[0].count}, []any{"firing", int64(4)}, "newest row and count")
}

// An object's firingId is its firing's row: the same once the firing resolves, new for the next firing, and kept
// when retention deletes old rows and the count falls.
func TestObjectFiringIDIsTheFiringsRow(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	fire(t, m, "Hot", "warning", "n1")
	drain(t, m)
	first := objects(t, amd)["Hot"].Status
	var row int64
	if err := db.QueryRow(`SELECT id FROM alert_events WHERE alert_name = 'Hot' AND status = 'firing'`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	equal(t, first.FiringID, row, "the firing's row")

	exec(t, db, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW() WHERE alert_name = 'Hot'`)
	rec, err := m.store.record(context.Background(), first.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, m.object(rec, nil).Status.FiringID, row, "the same row once resolved")

	fire(t, m, "Hot", "warning", "n1")
	rec, err = m.store.record(context.Background(), first.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	next := m.object(rec, nil).Status
	equal(t, next.FiringID > row, true, "a new firing, a later row")
	exec(t, db, `DELETE FROM alert_events WHERE id = $1`, row)
	rec, err = m.store.record(context.Background(), first.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, []int64{m.object(rec, nil).Status.FiringID, m.object(rec, nil).Status.Count}, []int64{next.FiringID, next.Count - 1},
		"the count falls with retention, the firing's id does not")
}

// current orders and cuts in the database, as sortRecords orders: dataplane-api's own, then firing, the
// more severe, the earlier recorded.
func TestCurrentReturnsOnlyTheRowsASweepKeeps(t *testing.T) {
	m, _, db := startedModule(t, testConfig())
	fire(t, m, "Gone", "critical", "n1")
	exec(t, db, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW() WHERE alert_name = 'Gone'`)
	fire(t, m, "Early", "warning", "n1")
	fire(t, m, "Late", "warning", "n1")
	fire(t, m, "Severe", "Critical", "n1")
	if _, err := m.store.fire(context.Background(), m.overflowEvent()); err != nil {
		t.Fatal(err)
	}
	records, err := m.store.current(context.Background(), m.cfg.ResolvedTTL, 3)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range records {
		names = append(names, r.AlertName)
	}
	equal(t, names, []string{OverflowAlert, "Severe", "Early"}, "rows")
}

// An alert of the workload series names its workload by the SaFE id, and one that counts a workspace's workloads the
// workspace.
func TestAlertsByWorkloadIDAndWorkspace(t *testing.T) {
	m, amd, db := startedModule(t, testConfig())
	exec(t, db, `INSERT INTO workload (uid, name, namespace, kind, infra_type, origin) VALUES ('safe-uid', 'train-abc', 'team-a', 'PyTorchJob', 'kubernetes', 'primus-safe')`)
	body := `[{"labels": {"alertname": "train-gpu-stalled", "severity": "warning", "workload_id": "train-abc", "workspace": "team-a"}},
		{"labels": {"alertname": "unknown", "severity": "warning", "workload_id": "nobody", "workspace": "team-a"}},
		{"labels": {"alertname": "sandbox-start-slow", "severity": "critical", "workspace": "team-a"}}]`
	if rec := post(t, m.Handler(), "/api/v2/alerts", body); rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	drain(t, m)
	got := objects(t, amd)
	s := got["train-gpu-stalled"].Status.Subject
	equal(t, []string{s.Kind, s.ID, s.SafeUID}, []string{"Workload", "train-abc", "safe-uid"}, "by the SaFE id")
	equal(t, got["sandbox-start-slow"].Status.Subject, amdv1.AlertSubject{Kind: "Workspace", Name: "team-a"}, "of a workspace")
	equal(t, got["unknown"].Status.Subject.Kind, "Workspace", "a workload the table does not have")
}
