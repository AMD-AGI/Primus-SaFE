/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	oteltrace "go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// The actions a policy audit records.
const (
	auditCreatePolicy          = "create-policy"
	auditUpdatePolicy          = "update-policy"
	auditDeletePolicy          = "delete-policy"
	auditCreatePolicyConfig    = "create-policyconfig"
	auditUpdatePolicyConfig    = "update-policyconfig"
	auditDeletePolicyConfig    = "delete-policyconfig"
	auditBindPolicy            = "bind-policy"
	auditUnbindPolicy          = "unbind-policy"
	auditCreateQos             = "create-qos"
	auditUpdateQos             = "update-qos"
	auditDeleteQos             = "delete-qos"
	auditSetUserQos            = "set-user-qos"
	auditSetImportantUser      = "set-important-user"
	auditUnsetImportantUser    = "unset-important-user"
	auditUpdateWorkspacePolicy = "update-workspace-policy"
	auditCreateTier            = "create-tier"
	auditUpdateTier            = "update-tier"
	auditDeleteTier            = "delete-tier"
	auditCreatePrivilege       = "create-privilege"
	auditUpdatePrivilege       = "update-privilege"
	auditDeletePrivilege       = "delete-privilege"
)

// The kinds of resources a policy audit records.
const (
	auditKindPolicy       = "policy"
	auditKindPolicyConfig = "policyconfig"
	auditKindQos          = "qos"
	auditKindUserQos      = "user-qos"
	auditKindMember       = "member"
	auditKindWorkspace    = "workspace"
	auditKindTier         = "tier"
	auditKindPrivilege    = "privilege"
)

// policyAuditWriteTimeout bounds the write of one audit, which runs after the change is stored.
const policyAuditWriteTimeout = 5 * time.Second

// policyAuditEntry is one business action to record. Before and after are encoded as JSON; nil is none.
type policyAuditEntry struct {
	action    string
	kind      string
	name      string
	cluster   string
	workspace string
	team      string
	subjects  []string
	before    any
	after     any
	summary   string
}

// ListPolicyAudit handles GET /policy-audits. System administrators and read-only system
// administrators see every audit; a workspace manager must name a workspace it manages.
func (h *Handler) ListPolicyAudit(c *gin.Context) {
	handle(c, h.listPolicyAudit)
}

// GetPolicyAudit handles GET /policy-audits/:name, one audit with its values.
func (h *Handler) GetPolicyAudit(c *gin.Context) {
	handle(c, h.getPolicyAudit)
}

func (h *Handler) listPolicyAudit(c *gin.Context) (interface{}, error) {
	if h.dbClient == nil {
		return nil, commonerrors.NewInternalError("database is not enabled")
	}
	filter, err := parsePolicyAuditQuery(c)
	if err != nil {
		return nil, err
	}
	if h.requireSystemAdminRead(c) != nil {
		if filter.Workspace == "" {
			return nil, commonerrors.NewForbidden("set workspace to a workspace you manage")
		}
		if err = h.authorizeWorkspaceManage(c, filter.Workspace); err != nil {
			return nil, err
		}
	}
	audits, total, err := h.dbClient.ListPolicyAudits(c.Request.Context(), *filter)
	if err != nil {
		klog.ErrorS(err, "failed to list policy audits")
		return nil, commonerrors.NewInternalError("failed to list policy audits")
	}
	resp := &view.ListPolicyAuditResponse{TotalCount: total, Items: make([]view.PolicyAuditItem, 0, len(audits))}
	for _, a := range audits {
		resp.Items = append(resp.Items, view.NewPolicyAuditItem(a, false))
	}
	return resp, nil
}

func (h *Handler) getPolicyAudit(c *gin.Context) (interface{}, error) {
	if h.dbClient == nil {
		return nil, commonerrors.NewInternalError("database is not enabled")
	}
	id, err := strconv.ParseInt(c.GetString(common.Name), 10, 64)
	if err != nil || id <= 0 {
		return nil, commonerrors.NewBadRequest("the policy audit id must be a positive integer")
	}
	systemAdminErr := h.requireSystemAdminRead(c)
	audit, err := h.dbClient.GetPolicyAudit(c.Request.Context(), id)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		if systemAdminErr != nil {
			return nil, systemAdminErr
		}
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("policy audit %d is not found", id))
	case err != nil:
		klog.ErrorS(err, "failed to get the policy audit", "id", id)
		return nil, commonerrors.NewInternalError("failed to get the policy audit")
	}
	if systemAdminErr != nil {
		if audit.WorkspaceID == "" {
			return nil, systemAdminErr
		}
		if err = h.authorizeWorkspaceManage(c, audit.WorkspaceID); err != nil {
			return nil, err
		}
	}
	return view.NewPolicyAuditItem(audit, true), nil
}

// maxPolicyAuditOffset bounds the offset of a page of policy audits; narrow the filter or the time
// range to reach older ones.
const maxPolicyAuditOffset = 10000

// parsePolicyAuditQuery reads the filter of GET /policy-audits. action takes a comma-separated list.
func parsePolicyAuditQuery(c *gin.Context) (*dbclient.PolicyAuditFilter, error) {
	filter := &dbclient.PolicyAuditFilter{
		Workspace: strings.TrimSpace(c.Query("workspace")),
		Team:      strings.TrimSpace(c.Query("team")),
		Subject:   strings.TrimSpace(c.Query("subject")),
		Actor:     strings.TrimSpace(c.Query("actor")),
		Actions:   splitAndTrim(c.Query("action")),
		Source:    strings.TrimSpace(c.Query("source")),
		Limit:     view.DefaultQueryLimit,
	}
	for _, t := range []struct {
		name string
		dst  *time.Time
	}{{"since", &filter.Since}, {"until", &filter.Until}} {
		if v := c.Query(t.name); v != "" {
			parsed, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid %s %q, expected RFC3339", t.name, v))
			}
			*t.dst = parsed
		}
	}
	for _, n := range []struct {
		name string
		dst  *int
		max  int
	}{{"offset", &filter.Offset, maxPolicyAuditOffset}, {"limit", &filter.Limit, 0}} {
		if v := c.Query(n.name); v != "" {
			parsed, err := strconv.Atoi(v)
			if err != nil || parsed < 0 || (n.max > 0 && parsed > n.max) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid %s %q", n.name, v))
			}
			*n.dst = parsed
		}
	}
	if filter.Limit == 0 {
		filter.Limit = view.DefaultQueryLimit
	}
	if filter.Limit > view.MaxPolicyAuditLimit {
		filter.Limit = view.MaxPolicyAuditLimit
	}
	return filter, nil
}

// authorizeWorkspaceManage refuses a caller who may not update the workspace.
func (h *Handler) authorizeWorkspaceManage(c *gin.Context, name string) error {
	ws, err := h.getAdminWorkspace(c.Request.Context(), name)
	if err != nil {
		return err
	}
	if !h.canManageWorkspace(c, ws) {
		return commonerrors.NewForbidden(fmt.Sprintf("you do not manage workspace %s", name))
	}
	return nil
}

// recordPolicyAudit stores one row per entry once the change it describes is written. A row that
// cannot be stored is logged and counted; the change stays. Without a database nothing is stored.
func (h *Handler) recordPolicyAudit(c *gin.Context, entries ...policyAuditEntry) {
	if h.dbClient == nil || len(entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), policyAuditWriteTimeout)
	defer cancel()
	actorId := c.GetString(common.UserId)
	actorName := c.GetString(common.UserName)
	if actorName == "" && actorId != "" {
		if u, err := h.accessController.GetRequestUser(c.Request.Context(), actorId); err == nil {
			actorName = v1.GetUserName(u)
		}
	}
	role := h.policyAuditRole(c)
	source := dbclient.PolicyAuditSourceConsole
	if t := c.GetString(common.UserType); t == authority.UserTypeApiKey || t == authority.UserTypeDelegated {
		source = dbclient.PolicyAuditSourceAPI
	}
	traceId := ""
	if sc := oteltrace.SpanContextFromContext(c.Request.Context()); sc.IsValid() {
		traceId = sc.TraceID().String()
	}
	clusters := map[string]string{}
	for _, e := range entries {
		cluster := e.cluster
		if cluster == "" && e.workspace != "" {
			if _, ok := clusters[e.workspace]; !ok {
				clusters[e.workspace] = h.workspaceCluster(ctx, e.workspace)
			}
			cluster = clusters[e.workspace]
		}
		audit := &dbclient.PolicyAudit{
			CreateTime:   time.Now().UTC(),
			ActorID:      truncateRunes(actorId, 64),
			ActorName:    truncateRunes(actorName, 128),
			ActorRole:    role,
			Source:       source,
			Action:       e.action,
			ResourceKind: e.kind,
			ResourceName: truncateRunes(e.name, 253),
			ClusterID:    truncateRunes(cluster, 64),
			WorkspaceID:  truncateRunes(e.workspace, 64),
			TeamID:       truncateRunes(e.team, 64),
			SubjectUsers: e.subjects,
			BeforeValue:  auditJSON(e.before),
			AfterValue:   auditJSON(e.after),
			Summary:      e.summary,
			TraceID:      truncateRunes(traceId, 64),
		}
		if err := h.dbClient.InsertPolicyAudit(ctx, audit); err != nil {
			apimetrics.PolicyAuditWriteFailuresTotal.Inc()
			klog.ErrorS(err, "failed to store the policy audit", "action", e.action,
				"kind", e.kind, "name", e.name, "workspace", e.workspace, "actor", actorId)
		}
	}
}

// policyAuditRole is the role the caller acts with: a system administrator, or else a workspace manager,
// the only other role the audited writes admit.
func (h *Handler) policyAuditRole(c *gin.Context) string {
	if h.requireSystemAdmin(c) == nil {
		return dbclient.PolicyAuditRoleSystemAdmin
	}
	return dbclient.PolicyAuditRoleWorkspaceAdmin
}

// workspaceCluster returns the cluster of the workspace, or "" when it cannot be read.
func (h *Handler) workspaceCluster(ctx context.Context, workspace string) string {
	ws := &v1.Workspace{}
	if err := h.Get(ctx, client.ObjectKey{Name: workspace}, ws); err != nil {
		return ""
	}
	return ws.Spec.Cluster
}

// auditJSON encodes a value of an audit, nil for none.
func auditJSON(v any) *string {
	if v == nil {
		return nil
	}
	if rv := reflect.ValueOf(v); (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Map) && rv.IsNil() {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil || string(data) == "null" {
		return nil
	}
	s := string(data)
	return &s
}

func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// configAuditScope returns the cluster and workspace a policy config applies to.
func configAuditScope(target v1.PolicyTarget) (cluster, workspace string) {
	if target.Kind == v1.PolicyTargetCluster {
		return target.Name, ""
	}
	return "", target.Name
}

// userQosAuditEntries returns one entry per workspace whose personal ceiling of the user changed.
func userQosAuditEntries(userId string, before, after *v1.UserQos) []policyAuditEntry {
	scopes := func(q *v1.UserQos) map[string]v1.UserQosScope {
		if q == nil {
			return nil
		}
		return q.Workspaces
	}
	b, a := scopes(before), scopes(after)
	var workspaces []string
	for ws := range b {
		workspaces = append(workspaces, ws)
	}
	for ws := range a {
		if _, ok := b[ws]; !ok {
			workspaces = append(workspaces, ws)
		}
	}
	slices.Sort(workspaces)
	var entries []policyAuditEntry
	for _, ws := range workspaces {
		old, hadOld := b[ws]
		cur, hasCur := a[ws]
		if hadOld == hasCur && reflect.DeepEqual(old, cur) {
			continue
		}
		e := policyAuditEntry{action: auditSetUserQos, kind: auditKindUserQos, name: userId, workspace: ws,
			subjects: []string{userId}}
		if hadOld {
			e.before = old
		}
		if hasCur {
			e.after = cur
		}
		entries = append(entries, e)
	}
	return entries
}
