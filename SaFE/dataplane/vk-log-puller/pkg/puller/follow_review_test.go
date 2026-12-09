/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"context"
	"errors"
	"io"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/checkpoint"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

// errCut makes the test GetLogs send the returned body and then break the stream.
var errCut = errors.New("cut")

type cutReader struct{}

func (cutReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestALineCutByTheStreamIsReadAgainWhole(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	logs := func(url.Values) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			full := logLine(t0, "first")
			cut := logLine(t0.Add(time.Second), "a long stack trace")
			return full + cut[:len(cut)-10], errCut
		}
		return logLine(t0, "first") + logLine(t0.Add(time.Second), "a long stack trace"), nil
	}
	h := start(t, config.Config{}, logs, vkNode())
	p := podOn("vk-pod", "cut", "vk-1", 0, true)
	p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	h.applyPod(t, p)
	eventually(t, "both lines", func() bool { return len(h.entries()) >= 2 })
	var msgs []string
	for _, e := range h.entries() {
		msgs = append(msgs, e.Doc["message"].(string))
	}
	if len(msgs) != 2 || msgs[0] != "first" || msgs[1] != "a long stack trace" {
		t.Fatalf("messages = %q, want the cut line once and whole", msgs)
	}
}

func TestAFailingFollowerStopsOnceItsContainerRestarted(t *testing.T) {
	logs := func(url.Values) (string, error) { return "", errors.New("connection reset") }
	h := start(t, config.Config{}, logs, vkNode())
	h.applyPod(t, podOn("vk-pod", "rs", "vk-1", 0, true))
	eventually(t, "the restart-0 follower", func() bool { return testutil.ToFloat64(h.m.Followers) == 1 })
	h.applyPod(t, podOn("vk-pod", "rs", "vk-1", 1, true))
	eventually(t, "the restart-1 follower's backfill", func() bool { return len(h.cs.callsWith("previous", "true")) >= 1 })
	// The restart-1 follower keeps retrying its live stream; the restart-0 one must not reopen a stream that
	// would now be instance 1's.
	eventually(t, "only the restart-1 follower", func() bool { return testutil.ToFloat64(h.m.Followers) == 1 })
}

func TestAFollowerOfAnEndedContainerWithoutLogStops(t *testing.T) {
	logs := func(url.Values) (string, error) {
		return "", errors.New("the server could not find the requested resource")
	}
	h := start(t, config.Config{}, logs, vkNode())
	p := podOn("vk-pod", "end", "vk-1", 0, true)
	p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	h.applyPod(t, p)
	eventually(t, "the follower to give up", func() bool {
		return len(h.cs.callsWith("container", "main")) >= maxEndedTries && testutil.ToFloat64(h.m.Followers) == 0
	})
}

func TestADeletedPodsCheckpointIsNotSetAgain(t *testing.T) {
	r := startBatcher(t, config.Config{BatchMaxLines: 1, BatchMaxWait: time.Hour})
	r.p.mu.Lock()
	r.p.deleted["uid-gone"] = time.Now()
	r.p.mu.Unlock()
	r.p.lines <- line{entry: doc.Entry{ID: "a", Doc: map[string]any{"message": "a"}}, ckKey: "uid-gone/main/0", podUID: "uid-gone", ts: t0}
	r.p.lines <- line{entry: doc.Entry{ID: "b", Doc: map[string]any{"message": "b"}}, ckKey: "uid-live/main/0", podUID: "uid-live", ts: t0}
	eventually(t, "both batches", func() bool { return len(r.batchSizes()) == 2 })
	ck, _, _ := r.ck.state()
	if _, ok := ck["uid-gone/main/0"]; ok {
		t.Error("a deleted Pod's checkpoint came back")
	}
	if _, ok := ck["uid-live/main/0"]; !ok {
		t.Error("a live Pod's checkpoint was not set")
	}

	r.p.forgetDeleted(time.Now().Add(tombstoneTTL + time.Second))
	if !r.p.checkpointable("uid-gone") {
		t.Error("the tombstone outlived its TTL")
	}
}

func TestCheckpointsOfPodsGoneWhileDownArePruned(t *testing.T) {
	live := podOn("vk-pod", "live", "vk-1", 0, true)
	cs := &testClient{Clientset: fake.NewSimpleClientset(vkNode(), live), logs: func(url.Values) (string, error) { return "", nil }}
	ck, err := checkpoint.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ck.Set(checkpoint.Key("uid-live", "main", 0), t0)
	ck.Set(checkpoint.Key("uid-gone", "main", 3), t0)
	p := New(&config.Config{BatchMaxWait: 10 * time.Millisecond}, cs, &fakeSink{}, ck, metrics.New(prometheus.NewRegistry()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	eventually(t, "the prune", func() bool {
		_, gone := ck.Get(checkpoint.Key("uid-gone", "main", 3))
		return !gone
	})
	if _, ok := ck.Get(checkpoint.Key("uid-live", "main", 0)); !ok {
		t.Error("a live Pod's checkpoint was pruned")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
