/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/dal"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

// GetImageImportJobByJobName returns the ImageImportJobByJobName value.
func (c *Client) GetImageImportJobByJobName(ctx context.Context, jobName string) (*model.ImageImportJob, error) {
	q := dal.Use(c.gorm).ImageImportJob
	item, err := q.WithContext(ctx).Where(q.JobName.Eq(jobName)).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get image import job by job name %s: %w", jobName, err)
	}
	return item, nil
}

// GetImageImportJobByTag returns the ImageImportJobByTag value.
func (c *Client) GetImageImportJobByTag(ctx context.Context, tag string) (*model.ImageImportJob, error) {
	q := dal.Use(c.gorm).ImageImportJob
	item, err := q.WithContext(ctx).Where(q.DstName.Eq(tag)).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get image import job by tag %s: %w", tag, err)
	}
	return item, nil
}

// GetImageImportJobByID returns the ImageImportJobByID value.
func (c *Client) GetImageImportJobByID(ctx context.Context, id int32) (*model.ImageImportJob, error) {
	q := dal.Use(c.gorm).ImageImportJob
	item, err := q.WithContext(ctx).Where(q.ID.Eq(id)).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get image import job by id %d: %w", id, err)
	}
	return item, nil
}

// UpsertImageImportJob performs the UpsertImageImportJob operation.
func (c *Client) UpsertImageImportJob(ctx context.Context, job *model.ImageImportJob) error {
	exist, err := c.GetImageImportJobByID(ctx, job.ID)
	if err != nil {
		return err
	}
	if exist == nil {
		// insert
		if err := dal.Use(c.gorm).ImageImportJob.WithContext(ctx).Create(job); err != nil {
			return fmt.Errorf("failed to insert image import job %v: %w", job, err)
		}
	} else {
		// update
		job.ID = exist.ID
		if err := dal.Use(c.gorm).ImageImportJob.WithContext(ctx).Save(job); err != nil {
			return fmt.Errorf("failed to update image import job %v: %w", job, err)
		}
	}
	return nil
}

// GetImportImageByImageID returns the ImportImageByImageID value.
func (c *Client) GetImportImageByImageID(ctx context.Context, imageID int32) (*model.ImageImportJob, error) {
	q := dal.Use(c.gorm).ImageImportJob
	item, err := q.WithContext(ctx).Where(q.ImageID.Eq(imageID)).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get import image by image id %d: %w", imageID, err)
	}
	return item, nil
}

// UpdateImageImportJob stores the layers of job, the progress of an import, while the import has the job name of job.
func (c *Client) UpdateImageImportJob(ctx context.Context, job *model.ImageImportJob) error {
	err := c.gorm.WithContext(ctx).Model(&model.ImageImportJob{}).Where("id = ? AND job_name = ?", job.ID, job.JobName).
		Select("layer").Updates(job).Error
	if err != nil {
		return fmt.Errorf("failed to update image import job %v: %w", job, err)
	}
	return nil
}

// TakeOverFailedImport replaces the records of a failed import, which image and job name by their ids, with image and
// job. It reports false, and changes nothing, when the import no longer has the job name failedJobName or is not failed.
func (c *Client) TakeOverFailedImport(ctx context.Context, image *model.Image, job *model.ImageImportJob, failedJobName string) (bool, error) {
	// The columns are named so that an empty value, such as no secret, replaces the previous one too.
	return c.updateImport(ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.ImageImportJob{}).Where("id = ? AND job_name = ?", job.ID, failedJobName).
			Select("src_tag", "dst_name", "os", "arch", "job_name", "log", "layer", "created_at").Updates(job)
	}, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.Image{}).Where("id = ? AND status = ?", image.ID, common.ImageImportFailedStatus).
			Select("description", "source", "status", "relation_digest", "secret_id", "created_at", "created_by", "created_by_id").
			Updates(image)
	})
}

// UpdateImport stores the log of job, a new job name, and the status of the image. It reports false, and changes
// nothing, when the image is deleted or the import no longer has the job name that job has.
func (c *Client) UpdateImport(ctx context.Context, job *model.ImageImportJob, jobName, status string) (bool, error) {
	return c.updateImport(ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.ImageImportJob{}).Where("id = ? AND job_name = ?", job.ID, job.JobName).
			Updates(map[string]interface{}{"job_name": jobName, "log": job.Log})
	}, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.Image{}).Where("id = ?", job.ImageID).Update("status", status)
	})
}

// updateImport updates the job record of an import and then its image in one transaction. It reports false, and changes
// neither, when one of the updates matches no record.
func (c *Client) updateImport(ctx context.Context, updateJob, updateImage func(tx *gorm.DB) *gorm.DB) (bool, error) {
	errNoMatch := errors.New("no record matches")
	err := c.gorm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, update := range []func(tx *gorm.DB) *gorm.DB{updateJob, updateImage} {
			if res := update(tx); res.Error != nil {
				return fmt.Errorf("failed to update the import of an image: %w", res.Error)
			} else if res.RowsAffected == 0 {
				return errNoMatch
			}
		}
		return nil
	})
	if errors.Is(err, errNoMatch) {
		return false, nil
	}
	return err == nil, err
}

// DeleteImageImportJob hard-deletes an import job record by id. The
// image_import_job table has no soft-delete column, so this is a hard delete;
// it is used to fully clean up an imported image on deletion.
func (c *Client) DeleteImageImportJob(ctx context.Context, id int32) error {
	q := dal.Use(c.gorm).ImageImportJob
	if _, err := q.WithContext(ctx).Where(q.ID.Eq(id)).Delete(); err != nil {
		return fmt.Errorf("failed to delete image import job %d: %w", id, err)
	}
	return nil
}
