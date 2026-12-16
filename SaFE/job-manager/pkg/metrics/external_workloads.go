/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

var externalWorkloadsDesc = prometheus.NewDesc(
	"safe_external_workloads",
	"External workloads by stage and waiting reason, read from the workloads the manager caches.",
	[]string{"cluster", "workspace", "stage", "reason"}, nil)

// stageReasonLabel bounds the waiting reason recorded with a stage: CamelCase tokens,
// the NodeProvisioning reasons of a pod or the Provisioned reasons of a request. The reason
// of the queued stage is one of QueueReasons and is bounded by QueueReasonLabel.
var stageReasonLabel = newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 32)

// stageLabels are the values of the stage label of safe_external_workloads.
var stageLabels = append(append([]string{}, externalStages...), StageUnknown)

// ExternalWorkloadsCollector reports safe_external_workloads from the Workloads and
// Workspaces the manager caches, computed on each scrape, so a workload that is deleted
// or whose workspace is no longer external leaves no series behind. A workload counts
// while it has not ended, and after it has ended while it is releasing. It reports only
// once elected is closed, so that a replica that is not the leader reports nothing.
type ExternalWorkloadsCollector struct {
	reader  client.Reader
	elected <-chan struct{}
}

// NewExternalWorkloadsCollector returns a collector that reads through reader. A nil
// elected reports at once.
func NewExternalWorkloadsCollector(reader client.Reader, elected <-chan struct{}) *ExternalWorkloadsCollector {
	return &ExternalWorkloadsCollector{reader: reader, elected: elected}
}

// RegisterExternalWorkloadsCollector registers c on the controller-runtime registry.
func RegisterExternalWorkloadsCollector(c *ExternalWorkloadsCollector) error {
	return ctrlmetrics.Registry.Register(c)
}

// Describe implements prometheus.Collector.
func (c *ExternalWorkloadsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- externalWorkloadsDesc
}

type externalWorkloadsKey struct {
	cluster, workspace, stage, reason string
}

// Collect implements prometheus.Collector. Every stage of every external workspace is
// reported, with reason none and the value zero when no workload is in it, so a count
// that drops to zero is reported as zero.
func (c *ExternalWorkloadsCollector) Collect(ch chan<- prometheus.Metric) {
	if c.elected != nil {
		select {
		case <-c.elected:
		default:
			return
		}
	}
	counts, err := c.count(context.Background())
	if err != nil {
		klog.ErrorS(err, "failed to read the external workloads for metrics")
		return
	}
	for key, n := range counts {
		ch <- prometheus.MustNewConstMetric(externalWorkloadsDesc, prometheus.GaugeValue, float64(n),
			key.cluster, key.workspace, key.stage, key.reason)
	}
}

func (c *ExternalWorkloadsCollector) count(ctx context.Context) (map[externalWorkloadsKey]int, error) {
	workspaces := &v1.WorkspaceList{}
	if err := c.reader.List(ctx, workspaces, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	clusters := map[string]string{}
	counts := map[externalWorkloadsKey]int{}
	for i := range workspaces.Items {
		ws := &workspaces.Items[i]
		if !v1.IsExternalWorkspace(ws) || ws.Spec.Cluster == "" {
			continue
		}
		clusters[ws.Name] = ws.Spec.Cluster
		for _, stage := range stageLabels {
			counts[externalWorkloadsKey{ws.Spec.Cluster, ws.Name, stage, LabelValueNone}] = 0
		}
	}
	if len(clusters) == 0 {
		return counts, nil
	}
	workloads := &v1.WorkloadList{}
	if err := c.reader.List(ctx, workloads, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	for i := range workloads.Items {
		w := &workloads.Items[i]
		cluster, ok := clusters[w.Spec.Workspace]
		if !ok {
			continue
		}
		stage, reason := "", ""
		if state := w.Status.ExternalExecution; state != nil {
			stage, reason = state.Stage, state.StageReason
		}
		if w.IsEnd() && stage != v1.ExternalStageReleasing {
			continue
		}
		if v1.ExternalStageRank(stage) == 0 {
			stage, reason = StageUnknown, ""
		}
		var label string
		if stage == v1.ExternalStageQueued {
			// Queue reasons are a fixed set and take none of the bounded label's slots. A
			// queued workload written before its queue reason was recorded reads as Other.
			label = QueueReasonLabel(reason)
		} else {
			label = stageReasonLabel.value(reason)
		}
		counts[externalWorkloadsKey{cluster, w.Spec.Workspace, stage, label}]++
	}
	return counts, nil
}
