/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// NodeOpsRead runs a read-only host command on a managed node over SSH for a trusted
// operations-agent client that acts for a system administrator. External lifecycle nodes are refused. The session jumps through
// the cluster control-plane node first.
func (h *Handler) NodeOpsRead(c *gin.Context) {
	handle(c, h.nodeOpsRead)
}

func (h *Handler) nodeOpsRead(c *gin.Context) (interface{}, error) {
	if err := h.authorizeOpsRead(c); err != nil {
		return nil, err
	}
	command, timeout, err := parseOpsReadRequest(c, opsReadOnNode)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	node, err := h.getAdminNode(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = rejectExternalNodeMutation(node); err != nil {
		return nil, commonerrors.NewForbidden(
			fmt.Sprintf("node %s is owned by an external capacity provider and cannot be reached over SSH", node.Name))
	}

	clusterID := ""
	if node.Spec.Cluster != nil {
		clusterID = *node.Spec.Cluster
	}
	if clusterID == "" {
		clusterID = v1.GetClusterId(node)
	}
	if clusterID == "" {
		return nil, commonerrors.NewBadRequest("the node is not bound to a managed cluster; SSH jumps through the control plane")
	}
	cluster, err := h.getAdminCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	masters, err := h.clusterMasters(ctx, cluster)
	if err != nil {
		return nil, err
	}
	if node.Spec.PrivateIP == "" || node.Spec.Port == nil {
		return nil, commonerrors.NewBadRequest("the node has no SSH address")
	}
	if opsReadSecretRef(node, cluster) == nil {
		return nil, commonerrors.NewBadRequest("the node has no SSH secret")
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	result, err := opsReadRunner(runCtx, h.Client, masters, node, cluster, command)
	summary := opsReadCommandSummary(command)
	if err != nil {
		klog.ErrorS(err, "operations agent node exec failed",
			"node", node.Name, "client", opsAgentCallerID(c),
			"user", c.GetString(common.UserId), "tokenJti", c.GetString(common.TokenJti), "command", summary)
		return nil, commonerrors.NewInternalError(fmt.Sprintf("ssh exec failed: %v", err))
	}
	klog.InfoS("operations agent node exec",
		"node", node.Name, "client", opsAgentCallerID(c),
		"user", c.GetString(common.UserId), "tokenJti", c.GetString(common.TokenJti), "command", summary,
		"exitCode", result.ExitCode, "truncated", result.Truncated)
	return result, nil
}
