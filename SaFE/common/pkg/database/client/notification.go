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
	"gorm.io/gorm/clause"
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

// CreateNotification stores a notification unless a unique index refuses it, as the alert topic's index of uids
// refuses a second row of a uid, and reports whether it was stored. Two submissions at once are settled by the index.
func (c *Client) CreateNotification(ctx context.Context, data *model.Notification) (bool, error) {
	res := c.gorm.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(data)
	return res.RowsAffected > 0, res.Error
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

// DeliveryFilter selects delivery records: by name (the id of the alert or the fault), channel, status (pending, sent or failed),
// kind and creation time. Zero values do not filter.
type DeliveryFilter struct {
	Name    string
	Channel string
	Status  string
	Kind    string
	Since   time.Time
	Until   time.Time
	Offset  int
	Limit   int
}

// ListDeliveries returns one page of the delivery records of topic, newest first, and how many match.
func (c *Client) ListDeliveries(ctx context.Context, topic string, f DeliveryFilter) ([]*model.Notification, int64, error) {
	db := c.gorm.WithContext(ctx).Model(&model.Notification{}).Where("topic = ?", topic)
	for column, value := range map[string]string{"name": f.Name, "channel": f.Channel, "kind": f.Kind} {
		if value != "" {
			db = db.Where(column+" = ?", value)
		}
	}
	switch f.Status {
	case "":
	case "pending":
		db = db.Where("sent_at = ?", time.Time{})
	default:
		db = db.Where("status = ?", f.Status)
	}
	if !f.Since.IsZero() {
		db = db.Where("created_at >= ?", f.Since)
	}
	if !f.Until.IsZero() {
		db = db.Where("created_at < ?", f.Until)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*model.Notification
	err := db.Order("created_at DESC").Order("id DESC").Offset(f.Offset).Limit(f.Limit).Find(&out).Error
	return out, total, err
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
		  AND (n.created_at < ? OR COALESCE(n.kind, '') NOT IN ('alert', 'fault') OR n.data->>'state' IS DISTINCT FROM 'firing'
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
