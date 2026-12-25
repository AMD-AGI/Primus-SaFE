/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"database/sql/driver"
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

// The records of an import change together, and only while the import has the expected job name: when one of them does not
// match or cannot be written, neither changes.
func TestUpdateImport(t *testing.T) {
	image := &model.Image{ID: 3, Tag: "repo:v1", Status: "Pending", CreatedBy: "Bob", CreatedByID: "u2"}
	job := &model.ImageImportJob{ID: 9, ImageID: 3, JobName: "job-1", Log: "denied"}
	down := errors.New("down")
	for name, tc := range map[string]struct {
		update             func(c *Client) (bool, error)
		jobQuery, imgQuery string
		jobArgs, imgArgs   []driver.Value
	}{
		"take over": {
			update: func(c *Client) (bool, error) {
				return c.TakeOverFailedImport(t.Context(), image, &model.ImageImportJob{ID: 9, SrcTag: "src:tag"}, "job-1")
			},
			jobQuery: `UPDATE "image_import_job" SET "src_tag"=\$1,"dst_name"=\$2,"os"=\$3,"arch"=\$4,"job_name"=\$5,"log"=\$6,"layer"=\$7,"created_at"=\$8 WHERE id = \$9 AND job_name = \$10`,
			jobArgs:  []driver.Value{"src:tag", "", "", "", "", "", sqlmock.AnyArg(), sqlmock.AnyArg(), 9, "job-1"},
			imgQuery: `UPDATE "image" SET .*"secret_id"=\$5.*"created_by_id"=\$8.* WHERE \(id = \$10 AND status = \$11\) AND "image"."deleted_at" IS NULL`,
			imgArgs: []driver.Value{"", "", "Pending", sqlmock.AnyArg(), "", sqlmock.AnyArg(), "Bob", "u2",
				sqlmock.AnyArg(), 3, "Failed"},
		},
		"move": {
			update: func(c *Client) (bool, error) {
				return c.UpdateImport(t.Context(), job, "job-2", "Importing")
			},
			jobQuery: `UPDATE "image_import_job" SET "job_name"=\$1,"log"=\$2 WHERE id = \$3 AND job_name = \$4`,
			jobArgs:  []driver.Value{"job-2", "denied", 9, "job-1"},
			imgQuery: `UPDATE "image" SET "status"=\$1,"updated_at"=\$2 WHERE id = \$3 AND "image"."deleted_at" IS NULL`,
			imgArgs:  []driver.Value{"Importing", sqlmock.AnyArg(), 3},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, rows := range [][]int64{{1, 1}, {0}, {1, 0}, {-1}, {1, -1}} {
				c, mock := newMockClient(t)
				mock.ExpectBegin()
				for i, n := range rows {
					exec := mock.ExpectExec([]string{tc.jobQuery, tc.imgQuery}[i]).WithArgs([][]driver.Value{tc.jobArgs, tc.imgArgs}[i]...)
					if n < 0 {
						exec.WillReturnError(down)
					} else {
						exec.WillReturnResult(sqlmock.NewResult(0, n))
					}
				}
				last := rows[len(rows)-1]
				if last == 1 {
					mock.ExpectCommit()
				} else {
					mock.ExpectRollback()
				}
				updated, err := tc.update(c)
				require.Equal(t, last < 0, errors.Is(err, down), "%v: %v", rows, err)
				require.Equal(t, last < 0, err != nil, "%v: %v", rows, err)
				require.Equal(t, last == 1, updated, "%v", rows)
				require.NoError(t, mock.ExpectationsWereMet())
			}
		})
	}
}

// An image is deleted while it has the creator it was read with, who is empty for a record without one.
func TestDeleteImageOfTheCreator(t *testing.T) {
	c, mock := newMockClient(t)
	for _, creator := range []string{"u1", ""} {
		for _, affected := range []int64{1, 0} {
			mock.ExpectExec(`UPDATE "image" SET .* WHERE \(id = \$\d+ AND COALESCE\(created_by_id, ''\) = \$\d+ AND deleted_at IS NULL\)`).
				WithArgs(sqlmock.AnyArg(), "admin", sqlmock.AnyArg(), 3, creator).WillReturnResult(sqlmock.NewResult(0, affected))
			deleted, err := c.DeleteImage(t.Context(), &model.Image{ID: 3, CreatedByID: creator}, "admin")
			require.NoError(t, err)
			require.Equal(t, affected == 1, deleted)
		}
	}
	mock.ExpectExec(`UPDATE "image"`).WillReturnError(errors.New("down"))
	_, err := c.DeleteImage(t.Context(), &model.Image{ID: 3}, "admin")
	require.ErrorContains(t, err, "down")
	require.NoError(t, mock.ExpectationsWereMet())
}

// The progress of an import changes its layers only, while the import has the job name it was read with.
func TestUpdateImageImportJobStoresTheLayers(t *testing.T) {
	c, mock := newMockClient(t)
	job := &model.ImageImportJob{ID: 9, SrcTag: "src:tag", JobName: "job-1", Layer: model.ExtType{"sha256:a": 1}}
	query := `UPDATE "image_import_job" SET "layer"=\$1 WHERE id = \$2 AND job_name = \$3`
	mock.ExpectExec(query).WithArgs(sqlmock.AnyArg(), 9, "job-1").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, c.UpdateImageImportJob(t.Context(), job))
	mock.ExpectExec(query).WillReturnError(errors.New("down"))
	require.ErrorContains(t, c.UpdateImageImportJob(t.Context(), job), "down")
	require.NoError(t, mock.ExpectationsWereMet())
}
