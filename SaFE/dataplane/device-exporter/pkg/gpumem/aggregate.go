/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpumem

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

const (
	// TopProcesses is how many processes are exported for each container and GPU.
	TopProcesses = 3
	// DefaultMaxContainers bounds the container and GPU pairs exported per node.
	DefaultMaxContainers = 256
)

// Container is the Kubernetes identity of a container.
type Container struct {
	PodUID    string
	Namespace string
	Pod       string
	Name      string
}

// ProcessUsage is one process among those holding the most GPU memory in a container on a GPU.
type ProcessUsage struct {
	ContainerPID int64
	Binary       string
	Bytes        uint64
}

// ContainerUsage is the GPU memory of a container on one GPU, with its processes holding the most, largest first.
type ContainerUsage struct {
	Address   string
	Container Container
	Bytes     uint64
	Top       []ProcessUsage
}

// Snapshot is one collection, ready to be exported.
type Snapshot struct {
	Containers []ContainerUsage
	// Unattributed is the GPU memory per address held by processes outside any running container the runtime lists.
	Unattributed map[string]uint64
	// Dropped counts the container and GPU pairs left out because the node had more than the limit.
	Dropped int
}

// Sample is a KFD process joined with what /proc says about it.
type Sample struct {
	Process
	Info ProcInfo
}

// errNoHostProcesses is returned when KFD lists processes and none of them is in procRoot: it is then not the
// host's /proc, and every process would be skipped as exited.
var errNoHostProcesses = errors.New("none of the KFD processes is in the proc root; it must be the host's /proc")

// Collect reads KFD and /proc, then lists the containers, and aggregates. Containers are listed last, so a process
// read earlier is never older than the list it is looked up in.
func Collect(kfdRoot, procRoot string, listContainers func() (map[string]Container, error), maxContainers int) (Snapshot, error) {
	topology, err := ReadTopology(kfdRoot)
	if err != nil {
		return Snapshot{}, err
	}
	procs, err := ReadProcesses(kfdRoot, topology)
	if err != nil {
		return Snapshot{}, err
	}
	samples := make([]Sample, 0, len(procs))
	for _, p := range procs {
		info, err := ReadProcInfo(procRoot, p.PID)
		if err != nil {
			// Exited after KFD listed it: its memory is freed.
			continue
		}
		samples = append(samples, Sample{Process: p, Info: info})
	}
	if len(procs) > 0 && len(samples) == 0 {
		return Snapshot{}, errNoHostProcesses
	}
	containers, err := listContainers()
	if err != nil {
		return Snapshot{}, fmt.Errorf("list containers: %w", err)
	}
	return Aggregate(samples, containers, maxContainers), nil
}

// usageKey is the label set of a container series. It has no container id: a restarted container whose old process
// still holds memory shares the new one's labels, and the two are summed rather than exported twice.
type usageKey struct {
	address string
	podUID  string
	name    string
}

type processKey struct {
	containerPID int64
	binary       string
}

// Aggregate sums the samples per container and GPU and keeps the TopProcesses processes of each. Processes holding
// no memory on a GPU count the container as using that GPU but are not among its top processes. When there are more
// than maxContainers pairs (maxContainers > 0), those holding the most are kept.
func Aggregate(samples []Sample, containers map[string]Container, maxContainers int) Snapshot {
	type acc struct {
		usage ContainerUsage
		procs map[processKey]uint64
	}
	byKey := map[usageKey]*acc{}
	snap := Snapshot{Unattributed: map[string]uint64{}}
	for _, s := range samples {
		ctr, ok := s.Info.containerIn(containers)
		for addr, bytes := range s.VRAM {
			if !ok {
				snap.Unattributed[addr] += bytes
				continue
			}
			k := usageKey{address: addr, podUID: ctr.PodUID, name: ctr.Name}
			a := byKey[k]
			if a == nil {
				a = &acc{usage: ContainerUsage{Address: addr, Container: ctr}, procs: map[processKey]uint64{}}
				byKey[k] = a
			}
			a.usage.Bytes += bytes
			if bytes > 0 {
				// Two processes share a key only across PID namespaces (a restarted container, a nested namespace).
				a.procs[processKey{containerPID: s.Info.ContainerPID, binary: s.Info.Binary}] += bytes
			}
		}
	}

	for _, a := range byKey {
		top := make([]ProcessUsage, 0, len(a.procs))
		for k, b := range a.procs {
			top = append(top, ProcessUsage{ContainerPID: k.containerPID, Binary: k.binary, Bytes: b})
		}
		slices.SortFunc(top, func(x, y ProcessUsage) int {
			return cmp.Or(cmp.Compare(y.Bytes, x.Bytes), cmp.Compare(x.ContainerPID, y.ContainerPID), cmp.Compare(x.Binary, y.Binary))
		})
		if len(top) > TopProcesses {
			top = top[:TopProcesses]
		}
		a.usage.Top = top
		snap.Containers = append(snap.Containers, a.usage)
	}
	slices.SortFunc(snap.Containers, func(x, y ContainerUsage) int {
		return cmp.Or(cmp.Compare(y.Bytes, x.Bytes), cmp.Compare(x.Address, y.Address),
			cmp.Compare(x.Container.PodUID, y.Container.PodUID), cmp.Compare(x.Container.Name, y.Container.Name))
	})
	if maxContainers > 0 && len(snap.Containers) > maxContainers {
		snap.Dropped = len(snap.Containers) - maxContainers
		snap.Containers = snap.Containers[:maxContainers]
	}
	return snap
}
