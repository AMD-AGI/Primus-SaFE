/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"

	corev1 "k8s.io/api/core/v1"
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
// the namespace. It is false when there is no such pool, or when one of them does not count machines or does not
// report what it holds.
func readPoolOccupancy(ctx context.Context, dynamicClient dynamic.Interface, namespace string) (poolOccupancy, bool) {
	if dynamicClient == nil || namespace == "" {
		return poolOccupancy{}, false
	}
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
func poolHeldResources(budget corev1.ResourceList, occupancy poolOccupancy) corev1.ResourceList {
	if occupancy.limit <= 0 {
		return nil
	}
	held := min(occupancy.held, occupancy.limit)
	return quantity.MultiResource(budget, float64(held)/float64(occupancy.limit))
}

// boundByPoolHeld returns the used quota raised to what the pools hold, and the available quota lowered to what
// the pools leave of the budget.
func boundByPoolHeld(budget, held, used, avail corev1.ResourceList) (corev1.ResourceList, corev1.ResourceList) {
	usedResult, availResult := quantity.Copy(used), quantity.Copy(avail)
	if usedResult == nil {
		usedResult = corev1.ResourceList{}
	}
	left := quantity.NonNegative(quantity.SubResource(budget, held))
	for name, heldQuantity := range held {
		if current := usedResult[name]; heldQuantity.Cmp(current) > 0 {
			usedResult[name] = heldQuantity.DeepCopy()
		}
		if current, ok := availResult[name]; ok && current.Cmp(left[name]) > 0 {
			availResult[name] = left[name].DeepCopy()
		}
	}
	return usedResult, availResult
}
