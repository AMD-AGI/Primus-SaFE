/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package clustercert

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
)

// recordingSubmitter keeps the notifications it is given.
type recordingSubmitter struct {
	got []*dbmodel.Notification
}

// SubmitNotification records the notification.
func (r *recordingSubmitter) SubmitNotification(_ context.Context, data *dbmodel.Notification) error {
	r.got = append(r.got, data)
	return nil
}

// The uid changes once a week from the start of the window, and once a day in the last seven days.
func TestUIDPeriods(t *testing.T) {
	notAfter := time.Date(2027, 5, 21, 3, 27, 11, 0, time.UTC)
	at := func(left time.Duration) string { return UID("c1", notAfter, notAfter.Add(-left)) }

	require.Equal(t, at(30*day-time.Hour), at(23*day+time.Hour))
	require.NotEqual(t, at(23*day+time.Hour), at(23*day-time.Hour))
	require.Equal(t, at(23*day-time.Hour), at(16*day+time.Hour))
	require.NotEqual(t, at(16*day+time.Hour), at(9*day+time.Hour))
	require.NotEqual(t, at(9*day+time.Hour), at(7*day-time.Hour))

	require.Equal(t, at(7*day-time.Hour), at(6*day+time.Hour))
	require.NotEqual(t, at(6*day+time.Hour), at(6*day-time.Hour))
	require.NotEqual(t, at(time.Hour), at(-time.Hour))
	require.Equal(t, at(-time.Hour), at(-23*time.Hour))
	require.NotEqual(t, at(-23*time.Hour), at(-25*time.Hour))

	require.NotEqual(t, at(10*day), UID("c2", notAfter, notAfter.Add(-10*day)))
	require.NotEqual(t, at(10*day), UID("c1", notAfter.Add(365*day), notAfter.Add(355*day)))
}

// An unreadable certificate has one uid per calendar day.
func TestUIDUnreadable(t *testing.T) {
	morning := time.Date(2027, 1, 20, 1, 0, 0, 0, time.UTC)
	require.Equal(t, UID("c1", time.Time{}, morning), UID("c1", time.Time{}, morning.Add(20*time.Hour)))
	require.NotEqual(t, UID("c1", time.Time{}, morning), UID("c1", time.Time{}, morning.Add(24*time.Hour)))
}

// The e-mail goes to the recipients and carries the cluster, the expiry and the reason.
func TestBuildMessage(t *testing.T) {
	sub := &recordingSubmitter{}
	notAfter := time.Date(2027, 5, 21, 3, 27, 11, 0, time.UTC)
	now := notAfter.Add(-10 * day)
	data := &TopicData{Cluster: "c1", NotAfter: notAfter, Reason: "ssh refused", To: []string{"admin@example.com"}}
	require.NoError(t, Submit(context.Background(), sub, data, now))
	require.Len(t, sub.got, 1)
	require.Equal(t, model.TopicClusterClientCert, sub.got[0].Topic)
	require.Equal(t, UID("c1", notAfter, now), sub.got[0].UID)

	topic := &Topic{}
	require.True(t, topic.Filter(sub.got[0].Data))
	msgs, err := topic.BuildMessage(context.Background(), sub.got[0].Data)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, []string{"admin@example.com"}, msgs[0].Email.To)
	require.Contains(t, msgs[0].Email.Title, "c1")
	require.Contains(t, msgs[0].Email.Title, "2027-05-21T03:27:11Z")
	for _, want := range []string{"c1", "2027-05-21T03:27:11Z", "ssh refused"} {
		require.Contains(t, msgs[0].Email.Content, want)
	}
}

// An unreadable certificate is named as such in the title and the body.
func TestBuildMessageUnreadable(t *testing.T) {
	sub := &recordingSubmitter{}
	data := &TopicData{Cluster: "c1", Reason: "ssh refused", To: []string{"admin@example.com"}}
	require.NoError(t, Submit(context.Background(), sub, data, time.Now()))
	require.Len(t, sub.got, 1)

	msgs, err := (&Topic{}).BuildMessage(context.Background(), sub.got[0].Data)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Contains(t, msgs[0].Email.Title, "cannot be read")
	require.Contains(t, msgs[0].Email.Content, "The stored certificate cannot be read")
}

// Data without recipients or without a cluster is neither stored nor sent.
func TestNoRecipientsNoMessage(t *testing.T) {
	sub := &recordingSubmitter{}
	require.NoError(t, Submit(context.Background(), sub, &TopicData{Cluster: "c1"}, time.Now()))
	require.NoError(t, Submit(context.Background(), sub, &TopicData{To: []string{"admin@example.com"}}, time.Now()))
	require.Empty(t, sub.got)

	topic := &Topic{}
	require.False(t, topic.Filter(map[string]interface{}{"cluster": "c1"}))
	msgs, err := topic.BuildMessage(context.Background(), map[string]interface{}{"cluster": "c1"})
	require.NoError(t, err)
	require.Empty(t, msgs)
}
