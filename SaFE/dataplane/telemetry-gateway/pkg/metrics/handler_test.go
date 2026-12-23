/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// stubLookup resolves a workload by node+gpu index, which is the channel a job
// with no pod has, by pod name and by NIC.
type stubLookup struct {
	nodeDevice map[string]*cache.WorkloadInfo
	pods       map[string]*cache.WorkloadInfo
	nics       map[string][]cache.NICHolder
}

func (s stubLookup) LookupByAddress(string, string) *cache.WorkloadInfo { return nil }
func (s stubLookup) LookupByNodeDevice(nodeName, gpuID string) *cache.WorkloadInfo {
	return s.nodeDevice[nodeName+":"+gpuID]
}
func (s stubLookup) LookupByPodName(name string) *cache.WorkloadInfo { return s.pods[name] }
func (s stubLookup) LookupByPodUID(string) *cache.WorkloadInfo       { return nil }
func (s stubLookup) Stats() map[string]int                           { return map[string]int{} }
func (s stubLookup) LookupNIC(nodeName, address string) []cache.NICHolder {
	return s.nics[cache.AddressKey(nodeName, address)]
}

// collector stands in for the metric store the gateway forwards to, recording
// the name of every series it is sent.
type collector struct {
	server *httptest.Server
	names  []string
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, ts := range decodeWrite(t, r) {
			for _, l := range ts.Labels {
				if l.Name == "__name__" {
					c.names = append(c.names, l.Value)
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(c.server.Close)
	return c
}

func (c *collector) sorted() []string {
	out := append([]string(nil), c.names...)
	sort.Strings(out)
	return out
}

func decodeWrite(t *testing.T, r *http.Request) []prompb.TimeSeries {
	t.Helper()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	raw, err := snappy.Decode(nil, buf.Bytes())
	if err != nil {
		t.Fatalf("snappy decode: %v", err)
	}
	var req prompb.WriteRequest
	if err := req.Unmarshal(raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return req.Timeseries
}

func writeRequest(series ...prompb.TimeSeries) *http.Request {
	body, _ := (&prompb.WriteRequest{Timeseries: series}).Marshal()
	return httptest.NewRequest(http.MethodPost, "/api/v1/write",
		bytes.NewReader(snappy.Encode(nil, body)))
}

func gpuSeries(node, gpuID string) prompb.TimeSeries {
	return prompb.TimeSeries{
		Labels: []prompb.Label{
			{Name: "__name__", Value: "gpu_utilization"},
			{Name: "node", Value: node},
			{Name: "gpu_id", Value: gpuID},
		},
		Samples: []prompb.Sample{{Value: 42, Timestamp: 1}},
	}
}

func attributedTo(uid string) stubLookup {
	return stubLookup{nodeDevice: map[string]*cache.WorkloadInfo{
		"node-1:0": {WorkloadUID: uid, WorkloadName: "job"},
	}}
}

// The raw forward is what puts the original metric names in storage. Relabel
// drops every series it cannot tie to a workload, so without it a store fed
// only by this gateway would hold nothing else.
func TestRawForwardCarriesTheOriginalNames(t *testing.T) {
	c := newCollector(t)
	h := NewHandler(attributedTo("uid-1"), Options{ForwardURL: c.server.URL, ForwardRaw: true})

	h.HandleRemoteWrite(httptest.NewRecorder(), writeRequest(gpuSeries("node-1", "0")))

	want := []string{"gpu_utilization", "workload_gpu_utilization"}
	if got := c.sorted(); !equal(got, want) {
		t.Errorf("forwarded %v, want %v", got, want)
	}
}

// Turning it off is what a deployment does when its vmagent already writes the
// same series to the same store. The enriched copies must still go.
func TestWithRawForwardOffOnlyTheEnrichedCopiesAreSent(t *testing.T) {
	c := newCollector(t)
	h := NewHandler(attributedTo("uid-1"), Options{ForwardURL: c.server.URL, ForwardRaw: false})

	h.HandleRemoteWrite(httptest.NewRecorder(), writeRequest(gpuSeries("node-1", "0")))

	want := []string{"workload_gpu_utilization"}
	if got := c.sorted(); !equal(got, want) {
		t.Errorf("forwarded %v, want %v", got, want)
	}
}

// A series no workload claims produces no enriched copy, so with the raw
// forward off the gateway has nothing to send at all -- which is only correct
// because something else is delivering it.
func TestAnUnattributedSeriesIsNotForwardedWithRawOff(t *testing.T) {
	c := newCollector(t)
	h := NewHandler(stubLookup{}, Options{ForwardURL: c.server.URL, ForwardRaw: false})

	h.HandleRemoteWrite(httptest.NewRecorder(), writeRequest(gpuSeries("node-9", "3")))

	if got := c.sorted(); len(got) != 0 {
		t.Errorf("forwarded %v, want nothing", got)
	}
}

func TestAnUnattributedSeriesStillReachesStorageWithRawOn(t *testing.T) {
	c := newCollector(t)
	h := NewHandler(stubLookup{}, Options{ForwardURL: c.server.URL, ForwardRaw: true})

	h.HandleRemoteWrite(httptest.NewRecorder(), writeRequest(gpuSeries("node-9", "3")))

	want := []string{"gpu_utilization"}
	if got := c.sorted(); !equal(got, want) {
		t.Errorf("forwarded %v, want %v", got, want)
	}
}

func labelsOf(ts prompb.TimeSeries) map[string]string {
	out := map[string]string{}
	for _, l := range ts.Labels {
		out[l.Name] = l.Value
	}
	return out
}

// Every copy of an enriched series carries the SaFE id and workspace as
// workload_id and workspace, next to the labels it had before; a workload SaFE
// did not dispatch gets neither, and a label the series already has is kept.
func TestEnrichedSeriesCarryTheSaFEIdAndWorkspace(t *testing.T) {
	h := NewHandler(stubLookup{nodeDevice: map[string]*cache.WorkloadInfo{
		"node-1:0": cache.NewWorkloadInfo(cache.WorkloadInfo{WorkloadUID: "safe-1", WorkloadName: "train-a", WorkloadID: "train-a",
			Workspace: "ws-a", User: "alice", Namespace: "ws-a", Type: "PyTorchJob"}, "pj-1"),
		"node-1:1": {WorkloadUID: "dep-1", WorkloadName: "web", Namespace: "apps"},
	}}, Options{RelabelPrefix: "workload_"})

	got := h.relabel([]prompb.TimeSeries{gpuSeries("node-1", "0")})
	if len(got) != 2 {
		t.Fatalf("%d copies, want one per uid", len(got))
	}
	for i, uid := range []string{"safe-1", "pj-1"} {
		want := map[string]string{"__name__": "workload_gpu_utilization", "node": "node-1", "gpu_id": "0",
			"workload_name": "train-a", "workload_user": "alice", "workload_namespace": "ws-a", "workload_type": "PyTorchJob",
			"workload_id": "train-a", "workspace": "ws-a", "workload_uid": uid}
		if l := labelsOf(got[i]); !reflect.DeepEqual(l, want) {
			t.Errorf("copy %d = %v\nwant     %v", i, l, want)
		}
	}

	got = h.relabel([]prompb.TimeSeries{gpuSeries("node-1", "1")})
	if l := labelsOf(got[0]); l["workload_id"] != "" || l["workspace"] != "" || len(got[0].Labels) != 6 {
		t.Errorf("a workload SaFE did not dispatch = %v", l)
	}

	own := gpuSeries("node-1", "0")
	own.Labels = append(own.Labels, prompb.Label{Name: "workspace", Value: "from-the-exporter"})
	got = h.relabel([]prompb.TimeSeries{own})
	if n, l := len(got[0].Labels), labelsOf(got[0]); l["workspace"] != "from-the-exporter" || l["workload_id"] != "train-a" || n != len(l) {
		t.Errorf("a series with its own workspace label = %v (%d labels)", l, n)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
