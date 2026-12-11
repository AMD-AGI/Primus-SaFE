/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"time"

	"github.com/lib/pq"

	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

const (
	TPolicyAudit = "policy_audit"

	// The roles a policy audit records the actor with.
	PolicyAuditRoleSystemAdmin    = "system-admin"
	PolicyAuditRoleWorkspaceAdmin = "workspace-admin"

	// Where the action came from.
	PolicyAuditSourceConsole = "console"
	PolicyAuditSourceAPI     = "api"
)

// PolicyAudit is one business action on policies, policy configs, qos or the limits of users.
// BeforeValue and AfterValue hold JSON, nil for none.
type PolicyAudit struct {
	ID           int64          `gorm:"column:id;primaryKey;autoIncrement"`
	CreateTime   time.Time      `gorm:"column:create_time"`
	ActorID      string         `gorm:"column:actor_id"`
	ActorName    string         `gorm:"column:actor_name"`
	ActorRole    string         `gorm:"column:actor_role"`
	Source       string         `gorm:"column:source"`
	Action       string         `gorm:"column:action"`
	ResourceKind string         `gorm:"column:resource_kind"`
	ResourceName string         `gorm:"column:resource_name"`
	ClusterID    string         `gorm:"column:cluster_id"`
	WorkspaceID  string         `gorm:"column:workspace_id"`
	TeamID       string         `gorm:"column:team_id"`
	SubjectUsers pq.StringArray `gorm:"column:subject_users;type:text[]"`
	BeforeValue  *string        `gorm:"column:before_value;type:jsonb"`
	AfterValue   *string        `gorm:"column:after_value;type:jsonb"`
	Summary      string         `gorm:"column:summary"`
	TraceID      string         `gorm:"column:trace_id"`
}

// TableName sets the SQL table name for PolicyAudit.
func (PolicyAudit) TableName() string {
	return TPolicyAudit
}

// PolicyAuditFilter selects audits for ListPolicyAudits. Zero-valued fields are ignored.
type PolicyAuditFilter struct {
	Workspace string
	Team      string
	// Subject matches the audits whose subject users include the user.
	Subject string
	Actor   string
	Actions []string
	Source  string
	Since   time.Time
	Until   time.Time
	Offset  int
	Limit   int
}

// InsertPolicyAudit stores one audit and sets its ID.
func (c *Client) InsertPolicyAudit(ctx context.Context, audit *PolicyAudit) error {
	if audit == nil {
		return commonerrors.NewBadRequest("the input is empty")
	}
	db, err := c.GetGormDB()
	if err != nil {
		return err
	}
	return db.WithContext(ctx).Create(audit).Error
}

// GetPolicyAudit fetches an audit by id. It returns gorm.ErrRecordNotFound when there is none.
func (c *Client) GetPolicyAudit(ctx context.Context, id int64) (*PolicyAudit, error) {
	db, err := c.GetGormDB()
	if err != nil {
		return nil, err
	}
	var audit PolicyAudit
	if err = db.WithContext(ctx).Where("id = ?", id).First(&audit).Error; err != nil {
		return nil, err
	}
	return &audit, nil
}

// policyAuditListColumns are the columns a list reads: every one but the snapshots, which only
// GetPolicyAudit returns.
var policyAuditListColumns = []string{"id", "create_time", "actor_id", "actor_name", "actor_role", "source",
	"action", "resource_kind", "resource_name", "cluster_id", "workspace_id", "team_id", "subject_users",
	"summary", "trace_id"}

// ListPolicyAudits returns one page of the audits matching filter, newest first, and the number of
// all audits matching it, without their snapshots.
func (c *Client) ListPolicyAudits(ctx context.Context, filter PolicyAuditFilter) ([]*PolicyAudit, int64, error) {
	db, err := c.GetGormDB()
	if err != nil {
		return nil, 0, err
	}
	query := db.WithContext(ctx).Model(&PolicyAudit{})
	if filter.Workspace != "" {
		query = query.Where("workspace_id = ?", filter.Workspace)
	}
	if filter.Team != "" {
		query = query.Where("team_id = ?", filter.Team)
	}
	if filter.Subject != "" {
		query = query.Where("subject_users @> ?", pq.StringArray{filter.Subject})
	}
	if filter.Actor != "" {
		query = query.Where("actor_id = ?", filter.Actor)
	}
	if len(filter.Actions) > 0 {
		query = query.Where("action IN ?", filter.Actions)
	}
	if filter.Source != "" {
		query = query.Where("source = ?", filter.Source)
	}
	if !filter.Since.IsZero() {
		query = query.Where("create_time >= ?", filter.Since)
	}
	if !filter.Until.IsZero() {
		query = query.Where("create_time <= ?", filter.Until)
	}
	var total int64
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	query = query.Select(policyAuditListColumns).Order("create_time DESC").Order("id DESC")
	if filter.Limit > 0 {
		query = query.Limit(filter.Limit)
	}
	if filter.Offset > 0 {
		query = query.Offset(filter.Offset)
	}
	var audits []*PolicyAudit
	if err = query.Find(&audits).Error; err != nil {
		return nil, 0, err
	}
	return audits, total, nil
}
