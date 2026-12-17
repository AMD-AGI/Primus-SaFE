/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The part of a workload's intent, workload_intent.result, the scraper reads: whether the workload
// serves inference, with which framework, on which port, and how to collect from it. The JSON
// names are those Robust's intent analysis writes.

// Category is what the workload does.
type Category string

const (
	CategoryInference Category = "inference"
	CategoryServing   Category = "serving"
)

// IntentResult is the analysis of a workload, as far as the scraper uses it.
type IntentResult struct {
	Category   Category         `json:"category,omitempty"`
	Inference  *InferenceDetail `json:"inference,omitempty"`
	Collection *CollectionPlan  `json:"collection,omitempty"`
}

// InferenceDetail describes the serving process. Topology is empty for a single serving process;
// "pd" means dispatch requires both a prefill pool and a decode pool.
type InferenceDetail struct {
	ServingFramework string `json:"serving_framework,omitempty"`
	Port             int    `json:"port,omitempty"`
	Topology         string `json:"topology,omitempty"`
}

const (
	InferenceTopologyPD    = "pd"
	DiscoveryKindPDWorkers = "pd_workers"
)

// CollectionPlan is how an inference workload exposes metrics and logs.
type CollectionPlan struct {
	Metrics   []MetricCollection    `json:"metrics,omitempty"`
	Logs      []LogCollection       `json:"logs,omitempty"`
	Discovery []DiscoveryCollection `json:"discovery,omitempty"`
}

type MetricCollection struct {
	Scheme string            `json:"scheme,omitempty"`
	Host   string            `json:"host,omitempty"`
	Port   int               `json:"port,omitempty"`
	Path   string            `json:"path,omitempty"`
	Names  map[string]string `json:"names,omitempty"`
}

// DiscoveryCollection is an extra scrape for cluster state /metrics does not expose, such as the
// prefill/decode worker list on a PD router. Role, when set, limits it to instances of that role.
type DiscoveryCollection struct {
	Kind      string `json:"kind,omitempty"`
	Role      string `json:"role,omitempty"`
	RunOnRole string `json:"run_on_role,omitempty"`
	Scheme    string `json:"scheme,omitempty"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
	Path      string `json:"path,omitempty"`
}

type LogCollection struct {
	Paths    []string     `json:"paths,omitempty"`
	Patterns []LogPattern `json:"patterns,omitempty"`
}

type LogPattern struct {
	Name     string `json:"name,omitempty"`
	Match    string `json:"match,omitempty"`
	Severity string `json:"severity,omitempty"`
}

var (
	tokenPattern     = regexp.MustCompile(`\S+`)
	base64ArgPattern = regexp.MustCompile(`^[A-Za-z0-9+/]{40,}={0,2}$`)
)

// decodeWrappedArgs expands base64-encoded arguments in place: launcher wrappers pass the real
// command as one base64 argument. A token is decoded only when it decodes to printable text with
// a path, flag or argument separator, as Robust's intent analysis does, so the two agree on what a
// command says.
func decodeWrappedArgs(cmd string) string {
	return tokenPattern.ReplaceAllStringFunc(cmd, func(token string) string {
		stripped := strings.Trim(token, `'"`)
		if !base64ArgPattern.MatchString(stripped) {
			return token
		}
		decoded, err := base64.StdEncoding.DecodeString(stripped)
		if err != nil {
			return token
		}
		text := string(decoded)
		if !utf8.ValidString(text) || strings.IndexFunc(text, isControlRune) >= 0 {
			return token
		}
		if !strings.ContainsAny(text, " /-") {
			return token
		}
		return text
	})
}

func isControlRune(r rune) bool {
	return r < 0x20 && r != '\t' && r != '\n' && r != '\r'
}
