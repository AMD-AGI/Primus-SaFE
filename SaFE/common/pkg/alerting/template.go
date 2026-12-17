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
	"text/template/parse"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// maxRenderedBytes bounds what one template may render, so a template cannot make a notification of any size, and
// what each function that builds a string may return. maxBodyBytes bounds the template itself, and maxRangeDepth
// how deeply its ranges nest: one level over a map of at most 64 entries runs the body that many times, which the
// body's size bounds in turn; nested ranges would multiply it.
const (
	maxRenderedBytes = 256 << 10
	maxBodyBytes     = 64 << 10
	maxRangeDepth    = 1
)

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

// maxFuncBytes is the budget of one render for the strings its functions build, all calls together: results kept in
// variables are never written, so the output bound alone does not hold the heap.
const maxFuncBytes = 1 << 20

// renderFuncs are the functions one render may call besides Go templates' own. The built-in functions that build a
// string are replaced by ones that draw on the render's budget of maxFuncBytes: a variable doubled by printf, escaped
// again and again, or many large results kept in variables would otherwise grow the heap before anything is written.
func renderFuncs() template.FuncMap {
	b := &funcBudget{left: maxFuncBytes}
	// call charges what f may build from args, factor times their size, before f runs, then charges its result.
	call := func(factor int, f func(...any) string) func(...any) (string, error) {
		return func(args ...any) (string, error) {
			if err := b.precharge(factor, args...); err != nil {
				return "", err
			}
			return b.take(f(args...))
		}
	}
	return template.FuncMap{
		"json": func(v any) (string, error) {
			if err := b.precharge(escapeFactor, v); err != nil {
				return "", err
			}
			return b.take(jsonString(v))
		},
		"print":    call(1, fmt.Sprint),
		"println":  call(1, fmt.Sprintln),
		"printf":   b.printf,
		"html":     call(escapeFactor, template.HTMLEscaper),
		"js":       call(escapeFactor, template.JSEscaper),
		"urlquery": call(escapeFactor, template.URLQueryEscaper),
	}
}

// escapeFactor is how many times its input an escaping function can write at most: a byte becomes "\u003c".
const escapeFactor = 6

// argSize is an upper estimate of what printing v writes: a string's length, a map or slice of strings' contents with
// their separators, and a short constant for anything else, as a number or a bool.
func argSize(v any) int {
	switch x := v.(type) {
	case string:
		return len(x)
	case map[string]string:
		n := 2
		for k, s := range x {
			n += len(k) + len(s) + 2
		}
		return n
	case []string:
		n := 2
		for _, s := range x {
			n += len(s) + 1
		}
		return n
	}
	return 32
}

// errStringTooLarge is returned once a function's result would pass a render's budget or maxRenderedBytes.
var errStringTooLarge = fmt.Errorf("the template's functions build more than %d bytes", maxFuncBytes)

// funcBudget is what is left of a render's budget for the strings its functions build.
type funcBudget struct{ left int }

// precharge refuses a call whose arguments, factor times their size, would pass maxRenderedBytes or what is left of
// the budget, before the call builds anything.
func (b *funcBudget) precharge(factor int, args ...any) error {
	n := 0
	for _, a := range args {
		if n += factor * argSize(a); n > maxRenderedBytes || n > b.left {
			return errStringTooLarge
		}
	}
	return nil
}

// take charges s to the budget, refusing it past maxRenderedBytes or what is left.
func (b *funcBudget) take(s string) (string, error) {
	if len(s) > maxRenderedBytes || len(s) > b.left {
		return "", errStringTooLarge
	}
	b.left -= len(s)
	return s, nil
}

// printf is fmt.Sprintf charged to the budget, with the result's size estimated before it is built from the format's
// widths and precisions and the arguments, so a padded verb cannot allocate past the budget first. A width or
// precision taken from an argument (*) and an explicit argument index ([n]), which would print one argument many
// times, are refused.
func (b *funcBudget) printf(format string, args ...any) (string, error) {
	if strings.IndexByte(format, '[') >= 0 {
		return "", fmt.Errorf("printf: an explicit argument index is not allowed")
	}
	estimate := len(format)
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		for i++; i < len(format) && strings.IndexByte("+-# 0", format[i]) >= 0; i++ {
		}
		for i < len(format) && (format[i] == '.' || format[i] == '*' || format[i] >= '0' && format[i] <= '9') {
			if format[i] == '*' {
				return "", fmt.Errorf("printf: a width or precision from an argument is not allowed")
			}
			n := 0
			for ; i < len(format) && format[i] >= '0' && format[i] <= '9'; i++ {
				if n = n*10 + int(format[i]-'0'); n > maxFuncBytes {
					return "", errStringTooLarge
				}
			}
			estimate += n
			if i < len(format) && format[i] == '.' {
				i++
			}
		}
	}
	for _, a := range args {
		estimate += argSize(a)
	}
	if estimate > maxRenderedBytes || estimate > b.left {
		return "", errStringTooLarge
	}
	return b.take(fmt.Sprintf(format, args...))
}

// CheckTree refuses what a template could run for long without writing: a range over anything but a field of the
// alert (a number, or a variable that may hold one, runs that many times from Go 1.22 on), ranges nested deeper than
// maxRangeDepth, and a call of a template (define, template, block), which could call itself inside a range.
func CheckTree(n parse.Node) error { return checkNode(n, 0) }

// rangesOverAField reports whether a range's pipeline is a field of the data or of the root ($.Labels): what a range
// may go over. Not the dot, which a with can set to a number.
func rangesOverAField(pipe *parse.PipeNode) bool {
	if pipe == nil || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	switch arg := pipe.Cmds[0].Args[0].(type) {
	case *parse.FieldNode:
		return true
	case *parse.VariableNode:
		return len(arg.Ident) > 1 && arg.Ident[0] == "$"
	}
	return false
}

// checkNode is CheckTree for n at a depth of ranges.
func checkNode(n parse.Node, depth int) error {
	switch x := n.(type) {
	case *parse.TemplateNode:
		return fmt.Errorf("calling a template is not allowed")
	case *parse.ListNode:
		if x == nil {
			return nil
		}
		for _, c := range x.Nodes {
			if err := checkNode(c, depth); err != nil {
				return err
			}
		}
	case *parse.RangeNode:
		if depth+1 > maxRangeDepth {
			return fmt.Errorf("ranges nested deeper than %d are not allowed", maxRangeDepth)
		}
		if x.Pipe != nil {
			for _, cmd := range x.Pipe.Cmds {
				for _, arg := range cmd.Args {
					if _, ok := arg.(*parse.NumberNode); ok {
						return fmt.Errorf("a range over a number is not allowed")
					}
				}
			}
		}
		if !rangesOverAField(x.Pipe) {
			return fmt.Errorf("a range must go over a field of the alert, as .Labels")
		}
		if err := checkNode(x.List, depth+1); err != nil {
			return err
		}
		return checkNode(x.ElseList, depth)
	case *parse.IfNode:
		if err := checkNode(x.List, depth); err != nil {
			return err
		}
		return checkNode(x.ElseList, depth)
	case *parse.WithNode:
		if err := checkNode(x.List, depth); err != nil {
			return err
		}
		return checkNode(x.ElseList, depth)
	}
	return nil
}

// jsonString prints v as a JSON value: a string quoted and escaped, so it can stand in a JSON document as is.
func jsonString(v any) string {
	// TemplateData holds only strings and maps of strings, which always encode.
	b, _ := json.Marshal(v)
	return string(b)
}

// Render renders a template's body from data. With the json format the result must be valid JSON; the error then
// says where it is not. A body over maxBodyBytes, or one CheckTree refuses, is not rendered.
func Render(format v1.NotificationTemplateFormat, body string, data TemplateData) (string, error) {
	if len(body) > maxBodyBytes {
		return "", fmt.Errorf("the template is longer than %d bytes", maxBodyBytes)
	}
	tmpl, err := template.New("notification").Option("missingkey=zero").Funcs(renderFuncs()).Parse(body)
	if err != nil {
		return "", fmt.Errorf("the template does not parse: %w", err)
	}
	for _, t := range tmpl.Templates() {
		if t.Tree == nil {
			continue
		}
		if err := CheckTree(t.Tree.Root); err != nil {
			return "", fmt.Errorf("the template does not parse: %w", err)
		}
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
