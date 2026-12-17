/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alerts receives the alerts of the data plane, from vmalert, the log rules and the node
// agents' checks, records each in alert_events, resolves those no source reports any more, and keeps
// one Alert object per alert firing or resolved in the last day, which the management plane watches
// to silence, group and send them.
//
// Every replica receives and sweeps: what they write is the same whichever does it. A row is
// refreshed or inserted under a lock on its fingerprint, a resolve updates only firing rows, and an
// object is written whole by server-side apply from its row, so a second replica's write changes
// nothing.
package alerts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/informers/externalversions"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
)

// Config configures the module.
type Config struct {
	// Namespace holds the Alert objects.
	Namespace string
	// StaleAfter resolves a firing alert no source has reported for this long.
	StaleAfter time.Duration
	// SweepInterval is how often the stale alerts are resolved and the objects compared with
	// alert_events.
	SweepInterval time.Duration
	// SeenInterval is how often a firing alert's lastSeenAt moves: it is its last report rounded down
	// to a multiple of this, so the object is rewritten at most this often while the alert fires.
	SeenInterval time.Duration
	// ResolvedTTL keeps the object of a resolved alert this long.
	ResolvedTTL time.Duration
	// MaxObjects bounds the objects; the alerts beyond are only in alert_events, and an alert says so.
	MaxObjects int
	// Retention deletes the rows of the alerts that ended and started longer ago.
	Retention time.Duration
	// AgentToken is the token POST /api/v1/alerts/agent requires; empty closes it.
	AgentToken string
	// MaxBodyBytes bounds a request body.
	MaxBodyBytes int64
	// WriteWorkers write the objects of the alerts that changed.
	WriteWorkers int
}

// DefaultConfig is the design's: resolved after 3 minutes without a report, lastSeenAt every 5
// minutes, objects kept a day after the alert resolves, at most 2000, rows kept 180 days.
func DefaultConfig() Config {
	return Config{
		StaleAfter:    3 * time.Minute,
		SweepInterval: 30 * time.Second,
		SeenInterval:  5 * time.Minute,
		ResolvedTTL:   24 * time.Hour,
		MaxObjects:    2000,
		Retention:     180 * 24 * time.Hour,
		MaxBodyBytes:  4 << 20,
		WriteWorkers:  2,
	}
}

// Validate rejects a configuration the module would misread.
func (c Config) Validate() error {
	if c.Namespace == "" {
		return fmt.Errorf("alerts: no namespace for the Alert objects")
	}
	for name, d := range map[string]time.Duration{"stale_after": c.StaleAfter, "sweep_interval": c.SweepInterval,
		"seen_interval": c.SeenInterval, "resolved_ttl": c.ResolvedTTL, "retention": c.Retention} {
		if d <= 0 {
			return fmt.Errorf("alerts.%s must be positive, not %s", name, d)
		}
	}
	if c.SweepInterval >= c.StaleAfter {
		return fmt.Errorf("alerts.sweep_interval %s must be below stale_after %s", c.SweepInterval, c.StaleAfter)
	}
	if c.Retention <= c.ResolvedTTL {
		return fmt.Errorf("alerts.retention %s must be above resolved_ttl %s", c.Retention, c.ResolvedTTL)
	}
	if c.MaxObjects <= 0 || c.MaxBodyBytes <= 0 || c.WriteWorkers <= 0 {
		return fmt.Errorf("alerts.max_objects, max_body_bytes and write_workers must be positive")
	}
	return nil
}

// retentionInterval is how often the old rows are deleted, and retentionBatch how many at most one
// statement deletes, so the first run on a large table does not hold one long transaction.
const (
	retentionInterval = time.Hour
	retentionBatch    = 10000
	retentionBatches  = 100
)

// Module is the alerts module of one replica.
type Module struct {
	cfg     Config
	store   *store
	amd     versioned.Interface
	factory externalversions.SharedInformerFactory
	lister  amdlisters.AlertNamespaceLister
	synced  cache.InformerSynced
	queue   workqueue.TypedRateLimitingInterface[string]
	metrics *metrics
	now     func() time.Time

	retentionMu  sync.Mutex
	retentionRan time.Time

	// recordingMu guards recordingSince: when this replica last started being able to record reports,
	// at its start and after each failed write. resolveStale waits for StaleAfter past it, so the
	// sources have reported to it before their alerts are taken for stale.
	recordingMu    sync.Mutex
	recordingSince time.Time
	// started is when Run began, for the grace given the informer to sync.
	started time.Time

	podCacheMu     sync.Mutex
	podCache       map[string]podCacheEntry
	podCachePruned time.Time
}

// informerSyncGrace is how long Run waits for the Alert informer before a sweep that cannot write the
// objects counts as failed: the CRD missing (crds.install=false) or a wrong Role keep it from syncing.
const informerSyncGrace = 2 * time.Minute

// writeFailed notes that the database could not be reached: the sources' reports since may be missing,
// so the stale alerts wait StaleAfter again.
func (m *Module) writeFailed() {
	m.recordingMu.Lock()
	defer m.recordingMu.Unlock()
	m.recordingSince = m.now()
}

// storeFailed notes err of a store call, when it means the database could not be reached: a request
// its sender abandoned, or a statement the database refused (a NUL, a value too long), does not hold the
// stale alerts back.
func (m *Module) storeFailed(err error) {
	if unreachable(err) {
		m.writeFailed()
	}
}

// unreachable reports whether err of a store call means the database could not be reached or answer:
// not a cancelled request, and not an error the database answered with, but for its classes of
// connection exceptions (08), operator intervention (57) and insufficient resources (53).
func unreachable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errRejected) {
		return false
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch pqErr.Code.Class() {
		case "08", "53", "57":
			return true
		}
		return false
	}
	return true
}

// mayResolveStale reports whether this replica has been able to record reports for StaleAfter.
func (m *Module) mayResolveStale() bool {
	m.recordingMu.Lock()
	defer m.recordingMu.Unlock()
	return m.now().Sub(m.recordingSince) >= m.cfg.StaleAfter
}

// New builds the module; db must be writable. Its metrics go to reg.
func New(cfg Config, db *sql.DB, amd versioned.Interface, reg prometheus.Registerer) (*Module, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	factory := externalversions.NewSharedInformerFactoryWithOptions(amd, 0,
		externalversions.WithNamespace(cfg.Namespace),
		externalversions.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = managedByLabel + "=" + FieldManager }))
	informer := factory.Amd().V1().Alerts()
	m := &Module{
		cfg:     cfg,
		store:   &store{db: db},
		amd:     amd,
		factory: factory,
		lister:  informer.Lister().Alerts(cfg.Namespace),
		synced:  informer.Informer().HasSynced,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "alerts"}),
		metrics: newMetrics(reg),
		now:     time.Now,
	}
	if cfg.AgentToken == "" {
		klog.Warning("[alerts] no agent token: POST /api/v1/alerts/agent rejects every request, so no agent check becomes an alert")
	}
	return m, nil
}

// Run watches the objects, writes those of the alerts that change and sweeps, until ctx ends.
func (m *Module) Run(ctx context.Context) {
	m.started = m.now()
	m.recordingMu.Lock()
	m.recordingSince = m.started
	m.recordingMu.Unlock()
	m.factory.Start(ctx.Done())
	var wg sync.WaitGroup
	for range m.cfg.WriteWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if cache.WaitForCacheSync(ctx.Done(), m.synced) {
				for m.processNext(ctx) {
				}
			}
		}()
	}
	go func() {
		<-ctx.Done()
		m.queue.ShutDown()
	}()

	ticker := time.NewTicker(m.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		m.sweep(ctx)
		select {
		case <-ctx.Done():
			wg.Wait()
			m.factory.Shutdown()
			return
		case <-ticker.C:
		}
	}
}

// sweep resolves the stale alerts, deletes the old rows once an hour and brings the objects in line
// with alert_events. The stale alerts wait until this replica has been able to record reports for
// StaleAfter, since its start and since its last failed write: after an outage every row's last_seen
// is old, and resolving them at once would end alerts whose sources only had no one to report to. The
// objects wait until they have been listed; past informerSyncGrace a sweep that still cannot write
// them counts as failed.
func (m *Module) sweep(ctx context.Context) {
	failed := false
	fail := func(format string, args ...any) {
		failed = true
		klog.Errorf("[alerts] "+format, args...)
	}
	if m.mayResolveStale() {
		stale, err := m.store.resolveStale(ctx, m.cfg.StaleAfter)
		if err != nil {
			m.storeFailed(err)
			fail("resolve stale alerts: %v", err)
		} else if len(stale) > 0 {
			klog.Infof("[alerts] resolved %d alerts not reported for %s", len(stale), m.cfg.StaleAfter)
		}
	}
	// Every failure of the database in a sweep holds the stale alerts back, so on a replica no report
	// reaches during an outage the last one is within a sweep of the recovery.
	if err := m.deleteOld(ctx); err != nil {
		m.storeFailed(err)
		fail("delete old alert_events rows: %v", err)
	}
	switch {
	case m.synced():
		if err := m.reconcile(ctx); err != nil {
			fail("reconcile Alert objects: %v", err)
		}
	case m.now().Sub(m.started) >= informerSyncGrace:
		fail("the Alert informer has not synced in %s: is the CRD installed and the Role right?", informerSyncGrace)
	}
	if ctx.Err() != nil {
		return
	}
	if failed {
		m.metrics.sweepErrors.Inc()
	} else {
		m.metrics.lastSweep.SetToCurrentTime()
	}
}

func (m *Module) deleteOld(ctx context.Context) error {
	m.retentionMu.Lock()
	defer m.retentionMu.Unlock()
	now := m.now()
	if now.Sub(m.retentionRan) < retentionInterval {
		return nil
	}
	var total int64
	for range retentionBatches {
		n, err := m.store.deleteOld(ctx, m.cfg.Retention, retentionBatch)
		if err != nil {
			return err
		}
		total += n
		if n < retentionBatch {
			break
		}
	}
	m.retentionRan = now
	if total > 0 {
		klog.Infof("[alerts] deleted %d alert_events rows older than %s", total, m.cfg.Retention)
	}
	return nil
}
