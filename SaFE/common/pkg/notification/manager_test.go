/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package notification

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/channel"
	nModel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic"
)

type fakeStore struct {
	unprocessed []*model.Notification
	updated     []*model.Notification
	updateErr   error
}

func (f *fakeStore) SubmitNotification(context.Context, *model.Notification) error { return nil }
func (f *fakeStore) ListUnprocessedNotifications(context.Context) ([]*model.Notification, error) {
	return f.unprocessed, nil
}
func (f *fakeStore) UpdateNotification(_ context.Context, n *model.Notification) error {
	f.updated = append(f.updated, n)
	return f.updateErr
}

// fakeChannel answers with err and sets the HTTP outcome of the message.
type fakeChannel struct {
	name string
	err  error
	sent int
}

func (c *fakeChannel) Init(channel.Config) error { return nil }
func (c *fakeChannel) Name() string              { return c.name }
func (c *fakeChannel) Send(_ context.Context, msg *nModel.Message) error {
	c.sent++
	if msg.HTTP != nil {
		msg.HTTP.StatusCode, msg.HTTP.Attempts = 503, 3
	}
	return c.err
}

// recorderTopic builds one HTTP message, or fails.
type recorderTopic struct{ err error }

func (r *recorderTopic) Name() string                       { return "rec" }
func (r *recorderTopic) Filter(map[string]interface{}) bool { return true }
func (r *recorderTopic) RecordsDelivery()                   {}
func (r *recorderTopic) BuildMessage(context.Context, map[string]interface{}) ([]*nModel.Message, error) {
	if r.err != nil {
		return nil, r.err
	}
	return []*nModel.Message{{HTTP: &nModel.HTTPMessage{URL: "https://x"}}}, nil
}

var _ topic.Recorder = &recorderTopic{}

// A delivery record is sent once: a failure is recorded on it and the next ones are still sent.
func TestDeliveryRecordsAreSentOnce(t *testing.T) {
	failing := &fakeChannel{name: nModel.ChannelHTTP, err: errors.New("status 503")}
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}, {ID: 2, Topic: "rec"}}}
	m := &Manager{channels: map[string]channel.Channel{nModel.ChannelHTTP: failing},
		topics: map[string]topic.Topic{"rec": &recorderTopic{}}, dbClient: db}
	require.NoError(t, m.listenNotifications(context.Background()))
	require.Len(t, db.updated, 2)
	n := db.updated[0]
	assert.Equal(t, []string{DeliveryFailed, "status 503", nModel.ChannelHTTP}, []string{n.Status, n.Error, n.Method})
	assert.Equal(t, 503, n.Data["statusCode"])
	assert.Equal(t, 3, n.Data["attempts"])
	assert.False(t, n.SentAt.IsZero())
	assert.Equal(t, 2, failing.sent)

	failing.err = nil
	db = &fakeStore{unprocessed: []*model.Notification{{ID: 3, Topic: "rec", Data: model.ExtType{"kept": true}}}}
	m.dbClient = db
	require.NoError(t, m.listenNotifications(context.Background()))
	assert.Equal(t, DeliverySent, db.updated[0].Status)
	assert.Equal(t, true, db.updated[0].Data["kept"])
}

// A message that cannot be built, or a channel that is not configured, fails the record; an update that fails
// stops the round.
func TestDeliveryFailures(t *testing.T) {
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}}}
	m := &Manager{channels: map[string]channel.Channel{}, topics: map[string]topic.Topic{"rec": &recorderTopic{err: errors.New("no secret")}},
		dbClient: db}
	require.NoError(t, m.listenNotifications(context.Background()))
	assert.Equal(t, "no secret", db.updated[0].Error)

	db = &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}}}
	m = &Manager{channels: map[string]channel.Channel{}, topics: map[string]topic.Topic{"rec": &recorderTopic{}}, dbClient: db}
	require.NoError(t, m.listenNotifications(context.Background()))
	assert.Equal(t, "no http channel is configured", db.updated[0].Error)

	db.updateErr = errors.New("down")
	assert.Error(t, m.listenNotifications(context.Background()))
}
