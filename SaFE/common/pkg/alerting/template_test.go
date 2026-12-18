/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// A json template that prints its variables with | json renders valid JSON from the sample, whose values hold quotes,
// newlines and non-ASCII characters; one that prints them raw is refused, and the error says where.
func TestRenderJSONEscapesTheVariables(t *testing.T) {
	good := `{"type":"AdaptiveCard","body":[{"type":"TextBlock","text":{{ .Title | json }}},` +
		`{"type":"TextBlock","text":{{ .Message | json }},"color":{{ .SeverityColor | json }}},` +
		`{"type":"TextBlock","text":{{ index .Labels "node" | json }}}]}`
	out, err := Render(v1.NotificationTemplateJSON, good, SampleData())
	if err != nil {
		t.Fatal(err)
	}
	var card struct {
		Body []struct{ Text, Color string } `json:"body"`
	}
	if err := json.Unmarshal([]byte(out), &card); err != nil || len(card.Body) != 3 ||
		card.Body[0].Text != SampleData().Title || card.Body[1].Text != SampleData().Message ||
		card.Body[1].Color != "attention" || card.Body[2].Text != "gpu942b" {
		t.Fatalf("rendered %s: %+v, %v", out, card, err)
	}

	_, err = Render(v1.NotificationTemplateJSON, `{"text":"{{ .Message }}"}`, SampleData())
	if err == nil || !strings.Contains(err.Error(), "not valid JSON at line 1, column") {
		t.Fatalf("a raw variable in a json template: %v", err)
	}
	_, err = Render(v1.NotificationTemplateJSON, "{\n\"a\": 1,\n}", SampleData())
	if err == nil || !strings.Contains(err.Error(), "line 3, column 1") {
		t.Fatalf("the position of the error: %v", err)
	}
}

// The resolved sample leaves every optional field empty: a template that prints a label raw renders from the
// firing sample and not from it.
func TestTheSamplesCoverBothStatusesAndEmptyFields(t *testing.T) {
	samples := Samples()
	if len(samples) != 2 || samples[0].Status != "firing" || samples[1].Status != "resolved" {
		t.Fatalf("samples = %+v", samples)
	}
	r := samples[1]
	if r.NodeName != "" || r.Message != "" || r.SubjectKey != "" || len(r.Labels) != 0 || len(r.Annotations) != 0 ||
		r.SeverityColor != "good" {
		t.Errorf("resolved sample = %+v", r)
	}
	body := `{"gpu": {{ .Labels.gpu }}}`
	if _, err := Render(v1.NotificationTemplateJSON, body, samples[0]); err != nil {
		t.Errorf("firing: %v", err)
	}
	if _, err := Render(v1.NotificationTemplateJSON, body, samples[1]); err == nil {
		t.Error("a raw label rendered from the resolved sample")
	}
}

func TestRenderText(t *testing.T) {
	out, err := Render(v1.NotificationTemplateText, "{{ .AlertName }} on {{ .NodeName }}: {{ .Missing }}", SampleData())
	if err == nil || !strings.Contains(err.Error(), "does not render") {
		t.Fatalf("an unknown field: %q, %v", out, err)
	}
	out, err = Render(v1.NotificationTemplateText, `{{ .AlertName }} on {{ index .Labels "nope" }}.`, SampleData())
	if err != nil || out != "gpu-hang on ." {
		t.Fatalf("text: %q, %v", out, err)
	}
}

func TestRenderRefusesWhatDoesNotParseOrGrowsTooLarge(t *testing.T) {
	if _, err := Render(v1.NotificationTemplateText, "{{ .AlertName ", SampleData()); err == nil ||
		!strings.Contains(err.Error(), "does not parse") {
		t.Errorf("unparsable: %v", err)
	}
	huge := `{{ range $i := .Labels }}{{ printf "%0100000d" 1 }}{{ end }}`
	if _, err := Render(v1.NotificationTemplateText, huge, SampleData()); err == nil ||
		!strings.Contains(err.Error(), "renders more than") {
		t.Errorf("too large: %v", err)
	}
	for name, body := range map[string]string{
		"a body over the bound":      strings.Repeat("x", maxBodyBytes+1),
		"a range over a number":      `{{ if .Labels }}{{ range 1000000000 }}{{ end }}{{ end }}`,
		"a range over a number by $": `{{ range $i := 9 }}{{ end }}`,
		"nested ranges":              `{{ range .Labels }}{{ range $.Labels }}{{ if eq . "x" }}{{ end }}{{ end }}{{ end }}`,
		"a range over the dot":       `{{ with 300000000 }}{{ range . }}{{ end }}{{ end }}`,
		"an explicit argument index": `{{ printf "%[1]*[2]d" 1000000 1 }}`,
		"print of many large values": `{{ $a := printf "%0200000d" 1 }}{{ print $a $a $a $a $a $a $a $a }}`,
		"js of a large value":        `{{ $a := printf "%0100000d" 1 }}{{ js $a }}`,
		"a template call":            `{{ define "a" }}{{ range $.Labels }}{{ template "a" $ }}{{ end }}{{ end }}{{ template "a" . }}`,
		"a doubled variable":         `{{ $a := "xxxxxxxxxxxxxxxx" }}` + strings.Repeat(`{{ $a = printf "%s%s" $a $a }}`, 20),
		"a variable escaped again":   `{{ $a := "\"" }}` + strings.Repeat(`{{ $a = json $a }}`, 30),
		"a range over a variable":    `{{ $n := 300000000 }}{{ range $n }}{{ end }}`,
		"a range over a function":    `{{ range (len .Labels) }}{{ end }}`,
		"padded printf verbs":        `{{ printf "` + strings.Repeat("%0262144d", 400) + `" 1 }}`,
		"a width from an argument":   `{{ printf "%*d" 1000000 1 }}`,
		"many results kept":          strings.Repeat(`{{ $v := printf "%0200000d" 1 }}`, 10),
	} {
		if _, err := Render(v1.NotificationTemplateText, body, SampleData()); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
	if out, err := Render(v1.NotificationTemplateText, `{{ range .Labels }}{{ if eq . "3" }}three{{ end }}{{ end }}`, SampleData()); err != nil ||
		out != "three" {
		t.Errorf("one range with a comparison: %q, %v", out, err)
	}
	if out, err := Render(v1.NotificationTemplateText, `{{ range $k, $v := .Labels }}{{ $k }}{{ end }}|{{ printf "%5s|%.2f" "x" 1.5 }}`,
		SampleData()); err != nil || out != "alertnamegpunode|    x|1.50" {
		t.Errorf("a range over a field and a printf with widths: %q, %v", out, err)
	}
	if out, err := Render(v1.NotificationTemplateText, `{{ printf "%s/%d" .AlertName 3 }} {{ html "<b>" }} {{ print 1 2 }}`,
		SampleData()); err != nil || out != "gpu-hang/3 &lt;b&gt; 1 2" {
		t.Errorf("the bounded built-ins: %q, %v", out, err)
	}
	out, err := Render(v1.NotificationTemplateText, `{{ json .Labels.gpu }} {{ json .Annotations }}`, SampleData())
	if err != nil || out != `"3" {"summary":"GPU hang on \"gpu942b\""}` {
		t.Errorf("json of a label and a map: %q, %v", out, err)
	}
}

func TestSeverityColor(t *testing.T) {
	for _, c := range []struct{ severity, status, want string }{
		{"critical", "firing", "attention"},
		{"warning", "firing", "warning"},
		{"info", "firing", "accent"},
		{"critical", "resolved", "good"},
	} {
		if got := SeverityColor(c.severity, c.status); got != c.want {
			t.Errorf("SeverityColor(%s, %s) = %s, want %s", c.severity, c.status, got, c.want)
		}
	}
}

func TestPosition(t *testing.T) {
	for _, c := range []struct{ i, line, col int }{{99, 2, 3}, {-1, 1, 1}, {0, 1, 1}, {3, 2, 1}} {
		if l, col := position("ab\ncd", c.i); l != c.line || col != c.col {
			t.Errorf("position(%d) = %d:%d, want %d:%d", c.i, l, col, c.line, c.col)
		}
	}
}

// printf refuses padded verbs from their widths before it builds them: refusing after building would allocate what
// the verbs ask for first.
func TestPrintfIsRefusedBeforeItBuilds(t *testing.T) {
	body := `{{ printf "` + strings.Repeat("%0262144d", 400) + `" 1 }}`
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := Render(v1.NotificationTemplateText, body, SampleData()); err == nil {
		t.Fatal("rendered")
	}
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 32<<20 {
		t.Errorf("the refused printf allocated %d MiB", grown>>20)
	}
}
