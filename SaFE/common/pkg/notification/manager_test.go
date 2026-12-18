/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package notification

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/channel"
	nModel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic"
)

type fakeStore struct {
	mu          sync.Mutex
	unprocessed []*model.Notification
	updated     []*model.Notification
	updateErr   error
}

func (f *fakeStore) SubmitNotification(context.Context, *model.Notification) error { return nil }
func (f *fakeStore) ListUnprocessedNotifications(context.Context) ([]*model.Notification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*model.Notification(nil), f.unprocessed...), nil
}
func (f *fakeStore) UpdateNotification(_ context.Context, n *model.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, n)
	return f.updateErr
}

func (f *fakeStore) byID(id int32) *model.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.updated {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// fakeChannel answers with err and sets the HTTP outcome of the message; a message to block waits for release.
type fakeChannel struct {
	name    string
	err     error
	mu      sync.Mutex
	sent    int
	order   []string
	block   string
	release chan struct{}
	noLimit bool
}

func (c *fakeChannel) Init(channel.Config) error { return nil }
func (c *fakeChannel) Name() string              { return c.name }
func (c *fakeChannel) Send(ctx context.Context, msg *nModel.Message) error {
	if _, ok := ctx.Deadline(); !ok {
		c.mu.Lock()
		c.noLimit = true
		c.mu.Unlock()
	}
	if msg.HTTP != nil && c.block != "" && msg.HTTP.URL == c.block {
		<-c.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent++
	if msg.HTTP != nil {
		c.order = append(c.order, msg.HTTP.Body)
		msg.HTTP.StatusCode, msg.HTTP.Attempts = 503, 3
	}
	return c.err
}

// recorderTopic builds one HTTP message to the data's url with its body, or fails.
type recorderTopic struct{ err error }

func (r *recorderTopic) Name() string                       { return "rec" }
func (r *recorderTopic) Filter(map[string]interface{}) bool { return true }
func (r *recorderTopic) RecordsDelivery()                   {}
func (r *recorderTopic) BuildMessage(_ context.Context, data map[string]interface{}) ([]*nModel.Message, error) {
	if r.err != nil {
		return nil, r.err
	}
	url, _ := data["url"].(string)
	if url == "" {
		url = "https://x"
	}
	body, _ := data["body"].(string)
	return []*nModel.Message{{HTTP: &nModel.HTTPMessage{URL: url, Body: body}}}, nil
}

var _ topic.Recorder = &recorderTopic{}

// otherTopic is a topic that is not a delivery record, whose messages cannot be built.
type otherTopic struct{}

func (o *otherTopic) Name() string                       { return "other" }
func (o *otherTopic) Filter(map[string]interface{}) bool { return true }
func (o *otherTopic) BuildMessage(context.Context, map[string]interface{}) ([]*nModel.Message, error) {
	return nil, errors.New("cannot build")
}

// listen runs one round and waits for the work it handed out.
func listen(t *testing.T, m *Manager) {
	t.Helper()
	require.NoError(t, m.listenNotifications(context.Background()))
	m.running.Wait()
}

// A delivery record is sent once: a failure is recorded on it and the next ones are still sent.
func TestDeliveryRecordsAreSentOnce(t *testing.T) {
	failing := &fakeChannel{name: nModel.ChannelHTTP, err: errors.New("status 503")}
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}, {ID: 2, Topic: "rec"}}}
	m := &Manager{channels: map[string]channel.Channel{nModel.ChannelHTTP: failing},
		topics: map[string]topic.Topic{"rec": &recorderTopic{}}, dbClient: db}
	listen(t, m)
	require.Len(t, db.updated, 2)
	n := db.byID(1)
	assert.Equal(t, []string{DeliveryFailed, "status 503", nModel.ChannelHTTP}, []string{n.Status, n.Error, n.Method})
	assert.Equal(t, 503, n.Data["statusCode"])
	assert.Equal(t, 3, n.Data["attempts"])
	assert.False(t, n.SentAt.IsZero())
	assert.Equal(t, 2, failing.sent)

	failing.err = nil
	db = &fakeStore{unprocessed: []*model.Notification{{ID: 3, Topic: "rec", Data: model.ExtType{"kept": true}}}}
	m.dbClient = db
	listen(t, m)
	assert.Equal(t, DeliverySent, db.updated[0].Status)
	assert.Equal(t, true, db.updated[0].Data["kept"])
}

// A message that cannot be built, or a channel that is not configured, fails the record; an update that fails ends
// that destination's queue, and the listing itself failing is the round's error.
func TestDeliveryFailures(t *testing.T) {
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}}}
	m := &Manager{channels: map[string]channel.Channel{}, topics: map[string]topic.Topic{"rec": &recorderTopic{err: errors.New("no secret")}},
		dbClient: db}
	listen(t, m)
	assert.Equal(t, "no secret", db.updated[0].Error)

	db = &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec", Data: model.ExtType{"destination": "d"}},
		{ID: 2, Topic: "rec", Data: model.ExtType{"destination": "d"}}}, updateErr: errors.New("down")}
	m = &Manager{channels: map[string]channel.Channel{}, topics: map[string]topic.Topic{"rec": &recorderTopic{}}, dbClient: db}
	listen(t, m)
	require.Len(t, db.updated, 1, "the queue stops at the record that could not be updated")
	assert.Equal(t, "no http channel is configured", db.updated[0].Error)
	assert.Error(t, (&Manager{dbClient: &failingList{}}).listenNotifications(context.Background()))
}

// failingList is a store whose listing fails.
type failingList struct{ fakeStore }

func (*failingList) ListUnprocessedNotifications(context.Context) ([]*model.Notification, error) {
	return nil, errors.New("down")
}

// A destination that does not answer holds only its own records, and not the next rounds: they hand out what came
// in meanwhile, for other destinations, while it is still sending. Its records go in the order they were submitted,
// and none is handed out twice although the listing shows them until they are sent. A notification of another topic
// that fails holds nothing, and each send has a deadline.
func TestDeliveriesGoPerDestination(t *testing.T) {
	ch := &fakeChannel{name: nModel.ChannelHTTP, block: "https://slow", release: make(chan struct{})}
	rec := func(id int32, destination, url, body string) *model.Notification {
		return &model.Notification{ID: id, Topic: "rec", Data: model.ExtType{"destination": destination, "url": url, "body": body}}
	}
	db := &fakeStore{unprocessed: []*model.Notification{
		{ID: 1, Topic: "other"},
		rec(2, "channel/slow", "https://slow", "slow-firing"),
		rec(3, "channel/a", "https://a", "a-firing"),
		rec(4, "channel/slow", "https://slow2", "slow-resolved"),
		rec(5, "channel/a", "https://a", "a-resolved"),
	}}
	m := &Manager{channels: map[string]channel.Channel{nModel.ChannelHTTP: ch},
		topics: map[string]topic.Topic{"rec": &recorderTopic{}, "other": &otherTopic{}}, dbClient: db}
	require.NoError(t, m.listenNotifications(context.Background()), "a round does not wait for its deliveries")
	require.Eventually(t, func() bool { return db.byID(5) != nil }, 5*time.Second, 10*time.Millisecond,
		"a's records wait for the slow destination")
	assert.Nil(t, db.byID(4), "the slow destination's second record went before its first")

	db.mu.Lock()
	db.unprocessed = append(db.unprocessed, rec(6, "channel/b", "https://b", "b-firing"))
	db.mu.Unlock()
	require.NoError(t, m.listenNotifications(context.Background()))
	require.Eventually(t, func() bool { return db.byID(6) != nil }, 5*time.Second, 10*time.Millisecond,
		"a record that came in later waits for the slow destination")

	close(ch.release)
	m.running.Wait()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	assert.Equal(t, []string{"a-firing", "a-resolved", "b-firing", "slow-firing", "slow-resolved"}, ch.order,
		"each record once, the slow destination's in order")
	assert.False(t, ch.noLimit, "a send without a deadline")
	assert.Equal(t, "channel/x", destinationOf(&model.Notification{Channel: "x"}))
	assert.Equal(t, "record/9", destinationOf(&model.Notification{ID: 9}))
}

// flakyOthers is a topic that is not a delivery record, whose messages fail to build while fail is set.
type flakyOthers struct {
	mu   sync.Mutex
	fail bool
}

func (o *flakyOthers) Name() string                       { return "other" }
func (o *flakyOthers) Filter(map[string]interface{}) bool { return true }
func (o *flakyOthers) BuildMessage(_ context.Context, data map[string]interface{}) ([]*nModel.Message, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail {
		return nil, errors.New("smtp down")
	}
	return nil, nil
}

// A notification whose send failed, and those behind it, are handed out again by the next round; so is a delivery
// record whose update failed, with the rest of its destination's queue. One recorded is not handed out again while
// the listing still shows it.
func TestFailedNotificationsAreHandedOutAgain(t *testing.T) {
	others := &flakyOthers{fail: true}
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "other"}, {ID: 2, Topic: "other"}}}
	m := &Manager{channels: map[string]channel.Channel{}, topics: map[string]topic.Topic{"other": others}, dbClient: db}
	listen(t, m)
	assert.Empty(t, db.updated, "nothing was sent")
	others.mu.Lock()
	others.fail = false
	others.mu.Unlock()
	listen(t, m)
	assert.NotNil(t, db.byID(1), "the failed one again")
	assert.NotNil(t, db.byID(2), "the one behind it")
	listen(t, m)
	assert.Len(t, db.updated, 2, "a recorded one is not handed out twice while it is still listed")

	ch := &fakeChannel{name: nModel.ChannelHTTP}
	rec := func(id int32) *model.Notification {
		return &model.Notification{ID: id, Topic: "rec", Data: model.ExtType{"destination": "channel/a", "body": fmt.Sprint(id)}}
	}
	db = &fakeStore{unprocessed: []*model.Notification{rec(1), rec(2)}, updateErr: errors.New("down")}
	m = &Manager{channels: map[string]channel.Channel{nModel.ChannelHTTP: ch}, topics: map[string]topic.Topic{"rec": &recorderTopic{}},
		dbClient: db}
	listen(t, m)
	db.mu.Lock()
	db.updateErr, db.updated = nil, nil
	db.mu.Unlock()
	listen(t, m)
	assert.NotNil(t, db.byID(1), "the record whose update failed is handed out again")
	assert.NotNil(t, db.byID(2), "with the rest of its destination's queue")
}

// stuckChannel never answers and ignores the context, as a direct SMTP send does.
type stuckChannel struct{ fakeChannel }

func (s *stuckChannel) Send(context.Context, *nModel.Message) error { select {} }

// A send that ignores its context is given up on at the delivery's deadline, and recorded as failed.
func TestDeliveryDeadlineHoldsForAChannelThatIgnoresIt(t *testing.T) {
	saved := deliveryTimeout
	deliveryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { deliveryTimeout = saved })
	db := &fakeStore{unprocessed: []*model.Notification{{ID: 1, Topic: "rec"}}}
	m := &Manager{channels: map[string]channel.Channel{nModel.ChannelHTTP: &stuckChannel{fakeChannel{name: nModel.ChannelHTTP}}},
		topics: map[string]topic.Topic{"rec": &recorderTopic{}}, dbClient: db}
	listen(t, m)
	require.Len(t, db.updated, 1)
	assert.Equal(t, DeliveryFailed, db.updated[0].Status)
	assert.Contains(t, db.updated[0].Error, "no answer within")
	assert.NotContains(t, db.updated[0].Data, "statusCode", "nothing is read from a send given up on")
}
