/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// gpuIndexToAddress builds an amd-smi GPU index -> BDF map from the inventory.
func gpuIndexToAddress(inv *Inventory) map[int]string {
	out := map[int]string{}
	if inv == nil {
		return out
	}
	for _, d := range inv.Devices {
		if d.DeviceType != deviceTypeGPU {
			continue
		}
		idxStr, ok := d.Attributes["index"]
		if !ok {
			continue
		}
		if idx, err := strconv.Atoi(idxStr); err == nil {
			out[idx] = d.Address
		}
	}
	return out
}

// collectContainers snapshots the node's Docker containers and, for GPU
// containers, the physical device addresses their processes occupy. The node
// reports facts only; telemetry-gateway correlates container -> job -> workload.
func collectContainers(ctx context.Context, docker *dockerClient, executor *CommandExecutor, inv *Inventory, nodeName string) []model.Container {
	containers, err := docker.ListContainers(ctx)
	if err != nil {
		slog.Error("failed to list docker containers", "error", err)
		return nil
	}

	occByContainer := gpuOccupancyByContainer(executor, gpuIndexToAddress(inv))

	out := make([]model.Container, 0, len(containers))
	for _, c := range containers {
		mc := model.Container{
			NodeName:    nodeName,
			ContainerID: c.ID,
			Name:        c.Name,
			Image:       c.Image,
			State:       c.State,
			PID:         c.PID,
			GPU:         c.GPU,
			InspectJSON: c.InspectJSON,
		}
		if occ := occByContainer[c.ID]; occ != nil {
			mc.Addresses = sortedAddresses(occ.Addresses)
			mc.JobID = occ.JobID
		}
		// Fall back to the main pid's cgroup for the spur job id when no
		// GPU-process cgroup carried it.
		if mc.JobID == "" && c.PID > 0 {
			mc.JobID = jobIDOfPID(c.PID)
		}
		out = append(out, mc)
	}

	slog.Debug("container snapshot complete", "containers", len(out))
	return out
}
