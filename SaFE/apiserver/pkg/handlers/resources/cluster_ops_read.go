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

// ClusterOpsRead runs a read-only command on a cluster's data-plane master over SSH for a
// trusted operations-agent client that acts for a system administrator. Prefer this path for diagnosis (kubectl / autopilot);
// node ops-read is only for host-level checks on managed workers.
func (h *Handler) ClusterOpsRead(c *gin.Context) {
	handle(c, h.clusterOpsRead)
}

func (h *Handler) clusterOpsRead(c *gin.Context) (interface{}, error) {
	if err := h.authorizeOpsRead(c); err != nil {
		return nil, err
	}
	command, timeout, err := parseOpsReadRequest(c, opsReadOnMaster)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	cluster, err := h.getAdminCluster(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	masters, err := h.clusterMasters(ctx, cluster)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	// Target is nil: the command runs on a master.
	result, err := opsReadRunner(runCtx, h.Client, masters, nil, cluster, command)
	summary := opsReadCommandSummary(command)
	if err != nil {
		klog.ErrorS(err, "operations agent cluster exec failed",
			"cluster", cluster.Name, "client", opsAgentCallerID(c),
			"user", c.GetString(common.UserId), "tokenJti", c.GetString(common.TokenJti), "command", summary)
		return nil, commonerrors.NewInternalError(fmt.Sprintf("ssh exec failed: %v", err))
	}
	result.Stdout = hideCephClusterSpec(command, hideDescribedEnvironment(command, result.Stdout))
	klog.InfoS("operations agent cluster exec",
		"cluster", cluster.Name, "master", result.Target, "client", opsAgentCallerID(c),
		"user", c.GetString(common.UserId), "tokenJti", c.GetString(common.TokenJti), "command", summary,
		"exitCode", result.ExitCode, "truncated", result.Truncated)
	return result, nil
}
