/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const groupCard = `{"node":{{.NodeName | json}},"subject":{{.SubjectValue | json}},"message":{{.Message | json}},` +
	`"severity":{{.Severity | json}},"fired":{{.FiredAt | json}},"sent":{{.SentAt | json}}}`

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
		"fired":"2026-12-09T07:50:00Z","sent":"2026-12-09T08:00:30Z"}`, got[0].Body, "sent at the flush, not when the first alert came")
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
// an alert that cannot be grouped is sent at once, as is every notification to a webhook, whose consumer reads one
// alert's fields.
func TestGroupsAreApart(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra", "hooks"}, ""), rule("rdma-down", []string{"teams-infra"}, ""),
		channel("teams-infra", v1.NotificationChannelTeams, nil), channel("hooks", v1.NotificationChannelWebhook, nil),
		channel("fallback", v1.NotificationChannelTeams, nil))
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
	sent := map[string][]string{}
	for _, del := range db.deliveries(t) {
		sent[del.Channel] = append(sent[del.Channel], fmt.Sprintf("%s%v", del.AlertID, del.Alerts))
	}
	assert.ElementsMatch(t, []string{"c1.1[]", "c1.2[]", "c2.1[]"}, sent["hooks"], "a webhook's notifications are sent at once")
	assert.Equal(t, []string{"c1.o[]"}, sent["fallback"], "an alert of no name has no group")

	named := alertObj("alert-n", "", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = map[string]string{"alertname": "agent-check"} })
	require.NoError(t, d.dispatch(context.Background(), alertKey{cluster: "c1", name: named.Name}, named, lister(named)))
	assert.Len(t, d.groups, 4, "gpu-hang of c1 and of c2, rdma-down, and the named alert of no rule")

	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	byChannel := map[string][]string{}
	for _, del := range db.deliveries(t)[4:] {
		if del.MergedInto == "" {
			byChannel[del.Channel] = append(byChannel[del.Channel], fmt.Sprintf("%s%v", del.AlertID, del.Alerts))
		}
	}
	assert.ElementsMatch(t, []string{"c1.1[c1.1 c1.2]", "c1.r[]", "c2.1[]"}, byChannel["teams-infra"])
	assert.Equal(t, []string{"c1.n[]"}, byChannel["fallback"])
	assert.Empty(t, byChannel["hooks"])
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

func (f *failingStore) CreateNotification(ctx context.Context, n *dbmodel.Notification) (bool, error) {
	if f.ok == 0 {
		return false, errors.New("down")
	}
	f.ok--
	return f.fakeStore.CreateNotification(ctx, n)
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
	data := mergeData(members, "alerts")
	assert.Equal(t, "job-00, job-01, job-02, job-03, job-04, job-05, job-06, job-07, job-08, job-09 (+2 more, 12 total)", data.WorkloadID)
	assert.Equal(t, "12 alerts", data.Message, "alerts without a subject are only counted")
	assert.Empty(t, data.NodeName)
	assert.Equal(t, alerting.SeverityColor("info", "firing"), data.SeverityColor)
	long := strings.Repeat("n", 8192)
	assert.Equal(t, strings.Repeat("n", maxNameLen)+"…, x (2 total)", summarise([]string{"x", long}), "each name is cut")
	assert.Equal(t, "", summarise(nil))
	assert.Equal(t, "a", summarise([]string{"a"}))
}

// An alert that fires and resolves within the wait is told on a gathered channel: its firing, checked at the flush
// against the watched object that has resolved since, is still sent, and its resolved, which found no record while
// the firing gathered, is looked at again and goes where the firing went.
func TestAResolvedWaitsForItsGroup(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	a1, a2 := onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil)
	dispatchAll(t, d, a1, a2)
	resolved := onNode("alert-1", "node-01", func(s *v1.AlertStatus) { s.State = v1.AlertStateResolved })
	d.watchers["c1"] = &watcher{lister: lister(resolved, a2)}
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

// blockingStore holds the first notification it creates until released, as a slow store does during a flush.
type blockingStore struct {
	*fakeStore
	entered, release chan struct{}
	once             sync.Once
}

func (b *blockingStore) CreateNotification(ctx context.Context, n *dbmodel.Notification) (bool, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.fakeStore.CreateNotification(ctx, n)
}

// A resolved dispatched while its firing's group is being stored finds no record yet: it is not taken as done, and
// once the group is stored it goes where the firing went.
func TestAResolvedWaitsForAGroupBeingStored(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	blocking := &blockingStore{fakeStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	d.db = blocking
	dispatchAll(t, d, onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil))
	*now = t0.Add(30 * time.Second)
	done := make(chan struct{})
	go func() {
		d.flush(context.Background(), false)
		close(done)
	}()
	<-blocking.entered
	key := alertKey{cluster: "c1", name: "alert-1"}
	resolved := onNode("alert-1", "node-01", func(s *v1.AlertStatus) { s.State = v1.AlertStateResolved })
	require.NoError(t, d.dispatch(context.Background(), key, resolved, lister(resolved)))
	assert.False(t, d.resolveDone(key, alerttopic.FiringKey(0, t0, 1)), "the firing is being stored")
	close(blocking.release)
	<-done

	require.NoError(t, d.dispatch(context.Background(), key, resolved, lister(resolved)))
	d.flush(context.Background(), true)
	got := db.deliveries(t)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"resolved", "c1.1"}, []string{got[2].State, got[2].AlertID})
}

// A firing and a resolved of one rule falling due together are two notifications, since the state is what the
// reader acts on.
func TestFiringAndResolvedAreNotMerged(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	dispatchAll(t, d, onNode("alert-1", "node-01", nil))
	d.flush(context.Background(), true)
	resolved := onNode("alert-1", "node-01", func(s *v1.AlertStatus) { s.State = v1.AlertStateResolved })
	dispatchAll(t, d, resolved, onNode("alert-2", "node-02", nil))
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	var got []string
	for _, del := range db.deliveries(t)[1:] {
		got = append(got, fmt.Sprintf("%s %s %v", del.State, del.AlertID, del.Alerts))
	}
	assert.Equal(t, []string{"resolved c1.1 []", "firing c1.2 []"}, got)
}

// The groups falling due in one flush are stored in the order they fell due, and those due together in the order
// they were started, so a resolved and the next firing of an alert reach a destination in turn.
func TestGroupsAreStoredInTheOrderTheyFellDue(t *testing.T) {
	for range 20 {
		objs := []client.Object{channel("teams-infra", v1.NotificationChannelTeams, nil)}
		for i := range 5 {
			objs = append(objs, rule(fmt.Sprintf("rule-%d", i), []string{"teams-infra"}, ""))
		}
		d, db, now := newGroupingDispatcher(t, objs...)
		ofRule := func(i int) *v1.Alert {
			return onNode(fmt.Sprintf("alert-%d", i), "node-01", func(s *v1.AlertStatus) { s.Rule = fmt.Sprintf("rule-%d", i) })
		}
		dispatchAll(t, d, ofRule(4))
		*now = t0.Add(time.Second)
		for i := range 4 {
			dispatchAll(t, d, ofRule(i))
		}
		d.flush(context.Background(), true)
		var ids []string
		for _, del := range db.deliveries(t) {
			ids = append(ids, del.AlertID)
		}
		require.Equal(t, []string{"c1.4", "c1.0", "c1.1", "c1.2", "c1.3"}, ids)
	}
}

// A group that reaches maxGroupMembers is sent at the next tick, and the group's next alert starts another.
func TestAFullGroupIsSentAtOnce(t *testing.T) {
	d, db, _ := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	var alerts []*v1.Alert
	for i := range maxGroupMembers + 1 {
		alerts = append(alerts, onNode(fmt.Sprintf("alert-%03d", i), fmt.Sprintf("node-%03d", i), nil))
	}
	dispatchAll(t, d, alerts...)
	d.flush(context.Background(), false)
	got := db.deliveries(t)
	require.Len(t, got, maxGroupMembers)
	assert.Len(t, got[0].Alerts, maxGroupMembers)
	assert.Len(t, d.groups, 1, "the last alert waits in a group of its own")
	assert.Len(t, d.held, 1)
}

// gpuOn is a firing gpu-ecc alert about a GPU of node.
func gpuOn(name, node string) *v1.Alert {
	return alertObj(name, "gpu-ecc", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: node, Node: node}
		s.Labels = map[string]string{"node": node, "entity_scope": "gpu"}
	})
}

// nodeDownOn is a firing critical alert about node itself.
func nodeDownOn(node string) *v1.Alert {
	return alertObj("alert-down-"+node, "node-down", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: node, Node: node}
		s.Labels = map[string]string{"node": node, "entity_scope": "node"}
	})
}

// The alerts gathered are checked again at the flush: one silenced since, one whose object is gone and one inhibited
// by a node's critical alert that came since are left out and not marked submitted, so a resync looks at them again.
// One that resolved and one that fired again meanwhile are still sent, so their resolved follow.
func TestGatheredAlertsAreCheckedAtTheFlush(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-ecc", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	silenced, gone, held, ended, refired, kept := gpuOn("alert-s", "node-01"), gpuOn("alert-g", "node-02"), gpuOn("alert-i", "node-03"),
		gpuOn("alert-e", "node-04"), gpuOn("alert-r", "node-06"), gpuOn("alert-k", "node-05")
	dispatchAll(t, d, silenced, gone, held, ended, refired, kept)
	require.Len(t, d.held, 6)

	require.NoError(t, d.client.Create(context.Background(), &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "maint"},
		Spec: v1.AlertSilenceSpec{Matchers: []v1.AlertMatcher{{Name: "node", Value: "node-01"}},
			StartsAt: metav1.NewTime(t0.Add(-time.Hour)), EndsAt: metav1.NewTime(t0.Add(time.Hour))}}))
	endedNow := ended.DeepCopy()
	endedNow.Status.State = v1.AlertStateResolved
	refiredNow := refired.DeepCopy()
	refiredNow.Status.StartsAt = metav1.NewTime(t0.Add(20 * time.Second))
	d.watchers["c1"] = &watcher{lister: lister(silenced, held, endedNow, refiredNow, kept, nodeDownOn("node-03"))}
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)

	got := db.deliveries(t)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"c1.e", "c1.r", "c1.k"}, got[0].Alerts)
	assert.Empty(t, d.held)
	assert.Empty(t, d.heldAlerts)
	for _, a := range []*v1.Alert{silenced, gone, held} {
		uid := deliveryUID(AlertID("c1", a.Name), alerttopic.FiringKey(0, t0, 1), "firing", "channel/teams-infra")
		assert.False(t, d.wasSubmitted(keyOf(a), uid), a.Name)
	}
}

// With inhibition off, a node's critical alert that came during the wait does not hold a gathered alert back; and a
// resolved whose object is gone by the flush is still sent, since the alert did end.
func TestTheFlushCheckWithoutInhibitionAndForAGoneResolved(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-ecc", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	d.cfg.Inhibit = false
	held := gpuOn("alert-i", "node-03")
	dispatchAll(t, d, held)
	d.watchers["c1"] = &watcher{lister: lister(held, nodeDownOn("node-03"))}
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	require.Len(t, db.deliveries(t), 1, "not inhibited")

	resolved := held.DeepCopy()
	resolved.Status.State = v1.AlertStateResolved
	dispatchAll(t, d, resolved)
	d.watchers["c1"] = &watcher{lister: lister()}
	*now = t0.Add(2 * time.Minute)
	d.flush(context.Background(), false)
	got := db.deliveries(t)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"resolved", "c1.i"}, []string{got[1].State, got[1].AlertID})
}

// The flush reads the silences and each cluster's alerts and faults once, however many alerts it checks.
func TestTheFlushReadsOncePerCluster(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-ecc", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	var alerts []*v1.Alert
	for i := range 20 {
		alerts = append(alerts, gpuOn(fmt.Sprintf("alert-%02d", i), fmt.Sprintf("node-%02d", i)))
	}
	dispatchAll(t, d, alerts...)
	counting := &countingLister{AlertNamespaceLister: lister(alerts...)}
	d.watchers["c1"] = &watcher{lister: counting}
	silenceLists, faultLists := 0, 0
	d.client = interceptor.NewClient(d.client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*v1.AlertSilenceList); ok {
				silenceLists++
			}
			if _, ok := list.(*v1.FaultList); ok {
				faultLists++
			}
			return c.List(ctx, list, opts...)
		},
	})
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), false)
	require.Len(t, db.deliveries(t), 20)
	assert.Equal(t, 1, counting.lists, "the cluster's alerts")
	assert.Equal(t, 1, silenceLists)
	assert.Equal(t, 1, faultLists)
}

// countingLister counts the lists of all alerts.
type countingLister struct {
	amdlisters.AlertNamespaceLister
	lists int
}

func (c *countingLister) List(selector labels.Selector) ([]*v1.Alert, error) {
	c.lists++
	return c.AlertNamespaceLister.List(selector)
}

// Start runs the dispatcher until ctx ends and returns only after the stop flush, so the manager's graceful
// shutdown waits for it.
func TestStartBlocksUntilTheDispatcherStops(t *testing.T) {
	d, db := newDispatcher(t)
	saved := newStore
	newStore = func() store { return db }
	t.Cleanup(func() { newStore = saved })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Start(ctx, stubManager{client: d.client})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Start returned while ctx was live")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after ctx ended")
	}
}

// Start takes the group wait and the workload recipients from the config.
func TestStartConfig(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	assert.Equal(t, 30*time.Second, startConfig().GroupWait)
	viper.Set("notification.alert_group_wait_second", 0)
	viper.Set("notification.alert_workload_recipients", true)
	cfg := startConfig()
	assert.Equal(t, time.Duration(0), cfg.GroupWait)
	assert.True(t, cfg.WorkloadRecipients)
}

// stubManager answers GetClient; Start uses nothing else.
type stubManager struct {
	manager.Manager
	client client.Client
}

func (s stubManager) GetClient() client.Client { return s.client }

// When the first alert's notification is found stored at the flush, as by another dispatcher over the same table,
// the group goes out from the next alert, and the first is not recorded as merged into it.
func TestAGroupWhoseFirstWasStoredGoesOutFromTheNext(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	dispatchAll(t, d, onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil), onNode("alert-3", "node-03", nil))
	firing := alerttopic.FiringKey(0, t0, 1)
	require.NoError(t, alerttopic.Submit(context.Background(), db, deliveryUID("c1.1", firing, "firing", "channel/teams-infra"),
		&alerttopic.Delivery{Kind: alerttopic.KindAlert, AlertID: "c1.1", State: "firing", Firing: firing, Destination: "channel/teams-infra"}, t0))
	*now = t0.Add(30 * time.Second)
	d.flush(context.Background(), false)
	got := db.deliveries(t)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"c1.2", "c1.3"}, got[1].Alerts)
	assert.Equal(t, []string{"c1.3", "c1.2"}, []string{got[2].AlertID, got[2].MergedInto})
	assert.Empty(t, d.held)
}

// A resolved goes to the target stored with its own firing: two alerts whose firings reached different recipients
// of a channel are resolved in two notifications.
func TestResolvedGroupsKeepTheirFiringsRecipients(t *testing.T) {
	d, db, now := newGroupingDispatcher(t, rule("gpu-hang", []string{"mail"}, ""), channel("mail", v1.NotificationChannelEmail, nil))
	a1, a2 := onNode("alert-1", "node-01", nil), onNode("alert-2", "node-02", nil)
	dispatchAll(t, d, a1)
	d.flush(context.Background(), true)
	mail := &v1.NotificationChannel{}
	require.NoError(t, d.client.Get(context.Background(), client.ObjectKey{Name: "mail"}, mail))
	mail.Spec.Email.Recipients = []string{"infra@example.com"}
	require.NoError(t, d.client.Update(context.Background(), mail))
	dispatchAll(t, d, a2)
	d.flush(context.Background(), true)

	var resolved []*v1.Alert
	for _, a := range []*v1.Alert{a1, a2} {
		r := a.DeepCopy()
		r.Status.State = v1.AlertStateResolved
		resolved = append(resolved, r)
	}
	dispatchAll(t, d, resolved...)
	*now = t0.Add(time.Minute)
	d.flush(context.Background(), true)
	var got []string
	for _, del := range db.deliveries(t)[2:] {
		got = append(got, fmt.Sprintf("%s %s %v %v", del.State, del.AlertID, del.Recipients, del.Alerts))
	}
	assert.Equal(t, []string{"resolved c1.1 [oncall@example.com] []", "resolved c1.2 [infra@example.com] []"}, got)
}

// gatherings run a dispatcher test with each alert sent on its own and with the alerts gathered, as by default.
var gatherings = map[string]time.Duration{"alone": 0, "gathered": DefaultConfig().GroupWait}

// dispatchFlushed dispatches an alert and stores the groups gathered, so a test reads the same records either way.
func dispatchFlushed(d *Dispatcher, a *v1.Alert, others amdlisters.AlertNamespaceLister) error {
	err := d.dispatch(context.Background(), keyOf(a), a, others)
	d.flush(context.Background(), true)
	return err
}
