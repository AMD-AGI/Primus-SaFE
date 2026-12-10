/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/api"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// Server is dataplane-api: the HTTP servers and the stores they read.
type Server struct {
	cfg    *Config
	stores api.Stores
	http   *http.Server
	// prometheus serves the Prometheus routes alone on server.prometheus_port; nil without one.
	prometheus *http.Server
}

// NewServer opens the stores without connecting to them, so the service comes up, and answers
// for the stores that work, while one is down.
func NewServer(cfg *Config) (*Server, error) {
	var stores api.Stores
	if cfg.Postgres.Host != "" {
		pg, err := store.OpenPostgres(cfg.Postgres.DSN(), cfg.Postgres.MaxOpenConns, cfg.Postgres.MaxIdleConns, cfg.Postgres.Timeout.D())
		if err != nil {
			return nil, err
		}
		stores.Postgres = pg
	} else {
		klog.Warning("postgres.host is empty: workloads, events and the Postgres retention entries answer 503")
	}
	logs, err := store.NewOpenSearch(store.OpenSearchConfig{
		URL:                cfg.OpenSearch.URL,
		Username:           resolveEnv(cfg.OpenSearch.Username),
		Password:           resolveEnv(cfg.OpenSearch.Password),
		CAFile:             cfg.OpenSearch.CAFile,
		InsecureSkipVerify: cfg.OpenSearch.InsecureSkipVerify,
		Timeout:            cfg.OpenSearch.Timeout.D(),
		MaxSearchBytes:     cfg.OpenSearch.MaxResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	stores.OpenSearch = logs
	if stores.OpenSearch == nil {
		klog.Warning("opensearch.url is empty: log search answers 503")
	}
	stores.VM = store.NewVictoriaMetrics(store.VMConfig{URL: cfg.VictoriaMetrics.URL, Timeout: cfg.VictoriaMetrics.Timeout.D()})
	if stores.VM == nil {
		klog.Warning("victoriametrics.url is empty: the Prometheus API answers 503")
	}

	handler := api.New(cfg.apiConfig(), stores, api.Options{})
	s := &Server{cfg: cfg, stores: stores, http: newHTTPServer(cfg, cfg.Server.Port, handler)}
	if cfg.Server.PrometheusPort > 0 {
		s.prometheus = newHTTPServer(cfg, cfg.Server.PrometheusPort, handler.PrometheusHandler())
	}
	return s, nil
}

func newHTTPServer(cfg *Config, port int, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout.D(),
		WriteTimeout:      cfg.Server.WriteTimeout.D(),
	}
}

// Start listens and serves in the background.
func (s *Server) Start(ctx context.Context) error {
	for _, srv := range s.servers() {
		ln, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", srv.Addr, err)
		}
		srv.BaseContext = func(net.Listener) context.Context { return ctx }
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				klog.Errorf("HTTP server on %s: %v", srv.Addr, err)
			}
		}()
	}
	return nil
}

// Stop drains the requests in flight and closes the stores.
func (s *Server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range s.servers() {
		if err := srv.Shutdown(ctx); err != nil {
			klog.Warningf("shut down HTTP server on %s: %v", srv.Addr, err)
		}
	}
	if err := s.stores.Postgres.Close(); err != nil {
		klog.Warningf("close database: %v", err)
	}
}

func (s *Server) servers() []*http.Server {
	if s.prometheus == nil {
		return []*http.Server{s.http}
	}
	return []*http.Server{s.http, s.prometheus}
}
