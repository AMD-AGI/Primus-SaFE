/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultMaxSearchBytes bounds a search answer read back from OpenSearch when the configuration leaves it 0. The
// answer is held once, so a pod serving its in-flight limit of searches holds that many times this.
const DefaultMaxSearchBytes = 16 << 20

// maxErrorBytes bounds what is read of an answer that is not a success; only its start is reported.
const maxErrorBytes = 64 << 10

// OpenSearchConfig is one OpenSearch cluster.
type OpenSearchConfig struct {
	URL      string
	Username string
	Password string
	// CAFile verifies the cluster's certificate; InsecureSkipVerify skips the check instead.
	CAFile             string
	InsecureSkipVerify bool
	Timeout            time.Duration
	// MaxSearchBytes bounds a search answer; DefaultMaxSearchBytes when 0.
	MaxSearchBytes int64
}

// OpenSearchClient reads the log indices. A nil *OpenSearchClient is a store that is not configured.
type OpenSearchClient struct {
	cfg  OpenSearchConfig
	http *http.Client
}

// NewOpenSearch returns nil when cfg names no URL.
func NewOpenSearch(cfg OpenSearchConfig) (*OpenSearchClient, error) {
	if cfg.URL == "" {
		return nil, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	switch {
	case cfg.CAFile != "":
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read the OpenSearch CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("the OpenSearch CA %s holds no PEM certificate", cfg.CAFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	case cfg.InsecureSkipVerify:
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // self-signed in-cluster certificate, opted into
	}
	if cfg.MaxSearchBytes <= 0 {
		cfg.MaxSearchBytes = DefaultMaxSearchBytes
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	return &OpenSearchClient{cfg: cfg, http: &http.Client{Transport: transport}}, nil
}

// Search runs body as a _search over indices. Missing indices are not an error, so a day without
// logs reads as no hits. An answer larger than MaxSearchBytes is a *TooLargeError.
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
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		if resp.StatusCode == http.StatusBadRequest {
			return nil, &QueryError{Store: OpenSearch, Status: resp.StatusCode, Body: truncate(string(out), 1000)}
		}
		return nil, &Error{Store: OpenSearch, Err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(out), 500))}
	}
	limit := o.cfg.MaxSearchBytes
	var buf bytes.Buffer
	if n := resp.ContentLength; n > 0 && n <= limit {
		buf.Grow(int(n))
	}
	if _, err := buf.ReadFrom(io.LimitReader(resp.Body, limit+1)); err != nil {
		return nil, wrap(OpenSearch, fmt.Errorf("read response: %w", err))
	}
	if int64(buf.Len()) > limit {
		return nil, &TooLargeError{Store: OpenSearch, Limit: limit}
	}
	return buf.Bytes(), nil
}
