/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alert is the topic of the alert center's notifications. Each notification is one delivery: an alert in
// one state, to one NotificationChannel or one e-mail recipient, rendered when it is submitted. It is sent once,
// and its outcome is recorded on it, which the alert center lists as the delivery records.
package alert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// Kinds of delivery.
const (
	KindAlert = "alert"
	KindTest  = "test"
)

// Delivery is the data of an alert notification.
type Delivery struct {
	Kind string `json:"kind"`
	// AlertID is the alert's id in the alert center, <cluster>.<object name without its prefix>.
	AlertID string `json:"alertId"`
	// State is firing or resolved.
	State string `json:"state"`
	// Channel is the NotificationChannel; empty for an e-mail to a workload's owner or a workspace manager.
	Channel     string                     `json:"channel,omitempty"`
	ChannelType v1.NotificationChannelType `json:"channelType"`
	// URLSecret is the Secret key of a Teams or webhook channel's address, read when the notification is sent.
	URLSecret  *v1.SecretKeyReference        `json:"urlSecret,omitempty"`
	Recipients []string                      `json:"recipients,omitempty"`
	Format     v1.NotificationTemplateFormat `json:"format"`
	Title      string                        `json:"title"`
	Body       string                        `json:"body"`
	// StatusCode and Attempts are the outcome of an HTTP delivery.
	StatusCode int `json:"statusCode,omitempty"`
	Attempts   int `json:"attempts,omitempty"`
}

// URLResolver reads a channel's address from its Secret. It is set by the process that sends.
var URLResolver func(ctx context.Context, ref v1.SecretKeyReference) (string, error)

// Topic builds the message of a delivery.
type Topic struct{}

func (t *Topic) Name() string { return model.TopicAlert }

// RecordsDelivery marks the topic's notifications as delivery records.
func (t *Topic) RecordsDelivery() {}

// Filter accepts a delivery with a destination.
func (t *Topic) Filter(data map[string]interface{}) bool {
	d, err := decode(data)
	return err == nil && (d.URLSecret != nil || len(d.Recipients) > 0)
}

func decode(data map[string]interface{}) (*Delivery, error) {
	d := &Delivery{}
	if err := commonutils.TransMapToStruct(data, d); err != nil {
		return nil, fmt.Errorf("failed to convert data to a delivery: %w", err)
	}
	return d, nil
}

// BuildMessage builds the one message of a delivery: a post to the channel's address, or an e-mail.
func (t *Topic) BuildMessage(ctx context.Context, data map[string]interface{}) ([]*model.Message, error) {
	d, err := decode(data)
	if err != nil {
		return nil, err
	}
	if d.URLSecret != nil {
		if URLResolver == nil {
			return nil, fmt.Errorf("no reader of the channel's Secret in this process")
		}
		url, err := URLResolver(ctx, *d.URLSecret)
		if err != nil {
			return nil, fmt.Errorf("read the address of channel %s: %w", d.Channel, err)
		}
		return []*model.Message{{HTTP: &model.HTTPMessage{URL: url, ContentType: alerting.ContentType(d.Format), Body: d.Body}}}, nil
	}
	if len(d.Recipients) == 0 {
		return nil, fmt.Errorf("a delivery without a destination")
	}
	return []*model.Message{{Email: &model.EmailMessage{To: d.Recipients, Title: d.Title, Content: d.Body}}}, nil
}

// UID is the uid of a delivery: the same for the same alert firing (startsAt), state and destination, so a
// delivery is submitted once however often the alert is seen. It is a hash, since the parts can be longer than the
// column.
func UID(alertID string, startsAt time.Time, state, destination string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s", alertID, startsAt.Unix(), state, destination)))
	return hex.EncodeToString(h[:])[:40]
}

// Submit stores a delivery for the notification manager to send; one with its uid is stored once.
func Submit(ctx context.Context, db interface {
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
}, uid string, d *Delivery, now time.Time) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	ext := dbmodel.ExtType{}
	if err := json.Unmarshal(raw, &ext); err != nil {
		return err
	}
	return db.SubmitNotification(ctx, &dbmodel.Notification{
		Topic:     model.TopicAlert,
		UID:       uid,
		Data:      ext,
		CreatedAt: now,
		Kind:      d.Kind,
		Name:      alerting.Truncate(d.AlertID, 128),
		Channel:   alerting.Truncate(d.Channel, 253),
	})
}
