/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdapply "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/applyconfiguration/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

const (
	// FieldManager owns every field of the objects.
	FieldManager = "dataplane-api"

	managedByLabel = "app.kubernetes.io/managed-by"
	subjectNode    = "node"
	subjectWork    = "workload"
	// uidBatch bounds the workload uids one query selects.
	uidBatch = 50
)

// objectSource is what a round reads from and writes to the robust database.
type objectSource interface {
	runningWorkloads(ctx context.Context) ([]workloadRef, error)
	workloadEnds(ctx context.Context, uids []string) (map[string]time.Time, error)
	gpuCapacityByNode(ctx context.Context) (map[string]int, error)
	allocatedGPUByNode(ctx context.Context, start, end time.Time) (map[string]int, error)
	upsertNodeStatistics(ctx context.Context, rows []nodeStatistic) error
	upsertCurrentUtilization(ctx context.Context, current map[string]float64) error
}

// seriesReader reads range queries.
type seriesReader interface {
	RangeSeries(ctx context.Context, query string, start, end time.Time, stepSeconds int) ([]vmclient.Series, error)
}

// objectsJob writes, every round, one GPUUtilization per running workload with GPU samples and one
// per node, node_statistic and the current utilization of workload_statistic. Each object is
// written whole by one server-side apply. A workload's object is marked ended when the workload no
// longer runs and deleted DeleteAfter later; a node's is deleted DeleteAfter after its last round.
type objectsJob struct {
	cfg     Config
	source  objectSource
	vm      seriesReader
	kube    kubernetes.Interface
	amd     versioned.Interface
	metrics *metrics
	now     func() time.Time

	// lastWindows are kept for a round in which the ConfigMap cannot be read.
	lastWindows []time.Duration
}

func (j *objectsJob) run(ctx context.Context) {
	for {
		started := j.now()
		interval := j.nextInterval(j.round(ctx))
		j.metrics.objectInterval.Set(interval.Seconds())
		timer := time.NewTimer(time.Until(started.Add(interval)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// nextInterval keeps the write rate of a large cluster down: above SlowAbove objects a round,
// rounds are SlowObjectInterval apart.
func (j *objectsJob) nextInterval(objects int) time.Duration {
	if objects > j.cfg.SlowAbove {
		return j.cfg.SlowObjectInterval
	}
	return j.cfg.ObjectInterval
}

// windows reads the windows ConfigMap. Without it, or without a usable entry in it, the default
// windows are computed; when it cannot be read, the last windows read are.
func (j *objectsJob) windows(ctx context.Context) []time.Duration {
	cm, err := j.kube.CoreV1().ConfigMaps(j.cfg.Namespace).Get(ctx, j.cfg.WindowsConfigMap, metav1.GetOptions{})
	var windows []time.Duration
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		klog.Warningf("[statistics/objects] read ConfigMap %s: %v", j.cfg.WindowsConfigMap, err)
		if j.lastWindows != nil {
			return j.lastWindows
		}
	default:
		var rejected []string
		windows, rejected = parseWindows(cm.Data, j.cfg.Step)
		j.metrics.rejectedWindows.Set(float64(len(rejected)))
		for _, r := range rejected {
			klog.Warningf("[statistics/objects] ConfigMap %s: left out %s", j.cfg.WindowsConfigMap, r)
		}
	}
	if len(windows) == 0 {
		windows = defaultWindows
	}
	j.lastWindows = windows
	return windows
}

// round writes everything once and returns how many objects it had to write.
func (j *objectsJob) round(ctx context.Context) int {
	now := j.now().UTC()
	windows := j.windows(ctx)
	j.metrics.windows.Set(float64(len(windows)))
	failed := false
	fail := func(format string, args ...any) {
		failed = true
		klog.Errorf("[statistics/objects] "+format, args...)
	}

	existing, err := j.listObjects(ctx)
	if err != nil {
		fail("list objects: %v", err)
	}

	var objects []*amdv1.GPUUtilization
	running, workloadsRead := j.workloads(ctx, now, windows, existing, &objects)
	if !workloadsRead {
		fail("read the workloads; their objects are left as they are this round")
	}
	nodes, nodesRead := j.nodes(ctx, now, &objects)
	if !nodesRead {
		fail("read the nodes; their objects are left as they are this round")
	}

	written, workloadsWritten := j.applyAll(ctx, objects)
	if written < len(objects) {
		fail("wrote %d of %d objects", written, len(objects))
	}
	j.metrics.objects.WithLabelValues(subjectWork).Set(float64(workloadsWritten))
	j.metrics.objects.WithLabelValues(subjectNode).Set(float64(written - workloadsWritten))

	if existing != nil {
		if workloadsRead {
			if err := j.endWorkloads(ctx, now, existing, running); err != nil {
				fail("end workloads: %v", err)
			}
		}
		if nodesRead {
			j.deleteGoneNodes(ctx, now, existing, nodes)
		}
	}
	if failed {
		j.metrics.jobErrors.WithLabelValues(jobObjects).Inc()
	} else {
		j.metrics.lastSuccess.WithLabelValues(jobObjects).SetToCurrentTime()
	}
	return len(objects)
}

func (j *objectsJob) listObjects(ctx context.Context) (map[string]*amdv1.GPUUtilization, error) {
	list, err := j.amd.AmdV1().GPUUtilizations(j.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=" + FieldManager,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]*amdv1.GPUUtilization, len(list.Items))
	for i := range list.Items {
		out[list.Items[i].Name] = &list.Items[i]
	}
	return out, nil
}

// workloads adds the object of every running workload that has samples in the longest span, or
// already has an object, and writes their current utilization. It returns the running workloads by
// object name, and false when they could not be read.
func (j *objectsJob) workloads(ctx context.Context, now time.Time, windows []time.Duration,
	existing map[string]*amdv1.GPUUtilization, objects *[]*amdv1.GPUUtilization) (map[string]bool, bool) {
	refs, err := j.source.runningWorkloads(ctx)
	if err != nil {
		klog.Errorf("[statistics/objects] list running workloads: %v", err)
		return nil, false
	}
	r := newReadRange(now, j.cfg.Step, append([]time.Duration{avg3hSpan}, windows...)...)
	uids := make([]string, len(refs))
	for i, w := range refs {
		uids[i] = w.uid
	}
	series, err := j.workloadSeries(ctx, uids, r)
	if err != nil {
		klog.Errorf("[statistics/objects] read workload series: %v", err)
		return nil, false
	}
	running := make(map[string]bool, len(refs))
	current := map[string]float64{}
	for _, w := range refs {
		name := amdv1.GPUUtilizationWorkloadName(w.uid)
		running[name] = true
		s := series[w.uid]
		if len(s) == 0 && existing[name] == nil {
			continue
		}
		obj := j.workloadObject(w, s, r, windows, now)
		*objects = append(*objects, obj)
		if obj.Status.Current != nil {
			current[w.uid] = *obj.Status.Current
		}
	}
	if err := j.source.upsertCurrentUtilization(ctx, current); err != nil {
		klog.Errorf("[statistics/objects] write current utilization: %v", err)
	}
	return running, true
}

// workloadSeries reads every workload's per-node series over r, collapsing a GPU's series to one
// value per step before averaging the node: a GPU's series restarts whenever a per-process label
// changes, and the old one stays in the lookback.
func (j *objectsJob) workloadSeries(ctx context.Context, uids []string, r readRange) (map[string][]nodeSeries, error) {
	m := j.cfg.Metrics
	out := map[string][]nodeSeries{}
	for first := 0; first < len(uids); first += uidBatch {
		batch := uids[first:min(first+uidBatch, len(uids))]
		query := fmt.Sprintf(`avg by (%[1]s, %[2]s) (max by (%[1]s, %[3]s, %[2]s) (%[4]s{%[2]s=~%[5]s}))`,
			m.NodeLabel, m.WorkloadUIDLabel, m.GPULabel, m.Window, quoteAlternatives(batch))
		got, err := j.vm.RangeSeries(ctx, query, r.start(), r.end, int(r.step/time.Second))
		if err != nil {
			return nil, err
		}
		for _, s := range got {
			uid, node := s.Labels[m.WorkloadUIDLabel], s.Labels[m.NodeLabel]
			if uid == "" || node == "" || len(s.Points) == 0 {
				continue
			}
			out[uid] = append(out[uid], nodeSeries{node: node, points: s.Points})
		}
	}
	return out, nil
}

func (j *objectsJob) workloadObject(w workloadRef, series []nodeSeries, r readRange, windows []time.Duration, now time.Time) *amdv1.GPUUtilization {
	subject := amdv1.GPUUtilizationSubject{Kind: amdv1.GPUUtilizationSubjectWorkload, Namespace: w.namespace}
	labels := map[string]string{managedByLabel: FieldManager, amdv1.GPUUtilizationSubjectLabel: subjectWork}
	if w.safe {
		subject.SafeUID, subject.ID, subject.UID = w.uid, w.name, w.child
		labels[amdv1.WorkloadUidLabel] = w.uid
		if validLabelValue(w.name) {
			labels[amdv1.WorkloadIdLabel] = w.name
		}
	} else {
		subject.UID, subject.Name = w.uid, w.name
	}
	status := amdv1.GPUUtilizationStatus{
		Subject:    subject,
		ObservedAt: metav1.NewTime(now),
		Step:       amdv1.FormatGPUUtilizationWindow(j.cfg.Step),
		Current:    average(series, r, currentSpan),
		Avg3h:      average(series, r, avg3hSpan),
	}
	for _, d := range windows {
		stats, _ := windowStats(series, r, d)
		status.Windows = append(status.Windows, stats)
	}
	return j.object(amdv1.GPUUtilizationWorkloadName(w.uid), labels, status)
}

// nodes adds the object of every node with GPUs or samples and writes node_statistic. It returns
// the nodes by object name, and false when they could not be read.
func (j *objectsJob) nodes(ctx context.Context, now time.Time, objects *[]*amdv1.GPUUtilization) (map[string]bool, bool) {
	capacity, err := j.source.gpuCapacityByNode(ctx)
	if err != nil {
		klog.Errorf("[statistics/objects] gpu capacity: %v", err)
		return nil, false
	}
	allocated, err := j.source.allocatedGPUByNode(ctx, time.Time{}, time.Time{})
	if err != nil {
		klog.Errorf("[statistics/objects] allocated gpus: %v", err)
		return nil, false
	}
	m := j.cfg.Metrics
	r := newReadRange(now, j.cfg.Step, avg3hSpan)
	query := fmt.Sprintf(`avg by (%[1]s) (max by (%[1]s, %[2]s) (%[3]s))`, m.NodeLabel, m.GPULabel, m.GPUUtilization)
	got, err := j.vm.RangeSeries(ctx, query, r.start(), r.end, int(r.step/time.Second))
	if err != nil {
		klog.Errorf("[statistics/objects] read node series: %v", err)
		return nil, false
	}
	series := map[string][]nodeSeries{}
	for _, s := range got {
		if node := s.Labels[m.NodeLabel]; node != "" && len(s.Points) > 0 {
			series[node] = append(series[node], nodeSeries{node: node, points: s.Points})
		}
	}
	names := map[string]bool{}
	for node := range series {
		names[node] = true
	}
	for node, n := range capacity {
		if n > 0 {
			names[node] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	seen := make(map[string]bool, len(sorted))
	var rows []nodeStatistic
	for _, node := range sorted {
		total := capacity[node]
		alloc := min(allocated[node], total)
		if total == 0 {
			alloc = allocated[node]
		}
		status := amdv1.GPUUtilizationStatus{
			Subject:    amdv1.GPUUtilizationSubject{Kind: amdv1.GPUUtilizationSubjectNode, Name: node},
			ObservedAt: metav1.NewTime(now),
			Step:       amdv1.FormatGPUUtilizationWindow(j.cfg.Step),
			Current:    average(series[node], r, currentSpan),
			Avg3h:      average(series[node], r, avg3hSpan),
			GPUs:       &amdv1.GPUUtilizationGPUs{Total: total, Allocated: alloc},
		}
		name := amdv1.GPUUtilizationNodeName(node)
		seen[name] = true
		*objects = append(*objects, j.object(name,
			map[string]string{managedByLabel: FieldManager, amdv1.GPUUtilizationSubjectLabel: subjectNode}, status))
		rows = append(rows, nodeStatistic{node: node, total: total, allocated: alloc, avg3h: status.Avg3h, current: status.Current})
	}
	if err := j.source.upsertNodeStatistics(ctx, rows); err != nil {
		klog.Errorf("[statistics/objects] write node_statistic: %v", err)
	}
	return seen, true
}

func (j *objectsJob) object(name string, labels map[string]string, status amdv1.GPUUtilizationStatus) *amdv1.GPUUtilization {
	return &amdv1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: j.cfg.Namespace, Labels: labels},
		Status:     status,
	}
}

// applyAll writes the objects with at most WriteConcurrency writes in flight, and returns how
// many were written, and how many of those were workloads'.
func (j *objectsJob) applyAll(ctx context.Context, objects []*amdv1.GPUUtilization) (int, int) {
	var (
		mu                sync.Mutex
		written, workload int
		wg                sync.WaitGroup
	)
	sem := make(chan struct{}, j.cfg.WriteConcurrency)
	for _, obj := range objects {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := j.apply(ctx, obj); err != nil {
				klog.Warningf("[statistics/objects] apply %s: %v", obj.Name, err)
				return
			}
			mu.Lock()
			written++
			if obj.IsWorkload() {
				workload++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return written, workload
}

func (j *objectsJob) apply(ctx context.Context, obj *amdv1.GPUUtilization) error {
	_, err := j.amd.AmdV1().GPUUtilizations(obj.Namespace).Apply(ctx, applyConfiguration(obj),
		metav1.ApplyOptions{FieldManager: FieldManager, Force: true})
	j.countWrite("apply", err)
	return err
}

func (j *objectsJob) countWrite(op string, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	j.metrics.objectWrites.WithLabelValues(op, result).Inc()
}

// endWorkloads marks the object of each workload that no longer runs with when it ended, the
// last end of its instances or now, and deletes it DeleteAfter after that.
func (j *objectsJob) endWorkloads(ctx context.Context, now time.Time, existing map[string]*amdv1.GPUUtilization, running map[string]bool) error {
	var toMark []*amdv1.GPUUtilization
	for name, obj := range existing {
		if !obj.IsWorkload() || running[name] {
			continue
		}
		if obj.Status.EndedAt == nil {
			toMark = append(toMark, obj)
			continue
		}
		if now.After(obj.Status.EndedAt.Add(j.cfg.DeleteAfter)) {
			j.delete(ctx, name)
		}
	}
	if len(toMark) == 0 {
		return nil
	}
	uids := make([]string, len(toMark))
	for i, obj := range toMark {
		uids[i] = workloadUIDOf(obj)
	}
	ends, err := j.source.workloadEnds(ctx, uids)
	if err != nil {
		return err
	}
	for i, obj := range toMark {
		ended := now
		if t, ok := ends[uids[i]]; ok && t.Before(now) {
			ended = t.UTC()
		}
		marked := obj.DeepCopy()
		marked.Status.EndedAt = &metav1.Time{Time: ended}
		if now.After(ended.Add(j.cfg.DeleteAfter)) {
			j.delete(ctx, obj.Name)
			continue
		}
		if err := j.apply(ctx, marked); err != nil {
			klog.Warningf("[statistics/objects] mark %s ended: %v", obj.Name, err)
		}
	}
	return nil
}

// deleteGoneNodes deletes the object of each node absent from this round and not written for
// DeleteAfter.
func (j *objectsJob) deleteGoneNodes(ctx context.Context, now time.Time, existing map[string]*amdv1.GPUUtilization, nodes map[string]bool) {
	for name, obj := range existing {
		if obj.IsWorkload() || nodes[name] {
			continue
		}
		if now.After(obj.Status.ObservedAt.Add(j.cfg.DeleteAfter)) {
			j.delete(ctx, name)
		}
	}
}

func (j *objectsJob) delete(ctx context.Context, name string) {
	err := j.amd.AmdV1().GPUUtilizations(j.cfg.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		err = nil
	}
	j.countWrite("delete", err)
	if err != nil {
		klog.Warningf("[statistics/objects] delete %s: %v", name, err)
		return
	}
	klog.V(2).Infof("[statistics/objects] deleted %s", name)
}

func workloadUIDOf(obj *amdv1.GPUUtilization) string {
	return strings.TrimPrefix(obj.Name, amdv1.GPUUtilizationWorkloadName(""))
}

// validLabelValue reports whether v can be a label value.
func validLabelValue(v string) bool {
	if v == "" || len(v) > 63 {
		return false
	}
	for i, c := range v {
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || i == len(v)-1 || c != '-' && c != '_' && c != '.') {
			return false
		}
	}
	return true
}

// applyConfiguration is obj as one apply: every field the module writes, so a field left out is
// removed.
func applyConfiguration(obj *amdv1.GPUUtilization) *amdapply.GPUUtilizationApplyConfiguration {
	st := obj.Status
	subject := amdapply.GPUUtilizationSubject().WithKind(st.Subject.Kind)
	for _, f := range []struct {
		value string
		set   func(string) *amdapply.GPUUtilizationSubjectApplyConfiguration
	}{
		{st.Subject.SafeUID, subject.WithSafeUID}, {st.Subject.ID, subject.WithID}, {st.Subject.UID, subject.WithUID},
		{st.Subject.Namespace, subject.WithNamespace}, {st.Subject.Name, subject.WithName},
	} {
		if f.value != "" {
			f.set(f.value)
		}
	}
	status := amdapply.GPUUtilizationStatus().WithSubject(subject).WithObservedAt(st.ObservedAt).WithStep(st.Step)
	if st.Current != nil {
		status.WithCurrent(*st.Current)
	}
	if st.Avg3h != nil {
		status.WithAvg3h(*st.Avg3h)
	}
	for _, w := range st.Windows {
		win := amdapply.GPUUtilizationWindow().WithWindow(w.Window).WithMax(w.Max).WithAvg(w.Avg).
			WithSamples(w.Samples).WithExpectedSamples(w.ExpectedSamples)
		for _, n := range w.Nodes {
			win.WithNodes(amdapply.GPUUtilizationNode().WithNode(n.Node).WithMax(n.Max).WithSamples(n.Samples))
		}
		status.WithWindows(win)
	}
	if st.GPUs != nil {
		status.WithGPUs(amdapply.GPUUtilizationGPUs().WithTotal(st.GPUs.Total).WithAllocated(st.GPUs.Allocated))
	}
	if st.EndedAt != nil {
		status.WithEndedAt(*st.EndedAt)
	}
	return amdapply.GPUUtilization(obj.Name, obj.Namespace).WithLabels(obj.Labels).WithStatus(status)
}
