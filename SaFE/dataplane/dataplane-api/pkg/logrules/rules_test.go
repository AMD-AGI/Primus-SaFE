/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
)

func equal(t *testing.T, got, want any, what string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

// rendered is a rule as the alert controller writes it into the ConfigMap.
func rendered(name string, change func(*amdv1.RenderedLogRule)) string {
	r := amdv1.RenderedLogRule{
		Name:     name,
		Severity: amdv1.AlertSeverityCritical,
		LogRule: amdv1.LogRule{Source: amdv1.LogRuleEvent, Pattern: "OOMKilled", TargetField: "reason", Threshold: 1,
			Window: metav1.Duration{Duration: 5 * time.Minute}},
	}
	if change != nil {
		change(&r)
	}
	b, _ := json.Marshal(r)
	return string(b)
}

func mustRule(t *testing.T, data string) *rule {
	t.Helper()
	r, err := compileRule("key", data, 0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCompileRule(t *testing.T) {
	r := mustRule(t, rendered("oom", nil))
	equal(t, []any{r.name, r.severity, r.source, r.field, r.threshold, r.window}, []any{"oom", "critical", amdv1.LogRuleEvent, "reason", 1, 5 * time.Minute}, "rule")

	r = mustRule(t, rendered("", func(r *amdv1.RenderedLogRule) {
		r.Severity, r.TargetField, r.Threshold, r.Source = "", "", 0, amdv1.LogRuleContainer
	}))
	equal(t, []any{r.name, r.severity, r.field, r.threshold}, []any{"key", "warning", "message", 1}, "defaults")

	for name, change := range map[string]func(*amdv1.RenderedLogRule){
		"source":             func(r *amdv1.RenderedLogRule) { r.Source = "audit" },
		"field of the other": func(r *amdv1.RenderedLogRule) { r.Source, r.TargetField = amdv1.LogRuleContainer, "reason" },
		"no pattern":         func(r *amdv1.RenderedLogRule) { r.Pattern = "" },
		"regex":              func(r *amdv1.RenderedLogRule) { r.PatternType, r.Pattern = amdv1.LogPatternRegex, "(" },
		"pattern type":       func(r *amdv1.RenderedLogRule) { r.PatternType = "glob" },
		"threshold":          func(r *amdv1.RenderedLogRule) { r.Threshold = -1 },
		"no window":          func(r *amdv1.RenderedLogRule) { r.Window.Duration = 0 },
		"window too long":    func(r *amdv1.RenderedLogRule) { r.Window.Duration = 25 * time.Hour },
	} {
		if _, err := compileRule("k", rendered("r", change), time.Minute); err == nil {
			t.Errorf("%s: compiled", name)
		}
	}
	if _, err := compileRule("k", "{", 0); err == nil {
		t.Error("a key that is not JSON compiled")
	}
}

// A contains rule matches the substring in any case, as Robust's ILIKE; a regex rule is RE2, unanchored.
func TestMatches(t *testing.T) {
	contains := mustRule(t, rendered("c", func(r *amdv1.RenderedLogRule) { r.Pattern = "oomkilled" }))
	equal(t, []bool{contains.matches("Reason: OOMKilled", ""), contains.matches("oom killed", "")}, []bool{true, false}, "contains")
	percent := mustRule(t, rendered("p", func(r *amdv1.RenderedLogRule) { r.Pattern = "100%" }))
	equal(t, []bool{percent.matches("disk 100% full", ""), percent.matches("disk 1000 full", "")}, []bool{true, false}, "contains with %")
	regex := mustRule(t, rendered("r", func(r *amdv1.RenderedLogRule) {
		r.PatternType, r.Pattern = amdv1.LogPatternRegex, `NCCL (WARN|ERROR)`
	}))
	equal(t, []bool{regex.matches("rank 3 NCCL ERROR timeout", ""), regex.matches("nccl error", "")}, []bool{true, false}, "regex")
}

func TestAlertRendersTheTemplates(t *testing.T) {
	r := mustRule(t, rendered("oom", func(r *amdv1.RenderedLogRule) {
		r.Labels = map[string]string{"team": "infra", "where": "{{ $labels.namespace }}", "alertname": "other", "cluster": "c1",
			"empty": "{{ .Missing }}"}
		r.Annotations = map[string]string{
			"summary":     "{{ $value | humanize }} OOMs in {{ $labels.pod }} ({{ $labels.where | toUpper }})",
			"description": "{{ unknownFunc . }}",
			"runbook":     "{{ index $labels 1 }}",
		}
	}))
	a := r.alert(map[string]string{"namespace": "team-a", "pod": "p-0"}, "w-1", "n1", 3, "")
	equal(t, a, alerts.LogAlert{
		RuleName: "oom", Severity: "critical", NodeName: "n1", WorkloadID: "w-1", Namespace: "team-a", Pod: "p-0",
		// A template that does not run is used as written.
		Labels: map[string]string{"namespace": "team-a", "pod": "p-0", "team": "infra", "where": "team-a", "cluster": "c1",
			"empty": "{{ .Missing }}"},
		Annotations: map[string]string{"summary": "3 OOMs in p-0 (TEAM-A)", "description": "{{ unknownFunc . }}",
			"runbook": "{{ index $labels 1 }}"},
	}, "alert")

	plain := mustRule(t, rendered("oom", nil))
	a = plain.alert(map[string]string{"pod": "p"}, "", "", 2, "the last line")
	equal(t, a.Message, "Log rule oom matched 2 times in 5m0s (threshold 1): the last line", "default message")
}

func TestTemplateFuncs(t *testing.T) {
	r := mustRule(t, rendered("f", func(r *amdv1.RenderedLogRule) {
		r.Annotations = map[string]string{
			"a": `{{ "a b" | title }} {{ "X" | toLower }} {{ match "^n" "node" }} {{ reReplaceAll "-[0-9]+$" "" "pod-12" }}`,
			"b": `{{ 0.25 | humanizePercentage }} {{ 90 | humanizeDuration }} {{ "say \"hi\"" | quotesEscape }} {{ "a\nb" | jsonEscape }} {{ "12" | humanize }}`,
			"d": `{{ true | humanize }}`,
			"c": `{{ "a b" | pathEscape }} {{ "a b" | queryEscape }} {{ "node-1:9100" | stripPort }} {{ "node-1.example.org" | stripDomain }} {{ "192.0.2.1" | stripDomain }} {{ "x" | stripPort }}`,
		}
	}))
	got := r.render("annotation", r.annotations, templateData{})
	equal(t, got, map[string]string{
		"a": "A B x true pod",
		"b": `25% 1m30s say \"hi\" a\nb 12`,
		"c": "a%20b a+b node-1 node-1 192.0.2.1 x",
		"d": `{{ true | humanize }}`,
	}, "rendered")
}

// The rules are split by source; a key that holds no rule, a second key with an earlier rule's name, and
// a window shorter than the evaluation and flush intervals are left out; templates used as written are
// listed.
func TestCompileRulesSplitsBySource(t *testing.T) {
	s := compileRules("7", map[string]string{
		"b-oom":   rendered("b-oom", nil),
		"a-nccl":  rendered("a-nccl", func(r *amdv1.RenderedLogRule) { r.Source, r.TargetField = amdv1.LogRuleContainer, "" }),
		"broken":  "{",
		"c-error": rendered("c-error", func(r *amdv1.RenderedLogRule) { r.Pattern = "" }),
		"d-twin":  rendered("b-oom", func(r *amdv1.RenderedLogRule) { r.Pattern = "Evicted" }),
		"e-short": rendered("e-short", func(r *amdv1.RenderedLogRule) { r.Window.Duration = 30 * time.Second }),
		"f-tmpl":  rendered("f-tmpl", func(r *amdv1.RenderedLogRule) { r.Annotations = map[string]string{"x": "{{ humanize1024 . }}"} }),
	}, 70*time.Second)
	equal(t, []int{len(s.events), len(s.lines), len(s.invalid)}, []int{2, 1, 4}, "counts")
	equal(t, s.version, "7", "version")
	for _, k := range []string{"broken", "c-error", "d-twin", "e-short"} {
		if _, ok := s.invalid[k]; !ok {
			t.Errorf("%s is not invalid", k)
		}
	}
	if len(s.templateErrors["f-tmpl"]) != 1 {
		t.Errorf("template errors %v", s.templateErrors)
	}
}

// A rule's counts are keyed by its name and what it matches, so changing the pattern starts new counts;
// the name, severity and label names are checked.
func TestRuleIdentityAndChecks(t *testing.T) {
	a := mustRule(t, rendered("oom", nil))
	b := mustRule(t, rendered("oom", func(r *amdv1.RenderedLogRule) { r.Pattern = "Evicted" }))
	again := mustRule(t, rendered("oom", nil))
	if a.id == b.id || a.id != again.id || !strings.HasPrefix(a.id, "oom@") {
		t.Errorf("ids %s, %s, %s", a.id, b.id, again.id)
	}
	for name, change := range map[string]func(*amdv1.RenderedLogRule){
		"long name":  func(r *amdv1.RenderedLogRule) { r.Name = strings.Repeat("n", 256) },
		"severity":   func(r *amdv1.RenderedLogRule) { r.Severity = "urgent" },
		"label name": func(r *amdv1.RenderedLogRule) { r.Labels = map[string]string{"bad-name": "x"} },
	} {
		if _, err := compileRule("k", rendered("r", change), 0); err == nil {
			t.Errorf("%s: compiled", name)
		}
	}
	if _, err := compileRule("k", rendered("r", func(r *amdv1.RenderedLogRule) { r.Severity = "Critical" }), 0); err != nil {
		t.Errorf("a severity in another case: %v", err)
	}
}

// humanize uses metric prefixes as vmalert's; title upper-cases a rune; a range over a number is not run;
// a template that writes more than maxRendered bytes is used as written.
func TestTemplateSafety(t *testing.T) {
	for v, want := range map[float64]string{12345: "12.35k", 0: "0", 1.5e9: "1.5G", 0.001234: "1.234m", -2500: "-2.5k"} {
		equal(t, humanize(v), want, fmt.Sprint(v))
	}
	equal(t, title("éclair au café"), "Éclair Au Café", "title")
	r := mustRule(t, rendered("s", func(r *amdv1.RenderedLogRule) {
		r.Annotations = map[string]string{
			"loop":  "{{ range 200000000 }}{{ end }}",
			"loop2": "{{ if true }}{{ range $i := 9 }}x{{ end }}{{ end }}",
			"long":  `{{ range $labels }}{{ . }}{{ . }}{{ . }}{{ . }}{{ . }}{{ . }}{{ . }}{{ . }}{{ end }}`,
			"ok":    "{{ $value }}",
		}
	}))
	equal(t, len(r.templateErrors), 2, "templates refused")
	got := r.render("annotation", r.annotations, templateData{Labels: map[string]string{"a": strings.Repeat("x", 1000)}, Value: 3})
	equal(t, got["loop"], "{{ range 200000000 }}{{ end }}", "a range over a number")
	equal(t, got["long"], r.raw["annotation/long"], "a template writing past the bound")
	equal(t, got["ok"], "3", "a template within the bound")
}

func TestGroupLabels(t *testing.T) {
	equal(t, lineLabels(&Line{WorkloadUID: "w", NodeName: "n", Namespace: "ns", PodName: "p", ContainerName: "c"}),
		map[string]string{"workload": "w", "node": "n"}, "a workload's line")
	equal(t, lineLabels(&Line{Namespace: "ns", PodName: "p", ContainerName: "c"}),
		map[string]string{"namespace": "ns", "pod": "p", "container": "c"}, "a line of no workload")
	equal(t, eventGroup{namespace: "ns", pod: "p", podUID: "u", kind: "Pod", name: "p"}.labels(),
		map[string]string{"namespace": "ns", "pod": "p", "pod_uid": "u"}, "a pod's event")
	node := eventGroup{kind: "Node", name: "n1"}
	equal(t, node.labels(), map[string]string{"involved_kind": "Node", "involved_name": "n1", "node": "n1"}, "a node's event")
	equal(t, node.node(), "n1", "node")
	equal(t, eventGroup{kind: "Pod", name: "p"}.node(), "", "a pod's node")
	if groupKey(map[string]string{"a": "1", "b": "2"}) != groupKey(map[string]string{"b": "2", "a": "1"}) ||
		groupKey(map[string]string{"a": "1"}) == groupKey(map[string]string{"a": "2"}) {
		t.Error("groupKey does not depend on the labels alone")
	}
}

func TestConfigValidate(t *testing.T) {
	ok := DefaultConfig()
	ok.Namespace = "ns"
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"namespace":      func(c *Config) { c.Namespace = "" },
		"configmap":      func(c *Config) { c.ConfigMap = "" },
		"interval":       func(c *Config) { c.Interval = 0 },
		"flush too slow": func(c *Config) { c.FlushInterval = c.Interval },
		"max rows":       func(c *Config) { c.MaxEventRows = 0 },
	} {
		c := ok
		change(&c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if !strings.Contains(DefaultConfig().ConfigMap, "log-rules") {
		t.Error("default ConfigMap")
	}
}
