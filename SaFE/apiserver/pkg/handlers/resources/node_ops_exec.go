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

// NodeOpsExec runs a read-only host command on a managed node over SSH for a trusted
// operations-agent client. External lifecycle nodes are refused. The session jumps through
// the cluster control-plane node first.
func (h *Handler) NodeOpsExec(c *gin.Context) {
	handle(c, h.nodeOpsExec)
}

func (h *Handler) nodeOpsExec(c *gin.Context) (interface{}, error) {
	if !opsAgentCallerAllowed(c) {
		return nil, commonerrors.NewForbidden("only a trusted operations agent client may run commands on nodes")
	}
	command, timeout, err := parseOpsExecRequest(c, opsExecOnNode)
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
	master, err := h.resolveClusterMaster(ctx, cluster)
	if err != nil {
		return nil, err
	}
	if node.Spec.PrivateIP == "" || node.Spec.Port == nil {
		return nil, commonerrors.NewBadRequest("the node has no SSH address")
	}
	if opsExecSecretRef(node, cluster) == nil {
		return nil, commonerrors.NewBadRequest("the node has no SSH secret")
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	result, err := opsExecRunner(runCtx, h.Client, master, node, cluster, command)
	summary := opsExecCommandSummary(command)
	if err != nil {
		klog.ErrorS(err, "operations agent node exec failed",
			"node", node.Name, "master", master.Name, "client", opsAgentCallerID(c), "command", summary)
		return nil, commonerrors.NewInternalError(fmt.Sprintf("ssh exec failed: %v", err))
	}
	klog.InfoS("operations agent node exec",
		"node", node.Name, "master", master.Name, "client", opsAgentCallerID(c), "command", summary,
		"exitCode", result.ExitCode, "truncated", result.Truncated)
	return result, nil
}
