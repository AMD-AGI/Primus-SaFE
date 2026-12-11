/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Inserting stores the row and sets the id; an empty audit fails without touching the database.
func TestInsertPolicyAudit(t *testing.T) {
	c, mock := newMockClient(t)
	require.Error(t, c.InsertPolicyAudit(context.Background(), nil))

	after := `{"tier":"basic"}`
	mock.ExpectQuery(`INSERT INTO "policy_audit" \("create_time","actor_id","actor_name","actor_role","source",` +
		`"action","resource_kind","resource_name","cluster_id","workspace_id","team_id","subject_users",` +
		`"before_value","after_value","summary","trace_id"\) VALUES .* RETURNING "id"`).
		WillReturnRows(idRows(7))
	audit := &PolicyAudit{ActorID: "admin", ActorRole: PolicyAuditRoleSystemAdmin, Source: PolicyAuditSourceConsole,
		Action: "set-tier", ResourceKind: "member", ResourceName: "ws1/alice", WorkspaceID: "ws1",
		SubjectUsers: []string{"alice"}, AfterValue: &after}
	require.NoError(t, c.InsertPolicyAudit(context.Background(), audit))
	require.Equal(t, int64(7), audit.ID)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Listing counts every match, then returns one page of them newest first.
func TestListPolicyAudits(t *testing.T) {
	c, mock := newMockClient(t)
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "policy_audit" WHERE workspace_id = \$1 AND team_id = \$2 `+
		`AND subject_users @> \$3 AND actor_id = \$4 AND action IN \(\$5,\$6\) AND source = \$7 AND create_time >= \$8`).
		WithArgs("ws1", "t1", sqlmock.AnyArg(), "admin", "set-tier", "reset", PolicyAuditSourceConsole, since).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery(`SELECT "id","create_time",.*"subject_users","summary","trace_id" FROM "policy_audit" WHERE .* `+
		`ORDER BY create_time DESC,id DESC LIMIT \$9 OFFSET \$10`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "action", "subject_users"}).
			AddRow(3, "reset", "{alice}").AddRow(2, "set-tier", "{alice,bob}"))
	got, total, err := c.ListPolicyAudits(context.Background(), PolicyAuditFilter{
		Workspace: "ws1", Team: "t1", Subject: "alice", Actor: "admin", Actions: []string{"set-tier", "reset"},
		Source: PolicyAuditSourceConsole, Since: since, Offset: 1, Limit: 2})
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	require.Len(t, got, 2)
	require.Equal(t, []string{"alice", "bob"}, []string(got[1].SubjectUsers))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Getting a missing audit returns gorm.ErrRecordNotFound.
func TestGetPolicyAudit(t *testing.T) {
	c, mock := newMockClient(t)
	mock.ExpectQuery(`SELECT \* FROM "policy_audit" WHERE id = \$1`).WithArgs(int64(9), 1).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, err := c.GetPolicyAudit(context.Background(), 9)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}
