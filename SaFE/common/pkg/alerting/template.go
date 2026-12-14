/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alerting holds what the alert center's parts share: rendering a NotificationTemplate.
package alerting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/template"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// maxRenderedBytes bounds what one template may render, so a template cannot make a notification of any size.
const maxRenderedBytes = 256 << 10

// TemplateData is what a NotificationTemplate renders from: the variables of section 15 of the alert center's
// interface document. Times are RFC 3339 in UTC.
type TemplateData struct {
	// Title is the notification's headline, saying whether the alert fires or has resolved.
	Title     string
	AlertName string
	Severity  string
	// SeverityColor is the accent colour of a card: the severity's, or good once the alert has resolved.
	SeverityColor string
	// Status is firing or resolved.
	Status string
	// Source is what raised the alert: a metric rule, a log rule or a node check.
	Source       string
	Cluster      string
	NodeName     string
	WorkloadID   string
	Component    string
	SubjectKey   string
	SubjectTitle string
	SubjectValue string
	Message      string
	FiredAt      string
	// SentAt is when the notification was rendered, which can be later than FiredAt.
	SentAt      string
	Labels      map[string]string
	Annotations map[string]string
}

// SeverityColor is the accent colour of a notification card for an alert of severity in status, in the colour
// names Teams' adaptive cards use.
func SeverityColor(severity, status string) string {
	if status == "resolved" {
		return "good"
	}
	switch v1.AlertSeverity(severity) {
	case v1.AlertSeverityCritical:
		return "attention"
	case v1.AlertSeverityWarning:
		return "warning"
	default:
		return "accent"
	}
}

// SampleData is the built-in alert a template is checked and previewed with. Its values hold quotes, backslashes,
// newlines and non-ASCII characters, so a json template that prints one without | json fails the check.
func SampleData() TemplateData {
	return TemplateData{
		Title:         `[FIRING] gpu-hang on "gpu942b"`,
		AlertName:     "gpu-hang",
		Severity:      string(v1.AlertSeverityCritical),
		SeverityColor: SeverityColor(string(v1.AlertSeverityCritical), "firing"),
		Status:        "firing",
		Source:        "metric rule",
		Cluster:       "cluster-a",
		NodeName:      "gpu942b",
		WorkloadID:    "train-x7k2p",
		Component:     "gpu",
		SubjectKey:    "node",
		SubjectTitle:  "Node",
		SubjectValue:  "gpu942b",
		Message:       "GPU 3 stopped answering \"ping\";\nthe driver logged C:\\reset — ГПУ 3",
		FiredAt:       "2026-12-20T08:00:00Z",
		SentAt:        "2026-12-20T08:00:30Z",
		Labels:        map[string]string{"alertname": "gpu-hang", "node": "gpu942b", "gpu": "3"},
		Annotations:   map[string]string{"summary": "GPU hang on \"gpu942b\""},
	}
}

// SampleResolvedData is the other end of what a template meets: a resolved alert of a rule with no subject,
// on no node or workload, with no message, labels or annotations. A template that renders both samples
// handles the branch on Status and the fields an alert may leave empty.
func SampleResolvedData() TemplateData {
	return TemplateData{
		Title:         "[RESOLVED] disk-full",
		AlertName:     "disk-full",
		Severity:      string(v1.AlertSeverityWarning),
		SeverityColor: SeverityColor(string(v1.AlertSeverityWarning), "resolved"),
		Status:        "resolved",
		Source:        "log rule",
		Cluster:       "cluster-a",
		FiredAt:       "2026-12-20T08:00:00Z",
		SentAt:        "2026-12-20T09:00:00Z",
	}
}

// Samples are the alerts a template is checked against before it is admitted.
func Samples() []TemplateData { return []TemplateData{SampleData(), SampleResolvedData()} }

// templateFuncs are the functions a template may call besides Go templates' own.
var templateFuncs = template.FuncMap{"json": jsonString}

// jsonString prints v as a JSON value: a string quoted and escaped, so it can stand in a JSON document as is.
func jsonString(v any) string {
	// TemplateData holds only strings and maps of strings, which always encode.
	b, _ := json.Marshal(v)
	return string(b)
}

// Render renders a template's body from data. With the json format the result must be valid JSON; the error then
// says where it is not.
func Render(format v1.NotificationTemplateFormat, body string, data TemplateData) (string, error) {
	tmpl, err := template.New("notification").Option("missingkey=zero").Funcs(templateFuncs).Parse(body)
	if err != nil {
		return "", fmt.Errorf("the template does not parse: %w", err)
	}
	var out limitedBuffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("the template does not render: %w", err)
	}
	rendered := out.String()
	if format == v1.NotificationTemplateJSON {
		if err := checkJSON(rendered); err != nil {
			return rendered, err
		}
	}
	return rendered, nil
}

// checkJSON reports where s is not valid JSON, as line and column.
func checkJSON(s string) error {
	var v any
	err := json.Unmarshal([]byte(s), &v)
	if err == nil {
		return nil
	}
	at := 0
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		at = int(syntax.Offset) - 1
	}
	line, col := position(s, at)
	return fmt.Errorf("the rendered template is not valid JSON at line %d, column %d: %v", line, col, err)
}

// position is the 1-based line and column of the byte at index i of s.
func position(s string, i int) (int, int) {
	i = max(0, min(i, len(s)))
	before := s[:i]
	return strings.Count(before, "\n") + 1, i - strings.LastIndex(before, "\n")
}

// errTooLarge is returned when a template renders more than maxRenderedBytes.
var errTooLarge = fmt.Errorf("the template renders more than %d bytes", maxRenderedBytes)

// limitedBuffer is a buffer that refuses to grow past maxRenderedBytes.
type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxRenderedBytes {
		return 0, errTooLarge
	}
	return b.Buffer.Write(p)
}
