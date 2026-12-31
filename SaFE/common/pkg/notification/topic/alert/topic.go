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
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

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
	// KindFault tells of a Fault, or of a FaultRule that makes too many; it has no alert id.
	KindFault = "fault"
)

// What the owner of a workload is told.
const (
	// NoticeStillRunning: the workload runs on a node that has had a fault for a while.
	NoticeStillRunning = "StillRunning"
	// NoticeEndedByPlatform: the platform ended the workload.
	NoticeEndedByPlatform = "EndedByPlatform"
	// NoticeFailedOnNode: the workload failed on its own while its node had a critical fault.
	NoticeFailedOnNode = "FailedOnNode"
)

// StatusMerged is the outcome of a delivery whose alert went out in another alert's notification.
const StatusMerged = "merged"

// Delivery is the data of an alert notification.
type Delivery struct {
	Kind string `json:"kind"`
	// AlertID is the alert's id in the alert center, <cluster>.<object name without its prefix>.
	AlertID string `json:"alertId"`
	// State is firing or resolved.
	State string `json:"state"`
	// Firing identifies the firing of the alert the delivery is for (FiringKey), so a resolved is sent where its
	// firing went.
	Firing string `json:"firing,omitempty"`
	// Destination is the destination in the uid: channel/<name> or email/<address>.
	Destination string `json:"destination,omitempty"`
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
	// Alerts are the ids of every alert a merged notification tells of, its own first.
	Alerts []string `json:"alerts,omitempty"`
	// FaultID is the Fault a fault delivery is about.
	FaultID string `json:"faultId,omitempty"`
	// WorkloadID is the workload whose owner a fault delivery is for, and Notice what the owner is told.
	WorkloadID string `json:"workloadId,omitempty"`
	Notice     string `json:"notice,omitempty"`
	// MergedInto is the id of the alert, or the fault, whose notification told of this one.
	MergedInto string `json:"mergedInto,omitempty"`
}

// URLResolver reads a channel's address from its Secret. It is set by the process that sends.
var URLResolver func(ctx context.Context, ref v1.SecretKeyReference) (string, error)

// Topic builds the message of a delivery.
type Topic struct{}

// Name is the topic's name in the notification table.
func (t *Topic) Name() string { return model.TopicAlert }

// RecordsDelivery marks the topic's notifications as delivery records.
func (t *Topic) RecordsDelivery() {}

// Filter accepts a delivery with a destination.
func (t *Topic) Filter(data map[string]interface{}) bool {
	d, err := Decode(data)
	return err == nil && (d.URLSecret != nil || len(d.Recipients) > 0)
}

// Decode reads a notification's data as a delivery.
func Decode(data map[string]interface{}) (*Delivery, error) {
	d := &Delivery{}
	if err := commonutils.TransMapToStruct(data, d); err != nil {
		return nil, fmt.Errorf("failed to convert data to a delivery: %w", err)
	}
	return d, nil
}

// BuildMessage builds the one message of a delivery: a post to the channel's address, or an e-mail.
func (t *Topic) BuildMessage(ctx context.Context, data map[string]interface{}) ([]*model.Message, error) {
	d, err := Decode(data)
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

// FiringKey identifies one firing of an alert: the id of its row in alert_events (the Alert's firingId), which is
// new for every firing, also one that resolved and fired again with the same startsAt, and never goes back, with its
// startsAt, which a firing keeps, so a data plane whose alert_events starts again and reuses an id is a new firing.
// A data plane that gives no firingId is keyed by startsAt and count, which retention can lower.
func FiringKey(firingID int64, startsAt time.Time, count int64) string {
	if firingID > 0 {
		return fmt.Sprintf("row/%d/%d", firingID, startsAt.Unix())
	}
	return fmt.Sprintf("%d/%d", startsAt.Unix(), count)
}

// UID is the uid of a delivery: the same for the same firing (FiringKey), state and destination, so a delivery is
// submitted once however often the alert is seen. It is a hash, since the parts can be longer than the column.
func UID(alertID, firing, state, destination string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s", alertID, firing, state, destination)))
	return hex.EncodeToString(h[:])[:40]
}

type submitter interface {
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
}

// Submit stores a delivery for the notification manager to send; one with its uid is stored once, the unique index
// of the alert topic's uids settling two submissions at once.
func Submit(ctx context.Context, db submitter, uid string, d *Delivery, now time.Time) error {
	n, err := record(uid, d, now)
	if err != nil {
		return err
	}
	return stored(db.SubmitNotification(ctx, n))
}

type creator interface {
	CreateNotification(ctx context.Context, data *dbmodel.Notification) (bool, error)
}

// SubmitNew stores a delivery as Submit does, and reports whether this call stored it: false when a delivery with
// its uid was there, as one stored by another dispatcher over the same table.
func SubmitNew(ctx context.Context, db creator, uid string, d *Delivery, now time.Time) (bool, error) {
	n, err := record(uid, d, now)
	if err != nil {
		return false, err
	}
	created, err := db.CreateNotification(ctx, n)
	if isDuplicate(err) {
		return false, nil
	}
	return created, err
}

// SubmitMerged stores, as already processed, the delivery of an alert that went out in the notification of
// d.MergedInto, so the alert is known to have been told to the destination and is not sent on its own.
func SubmitMerged(ctx context.Context, db submitter, uid string, d *Delivery, now time.Time) error {
	n, err := record(uid, d, now)
	if err != nil {
		return err
	}
	n.SentAt, n.Status = now, StatusMerged
	return stored(db.SubmitNotification(ctx, n))
}

// record is a delivery as a row of the notification table.
func record(uid string, d *Delivery, now time.Time) (*dbmodel.Notification, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	ext := dbmodel.ExtType{}
	if err := json.Unmarshal(raw, &ext); err != nil {
		return nil, err
	}
	name := d.AlertID
	if d.Kind == KindFault {
		name = d.FaultID
	}
	return &dbmodel.Notification{
		Topic:     model.TopicAlert,
		UID:       uid,
		Data:      ext,
		CreatedAt: now,
		Kind:      d.Kind,
		Name:      alerting.Truncate(name, 128),
		Channel:   alerting.Truncate(d.Channel, 253),
	}, nil
}

// stored is err of a submission, nil when the database refused a second row of its uid: it is stored already.
func stored(err error) error {
	if isDuplicate(err) {
		return nil
	}
	return err
}

// isDuplicate reports whether err is the database refusing a second row of a unique key.
func isDuplicate(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
