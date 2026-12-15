/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const groupCard = `{"node":{{.NodeName | json}},"subject":{{.SubjectValue | json}},"message":{{.Message | json}},` +
	`"severity":{{.Severity | json}},"fired":{{.FiredAt | json}}}`

// newGroupingDispatcher gathers each group for 30 seconds, on a clock the test moves.
func newGroupingDispatcher(t *testing.T, objs ...client.Object) (*Dispatcher, *fakeStore, *time.Time) {
	d, db := newDispatcher(t, objs...)
	d.cfg.GroupWait = 30 * time.Second
	now := t0
	d.now = func() time.Time { return now }
	return d, db, &now
}

func onNode(name, node string, change func(*v1.AlertStatus)) *v1.Alert {
	return alertObj(name, "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: node, Node: node}
		s.Labels = map[string]string{"node": node, "entity_scope": "node"}
		if change != nil {
			change(s)
		}
	})
}

func dispatchAll(t *testing.T, d *Dispatcher, alerts ...*v1.Alert) {
	t.Helper()
	for _, a := range alerts {
		require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: a.Name}, a, lister(alerts...)))
	}
}

func (f *fakeStore) records() []*dbmodel.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*dbmodel.Notification, 0, len(f.order))
	for _, uid := range f.order {
		out = append(out, f.byUID[uid])
	}
	return out
}

// One rule failing on three nodes is one notification to the channel once the group is due, telling of the three;
// each other alert's delivery is recorded as merged into it, so neither a resync nor a restart sends it again, and
// their resolving is merged the same way.
func TestGroupMergesOneRuleOnManyNodes(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, "card"),
		template("card", v1.NotificationChannelTeams, groupCard), channel("teams-infra", v1.NotificationChannelTeams, nil))
	alerts := []*v1.Alert{
		onNode("alert-1", "node-01", func(s *v1.AlertStatus) { s.Severity = "warning" }),
		onNode("alert-3", "node-03", nil),
		onNode("alert-2", "node-02", func(s *v1.AlertStatus) { s.StartsAt = metav1.NewTime(t0.Add(-10 * time.Minute)) }),
	}
	dispatchAll(t, d, alerts...)
	dispatchAll(t, d, alerts...)
	assert.Empty(t, db.deliveries(t), "the group is gathering")
	d.flush(context.Background(), false)
	assert.Empty(t, db.deliveries(t), "the group is not due")

	*now = t0.Add(30 * time.Second)
	d.flush(context.Background(), false)
	got := db.deliveries(t)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"c1.1", "c1.3", "c1.2"}, got[0].Alerts)
	assert.JSONEq(t, `{"node":"node-01, node-02, node-03 (3 total)","subject":"node-01, node-02, node-03 (3 total)",
		"message":"3 alerts on 3 node(s) — GPU 3 hung [node-01, node-02, node-03 (3 total)]","severity":"critical",
		"fired":"2026-12-09T07:50:00Z"}`, got[0].Body)
	records := db.records()
	assert.True(t, records[0].SentAt.IsZero(), "the notification is for the manager to send")
	for i, id := range []string{"c1.3", "c1.2"} {
		// A merged delivery names its firing and destination, so its alert's resolved goes where the notification did.
		assert.Equal(t, alerttopic.Delivery{Kind: "alert", AlertID: id, State: "firing", Firing: got[i+1].Firing,
			Destination: "channel/teams-infra", Channel: "teams-infra", ChannelType: v1.NotificationChannelTeams,
			URLSecret: &v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "url"}, MergedInto: "c1.1"}, got[i+1])
		assert.NotEmpty(t, got[i+1].Firing)
		assert.Equal(t, alerttopic.StatusMerged, records[i+1].Status)
		assert.Equal(t, *now, records[i+1].SentAt)
	}
	assert.Empty(t, d.groups)
	assert.Empty(t, d.held)

	dispatchAll(t, d, alerts...)
	again, _ := newDispatcher(t)
	again.client, again.db, again.cfg.GroupWait = d.client, db, time.Minute
	dispatchAll(t, again, alerts...)
	assert.Empty(t, again.groups, "every alert is known to have been told")
	// A new alert of the group after a restart is told on its own, not hidden behind a notification already stored.
	dispatchAll(t, again, append(alerts, onNode("alert-4", "node-04", nil))...)
	again.flush(context.Background(), true)
	got = db.deliveries(t)
	require.Len(t, got, 4)
	assert.Equal(t, []string{"c1.4", ""}, []string{got[3].AlertID, got[3].MergedInto})
	assert.Empty(t, got[3].Alerts)

	var resolved []*v1.Alert
	for _, a := range alerts {
		r := a.DeepCopy()
		r.Status.State = v1.AlertStateResolved
		resolved = append(resolved, r)
	}
	dispatchAll(t, d, resolved...)
	d.flush(context.Background(), true)
	got = db.deliveries(t)
	require.Len(t, got, 7)
	assert.Equal(t, "resolved", got[4].State)
	assert.Len(t, got[4].Alerts, 3)
	assert.Equal(t, []string{"c1.1", "c1.1"}, []string{got[5].MergedInto, got[6].MergedInto})
}

// The groups are apart by rule, cluster, state and destination; a group of one is its alert's own notification, and
// an alert that cannot be grouped is sent at once.
func TestGroupsAreApart(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra", "hooks"}, ""), rule("rdma-down", []string{"teams-infra"}, ""),
		channel("teams-infra", v1.NotificationChannelTeams, nil), channel("hooks", v1.NotificationChannelWebhook, nil),
		channel("fallback", v1.NotificationChannelWebhook, nil))
	fallback := &v1.NotificationChannel{}
	require.NoError(t, d.client.Get(context.Background(), client.ObjectKey{Name: "fallback"}, fallback))
	fallback.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	require.NoError(t, d.client.Update(context.Background(), fallback))

	a1, a2 := onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil)
	rdma := onNode("alert-r", "node-01", func(s *v1.AlertStatus) { s.Rule = "rdma-down" })
	dispatchAll(t, d, a1, a2, rdma)
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c2", name: a1.Name}, a1, lister(a1)))
	orphan := alertObj("alert-o", "", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = map[string]string{} })
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: orphan.Name}, orphan, lister(orphan)))
	require.Len(t, db.deliveries(t), 1, "an alert of no name has no group")
	assert.Equal(t, "fallback", db.deliveries(t)[0].Channel)

	named := alertObj("alert-n", "", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = map[string]string{"alertname": "agent-check"} })
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: named.Name}, named, lister(named)))
	assert.Len(t, d.groups, 6, "gpu-hang of c1 and of c2 to two channels each, rdma-down, and the named alert of no rule")

	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	byChannel := map[string][]string{}
	for _, del := range db.deliveries(t)[1:] {
		if del.MergedInto == "" {
			byChannel[del.Channel] = append(byChannel[del.Channel], fmt.Sprintf("%s%v", del.AlertID, del.Alerts))
		}
	}
	assert.ElementsMatch(t, []string{"c1.1[c1.1 c1.2]", "c1.r[]", "c2.1[]"}, byChannel["teams-infra"])
	assert.ElementsMatch(t, []string{"c1.1[c1.1 c1.2]", "c2.1[]"}, byChannel["hooks"])
	assert.Equal(t, []string{"c1.n[]"}, byChannel["fallback"])
}

// failingStore fails every submission after the first ok of them.
type failingStore struct {
	*fakeStore
	ok int
}

func (f *failingStore) SubmitNotification(ctx context.Context, n *dbmodel.Notification) error {
	if f.ok == 0 {
		return errors.New("down")
	}
	f.ok--
	return f.fakeStore.SubmitNotification(ctx, n)
}

// A group that cannot be stored, whole or in part, is let go and gathered again from the alerts not yet recorded.
func TestGroupStoreFailures(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	failing := &failingStore{fakeStore: db}
	d.db = failing
	alerts := []*v1.Alert{onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil), onNode("alert-3", "node-03", nil)}
	dispatchAll(t, d, alerts[0])
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	assert.Empty(t, db.deliveries(t))
	assert.Empty(t, d.held)

	failing.ok = 2
	dispatchAll(t, d, alerts...)
	d.flush(context.Background(), true)
	require.Len(t, db.deliveries(t), 2, "the notification and one merged delivery")

	failing.ok = 10
	dispatchAll(t, d, alerts...)
	assert.Len(t, d.held, 1, "only the alert whose delivery was not recorded")
	d.flush(context.Background(), true)
	got := db.deliveries(t)
	require.Len(t, got, 3)
	assert.Empty(t, got[2].Alerts, "a group of one")
	assert.Empty(t, got[2].MergedInto)

	db.exists = errors.New("down")
	assert.Error(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: "alert-5"}, onNode("alert-5", "node-05", nil), lister()))
}

// Run sends the groups as they fall due, and what is still gathering when it stops.
func TestRunFlushesTheGroups(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	for name, wait := range map[string]time.Duration{"due": time.Millisecond, "on stop": time.Hour} {
		t.Run(name, func(t *testing.T) {
			d, db := newDispatcher(t, cluster, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
			d.cfg.GroupWait, d.cfg.SyncInterval, d.now = wait, 20*time.Millisecond, time.Now
			amd := amdfake.NewSimpleClientset(onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil)) //nolint:staticcheck
			d.clients = func(string) (any, func() (versioned.Interface, error), error) {
				return cluster, func() (versioned.Interface, error) { return amd, nil }, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				d.Run(ctx)
				close(done)
			}()
			if wait == time.Hour {
				require.Eventually(t, func() bool {
					return d.isHeld(deliveryUID("c1.1", alerttopic.FiringKey(0, t0, 1), "firing", "channel/teams-infra")) &&
						d.isHeld(deliveryUID("c1.2", alerttopic.FiringKey(0, t0, 1), "firing", "channel/teams-infra"))
				}, 5*time.Second, 10*time.Millisecond)
				cancel()
				<-done
			} else {
				defer func() { cancel(); <-done }()
			}
			require.Eventually(t, func() bool { return len(db.deliveries(t)) == 2 }, 5*time.Second, 10*time.Millisecond)
			assert.Len(t, db.deliveries(t)[0].Alerts, 2)
		})
	}
}

func TestMergeData(t *testing.T) {
	var members []member
	for i := range 12 {
		w := fmt.Sprintf("job-%02d", i)
		members = append(members, member{data: alerting.TemplateData{Status: "firing", Severity: "info", WorkloadID: w,
			FiredAt: "2026-12-09T08:00:00Z"}})
	}
	data := mergeData(members)
	assert.Equal(t, "job-00, job-01, job-02, job-03, job-04, job-05, job-06, job-07, job-08, job-09 (+2 more, 12 total)", data.WorkloadID)
	assert.Equal(t, "12 alerts", data.Message, "alerts without a subject are only counted")
	assert.Empty(t, data.NodeName)
	assert.Equal(t, alerting.SeverityColor("info", "firing"), data.SeverityColor)
	assert.Equal(t, "", summarise(nil))
	assert.Equal(t, "a", summarise([]string{"a"}))
}

// A resolved that comes while its firing is still gathering in a group finds no record: it is looked at again, and
// once the group is sent, it goes where the firing went.
func TestAResolvedWaitsForItsGroup(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	a1, a2 := onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil)
	dispatchAll(t, d, a1, a2)
	resolved := onNode("alert-1", "node-01", func(s *v1.AlertStatus) { s.State = v1.AlertStateResolved })
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: "alert-1"}, resolved, lister(resolved)))
	assert.Empty(t, db.deliveries(t), "nothing is sent while the group gathers")

	*now = t0.Add(30 * time.Second)
	d.flush(context.Background(), false)
	require.Len(t, db.deliveries(t), 2, "the merged firing and alert-2's merged record")
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: "alert-1"}, resolved, lister(resolved)))
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	got := db.deliveries(t)
	require.Len(t, got, 3, "the resolved, gathered in its own group and sent")
	assert.Equal(t, []string{"resolved", "c1.1"}, []string{got[2].State, got[2].AlertID})
}
