/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"
	"k8s.io/klog/v2"
)

// CallerHeader names the component a request comes from. It is required on every /dataplane/v1
// route; the kube-apiserver service proxy in front has already authenticated the request.
const CallerHeader = "X-Dataplane-Caller"

// Callers.
const (
	CallerSaFEAPIServer       = "safe-apiserver"
	CallerSaFEResourceManager = "safe-resource-manager"
	CallerSaFEJobManager      = "safe-job-manager"
	CallerDebugAgent          = "debug-agent"
	CallerGrafana             = "grafana"
)

var knownCallers = map[string]bool{
	CallerSaFEAPIServer:       true,
	CallerSaFEResourceManager: true,
	CallerSaFEJobManager:      true,
	CallerDebugAgent:          true,
	CallerGrafana:             true,
}

// callerLabel stands for a missing or unknown caller in logs and metrics, which must not take
// the header's value.
const callerLabel = "invalid"

// RateLimit is a token bucket: RPS requests a second on average, Burst at once.
type RateLimit struct {
	RPS   float64
	Burst int
}

// RateLimits gives every caller its own bucket: Callers' entry if it has one, else Default.
type RateLimits struct {
	Default RateLimit
	Callers map[string]RateLimit
}

type limiter struct {
	cfg     RateLimits
	mu      sync.Mutex
	buckets map[string]*rate.Limiter
}

func newLimiter(cfg RateLimits) *limiter {
	return &limiter{cfg: cfg, buckets: map[string]*rate.Limiter{}}
}

// allow takes a token from caller's bucket, or says how long until one is there.
func (l *limiter) allow(caller string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	b := l.buckets[caller]
	if b == nil {
		limit, ok := l.cfg.Callers[caller]
		if !ok {
			limit = l.cfg.Default
		}
		burst := limit.Burst
		if burst < 1 {
			burst = max(1, int(math.Ceil(limit.RPS)))
		}
		b = rate.NewLimiter(rate.Limit(limit.RPS), burst)
		l.buckets[caller] = b
	}
	l.mu.Unlock()
	r := b.ReserveN(now, 1)
	if !r.OK() {
		return false, time.Second
	}
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return false, d
	}
	return true, 0
}

type metrics struct {
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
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
		storeErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_api_store_errors_total",
			Help: "Requests answered 503 because a store could not answer, by store and error code.",
		}, []string{"store", "code"}),
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.duration, m.storeErrors)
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
		caller := r.Header.Get(CallerHeader)
		if !knownCallers[caller] {
			caller = callerLabel
		}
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

// guard admits a /dataplane/v1 request: a known caller within its rate limit.
func (a *API) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := r.Header.Get(CallerHeader)
		if caller == "" {
			a.writeError(w, r, &apiError{status: http.StatusBadRequest, code: CodeInvalidCaller,
				msg: "header " + CallerHeader + " is required"})
			return
		}
		if !knownCallers[caller] {
			a.writeError(w, r, &apiError{status: http.StatusBadRequest, code: CodeInvalidCaller,
				msg: "header " + CallerHeader + " names an unknown caller"})
			return
		}
		if ok, wait := a.limiter.allow(caller, a.now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
			a.writeError(w, r, &apiError{status: http.StatusTooManyRequests, code: CodeRateLimited,
				msg: "rate limit of caller " + caller + " exceeded"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
