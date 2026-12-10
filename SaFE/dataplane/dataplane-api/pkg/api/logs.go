/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// Kinds of log search.
const (
	LogKindContainer = "container"
	LogKindKernel    = "kernel"
	LogKindEvent     = "event"
	LogKindService   = "service"
	LogKindProcess   = "process"
)

// LogKinds are the kinds POST /logs/search accepts.
var LogKinds = []string{LogKindContainer, LogKindKernel, LogKindEvent, LogKindService, LogKindProcess}

// DefaultIndexDateFormat is the day suffix fluent-bit's logstash format writes, e.g. node-2026.12.09.
const DefaultIndexDateFormat = "2006.01.02"

// LogIndex is where one kind of log is: daily indices named Prefix followed by the day, of which
// a search reads at most MaxRange back from its end.
type LogIndex struct {
	Prefix   string
	MaxRange time.Duration
}

// LogsConfig maps every kind to its indices.
type LogsConfig struct {
	DateFormat string
	Kinds      map[string]LogIndex
	// SearchTimeout is set as the timeout of every search body, so OpenSearch gives up on a
	// search whose answer could no longer arrive; none when 0.
	SearchTimeout time.Duration
}

// MaxLogRange bounds the range of a search of a kind whose MaxRange is 0.
const MaxLogRange = 90 * 24 * time.Hour

// LogSearchRequest is the body of POST /logs/search. Body is an OpenSearch _search body, sent as
// it is.
type LogSearchRequest struct {
	Kind  string          `json:"kind"`
	Start string          `json:"start"`
	End   string          `json:"end"`
	Body  json.RawMessage `json:"body"`
}

// LogSearchResponse is the body of a search: Result is OpenSearch's _search answer unchanged, and
// Start, End and Indices are the range and the daily indices searched. Start is later than asked
// when the range was longer than the kind's MaxRange.
type LogSearchResponse struct {
	Kind    string          `json:"kind"`
	Start   string          `json:"start"`
	End     string          `json:"end"`
	Indices []string        `json:"indices"`
	Result  json.RawMessage `json:"result,omitempty"`
	Meta
}

func (a *API) handleLogSearch(w http.ResponseWriter, r *http.Request) {
	var req LogSearchRequest
	if err := a.decodeBody(w, r, &req); err != nil {
		a.writeError(w, r, err)
		return
	}
	index, ok := a.cfg.Logs.Kinds[req.Kind]
	if !ok || index.Prefix == "" {
		a.writeError(w, r, invalidArgument("kind %q is not one of %s", req.Kind, strings.Join(LogKinds, ", ")))
		return
	}
	start, err := requiredTime("start", req.Start)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	end, err := requiredTime("end", req.End)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if end.Before(start) {
		a.writeError(w, r, invalidArgument("end %s is before start %s", req.End, req.Start))
		return
	}
	body := bytes.TrimSpace(req.Body)
	if len(body) == 0 || body[0] != '{' {
		a.writeError(w, r, invalidArgument("body must be an OpenSearch _search body, a JSON object"))
		return
	}
	body, err = checkSearchBody(body, a.cfg.Logs.SearchTimeout)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	maxRange := index.MaxRange
	if maxRange <= 0 {
		maxRange = MaxLogRange
	}
	if end.Sub(start) > maxRange {
		start = end.Add(-maxRange)
	}
	indices := DailyIndices(index.Prefix, a.dateFormat(), start, end)

	raw, err := a.stores.OpenSearch.Search(r.Context(), indices, body)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if !json.Valid(raw) {
		a.writeError(w, r, &store.Error{Store: store.OpenSearch, Err: errInvalidJSON})
		return
	}
	a.writeLogSearch(w, &LogSearchResponse{Kind: req.Kind, Start: formatTime(start), End: formatTime(end), Indices: indices}, raw)
}

// writeLogSearch answers a search with OpenSearch's answer spliced in as it is: encoding it again
// as a json.RawMessage would copy the largest buffer of the request once more.
func (a *API) writeLogSearch(w http.ResponseWriter, resp *LogSearchResponse, raw []byte) {
	resp.stamp(a.serverTime())
	resp.Result = nil
	// Strings only: it always encodes.
	head, _ := json.Marshal(resp)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(head[:len(head)-1])
	_, _ = w.Write([]byte(`,"result":`))
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte(`}`))
}

type constError string

func (e constError) Error() string { return string(e) }

const errInvalidJSON = constError("the answer is not JSON")

func requiredTime(name, s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, invalidArgument("%s is required", name)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, invalidArgument("%s %q is not an RFC 3339 time", name, s)
	}
	return t.UTC(), nil
}

func (a *API) dateFormat() string {
	if a.cfg.Logs.DateFormat != "" {
		return a.cfg.Logs.DateFormat
	}
	return DefaultIndexDateFormat
}

// DailyIndices names the index of every UTC day from start's to end's.
func DailyIndices(prefix, dateFormat string, start, end time.Time) []string {
	day := time.Date(start.UTC().Year(), start.UTC().Month(), start.UTC().Day(), 0, 0, 0, 0, time.UTC)
	var out []string
	for !day.After(end.UTC()) {
		out = append(out, prefix+day.Format(dateFormat))
		day = day.AddDate(0, 0, 1)
	}
	return out
}

// earliestIndexDay is the oldest day among the index names of prefix; false when none parses.
func earliestIndexDay(names []string, prefix, dateFormat string) (time.Time, bool) {
	var days []time.Time
	for _, n := range names {
		if !strings.HasPrefix(n, prefix) {
			continue
		}
		if d, err := time.ParseInLocation(dateFormat, strings.TrimPrefix(n, prefix), time.UTC); err == nil {
			days = append(days, d)
		}
	}
	if len(days) == 0 {
		return time.Time{}, false
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })
	return days[0], true
}
