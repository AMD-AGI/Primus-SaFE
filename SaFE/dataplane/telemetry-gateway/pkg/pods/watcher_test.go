/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/metrics"
)

// fakeWriter records what the watcher writes.
type fakeWriter struct {
	mu      sync.Mutex
	written map[string]Derived
	closed  []string
	live    [][]string
	chain   []AncestorRow
	fail    bool
}

func (f *fakeWriter) Write(_ context.Context, d *Derived) ([]AncestorRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("database down")
	}
	if f.written == nil {
		f.written = map[string]Derived{}
	}
	f.written[d.Instance.UID] = *d
	return f.chain, nil
}

func (f *fakeWriter) Close(_ context.Context, uid string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, uid)
	return nil
}

func (f *fakeWriter) CloseMissing(_ context.Context, live []string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sorted := append([]string{}, live...)
	sort.Strings(sorted)
	f.live = append(f.live, sorted)
	return 0, nil
}

func (f *fakeWriter) state(uid string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.written[uid]
	return d.Instance.State, ok
}

func (f *fakeWriter) closedUIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.closed...)
}

func pytorchOwners() *OwnerResolver {
	get := &fakeMetadata{}
	get.add("PyTorchJob", "train-abc", "pj-1", nil, map[string]string{WorkloadIDLabel: "train-abc", WorkloadUIDLabel: "wl-uid-1"})
	return NewOwnerResolver(get, time.Hour)
}

func newTestWatcher(t *testing.T, writer Writer, index Index) *Watcher {
	t.Helper()
	w := New(fake.NewClientset(), pytorchOwners(), writer, index, Options{ReconcileInterval: time.Hour})
	w.now = func() time.Time { return now }
	return w
}

// drain processes what is queued.
func drain(ctx context.Context, w *Watcher) {
	for w.queue.Len() > 0 {
		w.processNext(ctx)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Pod events reach the database and the index: a running Pod is attributed,
// a finished one no longer is, and a deleted one is closed.
func TestPodEventsKeepTheDatabaseAndTheIndex(t *testing.T) {
	client := fake.NewClientset()
	writer := &fakeWriter{}
	wc := cache.NewWorkloadCache(nil, time.Hour)
	w := New(client, pytorchOwners(), writer, wc, Options{ReconcileInterval: time.Hour, Workers: 2})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	eventually(t, "the informer to sync", w.Synced)

	pods := client.CoreV1().Pods("team-a")
	pod, err := pods.Create(ctx, safePod(), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the Pod to be indexed", func() bool { return wc.LookupByPodUID("pod-1") != nil })
	info := wc.LookupByPodName("train-abc-master-0")
	if info == nil || info.WorkloadUID != "wl-uid-1" || info.WorkloadName != "train-abc" || info.Namespace != "team-a" ||
		info.User != "alice" || info.Type != "PyTorchJob" || len(info.AncestorUIDs) != 1 || info.AncestorUIDs[0] != "pj-1" {
		t.Fatalf("info = %+v", info)
	}
	if state, ok := writer.state("pod-1"); !ok || state != "RUNNING" {
		t.Errorf("written state %q, %v", state, ok)
	}

	pod.Status.Phase = corev1.PodSucceeded
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the finished Pod to leave the index", func() bool { return wc.LookupByPodUID("pod-1") == nil })
	if state, _ := writer.state("pod-1"); state != "COMPLETED" {
		t.Errorf("written state %q, want COMPLETED", state)
	}

	if err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the deleted Pod to be closed", func() bool { return len(writer.closedUIDs()) == 1 })
	if got := writer.closedUIDs(); got[0] != "pod-1" {
		t.Errorf("closed %v", got)
	}
}

// B8-3: an event that never reached the handler (the Pod is in the informer's
// store, nothing was written or indexed) is made up for by one reconcile, and
// so is a missed delete.
func TestOneReconcileMakesUpForAMissedEvent(t *testing.T) {
	ctx := context.Background()
	writer := &fakeWriter{}
	wc := cache.NewWorkloadCache(nil, time.Hour)
	w := newTestWatcher(t, writer, wc)
	indexer := w.informer.GetIndexer()
	if err := indexer.Add(safePod()); err != nil {
		t.Fatal(err)
	}
	if _, ok := writer.state("pod-1"); ok || wc.LookupByPodUID("pod-1") != nil {
		t.Fatal("the Pod was recorded without an event")
	}

	w.reconcile(ctx)
	drain(ctx, w)
	if state, ok := writer.state("pod-1"); !ok || state != "RUNNING" {
		t.Errorf("after the reconcile the Pod is written as %q, %v", state, ok)
	}
	eventually(t, "the reconcile to index the Pod", func() bool { return wc.LookupByPodUID("pod-1") != nil })
	writer.mu.Lock()
	live := writer.live
	writer.mu.Unlock()
	if len(live) != 1 || len(live[0]) != 1 || live[0][0] != "pod-1" {
		t.Errorf("CloseMissing got %v, want the live Pod", live)
	}

	if err := indexer.Delete(safePod()); err != nil {
		t.Fatal(err)
	}
	w.reconcile(ctx)
	drain(ctx, w)
	if got := writer.closedUIDs(); len(got) != 1 || got[0] != "pod-1" {
		t.Errorf("closed %v after a missed delete", got)
	}
	eventually(t, "the missed delete to leave the index", func() bool { return wc.LookupByPodUID("pod-1") == nil })
}

// The index follows the Pod even while the database is down; the write is retried.
func TestAFailedWriteStillIndexesAndIsRetried(t *testing.T) {
	ctx := context.Background()
	writer := &fakeWriter{fail: true}
	wc := cache.NewWorkloadCache(nil, time.Hour)
	w := newTestWatcher(t, writer, wc)
	if err := w.informer.GetIndexer().Add(safePod()); err != nil {
		t.Fatal(err)
	}
	w.queue.Add("team-a/train-abc-master-0")
	w.processNext(ctx)
	if w.failures.Load() != 1 {
		t.Errorf("failures = %d", w.failures.Load())
	}
	eventually(t, "the Pod to be indexed", func() bool { return wc.LookupByPodUID("pod-1") != nil })
	writer.mu.Lock()
	writer.fail = false
	writer.mu.Unlock()
	eventually(t, "the retry", func() bool {
		if w.queue.Len() > 0 {
			w.processNext(ctx)
		}
		_, ok := writer.state("pod-1")
		return ok
	})
}

// A Pod replaced by one of the same name (a StatefulSet's) closes the old one.
func TestAReplacedPodIsClosed(t *testing.T) {
	ctx := context.Background()
	writer := &fakeWriter{}
	wc := cache.NewWorkloadCache(nil, time.Hour)
	w := newTestWatcher(t, writer, wc)
	indexer := w.informer.GetIndexer()
	old := safePod()
	if err := indexer.Add(old); err != nil {
		t.Fatal(err)
	}
	if err := w.sync(ctx, "team-a/train-abc-master-0"); err != nil {
		t.Fatal(err)
	}
	replacement := safePod()
	replacement.UID = "pod-2"
	if err := indexer.Update(replacement); err != nil {
		t.Fatal(err)
	}
	if err := w.sync(ctx, "team-a/train-abc-master-0"); err != nil {
		t.Fatal(err)
	}
	if got := writer.closedUIDs(); len(got) != 1 || got[0] != "pod-1" {
		t.Errorf("closed %v, want the replaced pod-1", got)
	}
	eventually(t, "the index to follow", func() bool {
		return wc.LookupByPodUID("pod-1") == nil && wc.LookupByPodUID("pod-2") != nil
	})
}

// B8-2: a GPU series of a Pod is emitted once for the root workload and once
// for every workload above the Pod, each queryable by its uid.
func TestEveryAncestorGetsASeries(t *testing.T) {
	var mu sync.Mutex
	var uids []string
	store := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		raw, err := snappy.Decode(nil, body)
		if err != nil {
			t.Errorf("decode: %v", err)
		}
		var req prompb.WriteRequest
		if err := req.Unmarshal(raw); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		mu.Lock()
		for _, ts := range req.Timeseries {
			for _, l := range ts.Labels {
				if l.Name == "workload_uid" {
					uids = append(uids, l.Value)
				}
			}
		}
		mu.Unlock()
		rw.WriteHeader(http.StatusNoContent)
	}))
	defer store.Close()

	pod := safePod()
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5d9", UID: "rs-1", Controller: &yes}}
	chain := Chain{Resolved: true, Owners: []Owner{
		{Kind: "ReplicaSet", Name: "web-5d9", UID: "rs-1", Labels: map[string]string{}},
		{Kind: "Deployment", Name: "web", UID: "dep-1", Labels: map[string]string{}},
	}}
	d := Derive(pod, chain, tGPU, now)
	info := d.Info([]AncestorRow{{UID: "wl-uid-1"}, {UID: "root-1", Name: "campaign"}})
	wc := cache.NewWorkloadCache(nil, time.Hour)
	wc.SetPod(d.Instance.UID, d.Instance.Name, d.Instance.Node, info)
	eventually(t, "the Pod to be indexed", func() bool { return wc.LookupByPodUID("pod-1") != nil })

	h := metrics.NewHandler(wc, metrics.Options{ForwardURL: store.URL})
	series := prompb.TimeSeries{
		Labels:  []prompb.Label{{Name: "__name__", Value: "gpu_utilization"}, {Name: "pod", Value: pod.Name}},
		Samples: []prompb.Sample{{Value: 90, Timestamp: 1}},
	}
	body, _ := (&prompb.WriteRequest{Timeseries: []prompb.TimeSeries{series}}).Marshal()
	h.HandleRemoteWrite(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(snappy.Encode(nil, body))))

	mu.Lock()
	defer mu.Unlock()
	sort.Strings(uids)
	if got, want := strings.Join(uids, ","), "dep-1,root-1,rs-1,wl-uid-1"; got != want {
		t.Errorf("series by workload_uid: %s, want %s", got, want)
	}
}
