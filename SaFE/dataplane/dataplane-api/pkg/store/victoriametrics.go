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
	"net/http"
	"net/url"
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

// Ping runs a constant instant query.
func (v *VMClient) Ping(ctx context.Context) error {
	if v == nil {
		return &Error{Store: VictoriaMetrics, Err: ErrNotConfigured}
	}
	ctx, cancel := withTimeout(ctx, v.cfg.Timeout)
	defer cancel()
	query := url.Values{"query": {"vector(1)"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.URL+"/api/v1/query?"+query, nil)
	if err != nil {
		return wrap(VictoriaMetrics, err)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return wrap(VictoriaMetrics, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return wrap(VictoriaMetrics, fmt.Errorf("read response: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return &Error{Store: VictoriaMetrics, Err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 500))}
	}
	var out struct {
		Status    string `json:"status"`
		Error     string `json:"error"`
		ErrorType string `json:"errorType"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return &Error{Store: VictoriaMetrics, Err: fmt.Errorf("decode response: %w", err)}
	}
	if out.Status != "success" {
		return &Error{Store: VictoriaMetrics, Err: fmt.Errorf("query error: %s (%s)", out.Error, out.ErrorType)}
	}
	return nil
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
