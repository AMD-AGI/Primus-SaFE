/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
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
