/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package logrules runs the log rules the alert controller renders into the ConfigMap
// dataplane-log-rules: an event rule counts the Kubernetes events of container_event, per pod, and a
// container rule the container log lines telemetry-gateway forwards, per workload and node, and a kernel
// rule the kernel log lines it forwards, per node. A group
// matched at least threshold times within the window fires an alert into the alerts module, at every
// evaluation while it does; once it stops, the alert resolves as a stale one. alert_events keeps the
// alert firing across restarts, so a restart sends nothing again.
//
// It moves Robust's log-alert-evaluator, which counted container_event, and the LogAlertEngine of
// telemetry-gateway, which matched live log lines. Every replica runs it: a replica counts the lines
// it is sent for a few seconds and writes the counts to log_rule_matches, so a rule's count is that of
// every replica, and reporting an alert twice changes nothing.
package logrules

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
)

// Config configures the module.
type Config struct {
	// Namespace holds the ConfigMap.
	Namespace string
	ConfigMap string
	// ReloadInterval is how often the ConfigMap is read.
	ReloadInterval time.Duration
	// Interval is how often the rules are evaluated; below the alerts module's stale timeout, so an
	// alert whose condition holds stays firing.
	Interval time.Duration
	// FlushInterval is how often a replica writes the counts of the lines it matched.
	FlushInterval time.Duration
	// MaxEventRows bounds the events one evaluation of an event rule reads, the newest first.
	MaxEventRows int
	// MaxGroups bounds the groups a replica counts between two flushes; lines of more are dropped.
	MaxGroups int
	// MaxBodyBytes bounds a batch of lines.
	MaxBodyBytes int64
}

// DefaultConfig evaluates every minute, reads the ConfigMap every 30 seconds and writes the counts of
// the lines every 10.
func DefaultConfig() Config {
	return Config{
		ConfigMap:      amdv1.LogRulesConfigMap,
		ReloadInterval: 30 * time.Second,
		Interval:       time.Minute,
		FlushInterval:  10 * time.Second,
		MaxEventRows:   20000,
		MaxGroups:      10000,
		MaxBodyBytes:   8 << 20,
	}
}

// Validate rejects a configuration the module would misread.
func (c Config) Validate() error {
	if c.Namespace == "" || c.ConfigMap == "" {
		return fmt.Errorf("log_rules: no namespace or ConfigMap")
	}
	for name, d := range map[string]time.Duration{"reload_interval": c.ReloadInterval, "interval": c.Interval,
		"flush_interval": c.FlushInterval} {
		if d <= 0 {
			return fmt.Errorf("log_rules.%s must be positive", name)
		}
	}
	if c.FlushInterval >= c.Interval {
		return fmt.Errorf("log_rules.flush_interval %s must be below interval %s", c.FlushInterval, c.Interval)
	}
	if c.MaxEventRows <= 0 || c.MaxGroups <= 0 || c.MaxBodyBytes <= 0 {
		return fmt.Errorf("log_rules.max_event_rows, max_groups and max_body_bytes must be positive")
	}
	return nil
}

// Reporter records a firing alert of a log rule: the alerts module.
type Reporter interface {
	FireLogAlert(ctx context.Context, in alerts.LogAlert) error
}

const (
	// retentionInterval is how often the counts older than the longest window are deleted.
	retentionInterval = time.Hour
	// absentVersion is the version of the rules while the ConfigMap does not exist, and initialVersion
	// theirs before it is read.
	absentVersion  = "<absent>"
	initialVersion = "<unread>"
)

// Module is the log rule module of one replica.
type Module struct {
	cfg     Config
	db      *sql.DB
	kube    kubernetes.Interface
	report  Reporter
	metrics *metrics
	now     func() time.Time

	rules atomic.Pointer[ruleSet]

	mu      sync.Mutex
	pending map[pendingKey]*pendingGroup

	retentionRan time.Time
}

// New builds the module; db must be writable.
func New(cfg Config, db *sql.DB, kube kubernetes.Interface, report Reporter, reg prometheus.Registerer) (*Module, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	m := &Module{
		cfg:     cfg,
		db:      db,
		kube:    kube,
		report:  report,
		metrics: newMetrics(reg),
		now:     time.Now,
		pending: map[pendingKey]*pendingGroup{},
	}
	m.rules.Store(&ruleSet{version: initialVersion, invalid: map[string]string{}})
	return m, nil
}

// Run reads the rules, writes the counts of the lines and evaluates the rules until ctx ends, and then
// writes the counts it still holds. The rules are evaluated once at the start, so after a restart their
// alerts are reported before the alerts module takes them for stale. Each round runs under a deadline
// of its period, so a statement that hangs does not stop the next.
func (m *Module) Run(ctx context.Context) {
	m.reload(ctx)
	m.bounded(ctx, m.cfg.Interval, m.evaluate)
	var wg sync.WaitGroup
	every := func(d time.Duration, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(d)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					m.bounded(ctx, d, fn)
				}
			}
		}()
	}
	every(m.cfg.ReloadInterval, m.reload)
	every(m.cfg.FlushInterval, m.flush)
	every(m.cfg.Interval, m.evaluate)
	wg.Wait()
	final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.flush(final)
}

// bounded runs fn under a deadline of d.
func (m *Module) bounded(ctx context.Context, d time.Duration, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	fn(ctx)
}

// reload reads the ConfigMap. Without it there are no rules; when it cannot be read, the rules read
// last stay.
func (m *Module) reload(ctx context.Context) {
	cm, err := m.kube.CoreV1().ConfigMaps(m.cfg.Namespace).Get(ctx, m.cfg.ConfigMap, metav1.GetOptions{})
	current := m.rules.Load()
	var set *ruleSet
	switch {
	case apierrors.IsNotFound(err):
		if current.version == absentVersion {
			return
		}
		set = &ruleSet{version: absentVersion, invalid: map[string]string{}}
	case err != nil:
		klog.Warningf("[logrules] read ConfigMap %s: %v; the rules read last stay", m.cfg.ConfigMap, err)
		m.metrics.reloadErrors.Inc()
		return
	default:
		if cm.ResourceVersion != "" && cm.ResourceVersion == current.version {
			return
		}
		set = compileRules(cm.ResourceVersion, cm.Data, m.cfg.Interval+m.cfg.FlushInterval)
	}
	for k, reason := range set.invalid {
		klog.Warningf("[logrules] ConfigMap %s: left out %s: %s", m.cfg.ConfigMap, k, reason)
	}
	templateErrors := 0
	for k, errs := range set.templateErrors {
		templateErrors += len(errs)
		for _, e := range errs {
			klog.Warningf("[logrules] ConfigMap %s: %s: %s; used as written", m.cfg.ConfigMap, k, e)
		}
	}
	m.metrics.templateErrors.Set(float64(templateErrors))
	kernel := 0
	for _, r := range set.lines {
		if r.source == amdv1.LogRuleKernel {
			kernel++
		}
	}
	klog.Infof("[logrules] %d event, %d container and %d kernel rules", len(set.events), len(set.lines)-kernel, kernel)
	m.metrics.rules.WithLabelValues(string(amdv1.LogRuleEvent)).Set(float64(len(set.events)))
	m.metrics.rules.WithLabelValues(string(amdv1.LogRuleContainer)).Set(float64(len(set.lines) - kernel))
	m.metrics.rules.WithLabelValues(string(amdv1.LogRuleKernel)).Set(float64(kernel))
	m.metrics.invalidRules.Set(float64(len(set.invalid)))
	m.rules.Store(set)
}

// evaluate counts every rule over its window and reports the groups at or above its threshold.
func (m *Module) evaluate(ctx context.Context) {
	set := m.rules.Load()
	now := m.now()
	failed := false
	for _, r := range set.events {
		if err := m.evaluateEvents(ctx, r, now); err != nil {
			failed = true
			m.metrics.evaluationErrors.WithLabelValues(string(amdv1.LogRuleEvent)).Inc()
			klog.Warningf("[logrules] evaluate %s: %v", r.name, err)
		}
	}
	for _, r := range set.lines {
		if err := m.evaluateLines(ctx, r, now); err != nil {
			failed = true
			m.metrics.evaluationErrors.WithLabelValues(string(r.source)).Inc()
			klog.Warningf("[logrules] evaluate %s: %v", r.name, err)
		}
	}
	if err := m.deleteOld(ctx, now); err != nil {
		failed = true
		klog.Warningf("[logrules] delete old counts: %v", err)
	}
	if !failed && ctx.Err() == nil {
		m.metrics.lastEvaluation.SetToCurrentTime()
	}
}

// fire reports the alert of a group; a failure is counted, and the next evaluation reports it again.
func (m *Module) fire(ctx context.Context, r *rule, a alerts.LogAlert) {
	result := "ok"
	if err := m.report.FireLogAlert(ctx, a); err != nil {
		result = "error"
		klog.V(2).Infof("[logrules] report %s: %v", r.name, err)
	}
	m.metrics.reports.WithLabelValues(result).Inc()
}

// deleteOld deletes, once an hour, the counts older than the longest window.
func (m *Module) deleteOld(ctx context.Context, now time.Time) error {
	if now.Sub(m.retentionRan) < retentionInterval {
		return nil
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM log_rule_matches WHERE bucket < $1`, now.Add(-maxWindow-time.Hour)); err != nil {
		return err
	}
	m.retentionRan = now
	return nil
}

type metrics struct {
	rules            *prometheus.GaugeVec
	invalidRules     prometheus.Gauge
	reloadErrors     prometheus.Counter
	lines            prometheus.Counter
	matches          *prometheus.CounterVec
	droppedGroups    prometheus.Counter
	flushErrors      prometheus.Counter
	evaluationErrors *prometheus.CounterVec
	reports          *prometheus.CounterVec
	lastEvaluation   prometheus.Gauge
	templateErrors   prometheus.Gauge
	eventRowsCapped  prometheus.Counter
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		rules: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dataplane_log_rules", Help: "Log rules loaded, by source: event, container or kernel.",
		}, []string{"source"}),
		invalidRules: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_log_rules_invalid", Help: "Keys of the log rules ConfigMap that hold no rule this replica can run.",
		}),
		reloadErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_log_rules_reload_errors_total", Help: "Reads of the log rules ConfigMap that failed.",
		}),
		lines: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_log_rule_lines_total", Help: "Container and kernel log lines received for the rules.",
		}),
		matches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_log_rule_matches_total", Help: "Container and kernel log lines that matched, by rule.",
		}, []string{"rule"}),
		droppedGroups: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_log_rule_dropped_lines_total", Help: "Matching lines not counted: more groups than max_groups between two flushes.",
		}),
		flushErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_log_rule_flush_errors_total", Help: "Writes of the counts of matching lines that failed; those counts are lost.",
		}),
		evaluationErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_log_rule_evaluation_errors_total", Help: "Evaluations of a rule that failed, by source.",
		}, []string{"source"}),
		reports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dataplane_log_rule_reports_total", Help: "Alerts of the log rules reported to the alerts module, by result.",
		}, []string{"result"}),
		lastEvaluation: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_log_rule_last_evaluation_timestamp_seconds", Help: "When every rule was last evaluated without an error.",
		}),
		templateErrors: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dataplane_log_rule_template_errors", Help: "Label and annotation templates of the loaded rules used as written: they do not parse here, or range over a number.",
		}),
		eventRowsCapped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dataplane_log_rule_event_rows_capped_total", Help: "Evaluations of an event rule that read max_event_rows events, the newest of its window, and may have counted fewer than there are.",
		}),
	}
	if reg != nil {
		reg.MustRegister(m.rules, m.invalidRules, m.reloadErrors, m.lines, m.matches, m.droppedGroups, m.flushErrors,
			m.evaluationErrors, m.reports, m.lastEvaluation, m.templateErrors, m.eventRowsCapped)
	}
	return m
}
