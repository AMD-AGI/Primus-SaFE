/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// flushes records what a watcher hands to its flush function, failing while err is set.
type flushes struct {
	mu      sync.Mutex
	batches [][]ContainerEvent
	calls   int
	err     error
}

func (f *flushes) fn(events []ContainerEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return f.err
	}
	f.batches = append(f.batches, events)
	return nil
}

func (f *flushes) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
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
	if f.calls != 1 {
		t.Errorf("flushing an empty buffer called the flush function")
	}
}

func TestWatcherWithoutNamespacesTakesEveryEvent(t *testing.T) {
	w := NewEventWatcher(nil, nil, 10, func([]ContainerEvent) error { return nil })
	if !w.shouldProcess(event("any", "a", "BackOff")) {
		t.Error("a watcher without namespaces skipped an event")
	}
}

func TestAFailedFlushKeepsTheBatchForTheNextOne(t *testing.T) {
	var f flushes
	w := NewEventWatcher(nil, nil, 2, f.fn)
	f.fail(errors.New("failover"))
	w.handleEvent(event("team", "a", "BackOff"))
	w.handleEvent(event("team", "b", "BackOff"))
	if f.calls != 1 {
		t.Fatalf("flush calls = %d, want the size-triggered one", f.calls)
	}
	// While the database fails, new events wait for the periodic flush.
	w.handleEvent(event("team", "c", "BackOff"))
	w.handleEvent(event("team", "d", "BackOff"))
	if f.calls != 1 {
		t.Errorf("flush calls = %d; a failing database was hit once per event", f.calls)
	}
	f.fail(nil)
	w.Flush()
	got := f.events()
	if len(got) != 4 || got[0].EventUID != "uid-a" || got[3].EventUID != "uid-d" {
		t.Errorf("flushed %+v, want a, b, c, d in order", got)
	}
	// The next full buffer flushes on its own again.
	w.handleEvent(event("team", "e", "BackOff"))
	w.handleEvent(event("team", "f", "BackOff"))
	if len(f.events()) != 6 {
		t.Errorf("flushed %d events, want 6", len(f.events()))
	}
}

func TestAFailingDatabaseDropsTheOldestEventsPastTheCap(t *testing.T) {
	var f flushes
	w := NewEventWatcher(nil, nil, 1, f.fn)
	f.fail(errors.New("down"))
	for i := 0; i < maxBufferedBatches+3; i++ {
		w.handleEvent(event("team", string(rune('a'+i)), "BackOff"))
		w.Flush()
	}
	w.mu.Lock()
	kept := len(w.buffer)
	first := w.buffer[0].EventUID
	w.mu.Unlock()
	if kept != maxBufferedBatches || first != "uid-"+string(rune('a'+3)) {
		t.Errorf("kept %d events from %s, want the newest %d", kept, first, maxBufferedBatches)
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
	if w.Synced() {
		t.Error("synced before Start")
	}
	w.Start(ctx)
	if !w.Synced() {
		t.Error("not synced after Start")
	}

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
	cancel()
	w.Stop()
}

func TestWatcherWithNamespacesListsOnlyThose(t *testing.T) {
	client := fake.NewClientset(event("team-a", "a", "BackOff"), event("team-b", "b", "BackOff"), event("other", "c", "BackOff"))
	var f flushes
	w := NewEventWatcher(client, []string{"team-a", "team-b"}, 1, f.fn)
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	waitFor(t, "the two namespaces' events", func() bool { return len(f.events()) == 2 })
	cancel()
	w.Stop()
	for _, a := range client.Actions() {
		if l, ok := a.(k8stesting.ListAction); ok && l.GetResource().Resource == "events" {
			if ns := l.GetNamespace(); ns != "team-a" && ns != "team-b" {
				t.Errorf("listed events in namespace %q", ns)
			}
		}
	}
}
