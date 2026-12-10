/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"fmt"
	"math"
	"sort"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// NodeCount returns how many nodes with the given capacity the pods of a workload take. The pods
// are packed first fit, largest share of a node first, the way a scheduler sizes a group job.
// Only the resources the node lists are packed. A workload that requires node spread takes one
// node per pod. Counting stops at the first count above limit, which must be positive, so the
// work is bounded by the limit and not by the replica count.
func NodeCount(workload *v1.Workload, node corev1.ResourceList, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("the node limit must be positive, got %d", limit)
	}
	type group struct {
		request corev1.ResourceList
		share   float64
		replica int
	}
	var groups []group
	total := 0
	for i := range workload.Spec.Resources {
		res := &workload.Spec.Resources[i]
		if res.Replica <= 0 {
			continue
		}
		list, err := GetPodResourceList(res)
		if err != nil {
			return 0, err
		}
		g := group{request: corev1.ResourceList{}, replica: res.Replica}
		for name, q := range list {
			capacity, ok := node[name]
			if !ok || q.Sign() <= 0 {
				continue
			}
			g.request[name] = q
			if capacity.Sign() > 0 {
				if s := float64(q.MilliValue()) / float64(capacity.MilliValue()); s > g.share {
					g.share = s
				}
			}
		}
		groups = append(groups, g)
		total += res.Replica
		if total > limit {
			total = limit + 1
		}
	}
	if v1.IsRequireNodeSpread(workload) {
		return total, nil
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].share > groups[j].share })
	var free []corev1.ResourceList
	for _, g := range groups {
		left := g.replica
		for i := range free {
			if left == 0 {
				break
			}
			n := min(left, podsFit(g.request, free[i]))
			take(free[i], g.request, n)
			left -= n
		}
		for left > 0 {
			if len(free) >= limit {
				return limit + 1, nil
			}
			room := node.DeepCopy()
			// A pod larger than a whole node still takes one.
			n := max(1, min(left, podsFit(g.request, room)))
			take(room, g.request, n)
			free = append(free, room)
			left -= n
		}
	}
	return len(free), nil
}

// podsFit returns how many pods with the request fit into the free resources.
func podsFit(request, free corev1.ResourceList) int {
	fit := int64(math.MaxInt)
	for name, q := range request {
		left, ok := free[name]
		if !ok || left.Sign() <= 0 {
			return 0
		}
		fit = min(fit, left.MilliValue()/q.MilliValue())
	}
	return int(fit)
}

// take subtracts n pods with the request from the free resources.
func take(free, request corev1.ResourceList, n int) {
	if n <= 0 {
		return
	}
	for name, q := range request {
		left := free[name].DeepCopy()
		used := q.DeepCopy()
		used.SetMilli(q.MilliValue() * int64(n))
		left.Sub(used)
		free[name] = left
	}
}
