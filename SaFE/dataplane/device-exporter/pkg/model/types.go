/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Device is a generic physical device fact, anchored on a stable address
// (PCIe BDF for gpu/rdma). It mirrors the `device` table.
type Device struct {
	NodeName   string            `json:"node_name"`
	DeviceType string            `json:"device_type"` // "gpu" | "rdma"
	Address    string            `json:"address"`     // PCIe BDF
	Serial     string            `json:"serial,omitempty"`
	UUID       string            `json:"uuid,omitempty"`
	Model      string            `json:"model,omitempty"`
	Vendor     string            `json:"vendor,omitempty"`
	NUMANode   int               `json:"numa_node"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// PodDevice is the persistent pod -> physical device binding, anchored on the
// device address. device_id is resolved downstream by telemetry-gateway from
// (node_name, device_type, address). It mirrors the `workload_instance_device` table.
type PodDevice struct {
	PodUID       string `json:"pod_uid"`
	PodName      string `json:"pod_name,omitempty"`
	PodNamespace string `json:"pod_namespace,omitempty"`
	ContainerID  string `json:"container_id"`
	NodeName     string `json:"node_name"`
	DeviceType   string `json:"device_type"`
	Address      string `json:"address"`
}

// Container is a Docker container fact observed on a Slurm/Spur node, plus the
// physical GPU addresses (PCIe BDF) its processes currently occupy. The node
// reports facts only; telemetry-gateway does container -> job -> workload
// correlation. It mirrors the `container` table.
type Container struct {
	NodeName    string   `json:"node_name"`
	ContainerID string   `json:"container_id"`
	Name        string   `json:"name"`
	Image       string   `json:"image"`
	State       string   `json:"state"`
	PID         int64    `json:"pid"`
	JobID       string   `json:"job_id,omitempty"`
	GPU         bool     `json:"gpu"`
	Addresses   []string `json:"addresses,omitempty"`
	// InspectJSON is the full, unparsed `docker inspect` response for this
	// container, so consumers can evaluate any field (mounts, env, attach mode,
	// autoremove, timestamps) remotely without node-side schema churn.
	InspectJSON string `json:"inspect_json,omitempty"`
}

// SpurJob carries the on-disk spur launch scripts for a job present on this
// node (/var/spool/spur/job<ID>/). The node reports facts only; consumers
// correlate job -> container and decide residual-container cleanup. It mirrors
// the `spur_job` table. Reported by the optional spur plugin.
type SpurJob struct {
	NodeName   string `json:"node_name"`
	JobID      string `json:"job_id"`
	SpurJobSh  string `json:"spur_job_sh,omitempty"`
	SpurNsSh   string `json:"spur_ns_sh,omitempty"`
	SpoolMtime int64  `json:"spool_mtime,omitempty"`
}

// Mount is one data-bearing filesystem mounted on this node. It mirrors the
// `storage_mount` table, plus the identity the gateway uses to collapse the
// same shared export seen from many nodes into a single `storage_volume` row.
//
// The capacity fields are only meaningful when Responsive is true: statfs
// blocks in the kernel against a hung mount, so an unresponsive probe reports
// itself as such rather than sending a zero that reads like an empty disk.
type Mount struct {
	NodeName    string `json:"node_name"`
	MountPoint  string `json:"mount_point"`
	Identity    string `json:"identity"`
	Kind        string `json:"kind"`
	FSType      string `json:"fs_type,omitempty"`
	Source      string `json:"source,omitempty"`
	Options     string `json:"options,omitempty"`
	ReadOnly    bool   `json:"read_only,omitempty"`
	Responsive  bool   `json:"responsive"`
	TotalBytes  int64  `json:"total_bytes,omitempty"`
	UsedBytes   int64  `json:"used_bytes,omitempty"`
	AvailBytes  int64  `json:"avail_bytes,omitempty"`
	InodesTotal int64  `json:"inodes_total,omitempty"`
	InodesUsed  int64  `json:"inodes_used,omitempty"`
}

// DriDevice describes a /dev/dri entry resolved from /dev/dri/by-path.
type DriDevice struct {
	PCIAddr string `json:"pci_addr"`
	Card    string `json:"card"`
	CardID  int    `json:"card_id"`
	Render  string `json:"render"`
}

// GPUInfo is the subset of `amd-smi static --json` needed to build a Device.
type GPUInfo struct {
	GPU  int      `json:"gpu"`
	Asic AsicInfo `json:"asic"`
	Bus  BusInfo  `json:"bus"`
	NUMA NUMAInfo `json:"numa"`
	VRAM VRAMInfo `json:"vram"`
}

type AsicInfo struct {
	MarketName string `json:"market_name"`
	VendorID   string `json:"vendor_id"`
	VendorName string `json:"vendor_name"`
	DeviceID   string `json:"device_id"`
	AsicSerial string `json:"asic_serial"`
}

type BusInfo struct {
	BDF string `json:"bdf"`
}

type NUMAInfo struct {
	Node int `json:"node"`
}

type VRAMInfo struct {
	Type string        `json:"type"`
	Size ValueWithUnit `json:"size"`
}

// RDMADevice mirrors a `rdma dev show -j` entry.
type RDMADevice struct {
	IfIndex      int    `json:"ifindex"`
	IfName       string `json:"ifname"`
	NodeType     string `json:"node_type"`
	FW           string `json:"fw"`
	NodeGUID     string `json:"node_guid"`
	SysImageGUID string `json:"sys_image_guid"`
}

// ValueWithUnit parses amd-smi numeric values that may be "N/A".
type ValueWithUnit struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

func (v *ValueWithUnit) UnmarshalJSON(data []byte) error {
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		if str == "N/A" {
			*v = ValueWithUnit{}
			return nil
		}
	}
	type alias ValueWithUnit
	var tmp alias
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	*v = ValueWithUnit(tmp)
	return nil
}

// MegaBytes converts the value to MiB based on its unit ("0" when unknown).
func (v ValueWithUnit) MegaBytes() int64 {
	unit := strings.ToUpper(strings.TrimSpace(v.Unit))
	mul := float64(0)
	switch unit {
	case "B":
		mul = 1.0 / (1 << 20)
	case "KB":
		mul = 1.0 / (1 << 10)
	case "MB":
		mul = 1
	case "GB":
		mul = 1 << 10
	case "TB":
		mul = 1 << 20
	default:
		return 0
	}
	return int64(v.Value * mul)
}

// ExtractJSON extracts the JSON array from raw command output: the first array that
// decodes, starting at a line that begins with '['. Tools print log lines such as
// `[WARNING] ...` before the JSON, and their brackets are not where it starts.
func ExtractJSON(raw string) string {
	for off := 0; off < len(raw); {
		line := raw[off:]
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		if trimmed := strings.TrimLeft(line, " \t\r"); strings.HasPrefix(trimmed, "[") {
			var v json.RawMessage
			if json.NewDecoder(strings.NewReader(raw[off+len(line)-len(trimmed):])).Decode(&v) == nil && len(v) > 0 && v[0] == '[' {
				return string(v)
			}
		}
		off += len(line)
	}
	return ""
}

// ParseUverbsIndex extracts N from a "/dev/infiniband/uverbsN" device path.
// Returns ("", false) when the path is not a uverbs character device.
func ParseUverbsIndex(path string) (string, bool) {
	const marker = "uverbs"
	idx := strings.LastIndex(path, marker)
	if idx < 0 {
		return "", false
	}
	num := path[idx+len(marker):]
	if num == "" {
		return "", false
	}
	if _, err := strconv.Atoi(num); err != nil {
		return "", false
	}
	return num, true
}

func (d Device) String() string {
	return fmt.Sprintf("%s/%s@%s", d.NodeName, d.DeviceType, d.Address)
}
