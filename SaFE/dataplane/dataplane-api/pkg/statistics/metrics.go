/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// The job label values.
const (
	jobOverview      = "overview"
	jobCache         = "cache"
	jobHourly        = "hourly"
	jobWorkloadStats = "workload_statistics"
	jobObjects       = "gpu_utilization"
)

type metrics struct {
	leader      prometheus.Gauge
	jobErrors   *prometheus.CounterVec
	lastSuccess *prometheus.GaugeVec
	// emptyHours counts the hours a dimension had GPUs to measure and no sample; emptyStreak is
	// the run of such hours up to the last hour done, and noData is 1 once the run reaches the
	// alert length.
	emptyHours  *prometheus.CounterVec
	emptyStreak *prometheus.GaugeVec
	noData      *prometheus.GaugeVec
	hourDone    prometheus.Gauge

	objects         *prometheus.GaugeVec
	objectWrites    *prometheus.CounterVec
	objectInterval  prometheus.Gauge
	windows         prometheus.Gauge
	rejectedWindows prometheus.Gauge
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		leader: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_statistics_leader",
			Help: "1 while this replica holds the statistics Lease and runs the statistics jobs.",
		}),
		jobErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_statistics_job_errors_total",
			Help: "Runs of a statistics job that failed in part or in whole.",
		}, []string{"job"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_statistics_last_success_timestamp_seconds",
			Help: "Unix time of the last run of a statistics job that completed without an error.",
		}, []string{"job"}),
		emptyHours: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_statistics_empty_hours_total",
			Help: "Hours in which a dimension had allocated GPUs but VictoriaMetrics had no sample; each is written as a no_data row.",
		}, []string{"dimension"}),
		emptyStreak: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_statistics_empty_hour_streak",
			Help: "Empty hours in a row of a dimension, up to the last hour done.",
		}, []string{"dimension"}),
		noData: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_statistics_no_data",
			Help: "1 while a dimension has had empty hours in a row for at least the alert length (3 by default).",
		}, []string{"dimension"}),
		hourDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_statistics_hour_done_timestamp_seconds",
			Help: "Start of the last hour the hourly statistics completed.",
		}),
		objects: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_gpu_utilization_objects",
			Help: "GPUUtilization objects written in the last round, by subject.",
		}, []string{"subject"}),
		objectWrites: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_gpu_utilization_writes_total",
			Help: "Writes of GPUUtilization objects, by operation and result.",
		}, []string{"operation", "result"}),
		objectInterval: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_gpu_utilization_interval_seconds",
			Help: "The interval between the rounds writing the GPUUtilization objects.",
		}),
		windows: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_gpu_utilization_windows",
			Help: "Windows computed for every workload in the last round.",
		}),
		rejectedWindows: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_gpu_utilization_rejected_windows",
			Help: "Entries of the windows ConfigMap left out in the last round: unreadable, outside (0, 24h], not a whole number of steps, or past the first 8.",
		}),
	}
	reg.MustRegister(m.leader, m.jobErrors, m.lastSuccess, m.emptyHours, m.emptyStreak, m.noData, m.hourDone,
		m.objects, m.objectWrites, m.objectInterval, m.windows, m.rejectedWindows)
	return m
}
