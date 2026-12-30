/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

type nodeObservability struct {
	nodeMeasurements
	Unavailable   []string               `json:"unavailable,omitempty"`
	Capacity      *int64                 `json:"capacity,omitempty"`
	Unschedulable *bool                  `json:"unschedulable,omitempty"`
	Conditions    []corev1.NodeCondition `json:"conditions,omitempty"`
}

func (h *Handler) GetNodeObservability(c *gin.Context) { handle(c, h.getNodeObservability) }

// Read the same node the caller can open in the console. Neither the cluster, the
// data-plane host name nor a Prometheus expression is accepted from the browser.
func (h *Handler) getNodeObservability(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	window, ok := nodeWindows[c.DefaultQuery("range", "1h")]
	if !ok {
		return nil, commonerrors.NewBadRequest("range must be 15m, 1h, 6h or 24h")
	}
	node, err := h.getAdminNode(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	user := c.GetString(common.UserId)
	if err := h.accessController.Authorize(authority.AccessInput{
		Context: ctx, Resource: node, Verb: v1.GetVerb, UserId: user,
		Workspaces: []string{v1.GetWorkspaceId(node)},
	}); err != nil {
		return nil, err
	}
	host, cluster := node.GetK8sNodeName(), v1.GetClusterId(node)
	if cluster == "" || len(validation.IsDNS1123Subdomain(host)) != 0 {
		return &nodeObservability{Unavailable: []string{"node"}}, nil
	}
	admin := h.isRequestSystemAdmin(ctx, user)
	factory, err := commonutils.GetK8sClientFactory(h.clientManager, cluster)
	if err != nil {
		return &nodeObservability{Unavailable: []string{"cluster"}}, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	core := factory.ClientSet().CoreV1()
	var result nodeObservability
	var wg sync.WaitGroup
	wg.Go(func() {
		n, err := core.Nodes().Get(readCtx, host, metav1.GetOptions{})
		if err == nil {
			result.Capacity = nodeGPUCapacity(n.Status.Capacity)
			result.Unschedulable = &n.Spec.Unschedulable
			for _, condition := range n.Status.Conditions {
				// Free-form host messages can name other tenants.
				if !admin {
					condition.Message = ""
				}
				result.Conditions = append(result.Conditions, condition)
			}
		}
	})
	dp, err := dataplaneclient.New(core.RESTClient(), dataplaneclient.Options{Caller: dataplaneclient.CallerAPIServer})
	if err == nil {
		now := time.Now()
		wg.Go(func() {
			result.Metrics = readNodeMetrics(readCtx, dp, host, window, now)
		})
		wg.Go(func() {
			scan := readDriverScan(readCtx, dp, host, now)
			result.DriverCount, result.DriverObservedAt = scan.DriverCount, scan.DriverObservedAt
		})
	}
	wg.Wait()
	if result.Unschedulable == nil {
		result.Unavailable = append(result.Unavailable, "kubernetesNode")
	}
	if result.DriverCount == nil && result.Capacity != nil {
		result.Unavailable = append(result.Unavailable, "driverCount")
	}
	if len(result.Metrics) == 0 {
		result.Unavailable = append(result.Unavailable, "metrics")
	}
	return &result, nil
}

// Missing resource keys are not an observation of zero GPUs.
func nodeGPUCapacity(resources corev1.ResourceList) *int64 {
	for _, name := range []corev1.ResourceName{common.AmdGpu, common.NvidiaGpu} {
		if q, ok := resources[name]; ok {
			n := q.Value()
			return &n
		}
	}
	return nil
}
