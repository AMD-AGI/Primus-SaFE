/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxResponseBytes bounds what is read back from OpenSearch and VictoriaMetrics.
const maxResponseBytes = 64 << 20

// OpenSearchConfig is one OpenSearch cluster.
type OpenSearchConfig struct {
	URL                string
	Username           string
	Password           string
	InsecureSkipVerify bool
	Timeout            time.Duration
}

// OpenSearchClient reads the log indices. A nil *OpenSearchClient is a store that is not configured.
type OpenSearchClient struct {
	cfg  OpenSearchConfig
	http *http.Client
}

// NewOpenSearch returns nil when cfg names no URL.
func NewOpenSearch(cfg OpenSearchConfig) *OpenSearchClient {
	if cfg.URL == "" {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.InsecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // self-signed in-cluster certificate, opted into
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	return &OpenSearchClient{cfg: cfg, http: &http.Client{Transport: transport}}
}

// Search runs body as a _search over indices. Missing indices are not an error, so a day without
// logs reads as no hits.
func (o *OpenSearchClient) Search(ctx context.Context, indices []string, body []byte) ([]byte, error) {
	if o == nil {
		return nil, &Error{Store: OpenSearch, Err: ErrNotConfigured}
	}
	escaped := make([]string, len(indices))
	for i, index := range indices {
		escaped[i] = url.PathEscape(index)
	}
	q := url.Values{"ignore_unavailable": {"true"}, "allow_no_indices": {"true"}}
	target := o.cfg.URL + "/" + strings.Join(escaped, ",") + "/_search?" + q.Encode()
	return o.call(ctx, http.MethodPost, target, body)
}

// IndexNames lists the open indices matching pattern, e.g. "node-*".
func (o *OpenSearchClient) IndexNames(ctx context.Context, pattern string) ([]string, error) {
	if o == nil {
		return nil, &Error{Store: OpenSearch, Err: ErrNotConfigured}
	}
	q := url.Values{"h": {"index"}, "format": {"json"}, "expand_wildcards": {"open"}}
	escaped := strings.ReplaceAll(url.PathEscape(pattern), "%2A", "*")
	body, err := o.call(ctx, http.MethodGet, o.cfg.URL+"/_cat/indices/"+escaped+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Index string `json:"index"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, &Error{Store: OpenSearch, Err: fmt.Errorf("decode _cat/indices: %w", err)}
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Index)
	}
	return names, nil
}

// Ping checks that the cluster answers with the configured credentials.
func (o *OpenSearchClient) Ping(ctx context.Context) error {
	if o == nil {
		return &Error{Store: OpenSearch, Err: ErrNotConfigured}
	}
	_, err := o.call(ctx, http.MethodGet, o.cfg.URL+"/", nil)
	return err
}

func (o *OpenSearchClient) call(ctx context.Context, method, target string, body []byte) ([]byte, error) {
	ctx, cancel := withTimeout(ctx, o.cfg.Timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, wrap(OpenSearch, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if o.cfg.Username != "" || o.cfg.Password != "" {
		req.SetBasicAuth(o.cfg.Username, o.cfg.Password)
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return nil, wrap(OpenSearch, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, wrap(OpenSearch, fmt.Errorf("read response: %w", err))
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return out, nil
	case resp.StatusCode == http.StatusBadRequest:
		return nil, &QueryError{Store: OpenSearch, Status: resp.StatusCode, Body: truncate(string(out), 1000)}
	default:
		return nil, &Error{Store: OpenSearch, Err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(out), 500))}
	}
}
