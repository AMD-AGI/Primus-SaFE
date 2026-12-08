/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package metrics holds the log puller's Prometheus metrics.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Reasons for dropped lines.
const (
	DropRate       = "rate"
	DropSpoolFull  = "spool_full"
	DropBadRequest = "bad_request"
	// DropSpoolError counts the lines of a batch that could not be written to the spool.
	DropSpoolError = "spool_error"
)

// Metrics is the set of puller metrics. Its methods are safe for concurrent use.
type Metrics struct {
	Shipped     prometheus.Counter
	Dropped     *prometheus.CounterVec
	BufferBytes prometheus.Gauge
	Followers   prometheus.Gauge
	PushErrors  prometheus.Counter
	NoLog       prometheus.Counter
	gatherer    prometheus.Gatherer
}

// New creates the metrics and registers them on reg. When reg is also a
// Gatherer (a *prometheus.Registry), Handler serves it; otherwise Handler
// serves the default gatherer. A nil reg gets a fresh registry.
func New(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.NewRegistry()
	}
	m := &Metrics{
		Shipped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vk_log_puller_lines_shipped_total",
			Help: "Log lines accepted by the store route.",
		}),
		Dropped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "vk_log_puller_lines_dropped_total",
			Help: "Log lines dropped, by reason (rate, spool_full, bad_request, spool_error); spool_full counts dropped batches, not lines.",
		}, []string{"reason"}),
		BufferBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "vk_log_puller_buffer_bytes",
			Help: "Bytes of unsent batches kept on disk.",
		}),
		Followers: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "vk_log_puller_active_followers",
			Help: "Container log followers running.",
		}),
		PushErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vk_log_puller_push_errors_total",
			Help: "Failed pushes to the store route.",
		}),
		NoLog: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vk_log_puller_containers_without_log_total",
			Help: "Container log streams stopped because the node holds no log of the container.",
		}),
		gatherer: prometheus.DefaultGatherer,
	}
	if g, ok := reg.(prometheus.Gatherer); ok {
		m.gatherer = g
	}
	reg.MustRegister(m.Shipped, m.Dropped, m.BufferBytes, m.Followers, m.PushErrors, m.NoLog)
	for _, r := range []string{DropRate, DropSpoolFull, DropBadRequest, DropSpoolError} {
		m.Dropped.WithLabelValues(r)
	}
	return m
}

// AddShipped counts n lines accepted by the store.
func (m *Metrics) AddShipped(n int) { m.Shipped.Add(float64(n)) }

// AddDropped counts n lines dropped for reason.
func (m *Metrics) AddDropped(reason string, n int) {
	m.Dropped.WithLabelValues(reason).Add(float64(n))
}

// SetBufferBytes sets the size of the unsent data on disk.
func (m *Metrics) SetBufferBytes(n int64) { m.BufferBytes.Set(float64(n)) }

// SetFollowers sets the number of running followers.
func (m *Metrics) SetFollowers(n int) { m.Followers.Set(float64(n)) }

// IncPushError counts one failed push.
func (m *Metrics) IncPushError() { m.PushErrors.Inc() }

// IncNoLog counts one container whose log stream was stopped for lack of a log.
func (m *Metrics) IncNoLog() { m.NoLog.Inc() }

// Handler serves the metrics for /metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.gatherer, promhttp.HandlerOpts{})
}
