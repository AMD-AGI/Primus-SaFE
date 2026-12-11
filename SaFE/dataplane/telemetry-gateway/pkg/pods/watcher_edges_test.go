/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/fake"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// closingWriter is a fakeWriter whose Close and CloseMissing report what the test sets.
type closingWriter struct {
	*fakeWriter
	closeErr   error
	missing    int64
	missingErr error
}

func (c *closingWriter) Close(context.Context, string, time.Time) error { return c.closeErr }

func (c *closingWriter) CloseMissing(context.Context, []string) (int64, error) {
	return c.missing, c.missingErr
}

// failingLister fails every read.
type failingLister struct{}

func (failingLister) List(labels.Selector) ([]*corev1.Pod, error) {
	return nil, errors.New("lister down")
}
func (failingLister) Pods(string) listersv1.PodNamespaceLister { return failingLister{} }
func (failingLister) Get(string) (*corev1.Pod, error)          { return nil, errors.New("lister down") }

func TestOptionsDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	if o.GPUResource != DefaultGPUResource || o.Workers != defaultWorkers || o.ReconcileInterval != DefaultReconcileInterval {
		t.Errorf("defaults = %+v", o)
	}
	set := Options{GPUResource: "nvidia.com/gpu", Workers: 2, ReconcileInterval: time.Second}
	if o := set.withDefaults(); o != set {
		t.Errorf("set options changed: %+v", o)
	}
}

func TestNewInClusterOutsideACluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := NewInCluster(&fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour), Options{}); err == nil ||
		!strings.Contains(err.Error(), "in-cluster config") {
		t.Fatalf("error %v", err)
	}
}

func TestNewForConfig(t *testing.T) {
	srv, _ := fakeAPIServer(t)
	w, err := newForConfig(&rest.Config{Host: srv.URL}, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour), Options{})
	if err != nil || w == nil || w.owners == nil {
		t.Fatalf("watcher %v, error %v", w, err)
	}
	bad := &rest.Config{Host: "https://192.0.2.1", TLSClientConfig: rest.TLSClientConfig{CAFile: "/no/such/ca.crt"}}
	if _, err := newForConfig(bad, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour), Options{}); err == nil ||
		!strings.Contains(err.Error(), "kubernetes client") {
		t.Fatalf("error %v", err)
	}
}

func TestEnqueueSkipsWhatIsNotAnObject(t *testing.T) {
	w := newTestWatcher(t, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour))
	w.enqueue(42)
	if n := w.queue.Len(); n != 0 {
		t.Errorf("queued %d", n)
	}
}

func TestRunReturnsWhenCancelledBeforeTheSync(t *testing.T) {
	w := newTestWatcher(t, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Run(ctx)
}

// The reconcile runs every reconcile interval.
func TestRunReconcilesOnTheInterval(t *testing.T) {
	writer := &fakeWriter{}
	w := New(fake.NewClientset(), pytorchOwners(), writer, cache.NewWorkloadCache(nil, time.Hour),
		Options{ReconcileInterval: 10 * time.Millisecond, Workers: 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	eventually(t, "a reconcile", func() bool {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		return len(writer.live) >= 2
	})
	cancel()
	<-done
}

func TestReconcileCountsTheClosedInstances(t *testing.T) {
	writer := &closingWriter{fakeWriter: &fakeWriter{}, missing: 3}
	w := newTestWatcher(t, writer, cache.NewWorkloadCache(nil, time.Hour))
	w.reconcile(context.Background())
	if n := w.closed.Load(); n != 3 {
		t.Errorf("closed %d", n)
	}
	writer.missing, writer.missingErr = 5, errors.New("database down")
	w.reconcile(context.Background())
	if n := w.closed.Load(); n != 3 {
		t.Errorf("a failed close counted: %d", n)
	}
}

func TestReconcileStopsWhenTheListerFails(t *testing.T) {
	writer := &fakeWriter{}
	w := newTestWatcher(t, writer, cache.NewWorkloadCache(nil, time.Hour))
	w.lister = failingLister{}
	w.reconcile(context.Background())
	if len(writer.live) != 0 {
		t.Errorf("closed instances without a list of the live Pods: %v", writer.live)
	}
}

func TestSyncFailures(t *testing.T) {
	ctx := context.Background()
	w := newTestWatcher(t, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour))
	if err := w.sync(ctx, "a/b/c"); err != nil {
		t.Errorf("a key that cannot be split: %v", err)
	}
	w.lister = failingLister{}
	if err := w.sync(ctx, "team-a/train-abc-master-0"); err == nil {
		t.Error("a failed read was not retried")
	}

	writer := &closingWriter{fakeWriter: &fakeWriter{}, closeErr: errors.New("database down")}
	w = newTestWatcher(t, writer, cache.NewWorkloadCache(nil, time.Hour))
	w.known["team-a/gone"] = recorded{uid: "uid-gone"}
	if err := w.sync(ctx, "team-a/gone"); err == nil || !strings.Contains(err.Error(), "uid-gone") {
		t.Fatalf("error %v", err)
	}
	if w.known["team-a/gone"].uid != "uid-gone" {
		t.Error("a Pod whose close failed was forgotten")
	}

	// A Pod replaced by one of the same name is not recorded while its predecessor cannot be closed.
	pod := safePod()
	if err := w.informer.GetIndexer().Add(pod); err != nil {
		t.Fatal(err)
	}
	w.known["team-a/train-abc-master-0"] = recorded{uid: "uid-before"}
	if err := w.sync(ctx, "team-a/train-abc-master-0"); err == nil || !strings.Contains(err.Error(), "uid-before") {
		t.Fatalf("error %v", err)
	}
	if _, ok := writer.state("pod-1"); ok {
		t.Error("the replacement was recorded before its predecessor was closed")
	}
}

func TestWriteMetrics(t *testing.T) {
	w := newTestWatcher(t, &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour))
	w.writes.Add(4)
	w.failures.Add(2)
	w.closed.Add(1)
	var out bytes.Buffer
	w.WriteMetrics(&out)
	for _, line := range []string{
		"telemetry_gateway_pod_informer_synced 0",
		"telemetry_gateway_pod_writes_total 4",
		"telemetry_gateway_pod_write_failures_total 2",
		"telemetry_gateway_pod_instances_closed_total 1",
		"telemetry_gateway_pod_owner_read_failures_total 0",
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Errorf("missing %q in\n%s", line, out.String())
		}
	}
	w.synced.Store(true)
	out.Reset()
	w.WriteMetrics(&out)
	if !strings.Contains(out.String(), "telemetry_gateway_pod_informer_synced 1\n") {
		t.Errorf("synced not reported:\n%s", out.String())
	}
}
