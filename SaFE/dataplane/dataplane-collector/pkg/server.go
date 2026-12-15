/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package pkg assembles dataplane-collector: the training and inference collection moved from
// Robust's training-analyzer. It writes training_performance and training_events in the data
// plane's robust database; dataplane-api reads them. Robust's intent analysis, on-demand
// collection and log discovery stay in Robust, so nothing here calls back into it.
package pkg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/inference"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/logparser"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/wandb"
)

// Version is set at build time, with -ldflags "-X <module>/pkg.Version=...", as the image's Dockerfile does.
var Version = "dev"

// Server runs dataplane-collector's ingest routes and workers.
type Server struct {
	cfg        *Config
	db         *sql.DB
	httpServer *http.Server
	listener   net.Listener
	wg         sync.WaitGroup
}

// NewServer connects to Postgres.
func NewServer(cfg *Config) (*Server, error) {
	db, err := sql.Open("postgres", cfg.Database.DSN())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(cfg.Database.MaxOpenConns)
	db.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return newServer(cfg, db), nil
}

func newServer(cfg *Config, db *sql.DB) *Server {
	return &Server{cfg: cfg, db: db}
}

// Start starts the workers the configuration enables and serves the routes on server.port.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.cfg.Server.Port))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	s.listener = ln
	s.httpServer = &http.Server{
		Handler:      s.routes(ctx),
		ReadTimeout:  s.cfg.Server.ReadTimeout,
		WriteTimeout: s.cfg.Server.WriteTimeout,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		klog.Infof("dataplane-collector listening on %s", ln.Addr())
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			klog.Errorf("HTTP server error: %v", err)
		}
	}()
	return nil
}

// routes builds the handler and starts the workers behind it.
func (s *Server) routes(ctx context.Context) http.Handler {
	perfDB := performance.NewDB(s.db)
	mux := http.NewServeMux()
	slots := make(chan struct{}, max(s.cfg.Server.MaxConcurrentIngest, 1))
	ingest := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, limitConcurrent(slots, http.MaxBytesHandler(h, s.cfg.Server.MaxBodyBytes)))
	}

	if s.cfg.LogParser.Enabled {
		registry := logparser.NewRegistry(perfDB, s.cfg.LogParser.ReloadInterval)
		s.goRun(func() { registry.Start(ctx) })
		lh := logparser.NewHandler(registry, perfDB)
		ingest("POST /api/v1/logs/training", lh.HandleLogs)
		mux.HandleFunc("GET /api/v1/logs/stats", lh.HandleStats)
		klog.Info("log parser enabled")
	}
	if s.cfg.WandB.Enabled {
		wh := wandb.NewHandler(perfDB)
		ingest("POST /api/v1/wandb/logs", wh.HandleLogs)
		ingest("POST /api/v1/wandb/metrics", wh.HandleMetrics)
		mux.HandleFunc("GET /api/v1/wandb/stats", wh.HandleStats)
		klog.Info("W&B ingest enabled")
	}
	if s.cfg.Inference.Enabled {
		scraper := inference.NewScraper(s.db, perfDB, s.cfg.Inference.ScrapeInterval, s.cfg.Inference.ScrapeTimeout)
		scraper.IntentTargets = s.cfg.Inference.IntentTargets
		scraper.Retention = s.cfg.Inference.Retention
		s.goRun(func() { syncTargets(ctx, scraper, s.cfg.Inference.SyncInterval) })
		s.goRun(func() { scraper.Start(ctx) })
		if scraper.Retention > 0 {
			s.goRun(func() { scraper.RunRetention(ctx) })
		}
		// The scraped serving metrics, as inference_* series with workload labels, for vmagent.
		mux.Handle("GET /metrics", inference.MetricsHandler())
		klog.Info("inference scraper enabled")
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.PingContext(r.Context()); err != nil {
			http.Error(w, "postgres: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ready"))
	})
	return mux
}

// limitConcurrent serves at most cap(slots) requests at once across the handlers that share slots, and
// answers one more 503 at once rather than queueing its body.
func limitConcurrent(slots chan struct{}, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			h.ServeHTTP(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many ingest requests at once", http.StatusServiceUnavailable)
		}
	})
}

// targetSyncer is the part of the inference scraper the target sync drives.
type targetSyncer interface {
	SyncTargetsFromDB(ctx context.Context)
}

// syncTargets reloads the scraper's targets now and every interval until ctx ends.
func syncTargets(ctx context.Context, s targetSyncer, interval time.Duration) {
	s.SyncTargetsFromDB(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.SyncTargetsFromDB(ctx)
		}
	}
}

func (s *Server) goRun(fn func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
}

// Stop drains the server and waits for the workers, whose context the caller cancels first.
func (s *Server) Stop() {
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpServer.Shutdown(ctx)
	}
	s.wg.Wait()
	if s.db != nil {
		_ = s.db.Close()
	}
	klog.Info("dataplane-collector stopped")
}
