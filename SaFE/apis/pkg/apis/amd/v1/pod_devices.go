/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"encoding/json"
	"fmt"
	"sort"
)

// PodDevicesAnnotation lists the GPUs and NICs a Pod uses, as a JSON array of PodDevice.
// device-exporter writes it on K8s nodes. VK nodes do not carry it: their Pods are attributed through Autopilot's
// binding metrics, autopilot_gpu_pod_binding and autopilot_nic_pod_binding.
const PodDevicesAnnotation = "primus-safe.amd.com/devices"

type PodDeviceType string

const (
	PodDeviceGPU  PodDeviceType = "gpu"
	PodDeviceRDMA PodDeviceType = "rdma"
)

// PodDevice is one device a Pod uses, an entry of PodDevicesAnnotation.
// Address together with the node name identifies the device.
type PodDevice struct {
	Type PodDeviceType `json:"type"`
	// Address is the PCIe BDF of the device, e.g. 0000:c1:00.0.
	Address string `json:"address"`
	// Index is the GPU index on the node. GPU only.
	Index *int `json:"index,omitempty"`
	// UUID of the GPU. GPU only.
	UUID string `json:"uuid,omitempty"`
	// Device is the RDMA device name, e.g. bnxt_re0. RDMA only.
	Device string `json:"device,omitempty"`
}

// ParsePodDevices reads PodDevicesAnnotation from a Pod's annotations. It returns nil when the annotation is absent.
func ParsePodDevices(annotations map[string]string) ([]PodDevice, error) {
	raw, ok := annotations[PodDevicesAnnotation]
	if !ok || raw == "" {
		return nil, nil
	}
	var devices []PodDevice
	if err := json.Unmarshal([]byte(raw), &devices); err != nil {
		return nil, fmt.Errorf("parse %s: %w", PodDevicesAnnotation, err)
	}
	for i, d := range devices {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("parse %s: device %d: %w", PodDevicesAnnotation, i, err)
		}
	}
	return devices, nil
}

// FormatPodDevices renders devices as the value of PodDevicesAnnotation.
// Devices are sorted by type and address, so the same set always gives the same value
// and writers can skip the update when nothing changed.
func FormatPodDevices(devices []PodDevice) (string, error) {
	for i, d := range devices {
		if err := d.validate(); err != nil {
			return "", fmt.Errorf("device %d: %w", i, err)
		}
	}
	sorted := append([]PodDevice(nil), devices...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Type != sorted[j].Type {
			return sorted[i].Type < sorted[j].Type
		}
		return sorted[i].Address < sorted[j].Address
	})
	if sorted == nil {
		sorted = []PodDevice{}
	}
	b, err := json.Marshal(sorted)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (d PodDevice) validate() error {
	switch d.Type {
	case PodDeviceGPU, PodDeviceRDMA:
	default:
		return fmt.Errorf("unknown type %q", d.Type)
	}
	if d.Address == "" {
		return fmt.Errorf("%s device without an address", d.Type)
	}
	return nil
}
