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

func (f *fakeStore) NotificationExists(_ context.Context, _, uid string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.byUID[uid]
	return ok, f.exists
}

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
		Message: "GPU 3 hung", StartsAt: metav1.NewTime(t0), LastSeenAt: metav1.NewTime(t0),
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
	require.NoError(t, d.dispatch(context.Background(), "c1", a, lister(a)))
	got := db.deliveries(t)
	require.Len(t, got, 3)
	teams := got[0]
	assert.Equal(t, alerttopic.Delivery{Kind: "alert", AlertID: "c1.3f9c2a71d4e8b605", State: "firing", Channel: "teams-infra",
		ChannelType: v1.NotificationChannelTeams, URLSecret: &v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams-infra", Key: "url"},
		Format: v1.NotificationTemplateJSON, Title: "[FIRING] gpu-hang",
		Body: `{"title":"[FIRING] gpu-hang","subject":"node-01","sent":"2026-12-09T08:00:30Z"}`}, teams)
	// The webhook channel is not of the template's type, so it takes the built-in template.
	assert.Contains(t, got[1].Body, `"alertName":"gpu-hang"`)
	assert.Equal(t, []string{"oncall@example.com"}, got[2].Recipients)
	assert.Contains(t, got[2].Body, "<html>")

	require.NoError(t, d.dispatch(context.Background(), "c1", a, lister(a)))
	again, _ := newDispatcher(t)
	again.client, again.db = d.client, db
	require.NoError(t, again.dispatch(context.Background(), "c1", a, lister(a)))
	assert.Len(t, db.deliveries(t), 3)
}

// A resolved alert goes to the destinations its firing went to, and a new firing of the alert is sent again.
func TestDispatchResolvesWhereItFired(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil),
		channel("late", v1.NotificationChannelWebhook, nil))
	firing := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), "c1", firing, lister(firing)))

	// A channel added to the rule after the alert fired is not told it resolved.
	updated := rule("gpu-hang", []string{"teams-infra", "late"}, "")
	require.NoError(t, d.client.Update(context.Background(), withVersion(t, d.client, updated)))
	resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil)
	require.NoError(t, d.dispatch(context.Background(), "c1", resolved, lister(resolved)))
	assert.Equal(t, []string{"firing teams-infra", "resolved teams-infra"}, destinations(db.deliveries(t)))
	assert.Contains(t, db.deliveries(t)[1].Body, `"style":"good"`)

	again := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.StartsAt = metav1.NewTime(t0.Add(2 * time.Hour)) })
	require.NoError(t, d.dispatch(context.Background(), "c1", again, lister(again)))
	assert.Equal(t, []string{"firing late", "firing teams-infra", "firing teams-infra", "resolved teams-infra"}, destinations(db.deliveries(t)))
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
	silence := &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "maint"}, Spec: v1.AlertSilenceSpec{
		Matchers: []v1.AlertMatcher{{Name: "node", Value: "node-0[0-9]", IsRegex: true}, {Name: "alertname", Value: "gpu-hang"}, {Name: "cluster", Value: "c1"}},
		StartsAt: metav1.NewTime(t0.Add(-time.Hour)), EndsAt: metav1.NewTime(t0.Add(time.Hour))}}
	d, db := newDispatcher(t, silence, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), "c1", a, lister(a)))
	assert.Empty(t, db.deliveries(t))

	assert.False(t, matchesAll([]v1.AlertMatcher{{Name: "node", Value: "node", IsRegex: true}}, alertLabels("c1", a)), "a partial match")
	assert.False(t, matchesAll([]v1.AlertMatcher{{Name: "node", Value: "(", IsRegex: true}}, alertLabels("c1", a)), "a bad expression")
	assert.False(t, matchesAll(nil, alertLabels("c1", a)), "no matchers")

	d.now = func() time.Time { return t0.Add(2 * time.Hour) }
	require.NoError(t, d.dispatch(context.Background(), "c1", a, lister(a)))
	assert.Len(t, db.deliveries(t), 1)
}

// An alert about a GPU on a node is held back while a critical alert about the node fires, unless inhibition is off.
func TestDispatchInhibits(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-ecc", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	nodeDown := alertObj("alert-node", "node-down", v1.AlertStateFiring, nil)
	gpu := alertObj("alert-gpu", "gpu-ecc", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Labels = map[string]string{"node": "node-01", "gpu_id": "3", "entity_scope": "gpu"}
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectNode, Name: "node-01"}
	})
	require.NoError(t, d.dispatch(context.Background(), "c1", gpu, lister(nodeDown, gpu)))
	assert.Empty(t, db.deliveries(t))

	warning := alertObj("alert-node", "node-down", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Severity = "warning" })
	require.NoError(t, d.dispatch(context.Background(), "c1", gpu, lister(warning, gpu)))
	assert.Len(t, db.deliveries(t), 1)

	d.cfg.Inhibit = false
	other := alertObj("alert-gpu2", "gpu-ecc", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Labels = map[string]string{"node": "node-01", "entity_scope": "gpu"} })
	require.NoError(t, d.dispatch(context.Background(), "c1", other, lister(nodeDown, other)))
	assert.Len(t, db.deliveries(t), 2)
	assert.False(t, inhibited(alertObj("alert-x", "r", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Labels = map[string]string{"entity_scope": "gpu"}
		s.Subject = v1.AlertSubject{}
	}), lister(nodeDown)), "an alert on no node")
}

// An alert of no rule goes to the default channels; a channel that is disabled or does not exist is skipped, and a
// template that does not render gives way to the built-in one.
func TestDispatchDefaultChannelsAndFallbacks(t *testing.T) {
	broken := template("broken", v1.NotificationChannelTeams, `{"x":{{.Missing.Field}}}`)
	def := channel("default-teams", v1.NotificationChannelTeams, func(s *v1.NotificationChannelSpec) { s.DefaultTemplate = "broken" })
	def.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	off := channel("off", v1.NotificationChannelWebhook, func(s *v1.NotificationChannelSpec) { s.Disabled = true })
	off.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	d, db := newDispatcher(t, broken, def, off, rule("r", []string{"gone", "off"}, "missing"))

	agent := alertObj("alert-agent", "agent-check-GPU-001", v1.AlertStateFiring, func(s *v1.AlertStatus) { s.Source = "agent" })
	require.NoError(t, d.dispatch(context.Background(), "c1", agent, lister(agent)))
	got := db.deliveries(t)
	require.Len(t, got, 1)
	assert.Equal(t, "default-teams", got[0].Channel)
	assert.Contains(t, got[0].Body, "AdaptiveCard")
	assert.Contains(t, got[0].Body, "node check")

	ruled := alertObj("alert-r", "r", v1.AlertStateFiring, nil)
	require.NoError(t, d.dispatch(context.Background(), "c1", ruled, lister(ruled)))
	assert.Len(t, db.deliveries(t), 1)

	// A state that is neither does nothing.
	odd := alertObj("alert-odd", "r", "pending", nil)
	require.NoError(t, d.dispatch(context.Background(), "c1", odd, lister(odd)))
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
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-x7k2p", Labels: map[string]string{v1.UserIdLabel: "alice"}},
		Spec: v1.WorkloadSpec{Workspace: "team-a"}}
	workspace := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}, Spec: v1.WorkspaceSpec{Managers: []string{"bob", "carol", "alice", "nobody"}}}
	d, db := newDispatcher(t, workload, workspace, user("alice", "alice@example.com", true), user("bob", "bob@example.com", true),
		user("carol", "carol@example.com", false))
	a := alertObj("alert-w", "oom", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, SafeUID: "u-1", ID: "train-x7k2p", Namespace: "team-a"}
		s.Labels = map[string]string{"workload": "u-1", "entity_scope": "workload"}
	})
	require.NoError(t, d.dispatch(context.Background(), "c1", a, lister(a)))
	assert.Equal(t, []string{"firing alice@example.com", "firing bob@example.com"}, destinations(db.deliveries(t)))
	assert.Contains(t, db.deliveries(t)[0].Body, "train-x7k2p")

	gone := alertObj("alert-g", "oom", v1.AlertStateFiring, func(s *v1.AlertStatus) {
		s.Subject = v1.AlertSubject{Kind: v1.AlertSubjectWorkload, ID: "gone"}
	})
	require.NoError(t, d.dispatch(context.Background(), "c1", gone, lister(gone)))
	assert.Len(t, db.deliveries(t), 2)
}

// A store that fails fails the dispatch, which is retried.
func TestDispatchStoreFailures(t *testing.T) {
	d, db := newDispatcher(t, rule("gpu-hang", []string{"teams-infra"}, ""), channel("teams-infra", v1.NotificationChannelTeams, nil))
	db.err = errors.New("down")
	a := alertObj("alert-1", "gpu-hang", v1.AlertStateFiring, nil)
	assert.ErrorContains(t, d.dispatch(context.Background(), "c1", a, lister(a)), "down")
	db.err = nil
	db.exists = errors.New("down")
	resolved := alertObj("alert-1", "gpu-hang", v1.AlertStateResolved, nil)
	assert.Error(t, d.dispatch(context.Background(), "c1", resolved, lister(resolved)))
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
		d := NewDispatcher(c, newFakeStore(), nil, DefaultConfig())
		assert.ErrorContains(t, d.dispatch(context.Background(), "c1", alert, lister(alert)), "api down", kind)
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
