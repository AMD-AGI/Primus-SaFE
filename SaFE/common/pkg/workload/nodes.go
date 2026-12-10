/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"sort"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// NodeCount returns how many nodes with the given capacity the pods of a workload take. The pods
// are packed first fit, largest share of a node first, the way a scheduler sizes a group job.
// Only the resources the node lists are packed. With a positive limit, counting stops at the
// first count above it.
func NodeCount(workload *v1.Workload, node corev1.ResourceList, limit int) (int, error) {
	type pod struct {
		request corev1.ResourceList
		share   float64
	}
	var pods []pod
	for i := range workload.Spec.Resources {
		res := &workload.Spec.Resources[i]
		if res.Replica <= 0 {
			continue
		}
		list, err := GetPodResourceList(res)
		if err != nil {
			return 0, err
		}
		p := pod{request: corev1.ResourceList{}}
		for name, q := range list {
			capacity, ok := node[name]
			if !ok || q.Sign() <= 0 {
				continue
			}
			p.request[name] = q
			if capacity.Sign() > 0 {
				if s := float64(q.MilliValue()) / float64(capacity.MilliValue()); s > p.share {
					p.share = s
				}
			}
		}
		for n := 0; n < res.Replica; n++ {
			pods = append(pods, p)
		}
	}
	sort.SliceStable(pods, func(i, j int) bool { return pods[i].share > pods[j].share })
	var free []corev1.ResourceList
	for _, p := range pods {
		placed := false
		for i := range free {
			if fits(p.request, free[i]) {
				take(free[i], p.request)
				placed = true
				break
			}
		}
		if placed {
			continue
		}
		left := node.DeepCopy()
		take(left, p.request)
		free = append(free, left)
		if limit > 0 && len(free) > limit {
			break
		}
	}
	return len(free), nil
}

func fits(request, free corev1.ResourceList) bool {
	for name, q := range request {
		if left, ok := free[name]; !ok || q.Cmp(left) > 0 {
			return false
		}
	}
	return true
}

func take(free, request corev1.ResourceList) {
	for name, q := range request {
		left := free[name].DeepCopy()
		left.Sub(q)
		free[name] = left
	}
}
