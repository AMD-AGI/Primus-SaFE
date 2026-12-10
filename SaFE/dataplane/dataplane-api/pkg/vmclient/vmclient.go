/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package vmclient queries the VictoriaMetrics / Prometheus HTTP API. It is a copy of Robust's
// pkg/vmclient, which the statistics module came with, so dataplane-api imports no Robust package.
//
// It escapes the query parameter, always has a timeout, and tells an empty result from a failed
// query except in InstantQuery, whose callers want an empty result to be an error.
//
// Nothing here knows about workloads or scoping. That belongs a layer up, where
// the caller's identity is known.
package vmclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"k8s.io/klog/v2"
)

// DataPoint is a single (timestamp, value) pair.
type DataPoint struct {
	Timestamp time.Time
	Value     float64
}

// Sample is one series from an instant query: its labels and its value.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// Series is one series from a range query.
type Series struct {
	Labels map[string]string
	Points []DataPoint
}

// response models the Prometheus HTTP API response envelope.
type response struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string   `json:"resultType"`
		Result     []result `json:"result"`
	} `json:"data"`
	Error     string `json:"error,omitempty"`
	ErrorType string `json:"errorType,omitempty"`
}

type result struct {
	Metric map[string]string `json:"metric"`
	Value  json.RawMessage   `json:"value"`  // instant: [timestamp, "val"]
	Values json.RawMessage   `json:"values"` // range:   [[ts, "val"], ...]
}

// Client queries one VictoriaMetrics / Prometheus endpoint.
type Client struct {
	baseURL string
	client  *http.Client
	params  url.Values
}

// Options configures a client beyond its base URL.
type Options struct {
	// Timeout bounds one request; ignored when HTTPClient is set, which
	// carries its own.
	Timeout time.Duration
	// HTTPClient replaces the default client, for sources behind auth or a
	// private CA: its transport is where credentials and headers go.
	HTTPClient *http.Client
	// Params are sent with every request, for flavour switches such as
	// Thanos' dedup and partial_response.
	Params url.Values
}

const defaultTimeout = 30 * time.Second

// New builds a client for a base URL such as http://localhost:8428.
func New(baseURL string) *Client {
	return NewWithTimeout(baseURL, defaultTimeout)
}

// NewWithTimeout builds a client with an explicit request timeout. A
// non-positive timeout falls back to the default rather than meaning "no
// timeout": an unbounded metrics query is how one slow scrape becomes a stuck
// caller.
func NewWithTimeout(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		baseURL: baseURL,
		client:  &http.Client{Timeout: timeout},
	}
}

// NewWithOptions builds a client with an injected HTTP client and per-request
// parameters. Without an HTTPClient it behaves like NewWithTimeout.
func NewWithOptions(baseURL string, opts Options) *Client {
	c := NewWithTimeout(baseURL, opts.Timeout)
	if opts.HTTPClient != nil {
		c.client = opts.HTTPClient
	}
	c.params = opts.Params
	return c
}

// InstantQuery executes an instant query and returns the first scalar value.
//
// An empty result is an error here, which is the behaviour its existing callers
// depend on. Callers that need to tell "no data" from "query failed" should use
// InstantSamples, where an empty slice says so without an error.
func (c *Client) InstantQuery(ctx context.Context, query string, ts time.Time) (float64, error) {
	samples, err := c.InstantSamples(ctx, query, ts)
	if err != nil {
		return 0, err
	}
	if len(samples) == 0 {
		return 0, fmt.Errorf("empty result for query: %s", query)
	}
	return samples[0].Value, nil
}

// InstantSamples executes an instant query and returns every series it matched.
// An empty slice means the query matched nothing, which is not an error.
func (c *Client) InstantSamples(ctx context.Context, query string, ts time.Time) ([]Sample, error) {
	params := url.Values{}
	params.Set("query", query)
	if !ts.IsZero() {
		params.Set("time", strconv.FormatInt(ts.Unix(), 10))
	}

	resp, err := c.doGet(ctx, c.baseURL+"/api/v1/query", params)
	if err != nil {
		return nil, err
	}

	out := make([]Sample, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		value, err := parseInstantValue(r.Value)
		if err != nil {
			klog.V(2).Infof("vmclient: skip instant sample: %v", err)
			continue
		}
		out = append(out, Sample{Labels: r.Metric, Value: value})
	}
	return out, nil
}

// RangeQuery executes a range query and returns the points of the first series.
func (c *Client) RangeQuery(ctx context.Context, query string, start, end time.Time, stepSeconds int) ([]DataPoint, error) {
	series, err := c.RangeSeries(ctx, query, start, end, stepSeconds)
	if err != nil {
		return nil, err
	}
	if len(series) == 0 {
		return nil, nil
	}
	return series[0].Points, nil
}

// RangeSeries executes a range query and returns every series it matched.
func (c *Client) RangeSeries(ctx context.Context, query string, start, end time.Time, stepSeconds int) ([]Series, error) {
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatInt(start.Unix(), 10))
	params.Set("end", strconv.FormatInt(end.Unix(), 10))
	params.Set("step", strconv.Itoa(stepSeconds))

	resp, err := c.doGet(ctx, c.baseURL+"/api/v1/query_range", params)
	if err != nil {
		return nil, err
	}

	out := make([]Series, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		points, err := parseRangeValues(r.Values)
		if err != nil {
			klog.V(2).Infof("vmclient: skip series: %v", err)
			continue
		}
		out = append(out, Series{Labels: r.Metric, Points: points})
	}
	return out, nil
}

// RangeQueryMulti executes a range query and returns points keyed by a label.
func (c *Client) RangeQueryMulti(ctx context.Context, query string, start, end time.Time, stepSeconds int, keyLabel string) (map[string][]DataPoint, error) {
	series, err := c.RangeSeries(ctx, query, start, end, stepSeconds)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]DataPoint, len(series))
	for _, s := range series {
		key := s.Labels[keyLabel]
		if key == "" {
			key = "__all__"
		}
		out[key] = s.Points
	}
	return out, nil
}

func (c *Client) doGet(ctx context.Context, rawURL string, params url.Values) (*response, error) {
	body, err := c.get(ctx, rawURL, params)
	if err != nil {
		return nil, err
	}

	var out response
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("vmclient: parse response: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("vmclient: query error: %s (%s)", out.Error, out.ErrorType)
	}
	return &out, nil
}

// StatusError is one non-200 response from the source: its status code and
// the body it came with.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("vmclient: HTTP %d: %s", e.Code, e.Body)
}

// get performs one GET against the source and returns its raw body; a
// non-200 response comes back as a *StatusError, so callers can tell a
// denied request from a failed one.
func (c *Client) get(ctx context.Context, rawURL string, params url.Values) ([]byte, error) {
	for k, vs := range c.params {
		if _, set := params[k]; !set {
			params[k] = vs
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("vmclient: build request: %w", err)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vmclient: request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("vmclient: read body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, Body: string(body)}
	}
	return body, nil
}

// Export calls GET /api/v1/export with the given series matches over the
// time range and returns the raw response body: the source's native export
// lines, which callers compress and store as-is. At least one match is
// required; an unscoped export would ask for the whole database.
func (c *Client) Export(ctx context.Context, matches []string, start, end time.Time) ([]byte, error) {
	if len(matches) == 0 {
		return nil, fmt.Errorf("vmclient: export needs at least one match")
	}
	params := url.Values{}
	for _, m := range matches {
		params.Add("match", m)
	}
	params.Set("start", strconv.FormatInt(start.Unix(), 10))
	params.Set("end", strconv.FormatInt(end.Unix(), 10))
	return c.get(ctx, c.baseURL+"/api/v1/export", params)
}

// InstantSeries executes an instant query whose result is a matrix — a
// range-vector selector such as up[5m] — and returns every series with its
// raw samples, timestamps to the millisecond. The query time is sent to the
// millisecond as well.
func (c *Client) InstantSeries(ctx context.Context, query string, ts time.Time) ([]Series, error) {
	params := url.Values{}
	params.Set("query", query)
	if !ts.IsZero() {
		params.Set("time", strconv.FormatFloat(float64(ts.UnixMilli())/1000, 'f', 3, 64))
	}
	resp, err := c.doGet(ctx, c.baseURL+"/api/v1/query", params)
	if err != nil {
		return nil, err
	}
	if resp.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("vmclient: query returned %q, not a matrix", resp.Data.ResultType)
	}
	out := make([]Series, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		var pairs [][2]json.RawMessage
		if err := json.Unmarshal(r.Values, &pairs); err != nil {
			klog.V(2).Infof("vmclient: skip series: %v", err)
			continue
		}
		points := make([]DataPoint, 0, len(pairs))
		for _, pair := range pairs {
			var sec float64
			if err := json.Unmarshal(pair[0], &sec); err != nil {
				continue
			}
			val, ok := parseValue(pair[1])
			if !ok {
				continue
			}
			points = append(points, DataPoint{Timestamp: time.UnixMilli(int64(math.Round(sec * 1000))), Value: val})
		}
		out = append(out, Series{Labels: r.Metric, Points: points})
	}
	return out, nil
}

// Series calls GET /api/v1/series and returns the label set of every series
// the matches select over the time range. At least one match is required,
// for the same reason as Export.
func (c *Client) Series(ctx context.Context, matches []string, start, end time.Time) ([]map[string]string, error) {
	if len(matches) == 0 {
		return nil, fmt.Errorf("vmclient: series needs at least one match")
	}
	params := rangeParams(matches, start, end)
	var out []map[string]string
	if err := c.getData(ctx, c.baseURL+"/api/v1/series", params, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LabelValues calls GET /api/v1/label/<label>/values and returns the values
// the label takes over the time range, narrowed to the matched series when
// matches are given.
func (c *Client) LabelValues(ctx context.Context, label string, matches []string, start, end time.Time) ([]string, error) {
	if label == "" {
		return nil, fmt.Errorf("vmclient: label values needs a label")
	}
	params := rangeParams(matches, start, end)
	var out []string
	if err := c.getData(ctx, c.baseURL+"/api/v1/label/"+url.PathEscape(label)+"/values", params, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LabelNames calls GET /api/v1/labels and returns the label names over the
// time range, narrowed to the matched series when matches are given.
func (c *Client) LabelNames(ctx context.Context, matches []string, start, end time.Time) ([]string, error) {
	var out []string
	if err := c.getData(ctx, c.baseURL+"/api/v1/labels", rangeParams(matches, start, end), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// MetricMetadata is one metric's metadata entry as the source reports it.
type MetricMetadata struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

// Metadata calls GET /api/v1/metadata, for one metric or for every metric
// when metric is empty. A metric can carry several entries when its
// targets disagree.
func (c *Client) Metadata(ctx context.Context, metric string) (map[string][]MetricMetadata, error) {
	params := url.Values{}
	if metric != "" {
		params.Set("metric", metric)
	}
	out := map[string][]MetricMetadata{}
	if err := c.getData(ctx, c.baseURL+"/api/v1/metadata", params, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func rangeParams(matches []string, start, end time.Time) url.Values {
	params := url.Values{}
	for _, m := range matches {
		params.Add("match[]", m)
	}
	if !start.IsZero() {
		params.Set("start", strconv.FormatInt(start.Unix(), 10))
	}
	if !end.IsZero() {
		params.Set("end", strconv.FormatInt(end.Unix(), 10))
	}
	return params
}

// getData decodes an envelope whose data is a plain JSON array (series,
// label values) rather than the query result object doGet expects.
func (c *Client) getData(ctx context.Context, rawURL string, params url.Values, out any) error {
	body, err := c.get(ctx, rawURL, params)
	if err != nil {
		return err
	}
	var env struct {
		Status    string          `json:"status"`
		Data      json.RawMessage `json:"data"`
		Error     string          `json:"error,omitempty"`
		ErrorType string          `json:"errorType,omitempty"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("vmclient: parse response: %w", err)
	}
	if env.Status != "success" {
		return fmt.Errorf("vmclient: query error: %s (%s)", env.Error, env.ErrorType)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("vmclient: parse data: %w", err)
	}
	return nil
}

// parseInstantValue parses [timestamp, "value"] from an instant query result.
func parseInstantValue(raw json.RawMessage) (float64, error) {
	var pair [2]json.RawMessage
	if err := json.Unmarshal(raw, &pair); err != nil {
		return 0, fmt.Errorf("parse instant pair: %w", err)
	}
	val, ok := parseValue(pair[1])
	if !ok {
		return 0, fmt.Errorf("instant value is not a finite number")
	}
	return val, nil
}

// parseRangeValues parses [[timestamp, "value"], ...] from a range query result.
//
// Unparseable points are skipped rather than failing the series: one bad sample in
// a long window is not a reason to lose the rest.
func parseRangeValues(raw json.RawMessage) ([]DataPoint, error) {
	var pairs [][2]json.RawMessage
	if err := json.Unmarshal(raw, &pairs); err != nil {
		return nil, fmt.Errorf("parse range pairs: %w", err)
	}

	points := make([]DataPoint, 0, len(pairs))
	for _, pair := range pairs {
		var ts float64
		if err := json.Unmarshal(pair[0], &ts); err != nil {
			continue
		}
		val, ok := parseValue(pair[1])
		if !ok {
			continue
		}
		points = append(points, DataPoint{
			Timestamp: time.Unix(int64(ts), 0),
			Value:     val,
		})
	}
	return points, nil
}

// parseValue reads one Prometheus sample value, rejecting the ones that are not
// measurements.
//
// Prometheus renders gaps and division results as the strings "NaN", "+Inf" and
// "-Inf", and strconv parses all three happily. Letting them through is worse than
// dropping the sample: one NaN makes every average computed from the series NaN,
// and because NaN compares false against any threshold, a caller testing
// "utilization below 5%" would read a monitoring gap as an idle GPU. A value that
// is not finite is not a reading, so it is treated as an absent sample.
func parseValue(raw json.RawMessage) (float64, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	return val, true
}
