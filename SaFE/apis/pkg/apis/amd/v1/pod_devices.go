/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
)

// PodDevicesAnnotation lists the GPUs and NICs a Pod uses, as a JSON array of PodDevice.
// It is meant for K8s nodes, written by the binding source there; device-exporter does not write it yet and reports
// the bindings to telemetry-gateway instead (B.16 decides the writer and may change the format). VK nodes do not
// carry it: their Pods are attributed through Autopilot's binding metrics, autopilot_gpu_pod_binding and
// autopilot_nic_pod_binding.
//
// Readers skip entries of a type they do not know, so a type can be added without breaking older readers.
const PodDevicesAnnotation = "primus-safe.amd.com/devices"

type PodDeviceType string

const (
	PodDeviceGPU  PodDeviceType = "gpu"
	PodDeviceRDMA PodDeviceType = "rdma"
)

// pciAddress is a PCIe BDF as sysfs writes it: domain:bus:device.function, lowercase hex. The domain has at
// least 4 digits and can have more, e.g. behind Intel VMD.
var pciAddress = regexp.MustCompile(`^[0-9a-f]{4,}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// PodDevice is one device a Pod uses, an entry of PodDevicesAnnotation.
// Address together with the node name identifies the device.
type PodDevice struct {
	Type PodDeviceType `json:"type"`
	// Address is the PCIe BDF of the device in lowercase, e.g. 0000:c1:00.0.
	Address string `json:"address"`
	// Index is the GPU index on the node. GPU only.
	Index *int `json:"index,omitempty"`
	// UUID of the GPU. GPU only.
	UUID string `json:"uuid,omitempty"`
	// Device is the RDMA device name, e.g. bnxt_re0. RDMA only.
	Device string `json:"device,omitempty"`
}

// ParsePodDevices reads PodDevicesAnnotation from a Pod's annotations. It returns nil when the annotation is absent.
// Entries of an unknown type are skipped; an invalid entry of a known type fails the whole value.
func ParsePodDevices(annotations map[string]string) ([]PodDevice, error) {
	raw, ok := annotations[PodDevicesAnnotation]
	if !ok || raw == "" {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("parse %s: %w", PodDevicesAnnotation, err)
	}
	devices := make([]PodDevice, 0, len(entries))
	for i, entry := range entries {
		// Only the type is read first: an unknown type may give its other fields JSON types PodDevice cannot hold.
		var head struct {
			Type PodDeviceType `json:"type"`
		}
		if err := json.Unmarshal(entry, &head); err != nil {
			return nil, fmt.Errorf("parse %s: device %d: %w", PodDevicesAnnotation, i, err)
		}
		if !head.Type.known() {
			continue
		}
		var d PodDevice
		if err := json.Unmarshal(entry, &d); err != nil {
			return nil, fmt.Errorf("parse %s: device %d: %w", PodDevicesAnnotation, i, err)
		}
		devices = append(devices, d)
	}
	if err := validatePodDevices(devices); err != nil {
		return nil, fmt.Errorf("parse %s: %w", PodDevicesAnnotation, err)
	}
	return devices, nil
}

// FormatPodDevices renders devices as the value of PodDevicesAnnotation.
// Devices are sorted by type and address, so the same set always gives the same value
// and writers can skip the update when nothing changed. Unlike ParsePodDevices, it rejects unknown types.
func FormatPodDevices(devices []PodDevice) (string, error) {
	for i, d := range devices {
		if !d.Type.known() {
			return "", fmt.Errorf("device %d: unknown type %q", i, d.Type)
		}
	}
	if err := validatePodDevices(devices); err != nil {
		return "", err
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

func (t PodDeviceType) known() bool {
	return t == PodDeviceGPU || t == PodDeviceRDMA
}

// validatePodDevices checks devices of known types, each on its own and that no device appears twice.
func validatePodDevices(devices []PodDevice) error {
	seen := make(map[PodDevice]bool, len(devices))
	for i, d := range devices {
		if err := d.validate(); err != nil {
			return fmt.Errorf("device %d: %w", i, err)
		}
		key := PodDevice{Type: d.Type, Address: d.Address}
		if seen[key] {
			return fmt.Errorf("device %d: %s %s appears twice", i, d.Type, d.Address)
		}
		seen[key] = true
	}
	return nil
}

func (d PodDevice) validate() error {
	if !pciAddress.MatchString(d.Address) {
		return fmt.Errorf("%s device address %q is not a lowercase PCIe BDF such as 0000:c1:00.0", d.Type, d.Address)
	}
	switch d.Type {
	case PodDeviceGPU:
		if d.Index != nil && *d.Index < 0 {
			return fmt.Errorf("gpu %s has a negative index", d.Address)
		}
		if d.Device != "" {
			return fmt.Errorf("gpu %s has an RDMA device name", d.Address)
		}
	case PodDeviceRDMA:
		if d.Index != nil || d.UUID != "" {
			return fmt.Errorf("rdma %s has a GPU index or UUID", d.Address)
		}
	}
	return nil
}
