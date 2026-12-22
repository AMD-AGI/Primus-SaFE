/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package api serves the read interface of the data plane under /dataplane/v1. It is reached
// through the kube-apiserver service proxy, which authenticates and authorizes every request, so
// it never redirects: a Location relative to this server would point outside the proxy path.
// The SaFE apiserver calls it, and the DumpLog OpsJob searches logs with it; Grafana's data
// sources read the Prometheus routes.
package api

import (
	"context"
	"net/http"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// Prefix is the path every read route is under.
const Prefix = "/dataplane/v1"

// Config is what the handlers need from the service configuration.
type Config struct {
	// MaxInFlight bounds the /dataplane/v1 requests served at once; one more is answered 429.
	// DefaultMaxInFlight when 0.
	MaxInFlight int
	// MaxBodyBytes bounds a request body.
	MaxBodyBytes int64
	// RequestTimeout bounds a /dataplane/v1 request as a whole, all its store calls together, so a
	// request making several is answered 503 store_timeout before the server's write timeout cuts
	// it off without an answer. None when 0.
	RequestTimeout time.Duration
	Logs           LogsConfig
	// Retention is how long each data class is kept; 0 is until it is deleted.
	Retention map[string]time.Duration
	// RequiredStores fail /readyz while one of them does not answer. Empty keeps the pod ready
	// whatever the stores do, so a store that is down is answered 503 naming it instead of the
	// service proxy finding no endpoint.
	RequiredStores []string
}

// Stores are the stores the handlers read; a nil one is not configured.
type Stores struct {
	Postgres   *store.PostgresDB
	OpenSearch *store.OpenSearchClient
	VM         *store.VMClient
}

// Options are the test seams.
type Options struct {
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Registry receives the service metrics and serves /metrics; a new one when nil.
	Registry *prometheus.Registry
}

// API is the HTTP handler of dataplane-api.
type API struct {
	cfg      Config
	stores   Stores
	now      func() time.Time
	inFlight chan struct{}
	metrics  *metrics
	registry *prometheus.Registry
	handler  http.Handler
	// prometheus serves the Prometheus routes alone, for a listener of its own.
	prometheus http.Handler
	// schema is set once every column and table storeSchema looks for is known to be there.
	schema atomic.Pointer[storeSchema]
}

// New builds the handler.
func New(cfg Config, stores Stores, opts Options) *API {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Registry == nil {
		opts.Registry = prometheus.NewRegistry()
		opts.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = DefaultMaxInFlight
	}
	a := &API{
		cfg:      cfg,
		stores:   stores,
		now:      opts.Now,
		inFlight: make(chan struct{}, cfg.MaxInFlight),
		metrics:  newMetrics(opts.Registry),
		registry: opts.Registry,
	}
	a.handler = a.routes(true)
	a.prometheus = a.routes(false)
	return a
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.handler.ServeHTTP(w, r) }

// PrometheusHandler serves the Prometheus routes and /healthz, and nothing else, so that a
// credential allowed to reach its Service, such as a Grafana data source's, reads metrics only.
func (a *API) PrometheusHandler() http.Handler { return a.prometheus }

func (a *API) routes(all bool) http.Handler {
	mux := http.NewServeMux()
	read := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, a.guard(h)) }

	if all {
		read("GET "+Prefix+"/workloads", a.handleListWorkloads)
		read("GET "+Prefix+"/workloads/{uid}", a.handleGetWorkload)
		read("GET "+Prefix+"/workloads/{uid}/instances", a.handleWorkloadInstances)
		read("GET "+Prefix+"/workloads/{uid}/training/metrics", a.handleTrainingMetrics)
		read("GET "+Prefix+"/workloads/{uid}/training/points", a.handleTrainingPoints)
		read("GET "+Prefix+"/events", a.handleListEvents)
		read("GET "+Prefix+"/alerts", a.handleListAlerts)
		read("GET "+Prefix+"/alerts/{id}", a.handleGetAlert)
		read("POST "+Prefix+"/logs/search", a.handleLogSearch)
		read("GET "+Prefix+"/retention", a.handleRetention)
		read("GET "+Prefix+"/gpu-aggregation/{dimension}/hourly-stats", a.handleHourlyStats)
		read("GET "+Prefix+"/gpu-aggregation/overview", a.handleOverview)
	}
	for _, p := range prometheusPaths {
		read("GET "+Prefix+"/prometheus"+p, a.handlePrometheus)
		read("POST "+Prefix+"/prometheus"+p, a.handlePrometheus)
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	if all {
		mux.HandleFunc("GET /readyz", a.handleReady)
		mux.Handle("GET /metrics", promhttp.HandlerFor(a.registry, promhttp.HandlerOpts{}))
	}
	mux.HandleFunc("/", a.handleNotFound)

	return a.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ServeMux answers an unclean path with a redirect to the clean one, and the redirect
		// would leave the service proxy path; such a path is simply not a route.
		if r.URL.Path != "/" && path.Clean(r.URL.Path) != r.URL.Path {
			a.handleNotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

// handleNotFound answers a path that is not a route with 404 no_route.
func (a *API) handleNotFound(w http.ResponseWriter, r *http.Request) {
	a.writeError(w, r, noRoute(r.Method, r.URL.Path))
}

// ReadyResponse is the body of /readyz.
type ReadyResponse struct {
	Ready  bool              `json:"ready"`
	Stores map[string]string `json:"stores"`
	Meta
}

func (a *API) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	checks := map[string]func(context.Context) error{
		store.Postgres:        a.stores.Postgres.Ping,
		store.OpenSearch:      a.stores.OpenSearch.Ping,
		store.VictoriaMetrics: a.stores.VM.Ping,
	}
	resp := &ReadyResponse{Ready: true, Stores: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, ping := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state := "ok"
			if err := ping(ctx); err != nil {
				state = "unavailable: " + err.Error()
			}
			mu.Lock()
			resp.Stores[name] = state
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, name := range a.cfg.RequiredStores {
		if resp.Stores[name] != "ok" {
			resp.Ready = false
		}
	}
	status := http.StatusOK
	if !resp.Ready {
		status = http.StatusServiceUnavailable
	}
	a.writeJSON(w, status, resp)
}
