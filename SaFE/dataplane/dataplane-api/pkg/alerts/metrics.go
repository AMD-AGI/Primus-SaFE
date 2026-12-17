/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import "github.com/prometheus/client_golang/prometheus"

// Results of a received alert.
const (
	resultAccepted = "accepted"
	// resultRejected is an alert that is not one: no name, or a value too long for its column.
	resultRejected = "rejected"
	resultFailed   = "failed"
)

type metrics struct {
	received     *prometheus.CounterVec
	objects      *prometheus.GaugeVec
	objectWrites *prometheus.CounterVec
	overflow     prometheus.Gauge
	sweepErrors  prometheus.Counter
	lastSweep    prometheus.Gauge
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		received: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_alerts_received_total",
			Help: "Alert reports received, by source and result: accepted, rejected or failed to record.",
		}, []string{"source", "result"}),
		objects: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_alert_objects",
			Help: "Alert objects after the last sweep, by state.",
		}, []string{"state"}),
		objectWrites: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_alert_object_writes_total",
			Help: "Writes of Alert objects, by operation (apply or delete) and result.",
		}, []string{"op", "result"}),
		overflow: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_alerts_overflow",
			Help: "1 while there are more alerts than the Alert objects allowed, the rest only in alert_events.",
		}),
		sweepErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_alert_sweep_errors_total",
			Help: "Sweeps that failed a step.",
		}),
		lastSweep: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_alert_sweep_last_success_timestamp_seconds",
			Help: "When a sweep last completed every step.",
		}),
	}
	if reg != nil {
		reg.MustRegister(m.received, m.objects, m.objectWrites, m.overflow, m.sweepErrors, m.lastSweep)
	}
	return m
}
