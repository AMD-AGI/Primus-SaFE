/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// containerInfo is the JSON shape of the CRI verbose status "info" blob; we only
// need the OCI runtime spec to read the injected device paths.
type containerInfo struct {
	RuntimeSpec *runtimespec.Spec `json:"runtimeSpec"`
}

// collectPodDevices snapshots every container's injected devices and resolves
// them to stable device addresses via the inventory. The result is deduplicated
// per (pod_uid, address): a pod that mounts the same device into multiple
// containers yields a single binding (first container wins).
// A failed list is an error, not an empty node: the gateway takes the bindings as the full set.
func collectPodDevices(ctx context.Context, cri *CRIClient, inv *Inventory, nodeName string) ([]model.PodDevice, error) {
	containers, err := cri.ListContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	seen := map[string]struct{}{} // pod_uid + "|" + address
	var bindings []model.PodDevice

	for _, ctr := range containers {
		status, err := cri.ContainerStatus(ctx, ctr.GetId())
		if grpcstatus.Code(err) == codes.NotFound {
			// Removed between the list and the status.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("status of container %s: %w", ctr.GetId(), err)
		}
		st := status.GetStatus()
		if st == nil {
			continue
		}
		labels := st.GetLabels()
		podUID := labels[criLabelPodUID]
		if podUID == "" {
			continue
		}

		infoStr, ok := status.GetInfo()["info"]
		if !ok {
			continue
		}
		var info containerInfo
		if err := json.Unmarshal([]byte(infoStr), &info); err != nil {
			slog.Debug("failed to parse container info", "container", ctr.GetId(), "error", err)
			continue
		}
		if info.RuntimeSpec == nil || info.RuntimeSpec.Linux == nil {
			continue
		}

		for _, dev := range info.RuntimeSpec.Linux.Devices {
			m, ok := inv.Match(dev.Path)
			if !ok {
				continue
			}
			key := podUID + "|" + m.Address
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			bindings = append(bindings, model.PodDevice{
				PodUID:       podUID,
				PodName:      labels[criLabelPodName],
				PodNamespace: labels[criLabelPodNamespace],
				ContainerID:  ctr.GetId(),
				NodeName:     nodeName,
				DeviceType:   m.DeviceType,
				Address:      m.Address,
			})
		}
	}

	slog.Debug("pod device snapshot complete", "bindings", len(bindings))
	return bindings, nil
}
