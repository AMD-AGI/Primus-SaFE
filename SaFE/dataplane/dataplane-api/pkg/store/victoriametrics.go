/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// VMConfig is the Prometheus API of the VictoriaMetrics cluster: the vmselect URL with its select
// path, e.g. http://vmselect-dataplane:8481/select/0/prometheus.
type VMConfig struct {
	URL     string
	Timeout time.Duration
}

// VMClient reads metrics. A nil *VMClient is a store that is not configured.
type VMClient struct {
	cfg  VMConfig
	http *http.Client
}

// NewVictoriaMetrics returns nil when cfg names no URL.
func NewVictoriaMetrics(cfg VMConfig) *VMClient {
	if cfg.URL == "" {
		return nil
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	return &VMClient{cfg: cfg, http: &http.Client{}}
}

// Point is one sample of a series.
type Point struct {
	Time  time.Time
	Value float64
}

// Series is one series of a range query.
type Series struct {
	Labels map[string]string
	Points []Point
}

// RangeSeries evaluates query over [start, end] every step seconds. Samples that are not finite
// numbers are dropped: a NaN is a gap, not a reading.
func (v *VMClient) RangeSeries(ctx context.Context, query string, start, end time.Time, step int) ([]Series, error) {
	if v == nil {
		return nil, &Error{Store: VictoriaMetrics, Err: ErrNotConfigured}
	}
	ctx, cancel := withTimeout(ctx, v.cfg.Timeout)
	defer cancel()
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatInt(start.Unix(), 10))
	params.Set("end", strconv.FormatInt(end.Unix(), 10))
	params.Set("step", strconv.Itoa(step))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.URL+"/api/v1/query_range?"+params.Encode(), nil)
	if err != nil {
		return nil, wrap(VictoriaMetrics, err)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, wrap(VictoriaMetrics, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, wrap(VictoriaMetrics, fmt.Errorf("read response: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Store: VictoriaMetrics, Err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 500))}
	}
	var out struct {
		Status    string `json:"status"`
		Error     string `json:"error"`
		ErrorType string `json:"errorType"`
		Data      struct {
			Result []struct {
				Metric map[string]string    `json:"metric"`
				Values [][2]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &Error{Store: VictoriaMetrics, Err: fmt.Errorf("decode response: %w", err)}
	}
	if out.Status != "success" {
		return nil, &Error{Store: VictoriaMetrics, Err: fmt.Errorf("query error: %s (%s)", out.Error, out.ErrorType)}
	}
	series := make([]Series, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		s := Series{Labels: r.Metric, Points: make([]Point, 0, len(r.Values))}
		for _, pair := range r.Values {
			var ts float64
			if err := json.Unmarshal(pair[0], &ts); err != nil {
				continue
			}
			val, ok := parseSampleValue(pair[1])
			if !ok {
				continue
			}
			s.Points = append(s.Points, Point{Time: time.Unix(int64(ts), 0), Value: val})
		}
		series = append(series, s)
	}
	return series, nil
}

func parseSampleValue(raw json.RawMessage) (float64, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// Forward sends a request to path under the Prometheus API (e.g. /api/v1/query) and returns the
// answer as it is. The store timeout covers reading the body, so the caller must close it.
func (v *VMClient) Forward(ctx context.Context, method, path, rawQuery string, header http.Header, body io.Reader) (*http.Response, error) {
	if v == nil {
		return nil, &Error{Store: VictoriaMetrics, Err: ErrNotConfigured}
	}
	ctx, cancel := withTimeout(ctx, v.cfg.Timeout)
	target := v.cfg.URL + path
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return nil, wrap(VictoriaMetrics, err)
	}
	req.Header = header
	resp, err := v.http.Do(req)
	if err != nil {
		cancel()
		return nil, wrap(VictoriaMetrics, err)
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// Ping runs a constant query.
func (v *VMClient) Ping(ctx context.Context) error {
	if v == nil {
		return &Error{Store: VictoriaMetrics, Err: ErrNotConfigured}
	}
	now := time.Now()
	_, err := v.RangeSeries(ctx, "vector(1)", now, now, 1)
	return err
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
