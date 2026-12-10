/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package gpumem reads the GPU memory of each KFD process, attributes the processes to containers and exports the
// sums per container and GPU, with the processes holding the most, as Prometheus metrics.
package gpumem

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultKFDRoot is where the amdgpu driver publishes KFD's topology and per-process files.
const DefaultKFDRoot = "/sys/class/kfd/kfd"

// Process is the GPU memory of one KFD process, in bytes per GPU PCIe address.
type Process struct {
	// PID is the process id in the host's PID namespace: KFD names its proc entries after it.
	PID  int64
	VRAM map[string]uint64
}

// ReadTopology maps each KFD gpu_id to the PCIe address of its GPU. A GPU split into partitions has one KFD node, and
// one gpu_id, per partition, all at the same address. CPU nodes have gpu_id 0 and are left out.
func ReadTopology(kfdRoot string) (map[string]string, error) {
	nodesDir := filepath.Join(kfdRoot, "topology", "nodes")
	nodes, err := os.ReadDir(nodesDir)
	if err != nil {
		return nil, fmt.Errorf("read KFD topology: %w", err)
	}
	out := map[string]string{}
	for _, n := range nodes {
		raw, err := os.ReadFile(filepath.Join(nodesDir, n.Name(), "gpu_id"))
		if err != nil {
			continue
		}
		gpuID := strings.TrimSpace(string(raw))
		if gpuID == "" || gpuID == "0" {
			continue
		}
		addr, err := nodeAddress(filepath.Join(nodesDir, n.Name(), "properties"))
		if err != nil {
			continue
		}
		out[gpuID] = addr
	}
	return out, nil
}

// nodeAddress formats a KFD node's PCIe address from its properties: location_id is the bus number and devfn
// (bus<<8 | device<<3 | function), domain the PCI domain, absent on kernels that predate multi-domain support.
func nodeAddress(propertiesPath string) (string, error) {
	f, err := os.Open(propertiesPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var location, domain uint64
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "location_id":
			location, found = v, true
		case "domain":
			domain = v
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if !found || location == 0 {
		return "", fmt.Errorf("%s has no location_id", propertiesPath)
	}
	return fmt.Sprintf("%04x:%02x:%02x.%x", domain, (location>>8)&0xff, (location>>3)&0x1f, location&0x7), nil
}

// ReadProcesses reads the GPU memory of every process KFD knows. Values are summed per PCIe address, so the
// partitions of one GPU add up. A process that exits while it is read, a gpu_id missing from the topology and an
// unreadable value are skipped; only an unreadable proc directory, KFD not being there, is an error.
func ReadProcesses(kfdRoot string, topology map[string]string) ([]Process, error) {
	procDir := filepath.Join(kfdRoot, "proc")
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, fmt.Errorf("read KFD processes: %w", err)
	}
	var out []Process
	for _, e := range entries {
		pid, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil || pid <= 0 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(procDir, e.Name()))
		if err != nil {
			continue
		}
		p := Process{PID: pid, VRAM: map[string]uint64{}}
		for _, f := range files {
			gpuID, ok := strings.CutPrefix(f.Name(), "vram_")
			if !ok {
				continue
			}
			addr, ok := topology[gpuID]
			if !ok {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(procDir, e.Name(), f.Name()))
			if err != nil {
				continue
			}
			v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
			if err != nil {
				continue
			}
			p.VRAM[addr] += v
		}
		if len(p.VRAM) > 0 {
			out = append(out, p)
		}
	}
	return out, nil
}
