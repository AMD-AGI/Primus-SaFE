/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
)

func asData(t *testing.T, d *Delivery) map[string]interface{} {
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	out := map[string]interface{}{}
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

var teamsSecret = &v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "url"}

func withResolver(t *testing.T, fn func(context.Context, v1.SecretKeyReference) (string, error)) {
	saved := URLResolver
	URLResolver = fn
	t.Cleanup(func() { URLResolver = saved })
}

func TestBuildMessage(t *testing.T) {
	topic := &Topic{}
	assert.Equal(t, model.TopicAlert, topic.Name())
	topic.RecordsDelivery()
	withResolver(t, func(_ context.Context, ref v1.SecretKeyReference) (string, error) {
		assert.Equal(t, *teamsSecret, ref)
		return "https://teams.example/hook", nil
	})
	post := asData(t, &Delivery{Channel: "teams-infra", ChannelType: v1.NotificationChannelTeams, URLSecret: teamsSecret,
		Format: v1.NotificationTemplateJSON, Body: `{"a":1}`})
	assert.True(t, topic.Filter(post))
	msgs, err := topic.BuildMessage(context.Background(), post)
	require.NoError(t, err)
	assert.Equal(t, []*model.Message{{HTTP: &model.HTTPMessage{URL: "https://teams.example/hook", ContentType: "application/json",
		Body: `{"a":1}`}}}, msgs)

	email := asData(t, &Delivery{ChannelType: v1.NotificationChannelEmail, Recipients: []string{"a@example.com"},
		Title: "[FIRING] gpu-hang", Body: "<p>x</p>"})
	assert.True(t, topic.Filter(email))
	msgs, err = topic.BuildMessage(context.Background(), email)
	require.NoError(t, err)
	assert.Equal(t, []*model.Message{{Email: &model.EmailMessage{To: []string{"a@example.com"}, Title: "[FIRING] gpu-hang",
		Content: "<p>x</p>"}}}, msgs)

	none := asData(t, &Delivery{ChannelType: v1.NotificationChannelEmail})
	assert.False(t, topic.Filter(none))
	_, err = topic.BuildMessage(context.Background(), none)
	assert.Error(t, err)
	assert.False(t, topic.Filter(map[string]interface{}{"recipients": "not a list"}))
	_, err = topic.BuildMessage(context.Background(), map[string]interface{}{"recipients": "not a list"})
	assert.Error(t, err)
}

func TestBuildMessageWithoutTheAddress(t *testing.T) {
	post := asData(t, &Delivery{Channel: "teams-infra", URLSecret: teamsSecret})
	withResolver(t, nil)
	_, err := (&Topic{}).BuildMessage(context.Background(), post)
	assert.ErrorContains(t, err, "no reader")
	withResolver(t, func(context.Context, v1.SecretKeyReference) (string, error) { return "", errors.New("not found") })
	_, err = (&Topic{}).BuildMessage(context.Background(), post)
	assert.EqualError(t, err, "read the address of channel teams-infra: not found")
}

func TestUID(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	first := FiringKey(41, t0, 1)
	uid := UID("c1.3f9c2a71d4e8b605", first, "firing", "channel/teams-infra")
	assert.Len(t, uid, 40)
	// The firing's row identifies it, whatever the count: retention can lower that.
	assert.Equal(t, uid, UID("c1.3f9c2a71d4e8b605", FiringKey(41, t0, 3), "firing", "channel/teams-infra"))
	assert.Equal(t, "1796803200/2", FiringKey(0, t0, 2), "a data plane without firingId")
	for _, other := range []string{
		// The same startsAt fired again, after a resolve: a new row.
		UID("c1.3f9c2a71d4e8b605", FiringKey(57, t0, 1), "firing", "channel/teams-infra"),
		// A data plane started again, reusing the row id for a later firing.
		UID("c1.3f9c2a71d4e8b605", FiringKey(41, t0.Add(48*time.Hour), 1), "firing", "channel/teams-infra"),
		UID("c1.3f9c2a71d4e8b605", FiringKey(0, t0, 1), "firing", "channel/teams-infra"),
		UID("c1.3f9c2a71d4e8b605", first, "resolved", "channel/teams-infra"),
		UID("c1.3f9c2a71d4e8b605", first, "firing", "email/a@example.com"),
		UID("c2.3f9c2a71d4e8b605", first, "firing", "channel/teams-infra"),
	} {
		assert.NotEqual(t, uid, other)
	}
}

type fakeDB struct {
	got []*dbmodel.Notification
	err error
}

func (f *fakeDB) SubmitNotification(_ context.Context, n *dbmodel.Notification) error {
	f.got = append(f.got, n)
	return f.err
}

// A second submission of a uid that the unique index refuses is stored already; another error is not.
func TestSubmitTakesADuplicateAsStored(t *testing.T) {
	d := &Delivery{Kind: KindAlert, AlertID: "c1.x", State: "firing", Recipients: []string{"a@example.com"}}
	db := &fakeDB{err: fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"})}
	assert.NoError(t, Submit(context.Background(), db, "uid-1", d, time.Now()))
	db.err = &pgconn.PgError{Code: "23503"}
	assert.Error(t, Submit(context.Background(), db, "uid-1", d, time.Now()))
}

// creatingDB stores a uid once, as the unique index does, and answers err when set.
type creatingDB struct {
	uids map[string]bool
	err  error
}

func (c *creatingDB) CreateNotification(_ context.Context, n *dbmodel.Notification) (bool, error) {
	if c.err != nil {
		return false, c.err
	}
	if c.uids[n.UID] {
		return false, nil
	}
	c.uids[n.UID] = true
	return true, nil
}

// SubmitNew tells a delivery it stored from one that was there, whether the index refused it quietly or with an error.
func TestSubmitNewReportsWhetherItStored(t *testing.T) {
	d := &Delivery{Kind: KindAlert, AlertID: "c1.x", State: "firing"}
	db := &creatingDB{uids: map[string]bool{}}
	created, err := SubmitNew(context.Background(), db, "uid-1", d, time.Now())
	require.NoError(t, err)
	assert.True(t, created)
	created, err = SubmitNew(context.Background(), db, "uid-1", d, time.Now())
	require.NoError(t, err)
	assert.False(t, created)
	db.err = fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"})
	created, err = SubmitNew(context.Background(), db, "uid-2", d, time.Now())
	require.NoError(t, err)
	assert.False(t, created)
	db.err = &pgconn.PgError{Code: "23503"}
	_, err = SubmitNew(context.Background(), db, "uid-3", d, time.Now())
	assert.Error(t, err)
}

func TestSubmit(t *testing.T) {
	db := &fakeDB{}
	now := time.Date(2026, 12, 9, 8, 0, 5, 0, time.UTC)
	d := &Delivery{Kind: KindAlert, AlertID: "c1.3f9c2a71d4e8b605", State: "firing", Channel: strings.Repeat("c", 300),
		ChannelType: v1.NotificationChannelWebhook, URLSecret: teamsSecret, Format: v1.NotificationTemplateJSON, Body: "{}"}
	require.NoError(t, Submit(context.Background(), db, "uid-1", d, now))
	require.Len(t, db.got, 1)
	n := db.got[0]
	assert.Equal(t, []string{model.TopicAlert, "uid-1", KindAlert, "c1.3f9c2a71d4e8b605"}, []string{n.Topic, n.UID, n.Kind, n.Name})
	assert.Len(t, n.Channel, 253)
	assert.Equal(t, now, n.CreatedAt)
	assert.Equal(t, "firing", n.Data["state"])
	assert.NotContains(t, n.Data, "url")
	assert.True(t, n.SentAt.IsZero(), "for the manager to send")
	assert.NotContains(t, n.Data, "alerts")
	assert.NotContains(t, n.Data, "mergedInto")
}

// The delivery of an alert merged into another's notification is stored as processed, so it is not sent.
func TestSubmitMerged(t *testing.T) {
	db := &fakeDB{}
	now := time.Date(2026, 12, 9, 8, 0, 35, 0, time.UTC)
	d := &Delivery{Kind: KindAlert, AlertID: "c1.2", State: "firing", Channel: "teams-infra",
		ChannelType: v1.NotificationChannelTeams, MergedInto: "c1.1"}
	require.NoError(t, SubmitMerged(context.Background(), db, "uid-2", d, now))
	require.Len(t, db.got, 1)
	n := db.got[0]
	assert.Equal(t, []string{"uid-2", "c1.2", StatusMerged, "c1.1"}, []string{n.UID, n.Name, n.Status, n.Data["mergedInto"].(string)})
	assert.Equal(t, now, n.SentAt)
}
