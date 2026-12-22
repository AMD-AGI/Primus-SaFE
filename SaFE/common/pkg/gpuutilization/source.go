/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpuutilization

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/klog/v2"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

// WindowReader returns the GPU utilization windows of workloads in one cluster, as robustclient
// does.
type WindowReader interface {
	GetWorkloadGPUWindow(ctx context.Context, cluster string, uids []string, window, step string) ([]robustclient.WorkloadGPUWindow, error)
}

// WindowSource reads a cluster's windows from its GPUUtilization objects while they are fresh, and
// from Fallback while the cluster has none, so nothing changes for a cluster that has not moved to
// them. A cluster whose objects are stale is unavailable: the answer is ErrStale, as a failed
// request to the fallback is an error.
type WindowSource struct {
	Reader   *Reader
	Fallback WindowReader
}

// GetWorkloadGPUWindow reads the windows from the source of the cluster. With a deadline, the
// objects get at most half the time left, so a cluster whose discovery does not answer leaves the
// fallback time of its own.
func (s *WindowSource) GetWorkloadGPUWindow(ctx context.Context, cluster string, uids []string, window, step string) ([]robustclient.WorkloadGPUWindow, error) {
	objectsCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		objectsCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	snapshot, state := s.Reader.Snapshot(objectsCtx, cluster)
	switch state {
	case Fresh:
		return snapshot.Windows(uids, window, step)
	case Stale:
		return nil, fmt.Errorf("cluster %s: %w", cluster, ErrStale)
	}
	if s.Fallback == nil {
		return nil, fmt.Errorf("cluster %s has no GPUUtilization objects and no other source", cluster)
	}
	return s.Fallback.GetWorkloadGPUWindow(ctx, cluster, uids, window, step)
}

// refreshAfter is how often an unchanged value is written again, so a ConfigMap deleted or
// recreated on the data plane gets it back.
const refreshAfter = 10 * time.Minute

// WindowsWriter writes the windows one component needs into the gpu-utilization-windows
// ConfigMap of each cluster that serves GPUUtilization, under its own key, by server-side apply
// with the key as field manager, so the other writers' keys are left alone. A value is written
// when it changes, and again every 10 minutes.
type WindowsWriter struct {
	Reader *Reader
	// Key is the component's key, e.g. "job-manager".
	Key string
	now func() time.Time

	mu      sync.Mutex
	written map[string]writtenValue
}

type writtenValue struct {
	value string
	at    time.Time
}

// NewWindowsWriter builds a writer for key.
func NewWindowsWriter(reader *Reader, key string) *WindowsWriter {
	return &WindowsWriter{Reader: reader, Key: key, now: time.Now, written: map[string]writtenValue{}}
}

// Write sets the cluster's value to windows; an empty list clears it. A cluster that does not
// serve GPUUtilization is left alone.
func (w *WindowsWriter) Write(ctx context.Context, cluster string, windows []string) error {
	value, err := FormatWindows(windows)
	if err != nil {
		return err
	}
	w.mu.Lock()
	last, ok := w.written[cluster]
	w.mu.Unlock()
	if ok && last.value == value && w.now().Sub(last.at) < refreshAfter {
		return nil
	}
	clients, served := w.Reader.Clients(ctx, cluster)
	if !served {
		return nil
	}
	cm := corev1apply.ConfigMap(v1.GPUUtilizationWindowsConfigMap, v1.GPUUtilizationNamespace).WithData(map[string]string{w.Key: value})
	applied, err := clients.Kube.CoreV1().ConfigMaps(v1.GPUUtilizationNamespace).Apply(ctx, cm,
		metav1.ApplyOptions{FieldManager: "safe-" + w.Key, Force: true})
	if err != nil {
		return fmt.Errorf("write %s of ConfigMap %s on cluster %s: %w", w.Key, v1.GPUUtilizationWindowsConfigMap, cluster, err)
	}
	checkMergedWindows(cluster, applied.Data)
	w.mu.Lock()
	w.written[cluster] = writtenValue{value: value, at: w.now()}
	w.mu.Unlock()
	if !ok || last.value != value {
		klog.Infof("[gpu-utilization] cluster %s: %s windows %q", cluster, w.Key, value)
	}
	return nil
}

// MaxWindows is the most windows dataplane-api computes for a cluster, the shortest of the union of
// every writer's; it drops the others.
const MaxWindows = 8

// Why a window is dropped, as the reason label of windowsDropped.
const (
	dropPartMinute = "part_minute"
	dropPastEighth = "past_eighth"
)

// windowsDropped is served with controller-runtime's registry, the one the components expose.
var windowsDropped = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "safe_gpu_utilization_windows_dropped",
	Help: "Windows of a cluster's gpu-utilization-windows ConfigMap its data plane does not compute, by reason: " +
		"part_minute (not a whole number of its 1-minute steps) or past_eighth (past the first 8 of the others).",
}, []string{"cluster", "reason"})

func init() {
	ctrlmetrics.Registry.MustRegister(windowsDropped)
}

// checkMergedWindows reports the windows of every writer the data plane drops, as it does: first
// those of part minutes, then those past the first MaxWindows of the rest. The rules asking for
// them stay window_pending.
func checkMergedWindows(cluster string, data map[string]string) {
	seen := map[time.Duration]bool{}
	var ds, partMinute []time.Duration
	for _, value := range data {
		for _, s := range strings.Split(value, ",") {
			d, err := time.ParseDuration(strings.TrimSpace(s))
			if err != nil || d <= 0 || seen[d] {
				continue
			}
			seen[d] = true
			if d%time.Minute != 0 {
				partMinute = append(partMinute, d)
			} else {
				ds = append(ds, d)
			}
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	sort.Slice(partMinute, func(i, j int) bool { return partMinute[i] < partMinute[j] })
	pastEighth := ds[min(len(ds), MaxWindows):]
	windowsDropped.WithLabelValues(cluster, dropPartMinute).Set(float64(len(partMinute)))
	windowsDropped.WithLabelValues(cluster, dropPastEighth).Set(float64(len(pastEighth)))
	if len(partMinute) > 0 {
		klog.Warningf("[gpu-utilization] cluster %s asks for windows of part minutes, which its data plane does not compute: %v",
			cluster, partMinute)
	}
	if len(pastEighth) > 0 {
		klog.Warningf("[gpu-utilization] cluster %s asks for %d windows; its data plane computes the first %d and drops %v",
			cluster, len(ds), MaxWindows, pastEighth)
	}
}

// FormatWindows writes windows as dataplane-api reads them: distinct, shortest first, as "30m,2h".
func FormatWindows(windows []string) (string, error) {
	seen := map[time.Duration]bool{}
	var ds []time.Duration
	for _, s := range windows {
		d, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil || d <= 0 {
			return "", fmt.Errorf("window %q is not a duration", s)
		}
		if !seen[d] {
			seen[d] = true
			ds = append(ds, d)
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = v1.FormatGPUUtilizationWindow(d)
	}
	return strings.Join(out, ","), nil
}

// SkipReason labels an error of a WindowSource for a skip metric: stale, window_pending, or
// error.
func SkipReason(err error) string {
	switch {
	case errors.Is(err, ErrStale):
		return "stale"
	case errors.Is(err, ErrWindowPending):
		return "window_pending"
	default:
		return "error"
	}
}
