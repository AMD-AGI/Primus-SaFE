/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

type Exporter struct {
	cfg     *Config
	store   *Store
	watcher *EventWatcher
	server  *http.Server

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewExporter(cfg *Config) (*Exporter, error) {
	store, err := NewStore(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("create store: %w", err)
	}

	k8sCfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("k8s config: %w", err)
	}
	k8sClient, err := kubernetes.NewForConfig(k8sCfg)
	if err != nil {
		return nil, fmt.Errorf("k8s client: %w", err)
	}
	e := newExporter(cfg, store, k8sClient)
	if cfg.Pods.Enabled {
		metadataClient, err := metadata.NewForConfig(k8sCfg)
		if err != nil {
			return nil, fmt.Errorf("k8s metadata client: %w", err)
		}
		e.watcher.WatchPods(metadataClient)
	}
	return e, nil
}

func newExporter(cfg *Config, store *Store, k8sClient kubernetes.Interface) *Exporter {
	flushFn := func(events []ContainerEvent) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := store.BatchInsert(ctx, events); err != nil {
			klog.Errorf("Failed to flush %d events, keeping them for the next flush: %v", len(events), err)
			return err
		}
		klog.V(2).Infof("Flushed %d events to database", len(events))
		return nil
	}

	watcher := NewEventWatcher(k8sClient, cfg.Namespaces, cfg.Buffer.MaxSize, flushFn)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !watcher.Synced() {
			http.Error(w, "listing events", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.Server.Port),
		Handler: mux,
	}

	return &Exporter{
		cfg:     cfg,
		store:   store,
		watcher: watcher,
		server:  server,
	}
}

// Start serves the health endpoints first, since the initial list of a large cluster's events can
// outlast the liveness probe, then returns once that list is handled.
func (e *Exporter) Start(ctx context.Context) error {
	if err := e.store.EnsureSchema(ctx); err != nil {
		return fmt.Errorf("ensure schema: %w", err)
	}
	ctx, e.cancel = context.WithCancel(ctx)

	go func() {
		klog.Infof("Health server listening on :%d", e.cfg.Server.Port)
		if err := e.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			klog.Errorf("Health server error: %v", err)
		}
	}()

	flushInterval := time.Duration(e.cfg.Buffer.FlushInterval) * time.Second
	e.wg.Add(2)
	go func() {
		defer e.wg.Done()
		e.watcher.StartPeriodicFlush(ctx, flushInterval)
	}()
	go func() {
		defer e.wg.Done()
		e.runRetention(ctx)
	}()

	e.watcher.Start(ctx)
	return nil
}

// runRetention deletes events last seen longer ago than the retention
// allows, at start and then every interval.
func (e *Exporter) runRetention(ctx context.Context) {
	r := e.cfg.Retention
	if r.MaxAgeDays <= 0 {
		klog.Info("Retention disabled: container_event keeps every event")
		return
	}
	interval := time.Duration(r.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = time.Hour
	}
	maxAge := time.Duration(r.MaxAgeDays) * 24 * time.Hour
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		n, err := e.store.DeleteOlderThan(pctx, time.Now().Add(-maxAge))
		cancel()
		if err != nil {
			klog.Errorf("Retention: deleting events older than %d days: %v", r.MaxAgeDays, err)
		} else if n > 0 {
			klog.Infof("Retention: deleted %d events older than %d days", n, r.MaxAgeDays)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Stop stops the informers and the background loops, writes what is still buffered, and only then
// closes the database.
func (e *Exporter) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.watcher.Stop()
	e.wg.Wait()
	e.watcher.Flush()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = e.server.Shutdown(ctx)
	_ = e.store.Close()
}
