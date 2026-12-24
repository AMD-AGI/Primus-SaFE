/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// gpuDimensionParam is the dimension of the hourly GPU statistics route.
	gpuDimensionParam = "dimension"
)

// gpuStatsReadTimeout keeps the read within the 10 seconds the console waits.
var gpuStatsReadTimeout = 8 * time.Second

// gpuStatsReader is the part of dataplaneclient.Client the GPU chart reads.
type gpuStatsReader interface {
	GetGPUHourlyStats(ctx context.Context, dimension string, opts dataplaneclient.HourlyStatsOptions) (*dataplaneclient.HourlyStatsResponse, error)
}

// newGPUStatsReader is the dataplane-api client of a cluster, through its service proxy.
var newGPUStatsReader = func(h *Handler, cluster string) (gpuStatsReader, error) {
	factory, err := commonutils.GetK8sClientFactory(h.clientManager, cluster)
	if err != nil {
		return nil, err
	}
	return dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(), dataplaneclient.Options{Caller: dataplaneclient.CallerAPIServer})
}

// GetGPUHourlyStats returns the hourly GPU statistics of one dimension of a cluster, read from its data plane with
// lens-compat's parameters and answer: the GPU chart of a workload reads its workload dimension.
func (h *Handler) GetGPUHourlyStats(c *gin.Context) { handle(c, h.getGPUHourlyStats) }

// getGPUHourlyStats checks the request and the caller, then reads the data plane within gpuStatsReadTimeout. A
// caller that went away is answered 499, not as a data plane that cannot be read.
func (h *Handler) getGPUHourlyStats(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	cluster := c.GetString(common.Name)
	if cluster == "" {
		cluster = c.Param(common.Name)
	}
	dimension := c.Param(gpuDimensionParam)
	opts, err := parseHourlyStatsQuery(c, dimension)
	if err != nil {
		return nil, err
	}
	if err = h.authorizeGPUHourlyStats(c, cluster, dimension, &opts); err != nil {
		return nil, err
	}
	if err = h.Get(ctx, client.ObjectKey{Name: cluster}, &v1.Cluster{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("cluster %s is not found", cluster))
		}
		return nil, err
	}
	readCtx, cancel := context.WithTimeout(ctx, gpuStatsReadTimeout)
	defer cancel()
	reader, err := newGPUStatsReader(h, cluster)
	var resp *dataplaneclient.HourlyStatsResponse
	if err == nil {
		resp, err = reader.GetGPUHourlyStats(readCtx, dimension, opts)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, apiutils.ClientClosedRequest()
		}
		return nil, apiutils.DataplaneReadError(cluster, "the hourly GPU statistics", err)
	}
	return resp, nil
}

// parseHourlyStatsQuery reads the parameters lens-compat's hourly-stats took, but cluster, which is in the path:
// start_time and end_time, required, in RFC 3339 as dataplane-api takes them.
func parseHourlyStatsQuery(c *gin.Context, dimension string) (dataplaneclient.HourlyStatsOptions, error) {
	opts := dataplaneclient.HourlyStatsOptions{Namespace: c.Query("namespace"), Workspace: c.Query("workspace"),
		Node: c.Query("node"), WorkloadName: c.Query("workload_name"), OrderBy: c.Query("order_by"),
		OrderDirection: c.Query("order_direction")}
	switch dimension {
	case dataplaneclient.DimensionCluster, dataplaneclient.DimensionWorkspace, dataplaneclient.DimensionNamespace,
		dataplaneclient.DimensionNode, dataplaneclient.DimensionWorkload:
	default:
		return opts, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("no dimension %q; one of cluster, workspace, namespace, node, workload", dimension))
	}
	for name, dst := range map[string]*time.Time{"start_time": &opts.Start, "end_time": &opts.End} {
		s := c.Query(name)
		if s == "" {
			return opts, commonerrors.NewBadRequest(name + " is required")
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return opts, commonerrors.NewBadRequest(fmt.Sprintf("%s %q is not an RFC 3339 time", name, s))
		}
		// The client takes the zero time for a time not given.
		if t.IsZero() {
			return opts, commonerrors.NewBadRequest(fmt.Sprintf("%s %q is the zero time", name, s))
		}
		*dst = t
	}
	if opts.End.Before(opts.Start) {
		return opts, commonerrors.NewBadRequest("end_time is before start_time")
	}
	for name, dst := range map[string]*int{"page": &opts.Page, "page_size": &opts.PageSize} {
		if s := c.Query(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil {
				return opts, commonerrors.NewBadRequest(fmt.Sprintf("%s %q is not an integer", name, s))
			}
			*dst = n
		}
	}
	return opts, nil
}

// authorizeWorkloadStats refuses a user who may read their own workloads of the workspace only the statistics of others:
// those of all its workloads, for which no name is given, and those of another user's workload.
func (h *Handler) authorizeWorkloadStats(c *gin.Context, workspace, name string) error {
	scope, err := h.accessController.WorkloadScope(c)
	if err != nil || scope.OwnOnly(workspace) == "" {
		return err
	}
	if name != "" {
		workload, err := h.getWorkloadForAuth(c.Request.Context(), name)
		if err != nil {
			return err
		}
		if scope.Includes(v1.GetUserId(workload), workspace) {
			return nil
		}
	}
	return commonerrors.NewForbidden(authority.ErrOwnWorkloadsOnly)
}

// authorizeGPUHourlyStats lets system administrators, read-only ones included, read every dimension, and anyone
// who may read a workspace of the cluster read its workloads, itself and its namespace, as the workload's logs and
// events are read. The workspace is the one dataplane-api narrows the statistics to.
//
// A workload named must be a SaFE workload of that workspace, live, else its database row. Its id is sent as an
// administrator's is, so the chart covers every run of a resumed workload, whose earlier runs keep their rows under
// their own uids: dataplane-api matches it by name within the namespace, and an id that is not uid-shaped cannot be
// another workload's uid. A uid-shaped id is replaced by the workload's recorded uid, since a dataplane-api older
// than the namespace narrowing matches workload_name as a uid without the namespace, and would read the workload of
// another workspace with that uid; such a chart covers the current run. Without a recorded uid it is refused.
func (h *Handler) authorizeGPUHourlyStats(c *gin.Context, cluster, dimension string, opts *dataplaneclient.HourlyStatsOptions) error {
	if h.requireSystemAdminRead(c) == nil {
		return nil
	}
	var workspace string
	switch dimension {
	case dataplaneclient.DimensionWorkspace:
		workspace = opts.Workspace
		if workspace == "" {
			workspace = opts.Namespace
		}
	case dataplaneclient.DimensionNamespace, dataplaneclient.DimensionWorkload:
		workspace = opts.Namespace
	default:
		return commonerrors.NewForbidden("the hourly GPU statistics of a cluster and its nodes are for system administrators")
	}
	if workspace == "" {
		return commonerrors.NewForbidden("the hourly GPU statistics beyond one workspace are for system administrators")
	}
	ws, err := h.authorizeWorkspaceRead(c, workspace)
	if err != nil {
		return err
	}
	if ws.Spec.Cluster != cluster {
		return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("workspace %s is not in cluster %s", workspace, cluster))
	}
	if dimension != dataplaneclient.DimensionWorkload {
		return nil
	}
	if err = h.authorizeWorkloadStats(c, workspace, opts.WorkloadName); err != nil {
		return err
	}
	if opts.WorkloadName == "" {
		return nil
	}
	uid, workloadWorkspace, err := h.workloadRef(c.Request.Context(), opts.WorkloadName)
	if err != nil {
		return err
	}
	if workloadWorkspace != workspace {
		return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("workload %s is not found in workspace %s", opts.WorkloadName, workspace))
	}
	if _, err = uuid.Parse(opts.WorkloadName); err != nil {
		return nil
	}
	if uid == "" {
		return commonerrors.NewForbidden(fmt.Sprintf("workload %s has no recorded uid; its hourly GPU statistics are for system administrators", opts.WorkloadName))
	}
	opts.WorkloadName = uid
	return nil
}
