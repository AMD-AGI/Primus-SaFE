/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"log/slog"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/gpumem"
)

const criLabelContainerName = "io.kubernetes.container.name"

// criContainerIndex maps the id of every container the runtime lists to its pod and name. Sandboxes are not
// listed: a GPU process never runs in one.
func criContainerIndex(ctx context.Context, cri *CRIClient) (map[string]gpumem.Container, error) {
	containers, err := cri.ListContainers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]gpumem.Container, len(containers))
	for _, ctr := range containers {
		labels := ctr.GetLabels()
		podUID := labels[criLabelPodUID]
		if podUID == "" {
			continue
		}
		name := ctr.GetMetadata().GetName()
		if name == "" {
			name = labels[criLabelContainerName]
		}
		out[ctr.GetId()] = gpumem.Container{
			PodUID:    podUID,
			Namespace: labels[criLabelPodNamespace],
			Pod:       labels[criLabelPodName],
			Name:      name,
		}
	}
	return out, nil
}

// runGPUMemory refreshes the GPU memory per container until ctx ends. It has its own loop: the other collections
// can each wait 30s on amd-smi, and this one is read every 15s and does not use amd-smi.
func (c *Collector) runGPUMemory(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.GPUMemoryInterval)
	defer ticker.Stop()
	var lastErr string
	for {
		snap, err := gpumem.Collect(c.cfg.KFDRoot, c.cfg.ProcRoot, func() (map[string]gpumem.Container, error) {
			return criContainerIndex(ctx, c.cri)
		}, c.cfg.GPUMemoryMaxContainers)
		if err != nil {
			c.gpuMemory.Fail()
			// Logged when it changes: on a node without KFD it would otherwise repeat every interval.
			if err.Error() != lastErr {
				slog.Warn("GPU memory per container not collected", "error", err)
			}
			lastErr = err.Error()
		} else {
			c.gpuMemory.Set(snap)
			if lastErr != "" {
				slog.Info("GPU memory per container collected again")
			}
			lastErr = ""
			if snap.Dropped > 0 {
				slog.Warn("more container and GPU pairs than the limit, exporting those holding the most",
					"dropped", snap.Dropped, "limit", c.cfg.GPUMemoryMaxContainers)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
