/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

var t0 = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)

// fakeStore keeps the notifications, one per topic and uid, as the table does.
type fakeStore struct {
	mu     sync.Mutex
	byUID  map[string]*dbmodel.Notification
	order  []string
	err    error
	exists error
	// deleted are the counts DeleteNotificationsBefore answers, in turn; deleteCalls its cutoffs.
	deleted     []int64
	deleteCalls []time.Time
	openBefore  time.Time
	listCalls   int
	// faults and workloads are the rows of their tables.
	faults    []*dbclient.Fault
	workloads []*dbclient.Workload
}

func (f *fakeStore) SelectFaults(context.Context, sqrl.Sqlizer, []string, int, int) ([]*dbclient.Fault, error) {
	return f.faults, f.exists
}

func (f *fakeStore) SelectWorkloads(context.Context, sqrl.Sqlizer, []string, int, int) ([]*dbclient.Workload, error) {
	return f.workloads, f.exists
}

func newFakeStore() *fakeStore { return &fakeStore{byUID: map[string]*dbmodel.Notification{}} }

func (f *fakeStore) SubmitNotification(_ context.Context, n *dbmodel.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if _, ok := f.byUID[n.UID]; !ok {
		f.byUID[n.UID] = n
		f.order = append(f.order, n.UID)
	}
	return nil
}

// CreateNotification stores n unless its uid is there, as the unique index does, and reports whether it stored it.
func (f *fakeStore) CreateNotification(_ context.Context, n *dbmodel.Notification) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	if _, ok := f.byUID[n.UID]; ok {
		return false, nil
	}
	f.byUID[n.UID] = n
	f.order = append(f.order, n.UID)
	return true, nil
}

func (f *fakeStore) NotificationExists(_ context.Context, _, uid string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.byUID[uid]
	return ok, f.exists
}

// ListNotificationsByName returns the stored notifications with name, newest first.
func (f *fakeStore) ListNotificationsByName(_ context.Context, _, name string, limit int) ([]*dbmodel.Notification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	var out []*dbmodel.Notification
	for i := len(f.order) - 1; i >= 0 && len(out) < limit; i-- {
		if n := f.byUID[f.order[i]]; n.Name == name {
			out = append(out, n)
		}
	}
	return out, f.exists
}

// DeleteNotificationsBefore answers the next of deleted, the batches it pretends to delete.
func (f *fakeStore) DeleteNotificationsBefore(_ context.Context, _ string, before, openBefore time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, before)
	f.openBefore = openBefore
	if len(f.deleted) == 0 {
		return 0, f.err
	}
	n := f.deleted[0]
	f.deleted = f.deleted[1:]
	return n, nil
}

// keyOf is the key of an alert of cluster c1.
func keyOf(a *v1.Alert) alertKey { return alertKey{cluster: "c1", name: a.Name} }

// deliveries are the stored deliveries, in order.
func (f *fakeStore) deliveries(t *testing.T) []alerttopic.Delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []alerttopic.Delivery
	for _, uid := range f.order {
		raw, _ := json.Marshal(f.byUID[uid].Data)
		var d alerttopic.Delivery
		require.NoError(t, json.Unmarshal(raw, &d))
		out = append(out, d)
	}
	return out
}

func destinations(ds []alerttopic.Delivery) []string {
	var out []string
	for _, d := range ds {
		dest := d.Channel
		if dest == "" {
			dest = strings.Join(d.Recipients, ",")
		}
		out = append(out, d.State+" "+dest)
	}
	sort.Strings(out)
	return out
}

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	return s
}

func newDispatcher(t *testing.T, objs ...client.Object) (*Dispatcher, *fakeStore) {
	c := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
	db := newFakeStore()
	d := NewDispatcher(c, db, nil, DefaultConfig())
	d.now = func() time.Time { return t0.Add(30 * time.Second) }
	// Each alert is sent on its own unless a test gathers them.
	d.cfg.GroupWait = 0
	return d, db
}

func lister(alerts ...*v1.Alert) amdlisters.AlertNamespaceLister {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, a := range alerts {
		_ = idx.Add(a)
	}
	return amdlisters.NewAlertLister(idx).Alerts(v1.AlertNamespace)
}

func alertObj(name, rule, state string, change func(*v1.AlertStatus)) *v1.Alert {
	a := &v1.Alert{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: v1.AlertNamespace}, Status: v1.AlertStatus{
		Fingerprint: strings.TrimPrefix(name, v1.AlertNamePrefix) + "0000", State: state, Rule: rule, Severity: "critical", Source: "metric",
		Subject: v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: "node-01", Node: "node-01"},
		Labels:  map[string]string{"node": "node-01", "entity_scope": "node", "cluster": "c1", "rule": rule},
		Message: "GPU 3 hung", StartsAt: metav1.NewTime(t0), LastSeenAt: metav1.NewTime(t0), Count: 1,
	}}
	if state == v1.AlertStateResolved {
		ends := metav1.NewTime(t0.Add(time.Hour))
		a.Status.EndsAt = &ends
	}
	if change != nil {
		change(&a.Status)
	}
	return a
}

func channel(name string, typ v1.NotificationChannelType, change func(*v1.NotificationChannelSpec)) *v1.NotificationChannel {
	ch := &v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.NotificationChannelSpec{Type: typ}}
	ref := v1.URLChannel{URLSecretRef: v1.SecretKeyReference{Namespace: "primus-safe", Name: name, Key: "url"}}
	switch typ {
	case v1.NotificationChannelTeams:
		ch.Spec.Teams = &ref
	case v1.NotificationChannelWebhook:
		ch.Spec.Webhook = &ref
	case v1.NotificationChannelEmail:
		ch.Spec.Email = &v1.EmailChannel{Recipients: []string{"oncall@example.com"}}
	}
	if change != nil {
		change(&ch.Spec)
	}
	return ch
}

func rule(name string, channels []string, template string) *v1.AlertRule {
	return &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.AlertRuleSpec{
		Type: v1.AlertRuleMetric, Severity: v1.AlertSeverityCritical, Metric: &v1.MetricRule{Expr: "up == 0"},
		Subject:      &v1.AlertRuleSubject{Key: "node", Title: "Node"},
		Notification: &v1.AlertNotification{Channels: channels, Template: template},
	}}
}

func template(name string, typ v1.NotificationChannelType, body string) *v1.NotificationTemplate {
	return &v1.NotificationTemplate{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.NotificationTemplateSpec{ChannelType: typ, Format: v1.NotificationTemplateJSON, Body: body}}
}

// A firing alert is sent to each channel of its rule with the rule's template, once however often it is seen,
// also by another dispatcher that starts afresh.
func TestDispatchSendsTheChannelsOfTheRule(t *testing.T) {
	d, db := newDispatcher(t,
		rule("gpu-hang", []string{"teams-infra", "hooks", "mail"}, "card"),
		template("card", v1.NotificationChannelTeams, `{"title":{{.Title | json}},"subject":{{.SubjectValue | json}},"sent":{{.SentAt | json}}}`),
		channel("teams-infra", v1.NotificationChannelTeams, nil),
		channel("hooks", v1.NotificationChannelWebhook, nil),
		channel("mail", v1.NotificationChannelEmail, nil))
	a := alertObj("alert-3f9c2a71d4e8b605", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
	got := db.deliveries(t)
	require.Len(t, got, 3)
	teams := got[0]
	assert.Equal(t, alerttopic.Delivery{Kind: "alert", AlertID: "c1.3f9c2a71d4e8b605", State: "firing",
		Firing: alerttopic.FiringKey(0, t0, 1), Destination: "channel/teams-infra", Channel: "teams-infra",
		ChannelType: v1.NotificationChannelTeams, URLSecret: &v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "url"},
		Format: v1.NotificationTemplateJSON, Title: "[FIRING] gpu-hang",
		Body: `{"title":"[FIRING] gpu-hang","subject":"node-01","sent":"2026-12-09T08:00:30Z"}`}, teams)
	// The webhook channel is not of the template's type, so it takes the built-in template.
	assert.Contains(t, got[1].Body, `"alertName":"gpu-hang"`)
	assert.Equal(t, []string{"oncall@example.com"}, got[2].Recipients)
	assert.Contains(t, got[2].Body, "<html>")

	require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
	again, _ := newDispatcher(t)
	again.client, again.db = d.client, db
	require.NoError(t, again.dispatch(context.Background(), keyOf(a), a, lister(a)))
	assert.Len(t, db.deliveries(t), 3)
}

// A resolved alert goes to the destinations its firing went to, and a new firing of the alert is sent again.
// A signal of a FaultRule is not sent on its own, wherever an alert of the same rule would go.
func TestDispatchLeavesOutTheSignalsOfFaultRules(t *testing.T) {
	d, db := newDispatcher(t, channel("ops", v1.NotificationChannelTeams, nil), rule("gpu-lost", []string{"ops"}, ""))
	send := func(name string, labels map[string]string) int {
		a := alertObj(name, "gpu-lost", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = labels })
		require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
		return len(db.deliveries(t))
	}
	assert.Equal(t, 0, send("a", map[string]string{"rule": "gpu-lost", v1.FaultSourceLabel: "metric"}))
	assert.Equal(t, 1, send("b", map[string]string{"rule": "gpu-lost"}))
	assert.Equal(t, 2, send("c", map[string]string{v1.FaultSourceLabel: "metric"}), "only the platform's rules have the rule label")
}

func TestDispatchResolvesWhereItFired(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil),
		channel("late", v1.NotificationChannelWebhook, nil))
	firing := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))

	// A channel added to the rule after the alert fired is not told it resolved.
	updated := rule("gpu-hang", []string{"teams-infra", "late"}, "")
	require.NoError(t, d.client.Update(context.Background(), withVersion(t, d.client, updated)))
	resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(resolved), resolved, lister(resolved)))
	assert.Equal(t, []string{"firing teams-infra", "resolved teams-infra"}, destinations(db.deliveries(t)))
	assert.Contains(t, db.deliveries(t)[1].Body, `"style":"good"`)

	again := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.StartsAt = metav1.NewTime(t0.Add(2 * time.Hour)) })
	require.NoError(t, d.dispatch(context.Background(), keyOf(again), again, lister(again)))
	assert.Equal(t, []string{"firing late", "firing teams-infra", "firing teams-infra", "resolved teams-infra"}, destinations(db.deliveries(t)))
}

// An alert that resolves and fires again with the same startsAt, as after a gap in its reports, is a new firing, a
// new row: both its firing and its resolve are sent again.
func TestDispatchNotifiesARefiringWithTheSameStart(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	for _, row := range []int64{10, 20} {
		withRow := func(s *v1.AlertStatus) { s.FiringID = row }
		firing := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, withRow)
		require.NoError(t, d.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))
		resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, withRow)
		require.NoError(t, d.dispatch(context.Background(), keyOf(resolved), resolved, lister(resolved)))
	}
	got := db.deliveries(t)
	require.Len(t, got, 4)
	assert.Equal(t, []string{"firing", "resolved", "firing", "resolved"}, []string{got[0].State, got[1].State, got[2].State, got[3].State})
	assert.Equal(t, alerttopic.FiringKey(20, t0, 1), got[3].Firing)
}

// The count falls while an alert fires, as the data plane's retention deletes its old ended rows: the firing is the
// same row, so nothing is sent again, also by a dispatcher that starts afresh.
func TestDispatchIgnoresAFallingCount(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	for _, count := range []int64{3, 2, 1} {
		firing := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.FiringID, s.Count = 30, count })
		fresh, _ := newDispatcher(t)
		fresh.client, fresh.db = d.client, db
		require.NoError(t, fresh.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))
	}
	assert.Len(t, db.deliveries(t), 1)
}

// A resolved goes where its firing went, from the firing's records: to a channel removed from the rule since, and
// to the owner of a workload deleted since. An alert whose AlertRule was deleted does not fall back to the default
// channels, and its resolved still reaches the rule's channel.
func TestDispatchResolvedGoesWhereTheFiringWent(t *testing.T) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-x7k2p", Labels: map[string]string{v1.UserIdLabel: "alice"}}}
	def := channel("default-hooks", v1.NotificationChannelWebhook, nil)
	def.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	d, db := newDispatcher(t, rule("oom", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil), def,
		workload, user("alice", "alice@example.com", true))
	d.cfg.WorkloadRecipients = true
	workloadAlert := func(state string) *v1.Alert {
		return alertObj("alert-w", "oom", state, func(s *v1.AlertStatus) {
			s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, ID: "train-x7k2p"}
			s.Labels["entity_scope"] = "workload"
		})
	}
	firing := workloadAlert(v1.AlertStateFiring)
	require.NoError(t, d.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))
	assert.Equal(t, []string{"firing alice@example.com", "firing teams-infra"}, destinations(db.deliveries(t)))

	require.NoError(t, d.client.Delete(context.Background(), workload))
	require.NoError(t, d.client.Delete(context.Background(), &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: "oom"}}))
	again, _ := newDispatcher(t)
	again.client, again.db, again.cfg.WorkloadRecipients = d.client, db, true
	require.NoError(t, again.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))
	assert.Len(t, db.deliveries(t), 2, "the firing went to the default channels once the rule was deleted")

	resolved := workloadAlert(v1.AlertStateResolved)
	require.NoError(t, again.dispatch(context.Background(), keyOf(resolved), resolved, lister(resolved)))
	assert.Equal(t, []string{"firing alice@example.com", "firing teams-infra", "resolved alice@example.com", "resolved teams-infra"},
		destinations(db.deliveries(t)))
	for _, del := range db.deliveries(t)[2:] {
		assert.NotEmpty(t, del.Body)
	}
	teams := db.deliveries(t)[2]
	assert.Equal(t, []string{"teams-infra", string(v1.NotificationTemplateJSON)}, []string{teams.Channel, string(teams.Format)},
		"the Teams channel's template")
}

// A silence on the SaFE cluster's name holds an alert that carries a cluster label of its own; that label stays
// matchable as exported_cluster.
func TestSilenceMatchesTheSaFEClusterName(t *testing.T) {
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels["cluster"] = "prod-east" })
	set := alertLabels("c1", a)
	assert.Equal(t, []string{"c1", "prod-east"}, []string{set["cluster"], set["exported_cluster"]})
	same := alertLabels("c1", alertObj("alert-2", "r", v1.AlertStateFiring, nil))
	assert.NotContains(t, same, "exported_cluster")

	assert.True(t, matchesAll([]v1.AlertMatcher{{Name: "cluster", Value: "c1"}}, set))
	assert.True(t, matchesAll([]v1.AlertMatcher{{Name: "exported_cluster", Value: "prod-.*", IsRegex: true}}, set))
}

// An alert waits while its cluster's informer has not synced; what was submitted for an alert goes with its object.
func TestProcessWaitsForTheInformerAndForgetsDeletedAlerts(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	synced := false
	d.watchers["c1"] = &watcher{lister: lister(a), synced: func() bool { return synced }, stop: make(chan struct{})}
	key := keyOf(a)
	require.NoError(t, d.process(context.Background(), key))
	assert.Empty(t, db.deliveries(t))
	require.Eventually(t, func() bool { return d.queue.Len() == 1 }, 5*time.Second, 50*time.Millisecond, "the alert is queued again")

	synced = true
	require.NoError(t, d.process(context.Background(), key))
	assert.Len(t, db.deliveries(t), 1)
	assert.Len(t, d.submitted[key], 1)
	d.forget(key)
	assert.NotContains(t, d.submitted, key)
}

// The delivery records older than the retention are deleted in batches until a batch is short.
func TestDeleteOldRecordsInBatches(t *testing.T) {
	d, db := newDispatcher(t)
	db.deleted = []int64{retentionBatch, retentionBatch, 3}
	before := t0.Add(-d.cfg.Retention)
	d.deleteOldRecords(context.Background(), before)
	assert.Equal(t, []time.Time{before, before, before}, db.deleteCalls)
	assert.Equal(t, t0.Add(30*time.Second).Add(-maxOpenRetention), db.openBefore, "the records of an open firing are kept a year")
	db.err = errors.New("down")
	d.deleteOldRecords(context.Background(), before)
	assert.Len(t, db.deleteCalls, 4)
}

// A resolved alert reads its firing's records once, whether it was sent or never had a record: the resyncs after
// make no read, until the object goes.
func TestDispatchReadsAResolvedOnce(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	firing := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(firing), firing, lister(firing)))
	for _, a := range []*v1.Alert{alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil),
		alertObj("alert-never", "gpu-hang", v1.AlertStateResolved, nil)} {
		before := db.listCalls
		for range 10 {
			require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
		}
		assert.Equal(t, before+1, db.listCalls, a.Name)
	}
	assert.Len(t, db.deliveries(t), 2)
	d.forget(keyOf(firing))
	resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(resolved), resolved, lister(resolved)))
	assert.Len(t, db.deliveries(t), 2, "a read after the object went sends nothing twice")
}

func withVersion(t *testing.T, c client.Client, r *v1.AlertRule) *v1.AlertRule {
	current := &v1.AlertRule{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: r.Name}, current))
	r.ResourceVersion = current.ResourceVersion
	return r
}

// A silence active now holds an alert back, by equality or a regular expression over the whole value, also on the
// cluster and alert name; once it ends the alert is sent.
func TestDispatchHonoursSilences(t *testing.T) {
	for name, wait := range gatherings {
		t.Run(name, func(t *testing.T) {
			silence := &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "maint"}, Spec: v1.AlertSilenceSpec{
				Matchers: []v1.AlertMatcher{{Name: "node", Value: "node-0[0-9]", IsRegex: true}, {Name: "alertname", Value: "gpu-hang"}, {Name: "cluster", Value: "c1"}},
				StartsAt: metav1.NewTime(t0.Add(-time.Hour)), EndsAt: metav1.NewTime(t0.Add(time.Hour))}}
			d, db := newDispatcher(t, silence, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
			d.cfg.GroupWait = wait
			a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
			require.NoError(t, dispatchFlushed(d, a, lister(a)))
			assert.Empty(t, db.deliveries(t))

			assert.False(t, matchesAll([]v1.AlertMatcher{{Name: "node", Value: "node", IsRegex: true}}, alertLabels("c1", a)), "a partial match")
			assert.False(t, matchesAll([]v1.AlertMatcher{{Name: "node", Value: "(", IsRegex: true}}, alertLabels("c1", a)), "a bad expression")
			assert.False(t, matchesAll(nil, alertLabels("c1", a)), "no matchers")

			d.now = func() time.Time { return t0.Add(2 * time.Hour) }
			require.NoError(t, dispatchFlushed(d, a, lister(a)))
			assert.Len(t, db.deliveries(t), 1)
		})
	}
}

// An alert about a GPU on a node is held back while a critical alert about the node fires, unless inhibition is off.
func TestDispatchInhibits(t *testing.T) {
	for name, wait := range gatherings {
		t.Run(name, func(t *testing.T) { testDispatchInhibits(t, wait) })
	}
}

func testDispatchInhibits(t *testing.T, wait time.Duration) {
	d, db := newDispatcher(t, rule("gpu-ecc", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	d.cfg.GroupWait = wait
	nodeDown := alertObj("alert-node", "node-down", v1.AlertStateFiring, nil)
	gpu := alertObj("alert-gpu", "gpu-ecc", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Labels = map[string]string{"node": "node-01", "gpu_id": "3", "entity_scope": "gpu"}
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: "node-01"}
	})
	require.NoError(t, dispatchFlushed(d, gpu, lister(nodeDown, gpu)))
	assert.Empty(t, db.deliveries(t))

	warning := alertObj("alert-node", "node-down", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Severity = "warning" })
	require.NoError(t, dispatchFlushed(d, gpu, lister(warning, gpu)))
	assert.Len(t, db.deliveries(t), 1)

	d.cfg.Inhibit = false
	other := alertObj("alert-gpu2", "gpu-ecc", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = map[string]string{"node": "node-01", "entity_scope": "gpu"} })
	require.NoError(t, dispatchFlushed(d, other, lister(nodeDown, other)))
	assert.Len(t, db.deliveries(t), 2)
	held, err := d.inhibited(context.Background(), "c1", alertObj("alert-x", "r", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Labels = map[string]string{"entity_scope": "gpu"}
		s.Subject = v1.AlertSubject{}
	}), lister(nodeDown))
	require.NoError(t, err)
	assert.False(t, held, "an alert on no node")
}

// An alert of no rule goes to the default channels; a channel that is disabled or does not exist is skipped, and a
// template that does not render gives way to the built-in one.
func TestDispatchDefaultChannelsAndFallbacks(t *testing.T) {
	for name, wait := range gatherings {
		t.Run(name, func(t *testing.T) { testDispatchDefaultChannelsAndFallbacks(t, wait) })
	}
}

func testDispatchDefaultChannelsAndFallbacks(t *testing.T, wait time.Duration) {
	broken := template("broken", v1.NotificationChannelTeams, `{"x":{{.Missing.Field}}}`)
	def := channel("default-teams", v1.NotificationChannelTeams, func(s *v1.NotificationChannelSpec) { s.DefaultTemplate = "broken" })
	def.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	off := channel("off", v1.NotificationChannelWebhook, func(s *v1.NotificationChannelSpec) { s.Disabled = true })
	off.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	d, db := newDispatcher(t, broken, def, off, rule("r", []string{"gone", "off"}, "missing"))
	d.cfg.GroupWait = wait

	agent := alertObj("alert-agent", "agent-check-GPU-001", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Source = "agent"
		delete(s.Labels, "rule")
	})
	require.NoError(t, dispatchFlushed(d, agent, lister(agent)))
	got := db.deliveries(t)
	require.Len(t, got, 1)
	assert.Equal(t, "default-teams", got[0].Channel)
	assert.Contains(t, got[0].Body, "AdaptiveCard")
	assert.Contains(t, got[0].Body, "node check")

	ruled := alertObj("alert-r", "r", v1.AlertStateFiring, nil)
	require.NoError(t, dispatchFlushed(d, ruled, lister(ruled)))
	assert.Len(t, db.deliveries(t), 1)

	// A state that is neither does nothing.
	odd := alertObj("alert-odd", "r", "pending", nil)
	require.NoError(t, dispatchFlushed(d, odd, lister(odd)))
}

func user(id, email string, notify bool) *v1.User {
	u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: id, Annotations: map[string]string{v1.UserEmailAnnotation: email}}}
	if notify {
		u.Annotations[v1.UserEnableNotificationAnnotation] = v1.TrueStr
	}
	return u
}

// An alert about a SaFE Workload is also sent by e-mail to its owner and the managers of its workspace who take
// notifications, each once.
func TestDispatchSendsWorkloadRecipients(t *testing.T) {
	for name, wait := range gatherings {
		t.Run(name, func(t *testing.T) { testDispatchSendsWorkloadRecipients(t, wait) })
	}
}

func testDispatchSendsWorkloadRecipients(t *testing.T, wait time.Duration) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-x7k2p", Labels: map[string]string{v1.UserIdLabel: "alice"}},
		Spec: v1.WorkloadSpec{Workspace: "team-a"}}
	workspace := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}, Spec: v1.WorkspaceSpec{Managers: []string{"bob", "carol", "alice", "nobody"}}}
	d, db := newDispatcher(t, workload, workspace, user("alice", "alice@example.com", true), user("bob", "bob@example.com", true),
		user("carol", "carol@example.com", false))
	d.cfg.WorkloadRecipients, d.cfg.GroupWait = true, wait
	a := alertObj("alert-w", "oom", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Severity = "warning"
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, SafeUID: "u-1", ID: "train-x7k2p", Namespace: "team-a"}
		s.Labels = map[string]string{"workload": "u-1", "entity_scope": "workload"}
	})
	require.NoError(t, dispatchFlushed(d, a, lister(a)))
	assert.Equal(t, []string{"firing alice@example.com", "firing bob@example.com"}, destinations(db.deliveries(t)))
	assert.Contains(t, db.deliveries(t)[0].Body, "train-x7k2p")

	gone := alertObj("alert-g", "oom", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, ID: "gone"}
	})
	require.NoError(t, dispatchFlushed(d, gone, lister(gone)))
	assert.Len(t, db.deliveries(t), 2)
}

// A store that fails fails the dispatch, which is retried.
func TestDispatchStoreFailures(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	db.err = errors.New("down")
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	assert.ErrorContains(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)), "down")
	db.err = nil
	db.exists = errors.New("down")
	resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil)
	assert.Error(t, d.dispatch(context.Background(), keyOf(resolved), resolved, lister(resolved)))
}

func TestTemplateDataSubjects(t *testing.T) {
	w := alertObj("alert-w", "r", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, Name: "nb"}
	})
	data := templateData("c1", w, nil, t0)
	assert.Equal(t, []string{"workload", "Workload", "nb"}, []string{data.SubjectKey, data.SubjectTitle, data.SubjectValue})
	n := alertObj("alert-n", "r", v1.AlertStateFiring, nil)
	data = templateData("c1", n, nil, t0)
	assert.Equal(t, []string{"node", "Node", "node-01", "metric rule", "attention"}, []string{data.SubjectKey, data.SubjectTitle, data.SubjectValue, data.Source, data.SeverityColor})
	keyed := rule("r", nil, "")
	keyed.Spec.Subject = &v1.AlertRuleSubject{Key: "gpu_id"}
	data = templateData("c1", n, keyed, t0)
	assert.Equal(t, []string{"", ""}, []string{data.SubjectKey, data.SubjectValue}, "a subject label the alert does not carry")
	c := alertObj("alert-c", "r", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectCluster} })
	assert.Empty(t, templateData("c1", c, nil, t0).SubjectValue)
	assert.Equal(t, "c1.3f9c", AlertID("c1", "alert-3f9c"))
}

// Run watches every cluster with a client, sends its alerts, and stops watching a cluster that is gone.
func TestRunWatchesTheClusters(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	d, db := newDispatcher(t, cluster, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	amd := amdfake.NewSimpleClientset(alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)) //nolint:staticcheck
	key := new(int)
	builds := 0
	d.clients = func(name string) (any, func() (versioned.Interface, error), error) {
		if name != "c1" {
			return nil, nil, errors.New("no client")
		}
		return key, func() (versioned.Interface, error) { builds++; return amd, nil }, nil
	}
	d.cfg.SyncInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.Run(ctx)
		close(done)
	}()
	require.Eventually(t, func() bool { return len(db.deliveries(t)) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, builds, "the client is built once while its key stays")

	require.NoError(t, d.client.Delete(ctx, cluster))
	require.Eventually(t, func() bool { return d.watcherOf("c1") == nil }, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	assert.NoError(t, d.process(context.Background(), alertKey{cluster: "c1", name: "alert-1"}), "an alert of a cluster no longer watched")
}

// A client that is replaced is watched again; one that cannot be built is skipped, and a cluster list that fails
// changes nothing.
func TestSyncWatchersRebuildsAReplacedClient(t *testing.T) {
	d, _ := newDispatcher(t, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2"}})
	defer d.stopAll()
	keys := map[string]any{"c1": new(int), "c2": new(int)}
	builds := 0
	d.clients = func(name string) (any, func() (versioned.Interface, error), error) {
		return keys[name], func() (versioned.Interface, error) {
			if name == "c2" {
				return nil, errors.New("bad config")
			}
			builds++
			return amdfake.NewSimpleClientset(), nil //nolint:staticcheck
		}, nil
	}
	d.syncWatchers(context.Background())
	first := d.watcherOf("c1")
	require.NotNil(t, first)
	assert.Nil(t, d.watcherOf("c2"))
	keys["c1"] = new(int)
	d.syncWatchers(context.Background())
	assert.NotSame(t, first, d.watcherOf("c1"))
	assert.Equal(t, 2, builds)

	broken := ctrlfake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	d.client = broken
	d.syncWatchers(context.Background())
	assert.NotNil(t, d.watcherOf("c1"))
}

// An alert that cannot be sent is tried again, a few times, then left to the next resync.
func TestProcessNextRetries(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	d.watchers["c1"] = &watcher{lister: lister(a), stop: make(chan struct{})}
	db.err = errors.New("down")
	key := alertKey{cluster: "c1", name: "alert-1"}
	d.queue.Add(key)
	for range maxRetries + 1 {
		require.True(t, d.processNext(context.Background()))
	}
	assert.Equal(t, 0, d.queue.NumRequeues(key))
	assert.Equal(t, 0, d.queue.Len())
	assert.NoError(t, d.process(context.Background(), alertKey{cluster: "c1", name: "gone"}))
	d.queue.ShutDown()
	assert.False(t, d.processNext(context.Background()))
}

// A management API that fails fails the dispatch.
func TestDispatchAPIErrors(t *testing.T) {
	a := alertObj("alert-w", "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, ID: "train-x7k2p"}
	})
	for _, kind := range []string{"AlertSilenceList", "AlertRule", "NotificationChannel", "NotificationTemplate", "Workload",
		"Workspace", "User", "NotificationChannelList"} {
		objs := []client.Object{rule("gpu-hang", []string{"teams-infra"}, "card"), channel("teams-infra", v1.NotificationChannelTeams, nil),
			&v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-x7k2p", Labels: map[string]string{v1.UserIdLabel: "alice"}},
				Spec: v1.WorkloadSpec{Workspace: "team-a"}}}
		alert := a
		if kind == "NotificationChannelList" {
			objs = nil
			alert = alertObj("alert-x", "", v1.AlertStateFiring, nil)
		}
		failing := kind
		c := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if kindOf(t, c, obj) == failing {
					return errors.New("api down")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if kindOf(t, c, list) == failing {
					return errors.New("api down")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
		cfg := DefaultConfig()
		cfg.WorkloadRecipients = true
		d := NewDispatcher(c, newFakeStore(), nil, cfg)
		assert.ErrorContains(t, d.dispatch(context.Background(), keyOf(alert), alert, lister(alert)), "api down", kind)
	}
}

func kindOf(t *testing.T, c client.Client, obj runtime.Object) string {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	require.NoError(t, err)
	return gvk.Kind
}

func TestSecretResolver(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "primus-safe", Name: "teams-infra"},
		Data: map[string][]byte{"url": []byte(" https://teams.example/hook \n")}}
	c := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(secret).Build()
	resolve := secretResolver(c)
	url, err := resolve(context.Background(), v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "url"})
	require.NoError(t, err)
	assert.Equal(t, "https://teams.example/hook", url)
	_, err = resolve(context.Background(), v1.SecretKeyReference{Namespace: "other", Name: "teams-infra", Key: "url"})
	assert.ErrorContains(t, err, "must be in primus-safe")
	_, err = resolve(context.Background(), v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "token"})
	assert.ErrorContains(t, err, "no key token")
	_, err = resolve(context.Background(), v1.SecretKeyReference{Namespace: "primus-safe", Name: "gone", Key: "url"})
	assert.Error(t, err)
}

func TestFactoryClients(t *testing.T) {
	objects := commonutils.NewObjectManager()
	clients := factoryClients(objects)
	_, _, err := clients("c1")
	assert.Error(t, err)
	objects.AddOrReplace("c1", commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", nil))
	key, build, err := clients("c1")
	require.NoError(t, err)
	assert.NotNil(t, key)
	_, err = build()
	assert.ErrorContains(t, err, "no REST config")
}

// An alert of a rule on the owner's workload, of a severity.
func workloadAlert(name, severity string) *v1.Alert {
	return alertObj(name, "infer-unavailable", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Severity = severity
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, ID: "svc"}
		s.Labels = map[string]string{"rule": "infer-unavailable", "entity_scope": "workload", "workload_id": "svc"}
	})
}

// While the node of a workload has a critical fault, the channels are not told of the workload's alerts, which the owner
// still is.
func TestAFaultyNodeHoldsBackTheChannelsOnly(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f"}, Spec: v1.FaultSpec{Source: v1.FaultSourceRule, Severity: "critical", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "sf-n1"}}}
	svc := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "svc", Labels: map[string]string{v1.UserIdLabel: "alice"}},
		Status: v1.WorkloadStatus{NodeUsage: []v1.NodePodUsage{{Node: "sf-n1", Running: map[string]int{"0": 1}}}}}
	send := func(objs ...client.Object) []string {
		d, db := newDispatcher(t, append(objs, svc.DeepCopy(), user("alice", "alice@example.com", false), rule("infer-unavailable", []string{"ops"}, ""),
			channel("ops", v1.NotificationChannelTeams, nil))...)
		d.cfg.WorkloadRecipients, d.cfg.GroupWait = true, 30*time.Second
		a := workloadAlert("alert-1", "critical")
		require.NoError(t, dispatchFlushed(d, a, lister(a)))
		return destinations(db.deliveries(t))
	}
	assert.Equal(t, []string{"firing alice@example.com", "firing ops"}, send())
	assert.Equal(t, []string{"firing alice@example.com"}, send(fault))
	stopped := fault.DeepCopy()
	stopped.Spec.StoppedBy = "admin"
	assert.Len(t, send(stopped), 2)
	elsewhere := fault.DeepCopy()
	elsewhere.Spec.Node.AdminName = "sf-n2"
	assert.Len(t, send(elsewhere), 2)
}

// A critical alert is told to an owner who has not chosen; another only to one who has notifications on; none when the
// rule says no. An alert of a workspace goes to its managers.
func TestWhichOwnersAreTold(t *testing.T) {
	workspace := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{Managers: []string{"bob"}}}
	svc := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "svc", Labels: map[string]string{v1.UserIdLabel: "alice"}}, Spec: v1.WorkloadSpec{Workspace: "ws"}}
	no := false
	quiet := rule("infer-unavailable", nil, "")
	quiet.Spec.Notification.Owners = &no
	send := func(r *v1.AlertRule, a *v1.Alert) []string {
		d, db := newDispatcher(t, workspace.DeepCopy(), svc.DeepCopy(), user("alice", "alice@example.com", false), user("bob", "bob@example.com", true), r)
		d.cfg.WorkloadRecipients = true
		require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
		return destinations(db.deliveries(t))
	}
	assert.Equal(t, []string{"firing alice@example.com", "firing bob@example.com"}, send(rule("infer-unavailable", nil, ""), workloadAlert("a", "critical")))
	assert.Equal(t, []string{"firing bob@example.com"}, send(rule("infer-unavailable", nil, ""), workloadAlert("a", "warning")))
	assert.Empty(t, send(quiet, workloadAlert("a", "critical")))
	ws := alertObj("w", "ci-runner-start-failures", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkspace, Name: "ws"}
	})
	assert.Equal(t, []string{"firing bob@example.com"}, send(rule("ci-runner-start-failures", nil, ""), ws))
}

// The channels of an override are those of its cluster.
func TestTheChannelsOfAnOverride(t *testing.T) {
	r := rule("gpu-hang", []string{"ops"}, "")
	r.Spec.Overrides = []v1.AlertRuleOverride{{Clusters: []string{"c1"}, Channels: []string{"gpu-team"}}}
	d, db := newDispatcher(t, r, channel("ops", v1.NotificationChannelTeams, nil), channel("gpu-team", v1.NotificationChannelTeams, nil))
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
	assert.Equal(t, []string{"firing gpu-team"}, destinations(db.deliveries(t)))
}

// A rule that names no channel goes to the default ones, unless it says no.
func TestTheDefaultChannelsOfARule(t *testing.T) {
	main := channel("main", v1.NotificationChannelTeams, nil)
	main.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	no := false
	for name, tc := range map[string]struct {
		notification *v1.AlertNotification
		want         []string
	}{
		"nothing said":  {nil, []string{"firing main"}},
		"no channel":    {&v1.AlertNotification{Owners: &no}, []string{"firing main"}},
		"a channel":     {&v1.AlertNotification{Channels: []string{"ops"}}, []string{"firing ops"}},
		"the rule says": {&v1.AlertNotification{DefaultChannels: &no}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			r := rule("gpu-hang", nil, "")
			r.Spec.Notification = tc.notification
			d, db := newDispatcher(t, r, main.DeepCopy(), channel("ops", v1.NotificationChannelTeams, nil))
			a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
			require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
			assert.ElementsMatch(t, tc.want, destinations(db.deliveries(t)))
		})
	}
}

// While a node has a critical fault, the channels are not told of its other alerts, but of the critical ones.
func TestAFaultyNodeHoldsBackItsOwnAlerts(t *testing.T) {
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f"}, Spec: v1.FaultSpec{Source: v1.FaultSourceRule, Severity: "critical", Node: &v1.FaultNode{ClusterName: "c1", AdminName: "n1"}}}
	for severity, want := range map[string]int{"warning": 0, "critical": 1} {
		for node, n := range map[string]int{"n1": want, "n2": 1} {
			d, db := newDispatcher(t, fault.DeepCopy(), rule("gpu-reset", []string{"ops"}, ""), channel("ops", v1.NotificationChannelTeams, nil))
			a := alertObj("alert-1", "gpu-reset", v1.AlertStateFiring, func(s *v1.AlertStatus) {
				s.Severity = severity
				s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: node, Node: node}
				s.Labels = map[string]string{"rule": "gpu-reset", "entity_scope": "node", "node": node}
			})
			require.NoError(t, d.dispatch(context.Background(), keyOf(a), a, lister(a)))
			assert.Len(t, db.deliveries(t), n, "%s on %s", severity, node)
		}
	}
}
