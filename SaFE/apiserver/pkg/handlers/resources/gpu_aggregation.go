/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// gpuDimensionParam is the dimension of the hourly GPU statistics route.
	gpuDimensionParam = "dimension"
	// dataplaneStoreAPI names dataplane-api itself, or a cluster that cannot be reached, as the store that failed.
	dataplaneStoreAPI = "dataplane-api"
	// dataplaneBusyRetryAfter is the wait, in seconds, a busy data plane is reported with when it gives none.
	dataplaneBusyRetryAfter = 5
)

// gpuStatsReader is the part of dataplaneclient.Client the GPU chart reads.
type gpuStatsReader interface {
	GetGPUHourlyStats(ctx context.Context, dimension string, opts dataplaneclient.HourlyStatsOptions) (*dataplaneclient.HourlyStatsResponse, error)
}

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
	if err = h.authorizeGPUHourlyStats(c, cluster, dimension, opts); err != nil {
		return nil, err
	}
	if err = h.Get(ctx, client.ObjectKey{Name: cluster}, &v1.Cluster{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("cluster %s is not found", cluster))
		}
		return nil, err
	}
	reader, err := newGPUStatsReader(h, cluster)
	var resp *dataplaneclient.HourlyStatsResponse
	if err == nil {
		resp, err = reader.GetGPUHourlyStats(ctx, dimension, opts)
	}
	if err != nil {
		return nil, dataplaneReadError(cluster, err)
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

// authorizeGPUHourlyStats lets system administrators, read-only ones included, read every dimension, and anyone
// who may read a workspace of the cluster read its workloads, itself and its namespace, as the workload's logs and
// events are read. The workspace is the one dataplane-api narrows the statistics to. A workload named is checked to
// be in that workspace, since dataplane-api also matches it by its uid alone.
func (h *Handler) authorizeGPUHourlyStats(c *gin.Context, cluster, dimension string, opts dataplaneclient.HourlyStatsOptions) error {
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
	if dimension != dataplaneclient.DimensionWorkload || opts.WorkloadName == "" {
		return nil
	}
	workload, err := h.getWorkloadForAuth(c.Request.Context(), opts.WorkloadName)
	if err != nil && !apierrors.IsNotFound(err) && !commonerrors.IsNotFound(err) {
		return err
	}
	if err != nil || workload.Spec.Workspace != workspace {
		return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("workload %s is not found in workspace %s", opts.WorkloadName, workspace))
	}
	return nil
}

// dataplaneReadError is the answer to a read of a cluster's data plane that failed: 429 Primus.00053 with
// retryAfter when its dataplane-api is busy; dataplane-api's own refusal of the request as 400 or 404; otherwise 503
// Primus.00052 with the store that did not answer, or dataplane-api when the cluster cannot be reached or has no
// dataplane-api. Only dataplane-api's answers carry a code: a 404 without one is the kube-apiserver's service proxy
// finding no dataplane-api on the cluster.
func dataplaneReadError(cluster string, err error) error {
	var e *dataplaneclient.Error
	if !errors.As(err, &e) {
		return &apiutils.PrimusApiError{HttpCode: http.StatusServiceUnavailable, ErrorCode: commonerrors.DataplaneUnavailable,
			Store: dataplaneStoreAPI, ErrorMessage: fmt.Sprintf("the data plane of cluster %s cannot be read: %v", cluster, err)}
	}
	switch {
	case e.StatusCode == http.StatusTooManyRequests:
		retry := int(e.RetryAfter / time.Second)
		if retry <= 0 {
			retry = dataplaneBusyRetryAfter
		}
		return &apiutils.PrimusApiError{HttpCode: http.StatusTooManyRequests, ErrorCode: commonerrors.DataplaneBusy,
			RetryAfter: retry, ErrorMessage: fmt.Sprintf("the data plane of cluster %s is busy", cluster)}
	case e.StatusCode == http.StatusBadRequest && e.Code != "":
		return commonerrors.NewBadRequest(e.Message)
	case e.StatusCode == http.StatusNotFound && e.Code != "":
		return commonerrors.NewNotFoundWithMessage(e.Message)
	}
	store := e.Store
	if store == "" {
		store = dataplaneStoreAPI
	}
	return &apiutils.PrimusApiError{HttpCode: http.StatusServiceUnavailable, ErrorCode: commonerrors.DataplaneUnavailable,
		Store: store, ErrorMessage: fmt.Sprintf("the data plane of cluster %s cannot be read: %v", cluster, err)}
}
