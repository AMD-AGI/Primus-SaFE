/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// A new image is inserted under a lock on its tag, and only when no live record has the tag.
func TestUpsertImageInsertsANewTagOnly(t *testing.T) {
	c, mock := newMockClient(t)
	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("image:repo:v1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT .* FROM "image"`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`INSERT INTO "image"`).WillReturnRows(idRows(3))
	mock.ExpectCommit()
	image := &model.Image{Tag: "repo:v1", CreatedByID: "u1"}
	require.NoError(t, c.UpsertImage(t.Context(), image))
	require.Equal(t, int32(3), image.ID)
	require.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT .* FROM "image"`).WillReturnRows(sqlmock.NewRows([]string{"id", "created_by_id"}).AddRow(3, "u1"))
	mock.ExpectRollback()
	err := c.UpsertImage(t.Context(), &model.Image{Tag: "repo:v1", CreatedByID: "u2"})
	require.True(t, commonerrors.IsAlreadyExist(err), "%v", err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// An image with an id is saved over its record.
func TestUpsertImageSavesAKnownImage(t *testing.T) {
	c, mock := newMockClient(t)
	mock.ExpectQuery(`SELECT .* FROM "image"`).WillReturnRows(idRows(3))
	mock.ExpectQuery(`INSERT INTO "image" .* ON CONFLICT \("id"\) DO UPDATE`).WillReturnRows(idRows(3))
	require.NoError(t, c.UpsertImage(t.Context(), &model.Image{ID: 3, Tag: "repo:v1", Status: "Ready"}))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Only the record of a failed import is taken over, and the previous secret does not stay on it.
func TestTakeOverFailedImage(t *testing.T) {
	c, mock := newMockClient(t)
	image := &model.Image{ID: 3, Tag: "repo:v1", Status: "Pending", CreatedBy: "Bob", CreatedByID: "u2"}
	for _, affected := range []int64{1, 0} {
		mock.ExpectExec(`UPDATE "image" SET .*"secret_id"=.*"created_by_id"=.* WHERE \(id = \$\d+ AND status = \$\d+\) AND "image"."deleted_at" IS NULL`).
			WillReturnResult(sqlmock.NewResult(0, affected))
		takenOver, err := c.TakeOverFailedImage(t.Context(), image)
		require.NoError(t, err)
		require.Equal(t, affected == 1, takenOver)
	}
	mock.ExpectExec(`UPDATE "image"`).WillReturnError(errors.New("down"))
	takenOver, err := c.TakeOverFailedImage(t.Context(), image)
	require.ErrorContains(t, err, "down")
	require.False(t, takenOver)
	require.NoError(t, mock.ExpectationsWereMet())
}
