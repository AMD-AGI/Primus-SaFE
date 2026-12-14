/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpuutilization

import (
	"fmt"
	"sort"
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

// Snapshot is a fresh cluster's objects at one moment. The objects belong to the informer's cache
// and are not to be changed.
type Snapshot struct {
	byName map[string]*v1.GPUUtilization
	// newest is the newest observedAt of the cluster's objects.
	newest time.Time
}

func newSnapshot(objects []*v1.GPUUtilization, newest time.Time) *Snapshot {
	s := &Snapshot{byName: make(map[string]*v1.GPUUtilization, len(objects)), newest: newest}
	for _, o := range objects {
		s.byName[o.Name] = o
	}
	return s
}

// current reports whether an object lags the cluster's newest by at most StaleAfter: a workload
// that ended, or a node that left, keeps its last object for a while. Both times are the data
// plane's, unless its clock runs ahead of the management plane's: newest is then the management
// plane's now, and an object stays current for StaleAfter plus the data plane's lead.
func (s *Snapshot) current(o *v1.GPUUtilization) bool {
	return o != nil && s.newest.Sub(o.Status.ObservedAt.Time) <= StaleAfter
}

// Windows answers as robustclient's GetWorkloadGPUWindow did: the window of each workload by its
// SaFE uid, read at step, in the order of uids. A workload without a current object holding the
// window has no entry, as one without samples had none. When no object of the cluster holds the
// window, which dataplane-api computes from the round after it is asked for, the answer is
// ErrWindowPending.
func (s *Snapshot) Windows(uids []string, window, step string) ([]robustclient.WorkloadGPUWindow, error) {
	w, err := time.ParseDuration(window)
	if err != nil || w <= 0 {
		return nil, fmt.Errorf("window %q is not a duration", window)
	}
	st, err := time.ParseDuration(step)
	if err != nil || st <= 0 {
		return nil, fmt.Errorf("step %q is not a duration", step)
	}
	held := false
	for _, o := range s.byName {
		if o.IsWorkload() && s.current(o) && o.Window(w) != nil {
			held = true
			break
		}
	}
	if !held {
		return nil, fmt.Errorf("%w: %s", ErrWindowPending, window)
	}
	out := []robustclient.WorkloadGPUWindow{}
	for _, uid := range uids {
		o := s.byName[v1.GPUUtilizationWorkloadName(uid)]
		if !s.current(o) || o.Status.EndedAt != nil {
			continue
		}
		if d, err := time.ParseDuration(o.Status.Step); err != nil || d != st {
			continue
		}
		win := o.Window(w)
		if win == nil {
			continue
		}
		entry := robustclient.WorkloadGPUWindow{
			UID: uid,
			Overall: robustclient.GPUWindowOverall{
				Max: win.Max, Avg: win.Avg, Samples: win.Samples, ExpectedSamples: win.ExpectedSamples,
			},
			Nodes: make([]robustclient.GPUWindowNode, 0, len(win.Nodes)),
		}
		for _, n := range win.Nodes {
			entry.Nodes = append(entry.Nodes, robustclient.GPUWindowNode{Node: n.Node, Max: n.Max, Samples: n.Samples})
		}
		out = append(out, entry)
	}
	return out, nil
}

// Workloads returns the current objects of running workloads, by name.
func (s *Snapshot) Workloads() []*v1.GPUUtilization {
	return s.list(func(o *v1.GPUUtilization) bool { return o.IsWorkload() && o.Status.EndedAt == nil })
}

// Nodes returns the current objects of nodes, by name.
func (s *Snapshot) Nodes() []*v1.GPUUtilization {
	return s.list(func(o *v1.GPUUtilization) bool { return !o.IsWorkload() })
}

func (s *Snapshot) list(keep func(*v1.GPUUtilization) bool) []*v1.GPUUtilization {
	var out []*v1.GPUUtilization
	for _, o := range s.byName {
		if s.current(o) && keep(o) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
