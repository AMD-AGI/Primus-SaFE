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

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// ClusterOpsExec runs a read-only command on a cluster's data-plane master over SSH for a
// trusted operations-agent client. Prefer this path for diagnosis (kubectl / autopilot);
// node ops-exec is only for host-level checks on managed workers.
func (h *Handler) ClusterOpsExec(c *gin.Context) {
	handle(c, h.clusterOpsExec)
}

func (h *Handler) clusterOpsExec(c *gin.Context) (interface{}, error) {
	if !opsAgentCallerAllowed(c) {
		return nil, commonerrors.NewForbidden("only a trusted operations agent client may run commands on cluster masters")
	}
	command, timeout, err := parseOpsExecRequest(c, opsExecOnMaster)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	cluster, err := h.getAdminCluster(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	master, err := h.resolveClusterMaster(ctx, cluster)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	// Jump is nil: dial the master directly.
	result, err := opsExecRunner(runCtx, h.Client, nil, master, cluster, command)
	summary := opsExecCommandSummary(command)
	if err != nil {
		klog.ErrorS(err, "operations agent cluster exec failed",
			"cluster", cluster.Name, "master", master.Name, "client", opsAgentCallerID(c), "command", summary)
		return nil, commonerrors.NewInternalError(fmt.Sprintf("ssh exec failed: %v", err))
	}
	klog.InfoS("operations agent cluster exec",
		"cluster", cluster.Name, "master", master.Name, "client", opsAgentCallerID(c), "command", summary,
		"exitCode", result.ExitCode, "truncated", result.Truncated)
	return result, nil
}
