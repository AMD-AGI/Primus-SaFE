/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	poolCapUnitHosts     = "hosts"
	poolCapUnitResources = "resources"
)

// poolReadTimeout bounds the read of the GPUPools of a namespace.
var poolReadTimeout = 3 * time.Second

// poolOccupancy is the machines the GPUPools of one namespace hold and the machines they may run at once.
type poolOccupancy struct {
	held  int64
	limit int64
}

// externalPoolHeld returns the part of the budget of an external workspace that its GPUPools hold. It is false
// for any other workspace and when the pools do not state it.
func (h *Handler) externalPoolHeld(ctx context.Context, workspace *v1.Workspace) (corev1.ResourceList, bool) {
	if !v1.IsExternalWorkspace(workspace) || h.clientManager == nil || workspace.Spec.Cluster == "" {
		return nil, false
	}
	factory, err := commonutils.GetK8sClientFactory(h.clientManager, workspace.Spec.Cluster)
	if err != nil {
		klog.ErrorS(err, "failed to get data plane client", "cluster", workspace.Spec.Cluster, "workspace", workspace.Name)
		return nil, false
	}
	var dynamicClient dynamic.Interface
	if c := factory.DynamicClient(); c != nil {
		dynamicClient = c
	}
	occupancy, ok := readPoolOccupancy(ctx, dynamicClient, workspace.Name)
	if !ok {
		return nil, false
	}
	return poolHeldResources(workspace.Status.TotalResources, occupancy), true
}

// readPoolOccupancy sums status.actualRunning and spec.qos.maxRunning over the GPUPools whose spec.namespace is
// the namespace. It is false when there is no such pool, when one of them does not count machines or does not
// report what it holds, or when the pools are not read within poolReadTimeout.
func readPoolOccupancy(ctx context.Context, dynamicClient dynamic.Interface, namespace string) (poolOccupancy, bool) {
	if dynamicClient == nil || namespace == "" {
		return poolOccupancy{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, poolReadTimeout)
	defer cancel()
	list, err := dynamicClient.Resource(gpuPoolGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		klog.ErrorS(err, "failed to list gpu pools for the workspace quota", "namespace", namespace)
		return poolOccupancy{}, false
	}
	var total poolOccupancy
	for i := range list.Items {
		item := &list.Items[i]
		if ns, _, _ := unstructured.NestedString(item.Object, "spec", "namespace"); ns != namespace {
			continue
		}
		if unit, _, _ := unstructured.NestedString(item.Object, "spec", "capUnit"); unit != poolCapUnitHosts &&
			unit != poolCapUnitResources {
			return poolOccupancy{}, false
		}
		limit, _, _ := unstructured.NestedInt64(item.Object, "spec", "qos", "maxRunning")
		held, found, _ := unstructured.NestedInt64(item.Object, "status", "actualRunning")
		if !found || held < 0 || limit <= 0 {
			return poolOccupancy{}, false
		}
		total.held += held
		total.limit += limit
	}
	return total, total.limit > 0
}

// poolHeldResources returns the share of the budget that the held machines take, at most the whole budget.
// CPU is shared out in millicores and every other resource in whole units, rounded down.
func poolHeldResources(budget corev1.ResourceList, occupancy poolOccupancy) corev1.ResourceList {
	if occupancy.limit <= 0 {
		return nil
	}
	held := min(occupancy.held, occupancy.limit)
	// share returns value * held / limit, rounded down.
	share := func(value int64) int64 {
		return value/occupancy.limit*held + value%occupancy.limit*held/occupancy.limit
	}
	result := make(corev1.ResourceList, len(budget))
	for name, total := range budget {
		if name == corev1.ResourceCPU {
			result[name] = *resource.NewMilliQuantity(share(total.MilliValue()), total.Format)
		} else {
			result[name] = *resource.NewQuantity(share(total.Value()), total.Format)
		}
	}
	return result
}

// availAfterPoolHeld returns the available quota lowered to what the pools leave of the budget.
func availAfterPoolHeld(budget, held, avail corev1.ResourceList) corev1.ResourceList {
	result := quantity.Copy(avail)
	left := quantity.NonNegative(quantity.SubResource(budget, held))
	for name := range held {
		if current, ok := result[name]; ok && current.Cmp(left[name]) > 0 {
			result[name] = left[name].DeepCopy()
		}
	}
	return result
}
