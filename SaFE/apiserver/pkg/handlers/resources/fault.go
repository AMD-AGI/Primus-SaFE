/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

// GetFault returns one fault with its alerts, also after it has ended.
func (h *Handler) GetFault(c *gin.Context) {
	handle(c, h.getFault)
}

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
// It checks if database functionality is enabled, authorizes the request,
// parses query parameters, executes database queries, and formats the response.
func (h *Handler) listFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.FaultKind,
		Verb:         v1.ListVerb,
		UserId:       c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}

	query, err := parseListFaultQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		return nil, err
	}

	ctx := c.Request.Context()
	dbSql, orderBy := cvtToListFaultSql(query)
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
		result.Items = append(result.Items, cvtToFaultResponseItem(f))
	}
	return result, nil
}

// deleteFault handles the deletion of a fault record.
// It first stops the fault (removes it from the k8s cluster) and then deletes the record from the database.
// Returns nil on successful deletion or an error if any step fails.
func (h *Handler) deleteFault(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	if err := h.authorizeFaultDelete(c); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	id := c.GetString(common.Name)
	fault, err := h.faultByUid(ctx, id)
	if err != nil {
		return nil, err
	}
	if fault != nil {
		// Deleted now, its alerts would make it again.
		if fault.IsFromAlerts() && fault.Status.RecoveredAt == nil && fault.DeletionTimestamp.IsZero() {
			return nil, commonerrors.NewConflict("the alerts of the fault have not resolved; stop it instead")
		}
		if err = h.Delete(ctx, fault); client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		klog.Infof("delete admin fault %s", id)
	}
	if err = h.dbClient.DeleteFault(ctx, id); err != nil {
		return nil, err
	}
	klog.Infof("delete fault from db %s", id)
	return nil, nil
}

// stopFault ends the isolation of a fault: it removes the fault resource from the k8s cluster, or keeps it without its
// action while the alerts that made it have not resolved (see endFault). One that is gone already is stopped.
func (h *Handler) stopFault(c *gin.Context) (interface{}, error) {
	if err := h.authorizeFaultDelete(c); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	id := c.GetString(common.Name)
	fault, err := h.faultByUid(ctx, id)
	if err != nil || fault == nil {
		return nil, err
	}
	if _, err = h.getAndSetUsername(c); err != nil {
		return nil, err
	}
	return nil, h.endFault(ctx, fault, c.GetString(common.UserName))
}

// authorizeFaultDelete checks that the user may stop and delete faults.
func (h *Handler) authorizeFaultDelete(c *gin.Context) error {
	return h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.FaultKind,
		Verb:         v1.DeleteVerb,
		UserId:       c.GetString(common.UserId),
	})
}

// faultByUid finds the fault resource with a uid, nil when it is gone.
func (h *Handler) faultByUid(ctx context.Context, uid string) (*v1.Fault, error) {
	faultList := &v1.FaultList{}
	if err := h.List(ctx, faultList); err != nil {
		return nil, err
	}
	for i := range faultList.Items {
		if string(faultList.Items[i].UID) == uid {
			return &faultList.Items[i], nil
		}
	}
	return nil, nil
}

// endFault releases the node of a fault for a user. The fault is deleted, whose finalizer removes the taint. One from
// alerts that have not resolved is kept without its action instead, which removes the taint too: deleted, they would
// make it again and isolate the node within half a minute. resource-manager deletes it once they resolve.
func (h *Handler) endFault(ctx context.Context, fault *v1.Fault, userName string) error {
	if !fault.IsFromAlerts() || fault.Status.RecoveredAt != nil || !fault.DeletionTimestamp.IsZero() {
		if err := h.Delete(ctx, fault); client.IgnoreNotFound(err) != nil {
			return err
		}
		klog.Infof("delete admin fault %s", fault.UID)
		return nil
	}
	if fault.Spec.NotIsolatedReason == v1.FaultStopped {
		return nil
	}
	stopped := fault.DeepCopy()
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	stopped.Spec.Action, stopped.Spec.NotIsolatedReason = "", v1.FaultStopped
	stopped.Spec.StoppedBy, stopped.Spec.StoppedAt = userName, &now
	if err := h.Patch(ctx, stopped, client.MergeFrom(fault)); client.IgnoreNotFound(err) != nil {
		return err
	}
	klog.Infof("stop admin fault %s, user: %s", fault.UID, userName)
	return nil
}

// getFault reads one fault from the database, which keeps the ended ones.
func (h *Handler) getFault(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	fault, err := h.dbClient.GetFault(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	return cvtToFaultDetail(fault), nil
}

// faultOfAlert is the latest fault a rule's alert is part of, nil without one.
func (h *Handler) faultOfAlert(ctx context.Context, alertId, cluster, rule string) (*view.AlertFaultRef, error) {
	dbTags := dbclient.GetFaultFieldTags()
	raw, err := json.Marshal(alertId)
	if err != nil {
		return nil, err
	}
	faults, err := h.dbClient.SelectFaults(ctx, sqrl.And{
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "Cluster"): cluster},
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "Source"): v1.FaultSourceAlert},
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "MonitorId"): commonfaults.AlertMonitorId(rule)},
		sqrl.Expr("detail::jsonb->'alerts' @> ?::jsonb", fmt.Sprintf(`[{"id":%s}]`, raw)),
	}, buildOrderBy(dbclient.GetFieldTag(dbTags, "CreationTime"), dbclient.DESC, dbTags), 1, 0)
	if err != nil || len(faults) == 0 {
		return nil, err
	}
	return &view.AlertFaultRef{ID: faults[0].Uid, State: faultState(faults[0], commonfaults.DecodeDetail(dbutils.ParseNullString(faults[0].Detail)))}, nil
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
		// One a person stopped is over for them, though it stays until its alerts resolve.
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "DeletionTime"): nil},
			sqrl.NotEq{faultStateSQL: view.FaultStateClosed})
	}
	source := dbclient.GetFieldTag(dbTags, "Source")
	switch query.Source {
	case v1.FaultSourceAlert:
		dbSql = append(dbSql, sqrl.Eq{source: v1.FaultSourceAlert})
	case view.FaultSourceCondition:
		dbSql = append(dbSql, sqrl.Expr("COALESCE("+source+", '') <> ?", v1.FaultSourceAlert))
	}
	if states := splitList(query.State); len(states) > 0 {
		dbSql = append(dbSql, sqrl.Eq{faultStateSQL: states})
	}
	if severities := splitList(query.Severity); len(severities) > 0 {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Severity"): severities})
	}
	if rule := strings.TrimSpace(query.Rule); rule != "" {
		dbSql = append(dbSql, sqrl.Eq{source: v1.FaultSourceAlert}, sqrl.Eq{monitorId: commonfaults.AlertMonitorId(rule)})
	}
	orderBy := buildOrderBy(query.SortBy, query.Order, dbTags)
	return dbSql, orderBy
}

// faultStateSQL is faultState as an expression of the fault table.
const faultStateSQL = `(CASE WHEN detail::jsonb->>'notIsolatedReason' = 'Stopped' THEN 'Closed' WHEN deletion_time IS NOT NULL THEN 'Resolved' ` +
	`WHEN detail::jsonb->>'recoveredAt' IS NOT NULL THEN 'Recovering' ELSE 'Open' END)`

// faultState is the state of a fault: Closed once a person stopped it, whether or not its alerts have resolved since.
func faultState(f *dbclient.Fault, d commonfaults.Detail) string {
	switch {
	case d.NotIsolatedReason == v1.FaultStopped:
		return view.FaultStateClosed
	case f.DeletionTime.Valid:
		return view.FaultStateResolved
	case d.RecoveredAt != nil:
		return view.FaultStateRecovering
	}
	return view.FaultStateOpen
}

// splitList splits a comma-separated parameter, without its empty parts.
func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// cvtToFaultDetail converts a database fault record to its detail.
func cvtToFaultDetail(f *dbclient.Fault) view.FaultDetail {
	d := commonfaults.DecodeDetail(dbutils.ParseNullString(f.Detail))
	detail := view.FaultDetail{FaultResponseItem: cvtToFaultResponseItem(f), Alerts: []view.FaultAlertItem{},
		AutoRepair: f.IsAutoRepaired, StoppedBy: d.StoppedBy}
	for _, a := range d.Alerts {
		item := view.FaultAlertItem{AlertID: a.ID, StartsAt: formatTime(a.StartsAt.Time), Stale: a.Stale}
		if a.ResolvedAt != nil {
			ends := formatTime(a.ResolvedAt.Time)
			item.EndsAt = &ends
		}
		detail.Alerts = append(detail.Alerts, item)
	}
	if d.RecoveredAt != nil {
		detail.RecoveringSince = formatTime(d.RecoveredAt.Time)
	}
	if d.StoppedAt != nil {
		detail.StoppedTime = formatTime(d.StoppedAt.Time)
	}
	return detail
}

// cvtToFaultResponseItem converts a database fault record to a response item format.
// Maps database fields to the appropriate response structure.
func cvtToFaultResponseItem(f *dbclient.Fault) view.FaultResponseItem {
	d := commonfaults.DecodeDetail(dbutils.ParseNullString(f.Detail))
	item := view.FaultResponseItem{
		ID:           f.Uid,
		NodeId:       dbutils.ParseNullString(f.Node),
		MonitorId:    f.MonitorId,
		Message:      dbutils.ParseNullString(f.Message),
		Action:       dbutils.ParseNullString(f.Action),
		Phase:        dbutils.ParseNullString(f.Phase),
		ClusterId:    dbutils.ParseNullString(f.Cluster),
		CreationTime: dbutils.ParseNullTimeToString(f.CreationTime),
		DeletionTime: dbutils.ParseNullTimeToString(f.DeletionTime),
		Source:       view.FaultSourceCondition,
		State:        faultState(f, d),
	}
	// The table keeps the action of a fault that was stopped, which isolates nothing any more.
	item.Isolated = strings.Contains(item.Action, common.TaintAction) && d.NotIsolatedReason == "" && !f.DeletionTime.Valid
	if dbutils.ParseNullString(f.Source) == v1.FaultSourceAlert {
		item.Source, item.Rule = v1.FaultSourceAlert, commonfaults.RuleOfMonitorId(f.MonitorId)
		item.Severity = dbutils.ParseNullString(f.Severity)
		item.NotIsolatedReason, item.AlertCount = d.NotIsolatedReason, int(d.AlertCount)
	}
	return item
}
