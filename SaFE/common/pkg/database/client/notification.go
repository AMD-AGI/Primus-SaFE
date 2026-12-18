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

// ListNotificationsByName returns the newest notifications of topic with name, at most limit of them: for the alert
// topic, the delivery records of one alert.
func (c *Client) ListNotificationsByName(ctx context.Context, topic, name string, limit int) ([]*model.Notification, error) {
	var out []*model.Notification
	err := c.gorm.WithContext(ctx).Where("topic = ? AND name = ?", topic, name).Order("id DESC").Limit(limit).Find(&out).Error
	return out, err
}

// DeleteNotificationsBefore deletes at most limit processed notifications of topic created before, and returns how
// many it deleted. A firing delivery record whose firing has no resolved one yet is kept until openBefore: the
// resolved of an alert that fires for long is sent where its firing went, which only its records tell.
func (c *Client) DeleteNotificationsBefore(ctx context.Context, topic string, before, openBefore time.Time, limit int) (int64, error) {
	res := c.gorm.WithContext(ctx).Exec(`DELETE FROM notification WHERE id IN (
		SELECT n.id FROM notification n WHERE n.topic = ? AND n.created_at < ? AND n.sent_at <> ?
		  AND (n.created_at < ? OR n.kind IS DISTINCT FROM 'alert' OR n.data->>'state' IS DISTINCT FROM 'firing'
		       OR EXISTS (SELECT 1 FROM notification r WHERE r.topic = n.topic AND r.name = n.name
		                  AND r.data->>'state' = 'resolved' AND r.data->>'firing' = n.data->>'firing'))
		LIMIT ?)`,
		topic, before, time.Time{}, openBefore, limit)
	return res.RowsAffected, res.Error
}

// ListUnprocessedNotifications returns the notifications not sent yet, in the order they were submitted, so a
// resolved is not sent before its firing.
func (c *Client) ListUnprocessedNotifications(ctx context.Context) ([]*model.Notification, error) {
	q := dal.Use(c.gorm).Notification
	return q.WithContext(ctx).Where(q.SentAt.Eq(time.Time{})).Order(q.ID).Find()
}
