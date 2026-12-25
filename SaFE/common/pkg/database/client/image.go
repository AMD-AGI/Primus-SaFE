/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/dal"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

type ImageFilter struct {
	UserName string
	Tag      string
	Image    string
	OrderBy  string
	Order    string
	PageNum  int
	PageSize int
	Ready    bool
}

// UpsertImage updates an image record that has an id, and inserts one that has none. A new image whose tag a live
// record already has is an AlreadyExist error, and that record stays as it is.
func (c *Client) UpsertImage(ctx context.Context, img *model.Image) error {
	if img == nil {
		return commonerrors.NewBadRequest("the input is empty")
	}
	if img.ID == 0 {
		return c.insertImage(ctx, img)
	}
	q := dal.Use(c.gorm).Image
	exist, err := c.GetImageByTag(ctx, img.Tag)
	if err != nil {
		return err
	}
	if exist != nil {
		img.ID = exist.ID
		if err := q.WithContext(ctx).Save(img); err != nil {
			klog.ErrorS(err, "failed to upsert image", "image", img)
			return err
		}
	} else {
		if err := q.WithContext(ctx).Create(img); err != nil {
			klog.ErrorS(err, "failed to upsert image", "image", img)
			return err
		}
	}
	return nil
}

// insertImage inserts a new image record. A lock on the tag, held to the end of the transaction, makes concurrent
// inserts of one tag wait for each other.
func (c *Client) insertImage(ctx context.Context, img *model.Image) error {
	return c.gorm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "image:"+img.Tag).Error; err != nil {
			klog.ErrorS(err, "failed to lock the image tag", "tag", img.Tag)
			return err
		}
		q := dal.Use(tx).Image
		_, err := q.WithContext(ctx).Where(q.Tag.Eq(img.Tag), q.DeletedAt.IsNull()).First()
		if err == nil {
			return commonerrors.NewAlreadyExist(fmt.Sprintf("the image %s already exists", img.Tag))
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			klog.ErrorS(err, "failed to get image by tag", "tag", img.Tag)
			return err
		}
		if err = q.WithContext(ctx).Create(img); err != nil {
			klog.ErrorS(err, "failed to insert image", "tag", img.Tag)
		}
		return err
	})
}

// TakeOverFailedImage replaces the record of a failed import, which img names by its id, with img. It reports false, and
// leaves the record as it is, when the record is no longer that of a failed import.
func (c *Client) TakeOverFailedImage(ctx context.Context, img *model.Image) (bool, error) {
	// The columns are named so that an empty value, such as no secret, replaces the previous one too.
	res := c.gorm.WithContext(ctx).Model(&model.Image{}).
		Where("id = ? AND status = ?", img.ID, common.ImageImportFailedStatus).
		Select("description", "source", "status", "relation_digest", "secret_id", "created_at", "created_by", "created_by_id").
		Updates(img)
	if res.Error != nil {
		klog.ErrorS(res.Error, "failed to take over the failed image", "id", img.ID)
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetImageByTag returns the ImageByTag value.
func (c *Client) GetImageByTag(ctx context.Context, tag string) (*model.Image, error) {
	q := dal.Use(c.gorm).Image
	img, err := q.WithContext(ctx).Where(q.Tag.Eq(tag), q.DeletedAt.IsNull()).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		klog.ErrorS(err, "failed to get image by tag", "tag", tag)
		return nil, err
	}
	return img, nil
}

// SelectImages performs the SelectImages operation.
func (c *Client) SelectImages(ctx context.Context, filter *ImageFilter) ([]*model.Image, int, error) {
	q := dal.Use(c.gorm).Image
	query := q.WithContext(ctx).Where(q.DeletedAt.IsNull())
	if filter.Tag != "" {
		query = query.Where(q.Tag.Like("%" + filter.Tag + "%"))
	}
	if filter.Image != "" {
		query = query.Where(q.Tag.Like("%" + filter.Image + "%"))
	}
	if filter.UserName != "" {
		query = query.Where(q.CreatedBy.Eq(filter.UserName))
	}
	if filter.Ready {
		query = query.Where(q.Status.Eq("Ready"))
	}
	count, err := query.Count()
	if err != nil {
		klog.ErrorS(err, "failed to count images")
		return nil, 0, err
	}
	gormDB := query.UnderlyingDB()
	if filter.OrderBy != "" {
		order := filter.Order
		if order == "" {
			order = "DESC"
		}
		gormDB = gormDB.Order(fmt.Sprintf("%s %s", filter.OrderBy, order))
	}
	if filter.PageSize > 0 {
		gormDB = gormDB.Limit(filter.PageSize)
	}
	if filter.PageNum > 0 {
		gormDB = gormDB.Offset((filter.PageNum - 1) * filter.PageSize)
	}
	var images []*model.Image
	err = gormDB.Find(&images).Error
	if err != nil {
		return nil, 0, err
	}
	return images, int(count), nil
}

// GetImage returns the Image value.
func (c *Client) GetImage(ctx context.Context, imageId int32) (*model.Image, error) {
	q := dal.Use(c.gorm).Image
	img, err := q.WithContext(ctx).Where(q.ID.Eq(imageId), q.DeletedAt.IsNull()).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		klog.ErrorS(err, "failed to get image by id", "id", imageId)
		return nil, err
	}
	return img, nil
}

// DeleteImage performs a soft delete of an image and records who deleted it.
// deleted_by and deleted_at are written in a single UPDATE so the soft delete
// and the deleter attribution are atomic. Deleting an already-deleted or
// missing image is a no-op (idempotent).
func (c *Client) DeleteImage(ctx context.Context, id int32, deletedBy string) error {
	res := c.gorm.WithContext(ctx).
		Model(&model.Image{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]interface{}{"deleted_by": deletedBy, "deleted_at": time.Now()})
	if res.Error != nil {
		klog.ErrorS(res.Error, "failed to delete image by id", "id", id)
		return res.Error
	}
	return nil
}
