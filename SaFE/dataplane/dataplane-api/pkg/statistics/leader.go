/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
)

// electionTiming is how long a Lease is held without renewal, how long the holder keeps trying to
// renew it, and how often a candidate tries to take it.
type electionTiming struct {
	lease, renew, retry time.Duration
}

var defaultElectionTiming = electionTiming{lease: 30 * time.Second, renew: 20 * time.Second, retry: 5 * time.Second}

// runElected campaigns for the Lease namespace/name until ctx ends, and runs run with a context
// that ends when the Lease is lost. A term's run returns before the next term's starts, so two
// terms never run at once in this process; the Lease keeps them from running at once in two. When
// ctx ends the Lease is given up once run has returned, so another replica takes over at once and
// never while this one's jobs are still stopping.
func runElected(ctx context.Context, kube kubernetes.Interface, namespace, name, identity string,
	timing electionTiming, onLeading func(bool), run func(context.Context)) {
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: namespace, Name: name},
		Client:     kube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}
	var term sync.Mutex
	for {
		elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
			Lock:          lock,
			LeaseDuration: timing.lease,
			RenewDeadline: timing.renew,
			RetryPeriod:   timing.retry,
			Name:          name,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(c context.Context) {
					term.Lock()
					defer term.Unlock()
					if c.Err() != nil {
						return
					}
					klog.Infof("[statistics] %s holds Lease %s/%s, starting the statistics jobs", identity, namespace, name)
					onLeading(true)
					defer onLeading(false)
					run(c)
					klog.Infof("[statistics] statistics jobs stopped")
				},
				OnStoppedLeading: func() {
					klog.Infof("[statistics] %s no longer holds Lease %s/%s", identity, namespace, name)
				},
			},
		})
		if err != nil {
			klog.Errorf("[statistics] leader election: %v", err)
			return
		}
		elector.Run(ctx)
		// Taking the term waits for its jobs to stop.
		term.Lock()
		term.Unlock()
		if ctx.Err() != nil {
			release(lock, identity)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(timing.retry):
		}
	}
}

// release gives up the Lease if identity still holds it, as client-go does on cancel: no holder and
// a one-second duration.
func release(lock *resourcelock.LeaseLock, identity string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	record, _, err := lock.Get(ctx)
	if err != nil || record.HolderIdentity != identity {
		return
	}
	now := metav1.NewTime(time.Now())
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{
		LeaderTransitions: record.LeaderTransitions, LeaseDurationSeconds: 1, RenewTime: now, AcquireTime: now,
	}); err != nil {
		klog.Warningf("[statistics] give up Lease %s: %v", lock.Describe(), err)
	}
}
