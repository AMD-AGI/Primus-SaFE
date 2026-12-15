/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package client

import (
	"context"
	"errors"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/dal"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"gorm.io/gorm"
)

// SubmitNotification submits a notification to be processed and sent.
func (c *Client) SubmitNotification(ctx context.Context, data *model.Notification) error {
	q := dal.Use(c.gorm).Notification
	existNotification, err := q.WithContext(ctx).Where(q.UID.Eq(data.UID), q.Topic.Eq(data.Topic)).First()
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if existNotification != nil {
		// Notification already exists
		return nil
	}
	return q.WithContext(ctx).Create(data)
}

// UpdateNotification records that a notification was processed: when, and for a delivery record its outcome
// and the data it was sent with.
func (c *Client) UpdateNotification(ctx context.Context, data *model.Notification) error {
	q := dal.Use(c.gorm).Notification
	updates := map[string]interface{}{"sent_at": data.SentAt}
	if data.Status != "" {
		updates["status"], updates["method"], updates["error"], updates["data"] = data.Status, data.Method, data.Error, data.Data
	}
	_, err := q.WithContext(ctx).Where(q.ID.Eq(data.ID)).Updates(updates)
	return err
}

// NotificationExists reports whether a notification of topic with uid was submitted.
func (c *Client) NotificationExists(ctx context.Context, topic, uid string) (bool, error) {
	q := dal.Use(c.gorm).Notification
	n, err := q.WithContext(ctx).Where(q.UID.Eq(uid), q.Topic.Eq(topic)).Count()
	return n > 0, err
}

// ListUnprocessedNotifications retrieves a list of resources.
func (c *Client) ListUnprocessedNotifications(ctx context.Context) ([]*model.Notification, error) {
	q := dal.Use(c.gorm).Notification
	return q.WithContext(ctx).Where(q.SentAt.Eq(time.Time{})).Find()
}
