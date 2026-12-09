/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/checkpoint"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

var t0 = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

// logFn answers one GetLogs call from its query.
type logFn func(q url.Values) (string, error)

// testClient is a fake clientset whose GetLogs serves what logFn says: the
// stock fake returns one fixed text without a timestamp.
type testClient struct {
	*fake.Clientset
	logs logFn

	mu    sync.Mutex
	calls []url.Values
}

func (c *testClient) CoreV1() typedcorev1.CoreV1Interface {
	return testCore{CoreV1Interface: c.Clientset.CoreV1(), c: c}
}

type testCore struct {
	typedcorev1.CoreV1Interface
	c *testClient
}

func (t testCore) Pods(ns string) typedcorev1.PodInterface {
	return testPods{PodInterface: t.CoreV1Interface.Pods(ns), c: t.c, ns: ns}
}

type testPods struct {
	typedcorev1.PodInterface
	c  *testClient
	ns string
}

func (p testPods) GetLogs(name string, opts *corev1.PodLogOptions) *restclient.Request {
	rc := &fakerest.RESTClient{
		Client: fakerest.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			p.c.mu.Lock()
			p.c.calls = append(p.c.calls, q)
			p.c.mu.Unlock()
			body, err := p.c.logs(q)
			if errors.Is(err, errCut) {
				// The body is sent, then the stream breaks.
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(io.MultiReader(strings.NewReader(body), cutReader{}))}, nil
			}
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		GroupVersion:         corev1.SchemeGroupVersion,
		VersionedAPIPath:     "/api/v1/namespaces/" + p.ns + "/pods/" + name + "/log",
	}
	return rc.Request().VersionedParams(opts, scheme.ParameterCodec)
}

// callsWith returns the queries with key=val.
func (c *testClient) callsWith(key, val string) []url.Values {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []url.Values
	for _, q := range c.calls {
		if q.Get(key) == val {
			out = append(out, q)
		}
	}
	return out
}

func logLine(ts time.Time, msg string) string {
	return ts.Format(time.RFC3339Nano) + " " + msg + "\n"
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func vkNode() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vk-1", Labels: map[string]string{"type": "virtual-kubelet"}}}
}

func podOn(name, uid, node string, restarts int32, labeled bool) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: name, UID: types.UID("uid-" + uid)},
		Spec:       corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:         "main",
			RestartCount: restarts,
			State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	if labeled {
		p.Labels = map[string]string{doc.WorkloadIDLabel: "wl-7", doc.DispatchCountLabel: "2"}
	}
	return p
}

type harness struct {
	cs *testClient
	ck *checkpoint.Store
	m  *metrics.Metrics
	p  *Puller

	sink *fakeSink
}

// fakeSink records the batches put into it; a set err fails every Put.
type fakeSink struct {
	mu      sync.Mutex
	batches [][]byte
	puts    int // calls, failed ones included
	err     error
}

func (s *fakeSink) Put(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	if s.err != nil {
		return s.err
	}
	s.batches = append(s.batches, append([]byte(nil), data...))
	return nil
}

func (s *fakeSink) batchEntries() [][]doc.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]doc.Entry
	for _, b := range s.batches {
		var es []doc.Entry
		for _, l := range bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) {
			var e doc.Entry
			if err := json.Unmarshal(l, &e); err != nil {
				panic(err)
			}
			es = append(es, e)
		}
		out = append(out, es)
	}
	return out
}

// entries returns what reached the sink, in order.
func (h *harness) entries() []doc.Entry {
	var all []doc.Entry
	for _, b := range h.sink.batchEntries() {
		all = append(all, b...)
	}
	return all
}

// start runs a Puller on a fake cluster until the test ends.
func start(t *testing.T, cfg config.Config, logs logFn, objs ...*corev1.Node) *harness {
	t.Helper()
	cs := &testClient{Clientset: fake.NewSimpleClientset(), logs: logs}
	for _, n := range objs {
		if _, err := cs.Clientset.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ck, err := checkpoint.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BatchMaxWait == 0 {
		cfg.BatchMaxWait = 10 * time.Millisecond
	}
	h := &harness{cs: cs, ck: ck, m: metrics.New(prometheus.NewRegistry()), sink: &fakeSink{}}
	h.p = New(&cfg, cs, h.sink, h.ck, h.m)
	h.p.minBackoff, h.p.maxBackoff = 5*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.p.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return h
}

func (h *harness) applyPod(t *testing.T, p *corev1.Pod) {
	t.Helper()
	pods := h.cs.Clientset.CoreV1().Pods(p.Namespace)
	if _, err := pods.Update(context.Background(), p, metav1.UpdateOptions{}); err == nil {
		return
	}
	if _, err := pods.Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestVKPodReachesSink(t *testing.T) {
	body := logLine(t0, "first") + logLine(t0, "second") + logLine(t0.Add(time.Second), "third")
	h := start(t, config.Config{}, func(url.Values) (string, error) { return body, nil }, vkNode())
	h.applyPod(t, podOn("vk-pod", "a", "vk-1", 0, true))
	eventually(t, "3 entries", func() bool { return len(h.entries()) >= 3 })
	es := h.entries()
	if len(es) != 3 {
		t.Fatalf("got %d entries, want 3", len(es))
	}
	d := es[0].Doc
	k := d["kubernetes"].(map[string]any)
	if d["message"] != "first" || d["@timestamp"] != t0.Format(time.RFC3339Nano) || k["pod_name"] != "vk-pod" || k["namespace_name"] != "ns1" || k["pod_id"] != "uid-a" ||
		k["container_name"] != "main" || k["host"] != "vk-1" {
		t.Fatalf("doc = %v", d)
	}
	labels := k["labels"].(map[string]any)
	if labels["primus-safe_workload_id"] != "wl-7" || labels["primus-safe_workload_dispatch_count"] != "2" {
		t.Fatalf("labels = %v", labels)
	}
}

func TestNonVKAndUnlabeledPodsIgnored(t *testing.T) {
	h := start(t, config.Config{}, func(url.Values) (string, error) { return logLine(t0, "x"), nil }, vkNode())
	h.applyPod(t, podOn("plain-pod", "b", "gpu-1", 0, true)) // node unknown, so not VK
	h.applyPod(t, podOn("unlabeled-pod", "c", "vk-1", 0, false))
	h.applyPod(t, podOn("vk-pod", "d", "vk-1", 0, true))
	eventually(t, "the VK pod", func() bool { return len(h.entries()) >= 1 })
	time.Sleep(50 * time.Millisecond)
	for _, e := range h.entries() {
		if pod := e.Doc["kubernetes"].(map[string]any)["pod_name"]; pod != "vk-pod" {
			t.Fatalf("entry of pod %v, want only the labeled VK pod", pod)
		}
	}
}

func TestLinesOlderThanCheckpointSkipped(t *testing.T) {
	body := logLine(t0, "old") + logLine(t0.Add(time.Second), "at checkpoint") + logLine(t0.Add(2*time.Second), "new")
	h := start(t, config.Config{}, func(url.Values) (string, error) { return body, nil }, vkNode())
	h.ck.Set(checkpoint.Key("uid-e", "main", 0), t0.Add(time.Second))
	h.applyPod(t, podOn("vk-pod", "e", "vk-1", 0, true))
	eventually(t, "2 entries", func() bool { return len(h.entries()) >= 2 })
	time.Sleep(50 * time.Millisecond)
	es := h.entries()
	if len(es) != 2 || es[0].Doc["message"] != "at checkpoint" || es[1].Doc["message"] != "new" {
		t.Fatalf("entries = %v", es)
	}
}

func TestBackfillAfterRestartCountRises(t *testing.T) {
	var restarted atomic.Bool
	logs := func(q url.Values) (string, error) {
		switch {
		case q.Get("previous") == "true":
			return logLine(t0, "old instance") + logLine(t0.Add(10*time.Second), "old tail"), nil
		case restarted.Load():
			return logLine(t0.Add(time.Minute), "new instance"), nil
		}
		return logLine(t0, "old instance"), nil
	}
	h := start(t, config.Config{}, logs, vkNode())
	h.ck.Set(checkpoint.Key("uid-f", "main", 0), t0)
	h.applyPod(t, podOn("vk-pod", "f", "vk-1", 0, true))
	eventually(t, "first instance line", func() bool { return len(h.entries()) >= 1 })

	restarted.Store(true)
	h.applyPod(t, podOn("vk-pod", "f", "vk-1", 1, true))
	old := doc.Source{Namespace: "ns1", Pod: "vk-pod", PodUID: "uid-f", Container: "main", Node: "vk-1", WorkloadID: "wl-7", DispatchCount: "2"}
	cur := old
	cur.Restart = 1
	wantOld := doc.Build(old, t0.Add(10*time.Second), "old tail", 0).ID
	wantNew := doc.Build(cur, t0.Add(time.Minute), "new instance", 0).ID
	eventually(t, "backfill and new instance", func() bool {
		got := map[string]bool{}
		for _, e := range h.entries() {
			got[e.ID] = true
		}
		return got[wantOld] && got[wantNew]
	})
	qs := h.cs.callsWith("previous", "true")
	if len(qs) < 1 || qs[0].Get("sinceTime") != t0.Format(time.RFC3339) {
		t.Fatalf("previous requests = %v, want one from the checkpoint of restart 0", qs)
	}
}

func TestRateCapCountsDrops(t *testing.T) {
	// Stamped after the stream opens, so these are live lines.
	live := time.Now().Add(time.Hour)
	var body strings.Builder
	for i := 0; i < 20; i++ {
		body.WriteString(logLine(live.Add(time.Duration(i)*time.Millisecond), "line"))
	}
	h := start(t, config.Config{RateLimitPerSec: 5}, func(url.Values) (string, error) { return body.String(), nil }, vkNode())
	h.applyPod(t, podOn("vk-pod", "g", "vk-1", 0, true))
	dropped := func() int { return int(testutil.ToFloat64(h.m.Dropped.WithLabelValues(metrics.DropRate))) }
	eventually(t, "all lines read", func() bool { return len(h.entries())+dropped() >= 20 })
	if got, d := len(h.entries()), dropped(); got < 5 || got > 7 || got+d != 20 {
		t.Fatalf("passed %d, dropped %d of 20 lines at a 5 lines/s cap", got, d)
	}
}

func TestHistoryWaitsForRateCap(t *testing.T) {
	const total = 30
	var body strings.Builder
	for i := 0; i < total; i++ {
		body.WriteString(logLine(t0.Add(time.Duration(i)*time.Millisecond), "old line"))
	}
	// Burst 20 is below the 30 lines of history.
	h := start(t, config.Config{RateLimitPerSec: 20}, func(url.Values) (string, error) { return body.String(), nil }, vkNode())
	h.applyPod(t, podOn("vk-pod", "k", "vk-1", 0, true))
	eventually(t, "all history delivered", func() bool { return len(h.entries()) >= total })
	if d := testutil.ToFloat64(h.m.Dropped.WithLabelValues(metrics.DropRate)); d != 0 || len(h.entries()) != total {
		t.Fatalf("delivered %d of %d lines, %v dropped as rate", len(h.entries()), total, d)
	}
}

func TestHistoryEndsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := start(t, config.Config{}, func(url.Values) (string, error) { return "", nil })
	f := &stream{p: h.p, key: "k", limit: rate.NewLimiter(1, 1), opened: time.Now(), previous: true}
	f.limit.Allow() // empty the burst, so Wait would block
	f.send(ctx, t0, "old", 0)
	if len(h.p.lines) != 0 || testutil.ToFloat64(h.m.Dropped.WithLabelValues(metrics.DropRate)) != 0 {
		t.Fatalf("a history line was sent or counted as dropped after ctx ended")
	}
}

func TestLiveLinesOverCapDropped(t *testing.T) {
	h := start(t, config.Config{}, func(url.Values) (string, error) { return "", nil })
	f := &stream{p: h.p, key: "k", limit: rate.NewLimiter(1, 2), opened: time.Now()}
	live := f.opened.Add(time.Second)
	for i := 0; i < 5; i++ {
		f.send(context.Background(), live, "live", i)
	}
	if d := testutil.ToFloat64(h.m.Dropped.WithLabelValues(metrics.DropRate)); d != 3 {
		t.Fatalf("%v live lines dropped as rate, want 3 over a burst of 2", d)
	}
}

func TestLogUnavailableStopsFollower(t *testing.T) {
	logs := func(url.Values) (string, error) {
		return "", errors.New(`LogUnavailable: this node holds no log of container "main" of task 7: the task has no container of that name on this node`)
	}
	h := start(t, config.Config{}, logs, vkNode())
	h.applyPod(t, podOn("vk-pod", "l", "vk-1", 0, true))
	eventually(t, "no-log count and no follower", func() bool {
		return testutil.ToFloat64(h.m.NoLog) == 1 && testutil.ToFloat64(h.m.Followers) == 0
	})
	// Several backoff periods: a retry would show as another call.
	time.Sleep(100 * time.Millisecond)
	if n := len(h.cs.callsWith("container", "main")); n != 1 || testutil.ToFloat64(h.m.NoLog) != 1 {
		t.Fatalf("%d attempts, no-log count %v, want 1 and 1", n, testutil.ToFloat64(h.m.NoLog))
	}
}

func TestNoLog(t *testing.T) {
	if !noLog(errors.New(`Get "x": LogUnavailable: no log`)) || noLog(errors.New("kubelet unavailable")) {
		t.Fatal("noLog must match LogUnavailable only")
	}
}

func TestFollowerStopsWhenPodDeleted(t *testing.T) {
	h := start(t, config.Config{}, func(url.Values) (string, error) { return logLine(t0, "x"), nil }, vkNode())
	h.ck.Set(checkpoint.Key("uid-h", "main", 0), t0)
	h.applyPod(t, podOn("vk-pod", "h", "vk-1", 0, true))
	eventually(t, "follower", func() bool { return testutil.ToFloat64(h.m.Followers) == 1 })
	if err := h.cs.Clientset.CoreV1().Pods("ns1").Delete(context.Background(), "vk-pod", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no followers and no checkpoint", func() bool {
		_, ok := h.ck.Get(checkpoint.Key("uid-h", "main", 0))
		return testutil.ToFloat64(h.m.Followers) == 0 && !ok
	})
}

func TestTerminatedContainerEndsFollower(t *testing.T) {
	h := start(t, config.Config{}, func(url.Values) (string, error) { return logLine(t0, "bye"), nil }, vkNode())
	p := podOn("vk-pod", "i", "vk-1", 0, true)
	p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	h.applyPod(t, p)
	eventually(t, "entry and no follower", func() bool {
		return len(h.entries()) >= 1 && testutil.ToFloat64(h.m.Followers) == 0
	})
}

func TestStreamErrorRetries(t *testing.T) {
	var mu sync.Mutex
	fails := 2
	logs := func(url.Values) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fails > 0 {
			fails--
			return "", errors.New("kubelet unavailable")
		}
		return logLine(t0, "after retry"), nil
	}
	h := start(t, config.Config{}, logs, vkNode())
	h.applyPod(t, podOn("vk-pod", "j", "vk-1", 0, true))
	eventually(t, "the entry after the retries", func() bool { return len(h.entries()) >= 1 })
	if n := testutil.ToFloat64(h.m.NoLog); n != 0 {
		t.Fatalf("no-log count %v after an ordinary error, want 0", n)
	}
}

func TestJitterStaysInRange(t *testing.T) {
	for _, d := range []time.Duration{0, 1, 2, time.Second, 30 * time.Second} {
		for i := 0; i < 1000; i++ {
			if got := jitter(d); got < d/2 || got > d {
				t.Fatalf("jitter(%v) = %v", d, got)
			}
		}
	}
}

func TestReadLineTruncates(t *testing.T) {
	long := strings.Repeat("a", maxLineBytes+5000)
	r := bufio.NewReaderSize(strings.NewReader(long+"\nshort\n"), 4096)
	got, err := readLine(r)
	if err != nil || len(got) != maxLineBytes {
		t.Fatalf("long line: len %d, err %v", len(got), err)
	}
	got, err = readLine(r)
	if err != nil || got != "short\n" {
		t.Fatalf("next line = %q, %v", got, err)
	}
}
