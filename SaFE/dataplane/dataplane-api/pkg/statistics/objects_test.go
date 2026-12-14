/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

const testNamespace = "primus-safe-dataplane"

var testNow = time.Date(2026, 12, 9, 8, 0, 30, 0, time.UTC)

// fakeSource is the robust database of a round.
type fakeSource struct {
	running    []workloadRef
	runningErr error
	ends       map[string]time.Time
	capacity   map[string]int
	allocated  map[string]int
	nodeRows   []nodeStatistic
	current    map[string]float64
}

func (f *fakeSource) runningWorkloads(context.Context) ([]workloadRef, error) {
	return f.running, f.runningErr
}

func (f *fakeSource) workloadEnds(_ context.Context, uids []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	for _, uid := range uids {
		if t, ok := f.ends[uid]; ok {
			out[uid] = t
		}
	}
	return out, nil
}

func (f *fakeSource) gpuCapacityByNode(context.Context) (map[string]int, error) {
	return f.capacity, nil
}

func (f *fakeSource) allocatedGPUByNode(context.Context, time.Time, time.Time) (map[string]int, error) {
	return f.allocated, nil
}

func (f *fakeSource) upsertNodeStatistics(_ context.Context, rows []nodeStatistic) error {
	f.nodeRows = rows
	return nil
}

func (f *fakeSource) upsertCurrentUtilization(_ context.Context, current map[string]float64) error {
	f.current = current
	return nil
}

// fakeVM answers the workload query with workloads and the node query with nodes, each a series
// per node of one value a minute ending at the range's end.
type fakeVM struct {
	workloads map[string]map[string][]float64
	nodes     map[string][]float64
	queries   []string
}

func (f *fakeVM) RangeSeries(_ context.Context, query string, start, end time.Time, step int) ([]vmclient.Series, error) {
	f.queries = append(f.queries, query)
	if got := end.Sub(start); got != 3*time.Hour-time.Minute || !end.Equal(testNow.Truncate(time.Minute)) {
		return nil, fmt.Errorf("range %v to %v, want the 3h ending at the last step", start, end)
	}
	points := func(values []float64) []vmclient.DataPoint {
		var out []vmclient.DataPoint
		for i, v := range values {
			out = append(out, vmclient.DataPoint{Timestamp: end.Add(-time.Duration(len(values)-1-i) * time.Duration(step) * time.Second), Value: v})
		}
		return out
	}
	var out []vmclient.Series
	if strings.Contains(query, "workload_uid=~") {
		for uid, byNode := range f.workloads {
			if !strings.Contains(query, uid) {
				continue
			}
			for node, values := range byNode {
				out = append(out, vmclient.Series{Labels: map[string]string{"workload_uid": uid, "node": node}, Points: points(values)})
			}
		}
		return out, nil
	}
	for node, values := range f.nodes {
		out = append(out, vmclient.Series{Labels: map[string]string{"node": node}, Points: points(values)})
	}
	return out, nil
}

func testConfig() Config {
	cfg := DefaultConfig()
	cfg.Namespace = testNamespace
	cfg.Identity = "dataplane-api-0"
	return cfg
}

// newAMDFake is a clientset whose server-side apply replaces the object: every apply of the module
// carries the whole object. The generated fake cannot apply a kind it has no schema for.
func newAMDFake(objects ...runtime.Object) *amdfake.Clientset {
	amd := amdfake.NewSimpleClientset(objects...) //nolint:staticcheck
	gvr := amdv1.SchemeGroupVersion.WithResource("gpuutilizations")
	amd.PrependReactor("patch", "gpuutilizations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		if patch.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		obj := &amdv1.GPUUtilization{}
		if err := json.Unmarshal(patch.GetPatch(), obj); err != nil {
			return true, nil, err
		}
		obj.Namespace = patch.GetNamespace()
		if _, err := amd.Tracker().Get(gvr, obj.Namespace, obj.Name); apierrors.IsNotFound(err) {
			return true, obj, amd.Tracker().Create(gvr, obj, obj.Namespace)
		}
		return true, obj, amd.Tracker().Update(gvr, obj, obj.Namespace)
	})
	return amd
}

func newObjectsJob(t *testing.T, source *fakeSource, vm *fakeVM, kube kubernetes.Interface, objects ...runtime.Object) (*objectsJob, *amdfake.Clientset) {
	t.Helper()
	amd := newAMDFake(objects...)
	if kube == nil {
		kube = kubefake.NewClientset()
	}
	return &objectsJob{
		cfg: testConfig(), source: source, vm: vm, kube: kube, amd: amd,
		metrics: newMetrics(prometheus.NewRegistry()), now: func() time.Time { return testNow },
	}, amd
}

func windowsConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gpu-utilization-windows", Namespace: testNamespace}, Data: data}
}

func get(t *testing.T, amd *amdfake.Clientset, name string) *amdv1.GPUUtilization {
	t.Helper()
	obj, err := amd.AmdV1().GPUUtilizations(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return obj
}

func absent(t *testing.T, amd *amdfake.Clientset, name string) {
	t.Helper()
	if _, err := amd.AmdV1().GPUUtilizations(testNamespace).Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("%s: err = %v, want it deleted", name, err)
	}
}

func ptr(v float64) *float64 { return &v }

func TestRoundWritesAnObjectPerWorkloadWithSamplesAndPerNode(t *testing.T) {
	source := &fakeSource{
		running: []workloadRef{
			{uid: "5b8e2a10", name: "train-x7k2p", namespace: "team-a", safe: true, child: "c41b7e2a"},
			{uid: "9f2d6c31", name: "notebook", namespace: "team-b"},
			{uid: "1c2d3e4f", name: "no-gpu", namespace: "team-b"},
		},
		capacity:  map[string]int{"n1": 8, "n2": 8, "n3": 8},
		allocated: map[string]int{"n1": 8, "n2": 9},
	}
	vm := &fakeVM{
		workloads: map[string]map[string][]float64{
			"5b8e2a10": {"n1": {10, 30, 50}, "n2": {30, 50, 70}},
			"9f2d6c31": {"n1": {0}},
		},
		nodes: map[string][]float64{"n1": {20, 40}, "n4": {60}},
	}
	kube := kubefake.NewClientset(windowsConfigMap(map[string]string{"job-manager": "2h", "resource-manager": "5m"}))
	job, amd := newObjectsJob(t, source, vm, kube)

	if written := job.round(context.Background()); written != 6 {
		t.Fatalf("written = %d, want 2 workloads and 4 nodes", written)
	}

	train := get(t, amd, "workload-5b8e2a10")
	wantSubject := amdv1.GPUUtilizationSubject{Kind: "Workload", SafeUID: "5b8e2a10", ID: "train-x7k2p", UID: "c41b7e2a", Namespace: "team-a"}
	if train.Status.Subject != wantSubject {
		t.Errorf("subject = %+v", train.Status.Subject)
	}
	if l := train.Labels; l["primus-safe.workload.uid"] != "5b8e2a10" || l["primus-safe.workload.id"] != "train-x7k2p" ||
		l[amdv1.GPUUtilizationSubjectLabel] != "workload" || l["app.kubernetes.io/managed-by"] != "dataplane-api" {
		t.Errorf("labels = %v", l)
	}
	st := train.Status
	if !st.ObservedAt.Time.Equal(testNow) || st.Step != "1m" || st.EndedAt != nil || st.GPUs != nil {
		t.Errorf("status = %+v", st)
	}
	// The node means per minute are 20, 40 and 60.
	if !reflect.DeepEqual(st.Current, ptr(40)) || !reflect.DeepEqual(st.Avg3h, ptr(40)) {
		t.Errorf("current = %v, avg3h = %v, want 40", *st.Current, *st.Avg3h)
	}
	wantWindows := []amdv1.GPUUtilizationWindow{
		{Window: "5m", Max: 60, Avg: 40, Samples: 3, ExpectedSamples: 5,
			Nodes: []amdv1.GPUUtilizationNode{{Node: "n1", Max: 50, Samples: 3}, {Node: "n2", Max: 70, Samples: 3}}},
		{Window: "2h", Max: 60, Avg: 40, Samples: 3, ExpectedSamples: 120,
			Nodes: []amdv1.GPUUtilizationNode{{Node: "n1", Max: 50, Samples: 3}, {Node: "n2", Max: 70, Samples: 3}}},
	}
	if !reflect.DeepEqual(st.Windows, wantWindows) {
		t.Errorf("windows = %+v, want %+v", st.Windows, wantWindows)
	}

	notebook := get(t, amd, "workload-9f2d6c31")
	if s := notebook.Status.Subject; s != (amdv1.GPUUtilizationSubject{Kind: "Workload", UID: "9f2d6c31", Name: "notebook", Namespace: "team-b"}) {
		t.Errorf("a workload SaFE did not submit is named by its own uid: %+v", s)
	}
	if _, ok := notebook.Labels["primus-safe.workload.uid"]; ok {
		t.Error("a workload SaFE did not submit has no SaFE uid label")
	}
	absent(t, amd, "workload-1c2d3e4f")

	n2 := get(t, amd, "node-n2")
	if n2.Status.Subject != (amdv1.GPUUtilizationSubject{Kind: "Node", Name: "n2"}) || *n2.Status.GPUs != (amdv1.GPUUtilizationGPUs{Total: 8, Allocated: 8}) {
		t.Errorf("node n2 = %+v; allocated is capped at the GPUs", n2.Status)
	}
	if n2.Status.Current != nil || n2.Status.Avg3h != nil {
		t.Error("a node without samples has no utilization")
	}
	if n1 := get(t, amd, "node-n1"); !reflect.DeepEqual(n1.Status.Avg3h, ptr(30)) || n1.Status.Windows != nil {
		t.Errorf("node n1 = %+v", n1.Status)
	}
	if n4 := get(t, amd, "node-n4"); *n4.Status.GPUs != (amdv1.GPUUtilizationGPUs{}) {
		t.Errorf("a node reporting samples without known GPUs = %+v", n4.Status.GPUs)
	}

	if want := map[string]float64{"5b8e2a10": 40, "9f2d6c31": 0}; !reflect.DeepEqual(source.current, want) {
		t.Errorf("current utilization = %v, want %v", source.current, want)
	}
	if len(source.nodeRows) != 4 || source.nodeRows[0].node != "n1" || source.nodeRows[0].total != 8 || *source.nodeRows[0].avg3h != 30 {
		t.Errorf("node_statistic = %+v", source.nodeRows)
	}
	if got := testutil.ToFloat64(job.metrics.windows); got != 2 {
		t.Errorf("windows gauge = %v", got)
	}
	if !strings.Contains(vm.queries[0], `avg by (node, workload_uid) (max by (node, gpu_id, workload_uid) (workload_amd_gpu_gfx_activity{workload_uid=~"5b8e2a10|9f2d6c31|1c2d3e4f"}))`) {
		t.Errorf("workload query = %s", vm.queries[0])
	}
}

func workloadObject(name string, ended *time.Time, observed time.Time) *amdv1.GPUUtilization {
	obj := &amdv1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace,
			Labels: map[string]string{managedByLabel: FieldManager, amdv1.GPUUtilizationSubjectLabel: subjectWork}},
		Status: amdv1.GPUUtilizationStatus{
			Subject:    amdv1.GPUUtilizationSubject{Kind: "Workload", UID: strings.TrimPrefix(name, "workload-")},
			ObservedAt: metav1.NewTime(observed), Step: "1m", Avg3h: ptr(12),
		},
	}
	if ended != nil {
		obj.Status.EndedAt = &metav1.Time{Time: *ended}
	}
	return obj
}

func nodeObject(name string, observed time.Time) *amdv1.GPUUtilization {
	return &amdv1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace,
			Labels: map[string]string{managedByLabel: FieldManager, amdv1.GPUUtilizationSubjectLabel: subjectNode}},
		Status: amdv1.GPUUtilizationStatus{Subject: amdv1.GPUUtilizationSubject{Kind: "Node", Name: strings.TrimPrefix(name, "node-")},
			ObservedAt: metav1.NewTime(observed), Step: "1m"},
	}
}

func at(d time.Duration) *time.Time {
	t := testNow.Add(d)
	return &t
}

func TestRoundEndsWorkloadsAndDeletesThemAnHourLater(t *testing.T) {
	source := &fakeSource{
		running: []workloadRef{{uid: "back", namespace: "team-a"}},
		ends: map[string]time.Time{
			"recent": testNow.Add(-10 * time.Minute),
			"old":    testNow.Add(-2 * time.Hour),
		},
		capacity: map[string]int{"n1": 8},
	}
	vm := &fakeVM{workloads: map[string]map[string][]float64{"back": {"n1": {50}}}}
	job, amd := newObjectsJob(t, source, vm, nil,
		workloadObject("workload-recent", nil, testNow.Add(-2*time.Minute)),
		workloadObject("workload-unknown", nil, testNow.Add(-2*time.Minute)),
		workloadObject("workload-old", nil, testNow.Add(-2*time.Minute)),
		workloadObject("workload-ended-long-ago", at(-61*time.Minute), testNow.Add(-61*time.Minute)),
		workloadObject("workload-ended", at(-30*time.Minute), testNow.Add(-30*time.Minute)),
		workloadObject("workload-back", at(-5*time.Minute), testNow.Add(-5*time.Minute)),
		nodeObject("node-gone", testNow.Add(-2*time.Hour)),
		nodeObject("node-quiet", testNow.Add(-5*time.Minute)),
	)
	job.round(context.Background())

	if got := get(t, amd, "workload-recent").Status; got.EndedAt == nil || !got.EndedAt.Time.Equal(testNow.Add(-10*time.Minute)) ||
		!reflect.DeepEqual(got.Avg3h, ptr(12)) {
		t.Errorf("recent = %+v, want ended at its last instance's end with its values kept", got)
	}
	if got := get(t, amd, "workload-unknown").Status.EndedAt; got == nil || !got.Time.Equal(testNow) {
		t.Errorf("a workload without an end time ended at %v, want now", got)
	}
	absent(t, amd, "workload-old")
	absent(t, amd, "workload-ended-long-ago")
	if got := get(t, amd, "workload-ended").Status.EndedAt; got == nil {
		t.Error("an object ended 30 minutes ago is kept")
	}
	if back := get(t, amd, "workload-back"); back.Status.EndedAt != nil || !back.Status.ObservedAt.Time.Equal(testNow) {
		t.Errorf("a workload running again = %+v, want it written again without endedAt", back.Status)
	}
	absent(t, amd, "node-gone")
	get(t, amd, "node-quiet")
}

func TestRoundLeavesObjectsAloneWhenTheDatabaseCannotBeRead(t *testing.T) {
	source := &fakeSource{runningErr: errors.New("connection refused"), capacity: map[string]int{"n1": 8}}
	job, amd := newObjectsJob(t, source, &fakeVM{}, nil, workloadObject("workload-a", nil, testNow.Add(-time.Minute)))
	job.round(context.Background())
	if got := get(t, amd, "workload-a").Status; got.EndedAt != nil {
		t.Errorf("a workload whose state is unknown was ended: %+v", got)
	}
	if got := testutil.ToFloat64(job.metrics.jobErrors.WithLabelValues(jobObjects)); got != 1 {
		t.Errorf("job errors = %v", got)
	}
}

func TestIntervalSwitchesAbove500Objects(t *testing.T) {
	capacity := map[string]int{}
	for i := 0; i < 501; i++ {
		capacity[fmt.Sprintf("n%03d", i)] = 8
	}
	job, _ := newObjectsJob(t, &fakeSource{capacity: capacity}, &fakeVM{}, nil)
	written := job.round(context.Background())
	if written != 501 {
		t.Fatalf("written = %d", written)
	}
	if got := job.nextInterval(written); got != 2*time.Minute {
		t.Errorf("interval after %d objects = %v, want 2m", written, got)
	}
	if got := job.nextInterval(500); got != time.Minute {
		t.Errorf("interval after 500 objects = %v, want 1m", got)
	}
}

func TestWindowsComeFromTheConfigMap(t *testing.T) {
	kube := kubefake.NewClientset()
	job, _ := newObjectsJob(t, &fakeSource{}, &fakeVM{}, kube)
	ctx := context.Background()
	if got := job.windows(ctx); !reflect.DeepEqual(got, defaultWindows) {
		t.Errorf("without the ConfigMap = %v, want 5m and 3h", got)
	}

	cm := windowsConfigMap(map[string]string{"job-manager": "30m,2h", "resource-manager": "5m,99h"})
	if _, err := kube.CoreV1().ConfigMaps(testNamespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour}
	if got := job.windows(ctx); !reflect.DeepEqual(got, want) {
		t.Errorf("windows = %v, want %v", got, want)
	}
	if got := testutil.ToFloat64(job.metrics.rejectedWindows); got != 1 {
		t.Errorf("rejected = %v, want 99h", got)
	}

	kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if got := job.windows(ctx); !reflect.DeepEqual(got, want) {
		t.Errorf("windows when the ConfigMap cannot be read = %v, want the last ones %v", got, want)
	}

	cm.Data = map[string]string{"job-manager": "forever"}
	kube2 := kubefake.NewClientset(cm)
	job.kube = kube2
	if got := job.windows(ctx); !reflect.DeepEqual(got, defaultWindows) {
		t.Errorf("windows of a ConfigMap without a usable entry = %v, want the defaults", got)
	}
}
