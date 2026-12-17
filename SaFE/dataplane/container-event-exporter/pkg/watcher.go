/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

// maxBufferedBatches bounds how many full batches a failing database can pile up in memory; past that
// the oldest events are dropped.
const maxBufferedBatches = 10

type EventWatcher struct {
	client     kubernetes.Interface
	namespaces []string
	buffer     []ContainerEvent
	mu         sync.Mutex
	maxSize    int
	flushFn    func([]ContainerEvent) error
	// failing is set while the last flush failed, so new events wait for the periodic retry instead of
	// hitting the database once per event.
	failing   bool
	factories []informers.SharedInformerFactory
	synced    atomic.Bool
	// pods, when set, finds the uid of the pod a controller event names; podClient watches the pods for it.
	pods      *podIndex
	podClient metadata.Interface
}

func NewEventWatcher(client kubernetes.Interface, namespaces []string, maxSize int, flushFn func([]ContainerEvent) error) *EventWatcher {
	return &EventWatcher{
		client:     client,
		namespaces: namespaces,
		buffer:     make([]ContainerEvent, 0, maxSize),
		maxSize:    maxSize,
		flushFn:    flushFn,
	}
}

// WatchPods makes the watcher fill the pod uid of the controller events that name a pod, from a watch of the
// pods' metadata in the same namespaces as the events.
func (w *EventWatcher) WatchPods(client metadata.Interface) {
	w.podClient = client
	w.pods = newPodIndex()
}

// Start lists and watches Events, in the configured namespaces only when there are any, and returns
// once the initial list is handled. With WatchPods, the pods are listed first, for a bounded time.
func (w *EventWatcher) Start(ctx context.Context) {
	scopes := w.namespaces
	if len(scopes) == 0 {
		scopes = []string{""}
	}
	if w.pods != nil && w.podClient != nil {
		w.pods.start(ctx, w.podClient, scopes)
	}
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			ev, ok := obj.(*corev1.Event)
			if !ok {
				return
			}
			w.handleEvent(ev)
		},
		UpdateFunc: func(_, newObj interface{}) {
			ev, ok := newObj.(*corev1.Event)
			if !ok {
				return
			}
			w.handleEvent(ev)
		},
	}
	for _, ns := range scopes {
		var opts []informers.SharedInformerOption
		if ns != "" {
			opts = append(opts, informers.WithNamespace(ns))
		}
		factory := informers.NewSharedInformerFactoryWithOptions(w.client, 0, opts...)
		if _, err := factory.Core().V1().Events().Informer().AddEventHandler(handler); err != nil {
			klog.Errorf("Adding the event handler for namespace %q: %v", ns, err)
		}
		w.factories = append(w.factories, factory)
	}
	for _, f := range w.factories {
		f.Start(ctx.Done())
	}
	for _, f := range w.factories {
		f.WaitForCacheSync(ctx.Done())
	}
	w.synced.Store(ctx.Err() == nil)
	klog.Infof("Event watcher started, watching %d namespaces", len(w.namespaces))
}

// Synced reports whether the initial list of events has been handled.
func (w *EventWatcher) Synced() bool {
	return w.synced.Load()
}

// Stop waits for the informers to finish; the context given to Start must be cancelled first.
func (w *EventWatcher) Stop() {
	for _, f := range w.factories {
		f.Shutdown()
	}
	if w.pods != nil {
		w.pods.stop()
	}
}

func (w *EventWatcher) handleEvent(ev *corev1.Event) {
	if !w.shouldProcess(ev) {
		return
	}
	ce := toContainerEvent(ev, time.Now())
	ce.podLookup = fillControllerPod(&ce, ev)

	w.mu.Lock()
	w.buffer = append(w.buffer, ce)
	shouldFlush := len(w.buffer) >= w.maxSize && !w.failing
	w.mu.Unlock()

	if shouldFlush {
		w.Flush()
	}
}

// toContainerEvent is the row of an event. The pod columns are the pod's
// only when the event is on a pod; the involved columns always name the
// object the event is on, a controller or a node included.
func toContainerEvent(ev *corev1.Event, now time.Time) ContainerEvent {
	first := ev.FirstTimestamp.Time
	last := ev.LastTimestamp.Time
	count := ev.Count
	if first.IsZero() {
		if ev.EventTime.Time.IsZero() {
			first = now
		} else {
			first = ev.EventTime.Time
		}
	}
	// events.k8s.io writers keep a repeated event's count and last time in
	// its series, not in the core fields.
	if ev.Series != nil {
		if count < ev.Series.Count {
			count = ev.Series.Count
		}
		if t := ev.Series.LastObservedTime.Time; t.After(last) {
			last = t
		}
	}
	if last.IsZero() {
		last = first
	}
	if count == 0 {
		count = 1
	}

	obj := ev.InvolvedObject
	ce := ContainerEvent{
		EventUID:        string(ev.UID),
		Namespace:       ev.Namespace,
		EventType:       ev.Type,
		Reason:          ev.Reason,
		Message:         ev.Message,
		FirstTimestamp:  first,
		LastTimestamp:   last,
		Count:           count,
		SourceHost:      ev.Source.Host,
		SourceComponent: ev.Source.Component,
		InvolvedUID:     string(obj.UID),
		InvolvedKind:    obj.Kind,
		InvolvedName:    obj.Name,
	}
	if obj.Kind == "Pod" {
		ce.PodName = obj.Name
		ce.PodUID = string(obj.UID)
		ce.ContainerName = containerFromFieldPath(obj.FieldPath)
	}
	return ce
}

// containerFromFieldPath reads the container an event's fieldPath points
// at: spec.containers{name}, spec.initContainers{name} or
// spec.ephemeralContainers{name}; empty for any other path.
func containerFromFieldPath(fieldPath string) string {
	for _, prefix := range []string{"spec.containers{", "spec.initContainers{", "spec.ephemeralContainers{"} {
		rest, ok := strings.CutPrefix(fieldPath, prefix)
		if !ok {
			continue
		}
		if name, _, ok := strings.Cut(rest, "}"); ok {
			return name
		}
	}
	return ""
}

func (w *EventWatcher) shouldProcess(ev *corev1.Event) bool {
	if len(w.namespaces) == 0 {
		return true
	}
	for _, ns := range w.namespaces {
		if ev.Namespace == ns {
			return true
		}
	}
	return false
}

// Flush writes the buffered events. A batch that fails goes back in front of the events buffered
// since, so the next flush retries it.
func (w *EventWatcher) Flush() {
	w.mu.Lock()
	if len(w.buffer) == 0 {
		w.mu.Unlock()
		return
	}
	batch := w.buffer
	w.buffer = make([]ContainerEvent, 0, w.maxSize)
	w.mu.Unlock()

	if w.pods != nil {
		w.pods.resolve(batch)
	}
	err := w.flushFn(batch)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.failing = err != nil
	if err == nil {
		return
	}
	w.buffer = append(batch, w.buffer...)
	if limit := maxBufferedBatches * w.maxSize; len(w.buffer) > limit {
		dropped := len(w.buffer) - limit
		w.buffer = w.buffer[dropped:]
		klog.Errorf("Dropped the %d oldest buffered events: the database has been failing for %d batches", dropped, maxBufferedBatches)
	}
}

func (w *EventWatcher) StartPeriodicFlush(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			w.Flush()
			return
		case <-ticker.C:
			w.Flush()
		}
	}
}
