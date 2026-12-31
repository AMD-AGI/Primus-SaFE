/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
	"unicode"
	"unicode/utf8"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
)

// maxWindow bounds how far back a rule counts, as the AlertRule webhook does.
const maxWindow = 24 * time.Hour

// reservedLabels are set here: alertname is the rule's name. cluster, rule and severity, which the webhook refuses
// in a rule, are rendered by the alert controller and taken as they come.
var reservedLabels = []string{"alertname"}

// rule is a log rule ready to match.
type rule struct {
	name string
	// id is the rule's name and a hash of what it matches: the key of its counts, so a rule whose
	// pattern changes, or one deleted and created again under its name, does not count the old matches.
	id        string
	severity  string
	source    amdv1.LogRuleSource
	field     string
	pattern   string
	threshold int
	window    time.Duration
	// regex is the pattern of a regex rule; a contains rule matches lower, the pattern in lower case,
	// in the field in lower case, as Robust's ILIKE did.
	regex *regexp.Regexp
	lower string

	labels      map[string]*template.Template
	annotations map[string]*template.Template
	// raw are the values of the labels and annotations as written, by "label/<name>" and
	// "annotation/<name>": used as they are when the template does not parse or run here.
	raw map[string]string
	// templateErrors are the templates used as written, and why.
	templateErrors []string
}

// maxNameLen is the longest rule name the alerts module stores.
const maxNameLen = 255

// labelName is what a Prometheus label name may be.
var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// compileRule reads the rule a key of the ConfigMap holds. A window shorter than minWindow, the
// evaluation interval and the flush interval, would miss the matches written between two evaluations.
func compileRule(key, data string, minWindow time.Duration) (*rule, error) {
	var in amdv1.RenderedLogRule
	if err := json.Unmarshal([]byte(data), &in); err != nil {
		return nil, fmt.Errorf("not a rendered log rule: %v", err)
	}
	r := &rule{
		name:      in.Name,
		severity:  string(in.Severity),
		source:    in.Source,
		field:     in.TargetField,
		pattern:   in.Pattern,
		threshold: int(in.Threshold),
		window:    in.Window.Duration,
		raw:       map[string]string{},
	}
	if r.name == "" {
		r.name = key
	}
	if len(r.name) > maxNameLen {
		return nil, fmt.Errorf("name is longer than %d bytes", maxNameLen)
	}
	if r.severity == "" {
		r.severity = string(amdv1.AlertSeverityWarning)
	}
	switch amdv1.AlertSeverity(strings.ToLower(r.severity)) {
	case amdv1.AlertSeverityCritical, amdv1.AlertSeverityWarning, amdv1.AlertSeverityInfo:
	default:
		return nil, fmt.Errorf("severity %q is not critical, warning or info", r.severity)
	}
	for k := range in.Labels {
		if !labelName.MatchString(k) {
			return nil, fmt.Errorf("label name %q is not a Prometheus label name", k)
		}
	}
	fields, ok := amdv1.LogRuleFields[r.source]
	if !ok {
		return nil, fmt.Errorf("source %q is not event, container or kernel", r.source)
	}
	if r.field == "" {
		r.field = fields[0]
	}
	if !slices.Contains(fields, r.field) {
		return nil, fmt.Errorf("field %q is not one of %s", r.field, strings.Join(fields, ", "))
	}
	if r.pattern == "" {
		return nil, fmt.Errorf("no pattern")
	}
	switch in.PatternType {
	case amdv1.LogPatternRegex:
		re, err := regexp.Compile(r.pattern)
		if err != nil {
			return nil, fmt.Errorf("pattern is not a regular expression: %v", err)
		}
		r.regex = re
	case amdv1.LogPatternContains, "":
		r.lower = strings.ToLower(r.pattern)
	default:
		return nil, fmt.Errorf("pattern type %q is not contains or regex", in.PatternType)
	}
	if r.threshold == 0 {
		r.threshold = 1
	}
	if r.threshold < 0 {
		return nil, fmt.Errorf("threshold %d is negative", r.threshold)
	}
	if r.window <= 0 || r.window > maxWindow {
		return nil, fmt.Errorf("window %s is not in (0, %s]", r.window, maxWindow)
	}
	if r.window < minWindow {
		return nil, fmt.Errorf("window %s is below %s, the evaluation interval and the flush interval: matches between two evaluations would not be counted",
			r.window, minWindow)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{string(r.source), r.field, string(in.PatternType), r.pattern}, "\x00")))
	r.id = r.name + "@" + hex.EncodeToString(sum[:])[:12]
	r.labels = r.parseTemplates(in.Labels, "label")
	r.annotations = r.parseTemplates(in.Annotations, "annotation")
	return r, nil
}

// matches reports whether the rule matches s; lower is s in lower case, or "" to have it lowered here,
// so a line is lowered once for every contains rule.
func (r *rule) matches(s, lower string) bool {
	if r.regex != nil {
		return r.regex.MatchString(s)
	}
	if lower == "" {
		lower = strings.ToLower(s)
	}
	return strings.Contains(lower, r.lower)
}

// templateVariables are the variables vmalert defines for a rule's labels and annotations; a log rule's
// alert has a value, its number of matches, and labels; the others are empty.
const templateVariables = `{{$labels := .Labels}}{{$value := .Value}}{{$expr := .Expr}}{{$externalLabels := .ExternalLabels}}` +
	`{{$externalURL := .ExternalURL}}{{$alertID := .AlertID}}{{$groupID := .GroupID}}{{$activeAt := .ActiveAt}}` +
	`{{$for := .For}}{{$isPartial := .IsPartial}}`

type templateData struct {
	Labels         map[string]string
	Value          float64
	Expr           string
	ExternalLabels map[string]string
	ExternalURL    string
	AlertID        string
	GroupID        string
	ActiveAt       time.Time
	For            time.Duration
	IsPartial      bool
}

// templateFuncs are the vmalert template functions that make sense for a log alert. A template calling
// another one does not parse here and is used as written.
var templateFuncs = template.FuncMap{
	"toUpper": strings.ToUpper,
	"toLower": strings.ToLower,
	"title":   title,
	"match":   regexp.MatchString,
	"reReplaceAll": func(pattern, repl, text string) string {
		return regexp.MustCompile(pattern).ReplaceAllString(text, repl)
	},
	"humanize": func(v any) (string, error) {
		f, err := toFloat(v)
		return humanize(f), err
	},
	"humanizePercentage": func(v any) (string, error) {
		f, err := toFloat(v)
		return strconv.FormatFloat(f*100, 'g', 4, 64) + "%", err
	},
	"humanizeDuration": func(v any) (string, error) {
		f, err := toFloat(v)
		return time.Duration(f * float64(time.Second)).String(), err
	},
	"quotesEscape": func(s string) string { return strings.ReplaceAll(s, `"`, `\"`) },
	"jsonEscape": func(s string) string {
		b, _ := json.Marshal(s)
		return string(b[1 : len(b)-1])
	},
	"pathEscape":  url.PathEscape,
	"queryEscape": url.QueryEscape,
	"stripPort": func(hostPort string) string {
		if host, _, err := net.SplitHostPort(hostPort); err == nil {
			return host
		}
		return hostPort
	},
	"stripDomain": func(host string) string {
		if net.ParseIP(host) != nil {
			return host
		}
		name, _, _ := strings.Cut(host, ".")
		return name
	},
}

// toFloat reads a template value as a number, as vmalert's functions take one.
func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int:
		return float64(x), nil
	case string:
		return strconv.ParseFloat(x, 64)
	default:
		return 0, fmt.Errorf("%v is not a number", v)
	}
}

// humanize is vmalert's (Prometheus') humanize: a number with a metric prefix, 12345 as 12.35k.
func humanize(v float64) string {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Sprintf("%.4g", v)
	}
	prefix := ""
	if math.Abs(v) >= 1 {
		for _, p := range []string{"k", "M", "G", "T", "P", "E", "Z", "Y"} {
			if math.Abs(v) < 1000 {
				break
			}
			prefix, v = p, v/1000
		}
		return fmt.Sprintf("%.4g%s", v, prefix)
	}
	for _, p := range []string{"m", "u", "n", "p", "f", "a", "z", "y"} {
		if math.Abs(v) >= 1 {
			break
		}
		prefix, v = p, v*1000
	}
	return fmt.Sprintf("%.4g%s", v, prefix)
}

// title upper-cases the first letter of each word, a rune and not a byte.
func title(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		r, size := utf8.DecodeRuneInString(w)
		words[i] = string(unicode.ToUpper(r)) + w[size:]
	}
	return strings.Join(words, " ")
}

// maxRendered bounds what a template writes: the alerts module keeps 4096 bytes of a value anyway.
const maxRendered = 4096

var errRenderTooLong = fmt.Errorf("the template writes more than %d bytes", maxRendered)

// cappedBuffer fails a write past maxRendered, which stops the template there.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxRendered {
		return 0, errRenderTooLong
	}
	return b.Buffer.Write(p)
}

func (r *rule) parseTemplates(values map[string]string, kind string) map[string]*template.Template {
	out := map[string]*template.Template{}
	for k, v := range values {
		if kind == "label" && slices.Contains(reservedLabels, k) {
			continue
		}
		r.raw[kind+"/"+k] = v
		t, err := template.New(k).Funcs(templateFuncs).Option("missingkey=zero").Parse(templateVariables + v)
		if err == nil {
			err = refuseNumberRange(t.Tree.Root)
		}
		if err != nil {
			r.templateErrors = append(r.templateErrors, fmt.Sprintf("%s %s: %v", kind, k, err))
			continue
		}
		out[k] = t
	}
	sort.Strings(r.templateErrors)
	return out
}

// refuseNumberRange refuses a range over a number, which runs that many times (Go 1.24) and could hold
// the evaluation of every rule, or the replica's memory, whatever it writes.
func refuseNumberRange(n parse.Node) error {
	switch x := n.(type) {
	case *parse.ListNode:
		if x == nil {
			return nil
		}
		for _, c := range x.Nodes {
			if err := refuseNumberRange(c); err != nil {
				return err
			}
		}
	case *parse.RangeNode:
		if x.Pipe != nil {
			for _, cmd := range x.Pipe.Cmds {
				for _, arg := range cmd.Args {
					if _, ok := arg.(*parse.NumberNode); ok {
						return fmt.Errorf("range over a number")
					}
				}
			}
		}
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	case *parse.IfNode:
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	case *parse.WithNode:
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	}
	return nil
}

// render expands the values of kind with data; one that does not parse or run, or writes more than
// maxRendered bytes, is used as written.
func (r *rule) render(kind string, templates map[string]*template.Template, data templateData) map[string]string {
	out := map[string]string{}
	for k, v := range r.raw {
		name, ok := strings.CutPrefix(k, kind+"/")
		if !ok {
			continue
		}
		out[name] = v
		if t := templates[name]; t != nil {
			var b cappedBuffer
			if err := t.Execute(&b, data); err == nil {
				out[name] = b.String()
			}
		}
	}
	return out
}

// alert is the alert of a group that matched count times. labels name the group; workload and node
// are what it is about.
func (r *rule) alert(labels map[string]string, workload, node string, count int, last string) alerts.LogAlert {
	data := templateData{Labels: copyMap(labels), Value: float64(count), Expr: r.pattern}
	final := copyMap(labels)
	for k, v := range r.render("label", r.labels, data) {
		if v != "" {
			final[k] = v
		}
	}
	data.Labels = final
	annotations := r.render("annotation", r.annotations, data)
	message := ""
	if annotations["summary"] == "" && annotations["description"] == "" {
		message = fmt.Sprintf("Log rule %s matched %d times in %s (threshold %d)", r.name, count, r.window, r.threshold)
		if last != "" {
			message += ": " + last
		}
	}
	return alerts.LogAlert{
		RuleName:    r.name,
		Severity:    r.severity,
		NodeName:    node,
		WorkloadID:  workload,
		Namespace:   final["namespace"],
		Pod:         final["pod"],
		Message:     message,
		Labels:      final,
		Annotations: annotations,
	}
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// groupKey identifies a group by its labels.
func groupKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\x00", k, labels[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// ruleSet is the rules of the ConfigMap by source, the keys that do not hold a rule, and the templates
// of the rules that are used as written.
type ruleSet struct {
	version        string
	events         []*rule
	lines          []*rule
	invalid        map[string]string
	templateErrors map[string][]string
}

// compileRules reads the rules of the ConfigMap. A key whose rule has the name of an earlier key's is
// left out: the two would share their counts.
func compileRules(version string, data map[string]string, minWindow time.Duration) *ruleSet {
	s := &ruleSet{version: version, invalid: map[string]string{}, templateErrors: map[string][]string{}}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	names := map[string]string{}
	for _, k := range keys {
		r, err := compileRule(k, data[k], minWindow)
		if err == nil {
			if first, ok := names[r.name]; ok {
				err = fmt.Errorf("rule %q is also key %s", r.name, first)
			}
		}
		if err != nil {
			s.invalid[k] = err.Error()
			continue
		}
		names[r.name] = k
		if len(r.templateErrors) > 0 {
			s.templateErrors[k] = r.templateErrors
		}
		if r.source == amdv1.LogRuleEvent {
			s.events = append(s.events, r)
		} else {
			s.lines = append(s.lines, r)
		}
	}
	return s
}
