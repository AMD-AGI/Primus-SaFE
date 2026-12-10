/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openSearchFor(t *testing.T, url string, cfg OpenSearchConfig) *OpenSearchClient {
	t.Helper()
	cfg.URL, cfg.Timeout = url, time.Second
	c, err := NewOpenSearch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOpenSearchSearch(t *testing.T) {
	var (
		mu      sync.Mutex
		got     *http.Request
		gotBody string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, gotBody = r.Clone(context.Background()), string(b)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
	}))
	t.Cleanup(srv.Close)
	c := openSearchFor(t, srv.URL+"/", OpenSearchConfig{Username: "reader", Password: "pw"})
	out, err := c.Search(context.Background(), []string{"node-2026.12.08", "node-2026.12.09"}, []byte(`{"size":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"hits":{"hits":[]}}` {
		t.Errorf("answer = %s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	user, pass, _ := got.BasicAuth()
	if got.Method != http.MethodPost || got.URL.Path != "/node-2026.12.08,node-2026.12.09/_search" ||
		got.URL.RawQuery != "allow_no_indices=true&ignore_unavailable=true" || user != "reader" || pass != "pw" ||
		got.Header.Get("Content-Type") != "application/json" || gotBody != `{"size":1}` {
		t.Errorf("request = %s %s?%s as %s:%s, %q", got.Method, got.URL.Path, got.URL.RawQuery, user, pass, gotBody)
	}
}

func TestOpenSearchAnswers(t *testing.T) {
	serving := func(status int, body string) *OpenSearchClient {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return openSearchFor(t, srv.URL, OpenSearchConfig{MaxSearchBytes: 64})
	}
	_, err := serving(http.StatusBadRequest, `{"error":"parse"}`).Search(context.Background(), []string{"x"}, []byte(`{}`))
	var qe *QueryError
	if !errors.As(err, &qe) || qe.Status != http.StatusBadRequest || !strings.Contains(qe.Body, "parse") {
		t.Errorf("400: %v, want a *QueryError", err)
	}
	_, err = serving(http.StatusServiceUnavailable, `down`).Search(context.Background(), []string{"x"}, []byte(`{}`))
	var se *Error
	if !errors.As(err, &se) || se.Store != OpenSearch || !strings.Contains(err.Error(), "HTTP 503: down") {
		t.Errorf("503: %v, want an opensearch *Error", err)
	}
	_, err = serving(http.StatusOK, strings.Repeat("x", 65)).Search(context.Background(), []string{"x"}, []byte(`{}`))
	var te *TooLargeError
	if !errors.As(err, &te) || te.Limit != 64 || te.Store != OpenSearch {
		t.Errorf("65 bytes over a 64 byte limit: %v, want a *TooLargeError", err)
	}
	out, err := serving(http.StatusOK, strings.Repeat("x", 64)).Search(context.Background(), []string{"x"}, []byte(`{}`))
	if err != nil || len(out) != 64 {
		t.Errorf("64 bytes: %d, %v", len(out), err)
	}
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"hits":`))
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	t.Cleanup(cut.Close)
	if _, err := openSearchFor(t, cut.URL, OpenSearchConfig{}).Search(context.Background(), []string{"x"}, []byte(`{}`)); !errors.As(err, &se) ||
		!strings.Contains(err.Error(), "read response") {
		t.Errorf("an answer cut short: %v, want an opensearch *Error", err)
	}
	if te := (&TooLargeError{Store: OpenSearch, Limit: 16 << 20}).Error(); te != "the opensearch answer is larger than 16 MiB" {
		t.Errorf("message = %q", te)
	}
	if err := wrap(OpenSearch, &TooLargeError{Store: OpenSearch}); !errors.As(err, &te) {
		t.Errorf("wrap hid the *TooLargeError: %v", err)
	}
}

func TestOpenSearchIndexNamesAndPing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_cat/indices/node-*":
			_, _ = w.Write([]byte(`[{"index":"node-2026.12.08"},{"index":"node-2026.12.09"}]`))
		case "/_cat/indices/broken-*":
			_, _ = w.Write([]byte(`not json`))
		case "/":
			_, _ = w.Write([]byte(`{"version":{"number":"2.11.0"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := openSearchFor(t, srv.URL, OpenSearchConfig{})
	names, err := c.IndexNames(context.Background(), "node-*")
	if err != nil || strings.Join(names, ",") != "node-2026.12.08,node-2026.12.09" {
		t.Errorf("names = %v, %v", names, err)
	}
	var se *Error
	if _, err := c.IndexNames(context.Background(), "broken-*"); !errors.As(err, &se) {
		t.Errorf("an answer that is not JSON: %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Error(err)
	}
	var none *OpenSearchClient
	for _, err := range []error{none.Ping(context.Background()), func() error { _, e := none.IndexNames(context.Background(), "x"); return e }(),
		func() error { _, e := none.Search(context.Background(), nil, nil); return e }()} {
		if !errors.Is(err, ErrNotConfigured) {
			t.Errorf("not configured: %v", err)
		}
	}
}

func TestNewOpenSearchVerifiesWithTheConfiguredCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := openSearchFor(t, srv.URL, OpenSearchConfig{CAFile: ca}).Ping(context.Background()); err != nil {
		t.Errorf("with the server's CA: %v", err)
	}
	if err := openSearchFor(t, srv.URL, OpenSearchConfig{}).Ping(context.Background()); err == nil {
		t.Error("an unknown CA was accepted")
	}
	if err := openSearchFor(t, srv.URL, OpenSearchConfig{InsecureSkipVerify: true}).Ping(context.Background()); err != nil {
		t.Errorf("insecure: %v", err)
	}
	notPEM := filepath.Join(dir, "not.pem")
	_ = os.WriteFile(notPEM, []byte("x"), 0o600)
	for _, f := range []string{filepath.Join(dir, "missing"), notPEM} {
		if _, err := NewOpenSearch(OpenSearchConfig{URL: srv.URL, CAFile: f}); err == nil {
			t.Errorf("CA file %s was accepted", f)
		}
	}
	if c, err := NewOpenSearch(OpenSearchConfig{}); c != nil || err != nil {
		t.Errorf("no URL: %v, %v", c, err)
	}
}
