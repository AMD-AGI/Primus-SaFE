/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"reflect"
	"strings"
	"testing"
	"time"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func equal(t *testing.T, got, want any, what string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

// robustFingerprint is what Robust's telemetry-gateway computes for robustEvent, so the alerts it
// recorded in alert_events stay the same alerts.
const robustFingerprint = "e108e9ba847931408bc78233630f1bbfdf9be02fe06486f5bca349548de909d0"

func robustEvent() *Event {
	return &Event{AlertName: "GPUHang", NodeName: "node-02", WorkloadID: "w-1", Labels: map[string]string{
		"gpu_id": "3", "instance": "192.0.2.7:9400", "job": "device-exporter", "severity": "critical", "alertname": "GPUHang"}}
}

func TestFingerprintIsRobusts(t *testing.T) {
	ev := robustEvent()
	ev.normalize()
	equal(t, ev.fingerprint(), robustFingerprint, "fingerprint")
}

// The scrape target and the severity do not change which alert it is; what it is about does.
func TestFingerprintIgnoresTheScrapePipeline(t *testing.T) {
	base := robustEvent()
	base.normalize()
	moved := robustEvent()
	moved.Labels["instance"], moved.Labels["job"], moved.Labels["severity"] = "192.0.2.9:9400", "other", "warning"
	moved.normalize()
	equal(t, moved.fingerprint(), base.fingerprint(), "fingerprint after a move")

	other := robustEvent()
	other.Labels["gpu_id"] = "4"
	other.normalize()
	if other.fingerprint() == base.fingerprint() {
		t.Error("another GPU has the same fingerprint")
	}
}

func TestNormalize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ev      Event
		node    string
		wl      string
		scope   string
		missing bool
	}{
		{name: "node from the field", ev: Event{NodeName: "n1"}, node: "n1", scope: "node"},
		{name: "node from the label", ev: Event{Labels: map[string]string{"node": "n1"}}, node: "n1", scope: "node"},
		{name: "workload", ev: Event{WorkloadID: "w", NodeName: "n1"}, node: "n1", wl: "w", scope: "workload"},
		{name: "rdma", ev: Event{NodeName: "n1", Labels: map[string]string{"rdma_dev": "mlx5_0"}}, node: "n1", scope: "rdma"},
		{name: "gpu over workload", ev: Event{WorkloadID: "w", Labels: map[string]string{"gpu_id": "1"}}, wl: "w", scope: "gpu"},
		{name: "nothing", ev: Event{}, scope: "none", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := tc.ev
			ev.normalize()
			ev.normalize()
			equal(t, ev.NodeName, tc.node, "node")
			equal(t, ev.Labels["node"], tc.node, "node label")
			equal(t, ev.WorkloadID, tc.wl, "workload")
			equal(t, ev.Labels["workload"], tc.wl, "workload label")
			equal(t, ev.Labels["entity_scope"], tc.scope, "entity_scope")
			equal(t, ev.Labels["entity_missing"] == "true", tc.missing, "entity_missing")
			equal(t, ev.Severity, defaultSeverity, "severity")
		})
	}
	// The label is cleared once the alert names something.
	ev := Event{NodeName: "n1", Labels: map[string]string{"entity_missing": "true"}}
	ev.normalize()
	if _, ok := ev.Labels["entity_missing"]; ok {
		t.Error("entity_missing kept on an alert about a node")
	}
}

func TestNodeNameFromInstance(t *testing.T) {
	for in, want := range map[string]string{
		"node-01:9100": "node-01", "node-01": "node-01", "192.0.2.7:9400": "", "192.0.2.7": "", "[2001:db8::1]:9400": "", "": "",
	} {
		equal(t, nodeNameFromInstance(in), want, in)
	}
}

func TestValid(t *testing.T) {
	for _, tc := range []struct {
		ev   Event
		want bool
	}{
		{Event{}, false},
		{Event{AlertName: "a", Severity: "critical"}, true},
		{Event{AlertName: strings.Repeat("a", 256)}, false},
		{Event{AlertName: "a", Severity: strings.Repeat("s", 21)}, false},
		{Event{AlertName: "a", NodeName: strings.Repeat("n", 256)}, false},
		{Event{AlertName: "a", WorkloadID: strings.Repeat("w", 256)}, false},
	} {
		equal(t, tc.ev.valid(), tc.want, "valid "+tc.ev.AlertName[:min(len(tc.ev.AlertName), 3)])
	}
}

func TestJoinMessage(t *testing.T) {
	equal(t, joinMessage(map[string]string{"summary": " s ", "description": "d"}), "s — d", "both")
	equal(t, joinMessage(map[string]string{"description": "d"}), "d", "description")
	equal(t, joinMessage(nil), "", "none")
}

func TestConfigValidate(t *testing.T) {
	ok := DefaultConfig()
	ok.Namespace = "ns"
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"namespace":           func(c *Config) { c.Namespace = "" },
		"stale":               func(c *Config) { c.StaleAfter = 0 },
		"sweep above stale":   func(c *Config) { c.SweepInterval = c.StaleAfter },
		"retention under ttl": func(c *Config) { c.Retention = c.ResolvedTTL },
		"max objects":         func(c *Config) { c.MaxObjects = 0 },
		"workers":             func(c *Config) { c.WriteWorkers = 0 },
	} {
		c := ok
		change(&c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSortRecords(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	rec := func(fp, status, severity, source string, fired time.Time) *record {
		return &record{Event: Event{Fingerprint: fp, Status: status, Severity: severity, Source: source, FiredAt: fired}}
	}
	records := []*record{
		rec("resolved-critical", amdv1.AlertStateResolved, "critical", SourceMetric, t0),
		rec("firing-info", amdv1.AlertStateFiring, "info", SourceMetric, t0),
		rec("firing-critical-new", amdv1.AlertStateFiring, "critical", SourceMetric, t0.Add(time.Hour)),
		rec("firing-critical-old", amdv1.AlertStateFiring, "critical", SourceMetric, t0),
		rec("self", amdv1.AlertStateFiring, "warning", SourceSelf, t0.Add(2*time.Hour)),
		rec("firing-warning", amdv1.AlertStateFiring, "warning", SourceLog, t0),
	}
	sortRecords(records)
	var got []string
	for _, r := range records {
		got = append(got, r.Fingerprint)
	}
	equal(t, got, []string{"self", "firing-critical-old", "firing-critical-new", "firing-warning", "firing-info", "resolved-critical"}, "order")
}

func TestSubject(t *testing.T) {
	workloads := map[string]workloadRef{
		"safe-uid": {name: "train-x7k2p", namespace: "team-a", safe: true, child: "job-uid"},
		"job-uid":  {name: "notebook", namespace: "team-b"},
	}
	for _, tc := range []struct {
		name string
		r    Event
		want amdv1.AlertSubject
	}{
		{"safe workload", Event{WorkloadID: "safe-uid", NodeName: "n1"},
			amdv1.AlertSubject{Kind: "workload", Node: "n1", SafeUID: "safe-uid", ID: "train-x7k2p", UID: "job-uid", Namespace: "team-a"}},
		{"other workload", Event{WorkloadID: "job-uid"},
			amdv1.AlertSubject{Kind: "workload", UID: "job-uid", Name: "notebook", Namespace: "team-b"}},
		{"unknown workload", Event{WorkloadID: "gone", Labels: map[string]string{"namespace": "team-c"}},
			amdv1.AlertSubject{Kind: "workload", UID: "gone", Namespace: "team-c"}},
		{"unknown workload with its namespace label", Event{WorkloadID: "gone", Labels: map[string]string{"namespace": "x", "workload_namespace": "team-c"}},
			amdv1.AlertSubject{Kind: "workload", UID: "gone", Namespace: "team-c"}},
		{"node", Event{NodeName: "n1"}, amdv1.AlertSubject{Kind: "node", Name: "n1", Node: "n1"}},
		{"cluster", Event{}, amdv1.AlertSubject{Kind: "cluster"}},
	} {
		equal(t, subject(&record{Event: tc.r}, workloads), tc.want, tc.name)
	}
}

func TestTruncate(t *testing.T) {
	equal(t, truncate("short"), "short", "short")
	equal(t, truncate(strings.Repeat("a", maxTextBytes-1)+"é"), strings.Repeat("a", maxTextBytes-1), "cut in a rune")
	if truncateValues(nil) != nil {
		t.Error("no annotations became a map")
	}
	equal(t, len(truncateValues(map[string]string{"d": strings.Repeat("x", maxTextBytes+10)})["d"]), maxTextBytes, "annotation")
}
