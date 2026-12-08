/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

const (
	deviceTypeGPU  = "gpu"
	deviceTypeRDMA = "rdma"
)

// devMatch is the device identity a container device path resolves to.
type devMatch struct {
	Address    string
	DeviceType string
}

// Inventory is an immutable snapshot of the node's physical devices plus the
// index used to resolve a container's runtime-spec device path to a stable
// device address.
type Inventory struct {
	Devices []model.Device
	// pathIndex maps a host device path (e.g. /dev/dri/card1,
	// /dev/infiniband/uverbs3) to the device it belongs to.
	pathIndex map[string]devMatch
}

// Match resolves a container device path to a device address + type.
func (inv *Inventory) Match(devPath string) (devMatch, bool) {
	m, ok := inv.pathIndex[devPath]
	return m, ok
}

// collectInventory builds a fresh device inventory from amd-smi static,
// /dev/dri/by-path and `rdma dev show`. GPU failures and RDMA failures are
// independent: a node may have only one device class.
func collectInventory(executor *CommandExecutor, nodeName, driByPath string) *Inventory {
	inv := &Inventory{pathIndex: map[string]devMatch{}}

	collectGPUInventory(inv, executor, nodeName, driByPath)
	collectRDMAInventory(inv, executor, nodeName)

	return inv
}

func collectGPUInventory(inv *Inventory, executor *CommandExecutor, nodeName, driByPath string) {
	gpus, err := GetGPUStaticInfo(executor)
	if err != nil {
		slog.Debug("amd-smi static unavailable, skipping GPU inventory", "error", err)
		return
	}
	driMap := loadDriDevices(driByPath)

	for _, g := range gpus {
		bdf := g.Bus.BDF
		if bdf == "" {
			slog.Warn("GPU has no BDF, skipping", "gpu", g.GPU)
			continue
		}
		attrs := map[string]string{
			"index": fmt.Sprintf("%d", g.GPU),
		}
		if mb := g.VRAM.Size.MegaBytes(); mb > 0 {
			attrs["vram_mb"] = fmt.Sprintf("%d", mb)
		}

		inv.Devices = append(inv.Devices, model.Device{
			NodeName:   nodeName,
			DeviceType: deviceTypeGPU,
			Address:    bdf,
			Serial:     g.Asic.AsicSerial,
			UUID:       g.Asic.DeviceID,
			Model:      g.Asic.MarketName,
			Vendor:     g.Asic.VendorName,
			NUMANode:   g.NUMA.Node,
			Attributes: attrs,
		})

		// Index both the card and render nodes so either path in a
		// container's runtime spec resolves to this GPU.
		if dri, ok := driMap[bdf]; ok {
			if dri.Card != "" {
				inv.pathIndex[dri.Card] = devMatch{Address: bdf, DeviceType: deviceTypeGPU}
			}
			if dri.Render != "" {
				inv.pathIndex[dri.Render] = devMatch{Address: bdf, DeviceType: deviceTypeGPU}
			}
		} else {
			slog.Warn("no /dev/dri entry for GPU BDF; pod binding will miss it", "bdf", bdf)
		}
	}
}

func collectRDMAInventory(inv *Inventory, executor *CommandExecutor, nodeName string) {
	rdmas, err := GetRDMADevices(executor)
	if err != nil {
		slog.Debug("rdma dev show unavailable, skipping RDMA inventory", "error", err)
		return
	}

	addrByIfname := make(map[string]string, len(rdmas))
	for _, r := range rdmas {
		addr := rdmaDeviceAddress(r.IfName)
		addrByIfname[r.IfName] = addr
		if addr == "" {
			slog.Warn("no PCIe address for RDMA device", "ifname", r.IfName)
			continue
		}
		inv.Devices = append(inv.Devices, model.Device{
			NodeName:   nodeName,
			DeviceType: deviceTypeRDMA,
			Address:    addr,
			Serial:     r.IfName,
			UUID:       r.NodeGUID,
			Model:      r.NodeType,
			Attributes: map[string]string{
				"ifname":         r.IfName,
				"node_guid":      r.NodeGUID,
				"sys_image_guid": r.SysImageGUID,
				"fw":             r.FW,
			},
		})
	}

	// Map /dev/infiniband/uverbs<N> -> RDMA device address via sysfs.
	for idx, ifname := range uverbsToIfname() {
		addr, ok := addrByIfname[ifname]
		if !ok || addr == "" {
			continue
		}
		inv.pathIndex["/dev/infiniband/uverbs"+idx] = devMatch{Address: addr, DeviceType: deviceTypeRDMA}
	}
}

// nodeNameFromEnv resolves the node name from NODE_NAME or the hostname.
func nodeNameFromEnv() string {
	if name := os.Getenv("NODE_NAME"); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil {
		return host
	}
	return "unknown"
}
