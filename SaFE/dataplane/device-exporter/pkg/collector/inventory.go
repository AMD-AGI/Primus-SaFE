/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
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
	// failed holds the device types whose collection failed this time.
	failed map[string]bool
	// missing holds the failed types the node has hardware of, with no previous devices to stand in for them:
	// the inventory then lacks devices the node has.
	missing map[string]bool
}

// complete reports whether the inventory holds every device the node has, as far as can be told. An incomplete
// one is not published, and neither are the bindings or containers resolved against it: the gateway would end
// every binding to the devices it lacks.
func (inv *Inventory) complete() bool { return len(inv.missing) == 0 }

// Match resolves a container device path to a device address + type.
func (inv *Inventory) Match(devPath string) (devMatch, bool) {
	m, ok := inv.pathIndex[devPath]
	return m, ok
}

// collectInventory builds a fresh device inventory from amd-smi static,
// /dev/dri/by-path and `rdma dev show`. GPU failures and RDMA failures are
// independent: a node may have only one device class.
func collectInventory(ctx context.Context, executor *CommandExecutor, nodeName, driByPath string) *Inventory {
	inv := &Inventory{pathIndex: map[string]devMatch{}, failed: map[string]bool{}, missing: map[string]bool{}}

	// A node without the hardware fails the tool too, and has nothing missing.
	if err := collectGPUInventory(ctx, inv, executor, nodeName, driByPath); err != nil {
		slog.Debug("amd-smi static unavailable, skipping GPU inventory", "error", err)
		inv.failed[deviceTypeGPU] = true
		if len(loadDriDevices(driByPath)) > 0 {
			inv.missing[deviceTypeGPU] = true
		}
	}
	if err := collectRDMAInventory(ctx, inv, executor, nodeName); err != nil {
		slog.Debug("rdma dev show unavailable, skipping RDMA inventory", "error", err)
		inv.failed[deviceTypeRDMA] = true
		if entries, _ := os.ReadDir(sysfsInfinibandPath); len(entries) > 0 {
			inv.missing[deviceTypeRDMA] = true
		}
	}

	return inv
}

// keepFailedFrom takes the devices of the types that failed this time from the previous inventory. The gateway
// takes every report as the full set, so a single failed amd-smi run would otherwise drop the node's GPUs, and every
// binding to them, until the next inventory.
func (inv *Inventory) keepFailedFrom(prev *Inventory) {
	if prev == nil {
		return
	}
	for t := range inv.failed {
		kept := 0
		for _, d := range prev.Devices {
			if d.DeviceType == t {
				inv.Devices = append(inv.Devices, d)
				kept++
			}
		}
		for path, m := range prev.pathIndex {
			if m.DeviceType == t {
				inv.pathIndex[path] = m
			}
		}
		if kept > 0 {
			slog.Warn("device collection failed, keeping the previous devices", "type", t, "devices", kept)
			delete(inv.missing, t)
		}
	}
}

func collectGPUInventory(ctx context.Context, inv *Inventory, executor *CommandExecutor, nodeName, driByPath string) error {
	gpus, err := GetGPUStaticInfo(ctx, executor)
	if err != nil {
		return err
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
	return nil
}

func collectRDMAInventory(ctx context.Context, inv *Inventory, executor *CommandExecutor, nodeName string) error {
	rdmas, err := GetRDMADevices(ctx, executor)
	if err != nil {
		return err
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
	return nil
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
