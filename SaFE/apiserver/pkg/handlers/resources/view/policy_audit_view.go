/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"encoding/json"
	"time"

	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// MaxPolicyAuditLimit bounds one page of policy audits.
const MaxPolicyAuditLimit = 500

// PolicyAuditItem is one policy audit. Before and After are only filled when one audit is read.
type PolicyAuditItem struct {
	Id           int64           `json:"id"`
	CreateTime   time.Time       `json:"createTime"`
	ActorId      string          `json:"actorId"`
	ActorName    string          `json:"actorName,omitempty"`
	ActorRole    string          `json:"actorRole"`
	Source       string          `json:"source"`
	Action       string          `json:"action"`
	ResourceKind string          `json:"resourceKind"`
	ResourceName string          `json:"resourceName"`
	Cluster      string          `json:"cluster,omitempty"`
	Workspace    string          `json:"workspace,omitempty"`
	Team         string          `json:"team,omitempty"`
	SubjectUsers []string        `json:"subjectUsers"`
	Summary      string          `json:"summary,omitempty"`
	TraceId      string          `json:"traceId,omitempty"`
	Before       json.RawMessage `json:"before,omitempty"`
	After        json.RawMessage `json:"after,omitempty"`
}

// ListPolicyAuditResponse is one page of policy audits and the number of all that match.
type ListPolicyAuditResponse struct {
	TotalCount int64             `json:"totalCount"`
	Items      []PolicyAuditItem `json:"items"`
}

// NewPolicyAuditItem copies an audit into the API response, with its values when withValues is set.
func NewPolicyAuditItem(a *dbclient.PolicyAudit, withValues bool) PolicyAuditItem {
	item := PolicyAuditItem{
		Id:           a.ID,
		CreateTime:   a.CreateTime,
		ActorId:      a.ActorID,
		ActorName:    a.ActorName,
		ActorRole:    a.ActorRole,
		Source:       a.Source,
		Action:       a.Action,
		ResourceKind: a.ResourceKind,
		ResourceName: a.ResourceName,
		Cluster:      a.ClusterID,
		Workspace:    a.WorkspaceID,
		Team:         a.TeamID,
		SubjectUsers: []string(a.SubjectUsers),
		Summary:      a.Summary,
		TraceId:      a.TraceID,
	}
	if item.SubjectUsers == nil {
		item.SubjectUsers = []string{}
	}
	if withValues {
		if a.BeforeValue != nil {
			item.Before = json.RawMessage(*a.BeforeValue)
		}
		if a.AfterValue != nil {
			item.After = json.RawMessage(*a.AfterValue)
		}
	}
	return item
}
