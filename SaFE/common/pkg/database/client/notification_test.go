/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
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

func TestNotificationExists(t *testing.T) {
	c, mock := newMockClient(t)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "notification" WHERE "notification"."uid" = \$1 AND "notification"."topic" = \$2`).
		WithArgs("uid-1", "alert").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	ok, err := c.NotificationExists(context.Background(), "alert", "uid-1")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}
