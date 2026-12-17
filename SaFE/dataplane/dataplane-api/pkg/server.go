/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/api"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/logrules"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/statistics"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// Server is dataplane-api: the HTTP servers, the stores they read, and the statistics and alerts
// modules.
type Server struct {
	cfg    *Config
	stores api.Stores
	http   *http.Server
	// prometheus serves the Prometheus routes alone on server.prometheus_port; nil without one.
	prometheus *http.Server

	statistics   *statistics.Module
	statsDB      *sql.DB
	stopStats    context.CancelFunc
	statsStopped sync.WaitGroup

	// alerts receives alerts on intake, the listener of alerts.intake_port; nil when off.
	alerts   *alerts.Module
	alertsDB *sql.DB
	// logRules runs with alerts and on its pool; nil when off.
	logRules      *logrules.Module
	intake        *http.Server
	stopAlerts    context.CancelFunc
	alertsStopped sync.WaitGroup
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

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	handler := api.New(cfg.apiConfig(), stores, api.Options{Registry: registry})
	s := &Server{cfg: cfg, stores: stores, http: newHTTPServer(cfg, cfg.Server.Port, handler)}
	if cfg.Server.PrometheusPort > 0 {
		s.prometheus = newHTTPServer(cfg, cfg.Server.PrometheusPort, handler.PrometheusHandler())
	}
	if cfg.Statistics.Enabled {
		if err := s.newStatistics(registry); err != nil {
			return nil, fmt.Errorf("statistics: %w", err)
		}
	}
	if cfg.Alerts.Enabled {
		if err := s.newAlerts(registry); err != nil {
			s.closeDBs()
			return nil, fmt.Errorf("alerts: %w", err)
		}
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

// inClusterConfig is the pod's ServiceAccount credentials.
var inClusterConfig = rest.InClusterConfig

// newStatistics builds the statistics module on its own pool, whose sessions may write, and on
// the in-cluster credentials of the pod's ServiceAccount.
func (s *Server) newStatistics(registry prometheus.Registerer) error {
	cfg := s.cfg
	restCfg, err := inClusterConfig()
	if err != nil {
		return fmt.Errorf("in-cluster config: %w", err)
	}
	restCfg.QPS, restCfg.Burst = cfg.Statistics.KubeQPS, cfg.Statistics.KubeBurst
	restCfg.UserAgent = "dataplane-api/" + Version
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	amd, err := versioned.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", cfg.Postgres.WritableDSN())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(cfg.Statistics.MaxOpenConns)
	db.SetMaxIdleConns(cfg.Statistics.MaxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)
	vm := vmclient.NewWithTimeout(cfg.VictoriaMetrics.URL, cfg.VictoriaMetrics.Timeout.D())
	module, err := statistics.New(cfg.Statistics.moduleConfig(), db, vm, kube, amd, registry)
	if err != nil {
		db.Close()
		return err
	}
	s.statistics, s.statsDB = module, db
	return nil
}

// newAlerts builds the alerts module on its own pool, whose sessions may write, and its intake
// listener, with a body limit of its own: vmalert sends every alert of a group in one request.
func (s *Server) newAlerts(registry prometheus.Registerer) error {
	cfg := s.cfg
	restCfg, err := inClusterConfig()
	if err != nil {
		return fmt.Errorf("in-cluster config: %w", err)
	}
	restCfg.QPS, restCfg.Burst = cfg.Alerts.KubeQPS, cfg.Alerts.KubeBurst
	restCfg.UserAgent = "dataplane-api/" + Version
	amd, err := versioned.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", cfg.Postgres.AlertsDSN())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(cfg.Alerts.MaxOpenConns)
	db.SetMaxIdleConns(cfg.Alerts.MaxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)
	alertsCfg := cfg.Alerts.moduleConfig()
	module, err := alerts.New(alertsCfg, db, amd, registry)
	if err != nil {
		db.Close()
		return err
	}
	var intake http.Handler = module.Handler()
	if cfg.LogRules.Enabled {
		kube, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			db.Close()
			return err
		}
		rules, err := logrules.New(cfg.LogRules.moduleConfig(alertsCfg.Namespace), db, kube, module, registry)
		if err != nil {
			db.Close()
			return fmt.Errorf("log rules: %w", err)
		}
		mux := http.NewServeMux()
		mux.Handle("/", intake)
		mux.HandleFunc("POST "+logrules.LinesPath, rules.HandleLines)
		intake, s.logRules = mux, rules
	}
	s.alerts, s.alertsDB = module, db
	s.intake = newHTTPServer(cfg, cfg.Alerts.IntakePort, boundIntake(intake, cfg.Alerts.MaxInFlight, cfg.Server.RequestTimeout.D()))
	return nil
}

// boundIntake serves at most maxInFlight intake requests at once, each under timeout, as the read
// routes are bounded: one more is answered 503 at once, and a request past its deadline gives up its
// remaining writes, which fail and are answered 503.
func boundIntake(h http.Handler, maxInFlight int, timeout time.Duration) http.Handler {
	slots := make(chan struct{}, max(maxInFlight, 1))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many alert reports at once", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Start listens and serves in the background, and starts the statistics module's campaign for its
// Lease and the alerts module.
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
	if s.statistics != nil {
		statsCtx, cancel := context.WithCancel(ctx)
		s.stopStats = cancel
		s.statsStopped.Add(1)
		go func() {
			defer s.statsStopped.Done()
			s.statistics.Run(statsCtx)
		}()
	}
	if s.alerts != nil {
		alertsCtx, cancel := context.WithCancel(ctx)
		s.stopAlerts = cancel
		s.alertsStopped.Add(1)
		go func() {
			defer s.alertsStopped.Done()
			s.alerts.Run(alertsCtx)
		}()
		if s.logRules != nil {
			s.alertsStopped.Add(1)
			go func() {
				defer s.alertsStopped.Done()
				s.logRules.Run(alertsCtx)
			}()
		}
	}
	return nil
}

// Stop stops the statistics module, which gives up its Lease, drains the requests in flight on every
// listener at once, for as long as a request may take, then stops the alerts module, whose intake is
// drained by then, and closes the stores.
func (s *Server) Stop() {
	if s.stopStats != nil {
		s.stopStats()
		s.statsStopped.Wait()
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.drainTimeout())
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range s.servers() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Shutdown(ctx); err != nil {
				klog.Warningf("shut down HTTP server on %s: %v", srv.Addr, err)
			}
		}()
	}
	wg.Wait()
	// The intake is drained, so no request queues a write any more.
	if s.stopAlerts != nil {
		s.stopAlerts()
		s.alertsStopped.Wait()
	}
	if err := s.stores.Postgres.Close(); err != nil {
		klog.Warningf("close database: %v", err)
	}
	s.closeDBs()
}

// closeDBs closes the modules' pools.
func (s *Server) closeDBs() {
	for name, db := range map[string]*sql.DB{"statistics": s.statsDB, "alerts": s.alertsDB} {
		if db == nil {
			continue
		}
		if err := db.Close(); err != nil {
			klog.Warningf("close the %s database: %v", name, err)
		}
	}
}

// drainTimeout is how long Stop waits for the requests in flight: the request timeout and a little
// more, so a request that started just before is still answered. The pod's termination grace period
// must be longer.
func (s *Server) drainTimeout() time.Duration {
	return s.cfg.Server.RequestTimeout.D() + 2*time.Second
}

func (s *Server) servers() []*http.Server {
	out := []*http.Server{s.http}
	for _, srv := range []*http.Server{s.prometheus, s.intake} {
		if srv != nil {
			out = append(out, srv)
		}
	}
	return out
}
