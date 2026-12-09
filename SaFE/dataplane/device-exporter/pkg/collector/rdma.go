/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// Variables so tests can point them at a fake sysfs.
var (
	sysfsInfinibandPath      = "/sys/class/infiniband"
	sysfsInfinibandVerbsPath = "/sys/class/infiniband_verbs"
)

// GetRDMADevices lists RDMA devices via `rdma dev show -j`.
func GetRDMADevices(ctx context.Context, executor *CommandExecutor) ([]model.RDMADevice, error) {
	output, err := executor.Execute(ctx, "rdma", "dev", "show", "-j")
	if err != nil {
		return nil, fmt.Errorf("failed to run rdma dev show: %w", err)
	}
	var devices []model.RDMADevice
	if err := json.Unmarshal(output, &devices); err != nil {
		return nil, fmt.Errorf("failed to parse rdma dev show output: %w", err)
	}
	return devices, nil
}

// rdmaDeviceAddress resolves an RDMA device's PCIe BDF via the sysfs `device`
// symlink: /sys/class/infiniband/<ifname>/device -> .../0000:c1:00.0.
func rdmaDeviceAddress(ifname string) string {
	link, err := os.Readlink(filepath.Join(sysfsInfinibandPath, ifname, "device"))
	if err != nil {
		return ""
	}
	return filepath.Base(link)
}

// uverbsToIfname maps the uverbs index ("3" for /dev/infiniband/uverbs3) to the
// owning RDMA device name, read from /sys/class/infiniband_verbs/uverbs<N>/ibdev.
func uverbsToIfname() map[string]string {
	result := map[string]string{}
	entries, err := os.ReadDir(sysfsInfinibandVerbsPath)
	if err != nil {
		return result
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, "uverbs") {
			continue
		}
		idx := strings.TrimPrefix(name, "uverbs")
		data, err := os.ReadFile(filepath.Join(sysfsInfinibandVerbsPath, name, "ibdev"))
		if err != nil {
			continue
		}
		result[idx] = strings.TrimSpace(string(data))
	}
	return result
}
