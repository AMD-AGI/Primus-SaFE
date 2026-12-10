/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kubefake "k8s.io/client-go/kubernetes/fake"
)

// fastElection is as short as a Lease can be: its duration is kept in whole seconds.
var fastElection = electionTiming{lease: 2 * time.Second, renew: time.Second, retry: 100 * time.Millisecond}

// TestOnlyTheLeaseHolderRunsTheJobs starts two replicas on one Lease: one runs, and when it stops,
// giving up the Lease, the other takes over.
func TestOnlyTheLeaseHolderRunsTheJobs(t *testing.T) {
	kube := kubefake.NewClientset()
	var running, maxRunning atomic.Int32
	var mu sync.Mutex
	started := map[string]int{}
	replica := func(identity string) (context.CancelFunc, chan struct{}) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runElected(ctx, kube, testNamespace, "dataplane-api-statistics", identity, fastElection, func(bool) {},
				func(c context.Context) {
					n := running.Add(1)
					for m := maxRunning.Load(); n > m && !maxRunning.CompareAndSwap(m, n); m = maxRunning.Load() {
					}
					mu.Lock()
					started[identity]++
					mu.Unlock()
					<-c.Done()
					running.Add(-1)
				})
		}()
		return cancel, done
	}
	stopA, doneA := replica("a")
	waitFor(t, func() bool { return running.Load() == 1 }, "a replica to lead")
	stopB, doneB := replica("b")
	time.Sleep(fastElection.lease + fastElection.lease/2)

	mu.Lock()
	first := "a"
	if started["a"] == 0 {
		first = "b"
	}
	mu.Unlock()
	if first != "a" {
		t.Fatalf("started = %v, want a to lead first", started)
	}
	stopA()
	<-doneA
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return started["b"] == 1 && running.Load() == 1 }, "b to take over")
	stopB()
	<-doneB
	if got := maxRunning.Load(); got != 1 {
		t.Errorf("at most %d replicas ran at once, want 1", got)
	}
	if running.Load() != 0 {
		t.Error("the jobs are still running after both replicas stopped")
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
