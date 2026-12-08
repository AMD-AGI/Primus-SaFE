/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// flushes records what a watcher hands to its flush function.
type flushes struct {
	mu      sync.Mutex
	batches [][]ContainerEvent
}

func (f *flushes) fn(events []ContainerEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, events)
}

func (f *flushes) events() []ContainerEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []ContainerEvent
	for _, b := range f.batches {
		all = append(all, b...)
	}
	return all
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func event(ns, uid, reason string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: uid, UID: types.UID("uid-" + uid)},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p", UID: "pod-1"},
		Type:           "Warning", Reason: reason, Count: 1,
		FirstTimestamp: metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)),
	}
}

func TestWatcherFlushesAtMaxSizeAndSkipsOtherNamespaces(t *testing.T) {
	var f flushes
	w := NewEventWatcher(nil, []string{"team"}, 2, f.fn)
	w.handleEvent(event("team", "a", "BackOff"))
	w.handleEvent(event("other", "b", "BackOff"))
	if got := len(f.events()); got != 0 {
		t.Fatalf("flushed %d events before the buffer was full", got)
	}
	w.handleEvent(event("team", "c", "BackOff"))
	got := f.events()
	if len(got) != 2 || got[0].EventUID != "uid-a" || got[1].EventUID != "uid-c" {
		t.Errorf("flushed %+v, want the two events of namespace team", got)
	}
	w.Flush()
	if len(f.batches) != 1 {
		t.Errorf("flushing an empty buffer called the flush function")
	}
}

func TestWatcherWithoutNamespacesTakesEveryEvent(t *testing.T) {
	w := NewEventWatcher(nil, nil, 10, func([]ContainerEvent) {})
	if !w.shouldProcess(event("any", "a", "BackOff")) {
		t.Error("a watcher without namespaces skipped an event")
	}
}

func TestWatcherPeriodicFlushFlushesOnTickAndOnStop(t *testing.T) {
	var f flushes
	w := NewEventWatcher(nil, nil, 100, f.fn)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.StartPeriodicFlush(ctx, 20*time.Millisecond)
		close(done)
	}()
	w.handleEvent(event("team", "a", "BackOff"))
	waitFor(t, "the tick to flush", func() bool { return len(f.events()) == 1 })
	w.handleEvent(event("team", "b", "BackOff"))
	cancel()
	<-done
	if got := len(f.events()); got != 2 {
		t.Errorf("flushed %d events, want the last one flushed on stop", got)
	}
}

func TestWatcherStartFollowsAddedAndUpdatedEvents(t *testing.T) {
	client := fake.NewClientset()
	var f flushes
	w := NewEventWatcher(client, nil, 1, f.fn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)

	ev := event("team", "a", "FailedScheduling")
	created, err := client.CoreV1().Events("team").Create(ctx, ev, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the added event", func() bool { return len(f.events()) == 1 })

	created.Count = 5
	if _, err := client.CoreV1().Events("team").Update(ctx, created, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the updated event", func() bool { return len(f.events()) == 2 })
	if got := f.events()[1]; got.EventUID != "uid-a" || got.Count != 5 || got.Reason != "FailedScheduling" {
		t.Errorf("updated event = %+v", got)
	}
}
