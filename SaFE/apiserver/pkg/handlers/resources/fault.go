/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"strings"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// ListFault handles the listing of fault records.
// It authorizes the request, parses query parameters, and retrieves fault records from the database.
// Returns a list of faults with pagination and filtering support.
func (h *Handler) ListFault(c *gin.Context) {
	handle(c, h.listFault)
}

// DeleteFault handles the deletion of a fault record.
// It first stops the fault (removes it from the k8s cluster) and then deletes the record from the database.
// Returns nil on successful deletion or an error if any step fails.
func (h *Handler) DeleteFault(c *gin.Context) {
	handle(c, h.deleteFault)
}

// StopFault handles removing a fault resource from the k8s cluster.
// It performs authorization checks and deletes the fault resource from the cluster.
func (h *Handler) StopFault(c *gin.Context) {
	handle(c, h.stopFault)
}

// listFault implements the logic for listing fault records from the database.
// It checks if database functionality is enabled, limits the faults to those the user may see,
// parses query parameters, executes database queries, and formats the response.
func (h *Handler) listFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	query, err := parseListFaultQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		return nil, err
	}
	if v.empty() {
		return &view.ListFaultResponse{Items: []view.FaultResponseItem{}}, nil
	}

	ctx := c.Request.Context()
	names, err := h.faultNames(ctx)
	if err != nil {
		return nil, err
	}
	filters, err := names.faultFilters(query)
	if err != nil {
		return nil, err
	}
	base, orderBy := cvtToListFaultSql(query)
	dbSql := append(sqrl.And{base}, filters...)
	if visible := names.visibleFaults(v); visible != nil {
		dbSql = append(dbSql, visible)
	}
	faults, err := h.dbClient.SelectFaults(ctx, dbSql, orderBy, query.Limit, query.Offset)
	if err != nil {
		return nil, err
	}
	count, err := h.dbClient.CountFaults(ctx, dbSql)
	if err != nil {
		return nil, err
	}
	result := &view.ListFaultResponse{
		TotalCount: count,
	}
	for _, f := range faults {
		item, d, _ := faultOf(f, names)
		_, item.AffectedWorkloadCount = affectedFor(&d, v)
		result.Items = append(result.Items, item)
	}
	return result, nil
}

// deleteFault handles the deletion of a fault record.
// It first stops the fault (removes it from the k8s cluster) and then deletes the record from the database.
// A fault of a FaultRule has to have ended: the record of an open one would be written again.
// Returns nil on successful deletion or an error if any step fails.
func (h *Handler) deleteFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	id := c.GetString(common.Name)
	fault, err := h.authorizedFault(c)
	if err != nil {
		return nil, err
	}
	if fault != nil {
		if fault.IsFromRule() {
			return nil, faultStillOpen(fault)
		}
		if err = h.endFault(c.Request.Context(), fault, c.GetString(common.UserName)); err != nil {
			return nil, err
		}
	}
	err = h.dbClient.DeleteFault(c.Request.Context(), id)
	if err != nil {
		return nil, err
	}
	klog.Infof("delete fault from db %s", id)
	return nil, nil
}

// stopFault ends a fault on a person's word, see endFault. One that has ended already is left as it is.
func (h *Handler) stopFault(c *gin.Context) (interface{}, error) {
	fault, err := h.authorizedFault(c)
	if err != nil || fault == nil {
		return nil, err
	}
	user := c.GetString(common.UserName)
	if err := h.endFault(c.Request.Context(), fault, user); err != nil {
		return nil, err
	}
	klog.Infof("fault %s (%s) is stopped by %s", fault.Name, fault.UID, user)
	return nil, nil
}

// authorizedFault is the object of the request's fault for a user who may end it; nil when it is gone.
func (h *Handler) authorizedFault(c *gin.Context) (*v1.Fault, error) {
	ctx := c.Request.Context()
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		ResourceKind: v1.FaultKind,
		Verb:         v1.DeleteVerb,
		UserId:       c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	id := c.GetString(common.Name)
	faultList := &v1.FaultList{}
	if err := h.List(ctx, faultList); err != nil {
		return nil, err
	}
	for i := range faultList.Items {
		if string(faultList.Items[i].UID) == id {
			return &faultList.Items[i], nil
		}
	}
	return nil, nil
}

// getAdminFault retrieves a fault resource by ID from the k8s cluster.
// Returns the fault object or an error if the fault doesn't exist or the ID is empty.
func (h *Handler) getAdminFault(ctx context.Context, faultId string) (*v1.Fault, error) {
	if faultId == "" {
		return nil, commonerrors.NewBadRequest("the faultId is empty")
	}
	fault := &v1.Fault{}
	if err := h.Get(ctx, client.ObjectKey{Name: faultId}, fault); err != nil {
		return nil, err
	}
	return fault.DeepCopy(), nil
}

// parseListFaultQuery parses and validates the query parameters for listing faults.
// Sets default values for pagination and sorting if not provided in the request.
func parseListFaultQuery(c *gin.Context) (*view.ListFaultRequest, error) {
	query := &view.ListFaultRequest{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if query.Limit <= 0 {
		query.Limit = view.DefaultQueryLimit
	}
	if query.Order == "" {
		query.Order = dbclient.DESC
	}
	if query.SortBy == "" {
		dbTags := dbclient.GetFaultFieldTags()
		creationTime := dbclient.GetFieldTag(dbTags, "CreationTime")
		query.SortBy = creationTime
	}
	return query, nil
}

// cvtToListFaultSql converts the fault list query parameters into an SQL query.
// Builds WHERE conditions based on filter parameters like monitor ID, cluster ID, node ID, and open status.
func cvtToListFaultSql(query *view.ListFaultRequest) (sqrl.Sqlizer, []string) {
	dbTags := dbclient.GetFaultFieldTags()
	monitorId := dbclient.GetFieldTag(dbTags, "MonitorId")
	dbSql := sqrl.And{}
	if query.MonitorId != "" {
		values := strings.Split(query.MonitorId, ",")
		var sqlList []sqrl.Sqlizer
		for _, val := range values {
			sqlList = append(sqlList, sqrl.Eq{monitorId: val})
		}
		dbSql = append(dbSql, sqrl.Or(sqlList))
	} else {
		// Exclude all monitorIds starting with "5", which are system reserved
		dbSql = append(dbSql, sqrl.NotLike{monitorId: "5%"})
	}

	if clusterId := strings.TrimSpace(query.ClusterId); clusterId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Cluster"): clusterId})
	}
	if nodeId := strings.TrimSpace(query.NodeId); nodeId != "" {
		dbSql = append(dbSql, sqrl.Like{
			dbclient.GetFieldTag(dbTags, "Node"): fmt.Sprintf("%%%s%%", nodeId)})
	}
	if query.OnlyOpen {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "DeletionTime"): nil})
	}
	orderBy := buildOrderBy(query.SortBy, query.Order, dbTags)
	return dbSql, orderBy
}
