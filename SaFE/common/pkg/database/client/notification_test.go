/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

// A processed notification records when; a delivery record also its outcome and data.
func TestUpdateNotification(t *testing.T) {
	c, mock := newMockClient(t)
	sent := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	mock.ExpectExec(`UPDATE "notification" SET "sent_at"=\$1 WHERE "notification"."id" = \$2`).
		WithArgs(sent, 1).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, c.UpdateNotification(context.Background(), &model.Notification{ID: 1, SentAt: sent}))

	mock.ExpectExec(`UPDATE "notification" SET "data"=\$1,"error"=\$2,"method"=\$3,"sent_at"=\$4,"status"=\$5 WHERE "notification"."id" = \$6`).
		WithArgs(sqlmock.AnyArg(), "status 503", "http", sent, "failed", 2).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, c.UpdateNotification(context.Background(), &model.Notification{ID: 2, SentAt: sent, Status: "failed",
		Method: "http", Error: "status 503", Data: model.ExtType{"attempts": 3}}))
	require.NoError(t, mock.ExpectationsWereMet())
}

// CreateNotification inserts with ON CONFLICT DO NOTHING and reports whether a row was stored: none comes back when
// a unique index refused it.
func TestCreateNotification(t *testing.T) {
	c, mock := newMockClient(t)
	insert := `INSERT INTO "notification" .* ON CONFLICT DO NOTHING RETURNING "id"`
	mock.ExpectQuery(insert).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	created, err := c.CreateNotification(context.Background(), &model.Notification{Topic: "alert", UID: "uid-1"})
	require.NoError(t, err)
	require.True(t, created)

	mock.ExpectQuery(insert).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	created, err = c.CreateNotification(context.Background(), &model.Notification{Topic: "alert", UID: "uid-1"})
	require.NoError(t, err)
	require.False(t, created)

	mock.ExpectQuery(insert).WillReturnError(errors.New("down"))
	_, err = c.CreateNotification(context.Background(), &model.Notification{Topic: "alert", UID: "uid-2"})
	require.Error(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Deliveries are filtered by name, channel, kind, status and time, counted, and paged newest first; pending is one
// not sent yet.
func TestListDeliveries(t *testing.T) {
	c, mock := newMockClient(t)
	since, until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "notification" WHERE topic = \$1 AND .* AND status = \$\d AND created_at >= \$\d AND created_at < \$\d`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery(`SELECT \* FROM "notification" WHERE topic = \$1 .* ORDER BY created_at DESC,id DESC LIMIT \$\d+ OFFSET \$\d+`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "status"}).AddRow(9, "c1.ab", "failed"))
	got, total, err := c.ListDeliveries(context.Background(), "alert", DeliveryFilter{Name: "c1.ab", Channel: "teams", Kind: "alert",
		Status: "failed", Since: since, Until: until, Offset: 1, Limit: 1})
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	require.Len(t, got, 1)
	require.Equal(t, "failed", got[0].Status)

	mock.ExpectQuery(`SELECT count\(\*\) FROM "notification" WHERE topic = \$1 AND sent_at = \$2`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT \* FROM "notification" WHERE topic = \$1 AND sent_at = \$2 ORDER BY`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, _, err = c.ListDeliveries(context.Background(), "alert", DeliveryFilter{Status: "pending", Limit: 10})
	require.NoError(t, err)

	mock.ExpectQuery(`SELECT count`).WillReturnError(sqlmock.ErrCancelled)
	_, _, err = c.ListDeliveries(context.Background(), "alert", DeliveryFilter{Limit: 10})
	require.Error(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNotificationExists(t *testing.T) {
	c, mock := newMockClient(t)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "notification" WHERE "notification"."uid" = \$1 AND "notification"."topic" = \$2`).
		WithArgs("uid-1", "alert").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	ok, err := c.NotificationExists(context.Background(), "alert", "uid-1")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}

// The unprocessed notifications come in the order they were submitted; an alert's records newest first; the old
// processed ones of a topic are deleted in batches.
func TestNotificationQueries(t *testing.T) {
	c, mock := newMockClient(t)
	ctx := context.Background()
	mock.ExpectQuery(`SELECT \* FROM "notification" WHERE "notification"."sent_at" = \$1 ORDER BY "notification"."id"$`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2))
	unsent, err := c.ListUnprocessedNotifications(ctx)
	require.NoError(t, err)
	require.Len(t, unsent, 2)

	mock.ExpectQuery(`SELECT \* FROM "notification" WHERE topic = \$1 AND name = \$2 ORDER BY id DESC LIMIT \$3`).
		WithArgs("alert", "c1.abc", 50).WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(7, "c1.abc"))
	records, err := c.ListNotificationsByName(ctx, "alert", "c1.abc", 50)
	require.NoError(t, err)
	require.Len(t, records, 1)

	before, openBefore := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectExec(`DELETE FROM notification WHERE id IN \(\s*SELECT n.id FROM notification n WHERE n.topic = \$1 AND n.created_at < \$2 `+
		`AND n.sent_at <> \$3\s+AND \(n.created_at < \$4 OR COALESCE\(n.kind, ''\) NOT IN \('alert', 'fault'\) OR n.data->>'state' IS DISTINCT FROM 'firing'\s+`+
		`OR EXISTS \(SELECT 1 FROM notification r WHERE r.topic = n.topic AND r.name = n.name\s+`+
		`AND r.data->>'state' = 'resolved' AND r.data->>'firing' = n.data->>'firing'\)\)\s+LIMIT \$5\)`).
		WithArgs("alert", before, time.Time{}, openBefore, 1000).WillReturnResult(sqlmock.NewResult(0, 3))
	n, err := c.DeleteNotificationsBefore(ctx, "alert", before, openBefore, 1000)
	require.NoError(t, err)
	require.Equal(t, int64(3), n)
	require.NoError(t, mock.ExpectationsWereMet())
}
