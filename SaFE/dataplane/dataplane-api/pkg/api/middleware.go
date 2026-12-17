/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
)

// CallerHeader optionally names the component a request comes from. It labels the access log and
// the metrics and nothing else: the kube-apiserver service proxy in front has authenticated the
// request, and its API Priority and Fairness limits each ServiceAccount.
const CallerHeader = "X-Dataplane-Caller"

// Callers a request may name.
const (
	CallerSaFEAPIServer       = "safe-apiserver"
	CallerSaFEResourceManager = "safe-resource-manager"
	CallerSaFEJobManager      = "safe-job-manager"
	CallerDebugAgent          = "debug-agent"
	CallerGrafana             = "grafana"
)

// CallerUnknown labels a request that names no caller or one not listed above, so the header's
// value never becomes a label.
const CallerUnknown = "unknown"

var knownCallers = map[string]bool{
	CallerSaFEAPIServer:       true,
	CallerSaFEResourceManager: true,
	CallerSaFEJobManager:      true,
	CallerDebugAgent:          true,
	CallerGrafana:             true,
}

func callerOf(r *http.Request) string {
	if c := r.Header.Get(CallerHeader); knownCallers[c] {
		return c
	}
	return CallerUnknown
}

// DefaultMaxInFlight is how many /dataplane/v1 requests are served at once when Config leaves
// MaxInFlight 0.
const DefaultMaxInFlight = 64

type metrics struct {
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	inFlight    prometheus.Gauge
	storeErrors *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_api_requests_total",
			Help: "Requests answered, by caller, route template and status code.",
		}, []string{"caller", "route", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "dataplane_api_request_duration_seconds",
			Help:    "Time to answer a request, by caller and route template.",
			Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 25, 30},
		}, []string{"caller", "route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_api_requests_in_flight",
			Help: "/dataplane/v1 requests being served.",
		}),
		storeErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_api_store_errors_total",
			Help: "Requests answered 503 because a store could not answer, by store and error code.",
		}, []string{"store", "code"}),
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.duration, m.inFlight, m.storeErrors)
	}
	return m
}

// recorder keeps the status a handler wrote.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// routeOf is the route template of a matched request, e.g. /dataplane/v1/workloads/{uid}.
func routeOf(r *http.Request) string {
	p := r.Pattern
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[i+1:]
	}
	if p == "" || p == "/" {
		return "unmatched"
	}
	return p
}

// instrument logs and counts every request.
func (a *API) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := a.now()
		rec := &recorder{ResponseWriter: w}
		rec.Header().Set(ServerTimeHeader, formatTime(start))
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		caller := callerOf(r)
		route := routeOf(r)
		elapsed := a.now().Sub(start)
		a.metrics.requests.WithLabelValues(caller, route, strconv.Itoa(rec.status)).Inc()
		a.metrics.duration.WithLabelValues(caller, route).Observe(elapsed.Seconds())
		level := klog.Level(2)
		if !strings.HasPrefix(r.URL.Path, Prefix) {
			level = 4
		}
		klog.V(level).InfoS("request", "caller", caller, "method", r.Method, "route", route, "path", r.URL.Path,
			"status", rec.status, "bytes", rec.bytes, "duration", elapsed.Round(time.Millisecond))
	})
}

// guard admits a /dataplane/v1 request while fewer than MaxInFlight are being served, so that a
// burst, whoever sends it, cannot pile up queries on the stores.
func (a *API) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case a.inFlight <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "1")
			a.writeError(w, r, &apiError{status: http.StatusTooManyRequests, code: CodeOverloaded,
				msg: "too many requests in flight"})
			return
		}
		a.metrics.inFlight.Inc()
		defer func() {
			a.metrics.inFlight.Dec()
			<-a.inFlight
		}()
		if a.cfg.RequestTimeout > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), a.cfg.RequestTimeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}
