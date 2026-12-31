/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alerting sends the alerts of the data planes. It watches the Alert objects dataplane-api writes on each
// data-plane cluster, holds back the silenced and the inhibited ones, gathers for a while the alerts of one rule
// going to one destination in one state, and submits one notification per group to SaFE's notification framework,
// which sends it and records the outcome. Every alert in a group gets a delivery of its own, identified by the
// alert's firing, its state and its destination, and the framework stores each once, so an alert seen again, after
// a restart, a new leader or a cluster reconnecting, is not sent again. The FaultEngine, which runs whether or not
// notifications are enabled, makes the Faults of the FaultRules and decides which nodes they isolate.
package alerting

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// Config configures the dispatcher.
type Config struct {
	// SyncInterval is how often the clusters are listed to watch the new ones and stop the gone ones.
	SyncInterval time.Duration
	// Resync goes over every alert again this often, so an alert whose silence ended is sent.
	Resync  time.Duration
	Workers int
	// Inhibit holds back the alerts about a GPU, an RDMA device or a workload on a node while a critical alert about
	// the node itself fires.
	Inhibit bool
	// WorkloadRecipients sends a workload's alerts by e-mail to its owner and the managers of its workspace.
	WorkloadRecipients bool
	// Retention is how long the delivery records are kept.
	Retention time.Duration
	// GroupWait is how long the alerts of one group, in one state and to one destination, are gathered into one
	// notification; 0 sends every alert on its own.
	GroupWait time.Duration
	// Faults sends the notifications of the faults, and PlatformNotice is whether a user who has not chosen is told of the
	// trouble the platform has with the user's workloads.
	Faults         bool
	PlatformNotice bool
}

// DefaultConfig lists the clusters every 30 seconds, goes over the alerts every minute, gathers each group's alerts
// for 30 seconds and keeps the delivery records 90 days. A workload's owner and workspace managers are not mailed
// unless enabled.
func DefaultConfig() Config {
	return Config{SyncInterval: 30 * time.Second, Resync: time.Minute, Workers: 2, Inhibit: true, Retention: 90 * 24 * time.Hour,
		GroupWait: 30 * time.Second, PlatformNotice: true}
}

// store is the notification table, and the faults and the workloads their notifications tell of, which outlive the objects.
type store interface {
	SelectFaults(ctx context.Context, query sqrl.Sqlizer, orderBy []string, limit, offset int) ([]*dbclient.Fault, error)
	SelectWorkloads(ctx context.Context, query sqrl.Sqlizer, orderBy []string, limit, offset int) ([]*dbclient.Workload, error)
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
	CreateNotification(ctx context.Context, data *dbmodel.Notification) (bool, error)
	NotificationExists(ctx context.Context, topic, uid string) (bool, error)
	ListNotificationsByName(ctx context.Context, topic, name string, limit int) ([]*dbmodel.Notification, error)
	DeleteNotificationsBefore(ctx context.Context, topic string, before, openBefore time.Time, limit int) (int64, error)
}

// clusterClients returns a key of a cluster's client, which changes when the client is replaced, as when the
// cluster's credentials are refreshed, and how to build the client of its Alert objects.
type clusterClients func(cluster string) (key any, build func() (versioned.Interface, error), err error)

type alertKey struct{ cluster, name string }

// Dispatcher sends the alerts of every data-plane cluster.
type Dispatcher struct {
	*alertWatchers
	db    store
	cfg   Config
	queue workqueue.TypedRateLimitingInterface[alertKey]
	now   func() time.Time

	// submitted are the uids each alert had submitted by this process, so an alert seen again does not query the
	// table; an alert's go when its object is deleted.
	submittedMu sync.Mutex
	submitted   map[alertKey]map[string]struct{}
	// resolved is, per alert, the firing whose resolved this process has dealt with.
	resolved map[alertKey]string

	groupMu sync.Mutex
	// groups are the notifications being gathered, by group key; held are the uids in them and in the groups the flush
	// is storing, heldAlerts how many of those each alert has, and groupSeq numbers the groups.
	groups     map[string]*pendingGroup
	held       map[string]bool
	heldAlerts map[alertKey]int
	groupSeq   uint64

	// noticed are the notices of the faults this process has dealt with, by fault; only runFaultNotices uses it.
	noticed map[string]map[string]bool
}

// NewDispatcher builds a dispatcher; c reads the management cluster's objects.
func NewDispatcher(c client.Client, db store, clients clusterClients, cfg Config) *Dispatcher {
	d := &Dispatcher{
		alertWatchers: newAlertWatchers(c, clients, cfg.Resync),
		db:            db,
		cfg:           cfg,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[alertKey](),
			workqueue.TypedRateLimitingQueueConfig[alertKey]{Name: "alert-dispatch"}),
		now:        time.Now,
		submitted:  map[alertKey]map[string]struct{}{},
		resolved:   map[alertKey]string{},
		groups:     map[string]*pendingGroup{},
		held:       map[string]bool{},
		heldAlerts: map[alertKey]int{},
		noticed:    map[string]map[string]bool{},
	}
	d.changed = d.queue.Add
	d.deleted = d.forget
	return d
}

// retentionInterval is how often the old delivery records are deleted, retentionBatch how many at once, and
// maxOpenRetention how long the records of a firing that has not resolved are kept at most.
const (
	retentionInterval = time.Hour
	retentionBatch    = 10000
	maxOpenRetention  = 365 * 24 * time.Hour
)

// Run watches the clusters and sends their alerts until ctx ends, and deletes the delivery records older than
// Retention.
func (d *Dispatcher) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range d.cfg.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d.processNext(ctx) {
			}
		}()
	}
	if d.cfg.GroupWait > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runFlush(ctx)
		}()
	}
	if d.cfg.Faults {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runFaultNotices(ctx)
		}()
	}
	ticker := time.NewTicker(d.cfg.SyncInterval)
	defer ticker.Stop()
	var swept time.Time
	for {
		d.syncWatchers(ctx)
		if now := d.now(); d.cfg.Retention > 0 && now.Sub(swept) >= retentionInterval {
			d.deleteOldRecords(ctx, now.Add(-d.cfg.Retention))
			swept = now
		}
		select {
		case <-ctx.Done():
			d.queue.ShutDown()
			wg.Wait()
			d.stopAll()
			// The gathered notifications are sent rather than dropped; ctx has ended, so they get a moment of
			// their own.
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			d.flush(flushCtx, true)
			cancel()
			return
		case <-ticker.C:
		}
	}
}

// deleteOldRecords deletes the delivery records created before, in batches. Those of a firing that has not
// resolved are kept until maxOpenRetention, so the resolved of an alert that fires for long still finds them.
func (d *Dispatcher) deleteOldRecords(ctx context.Context, before time.Time) {
	for {
		n, err := d.db.DeleteNotificationsBefore(ctx, topicAlert, before, d.now().Add(-maxOpenRetention), retentionBatch)
		if err != nil {
			klog.Warningf("[alert-dispatch] delete the delivery records before %s: %v", before.Format(time.RFC3339), err)
			return
		}
		if n < retentionBatch {
			return
		}
	}
}

// wasSubmitted reports whether this process submitted uid for the alert.
func (d *Dispatcher) wasSubmitted(key alertKey, uid string) bool {
	d.submittedMu.Lock()
	defer d.submittedMu.Unlock()
	_, ok := d.submitted[key][uid]
	return ok
}

// markSubmitted remembers that this process submitted uid for the alert.
func (d *Dispatcher) markSubmitted(key alertKey, uid string) {
	d.submittedMu.Lock()
	defer d.submittedMu.Unlock()
	if d.submitted[key] == nil {
		d.submitted[key] = map[string]struct{}{}
	}
	d.submitted[key][uid] = struct{}{}
}

// resolveDone reports whether the resolved of the alert's firing was dealt with by this process: submitted to every
// destination its firing went to, or found to have none. A resolved object stays a day, and its records are not
// read again at every resync.
func (d *Dispatcher) resolveDone(key alertKey, firing string) bool {
	d.submittedMu.Lock()
	defer d.submittedMu.Unlock()
	return d.resolved[key] == firing
}

// markResolveDone remembers that the resolved of the alert's firing was dealt with.
func (d *Dispatcher) markResolveDone(key alertKey, firing string) {
	d.submittedMu.Lock()
	defer d.submittedMu.Unlock()
	d.resolved[key] = firing
}

// forget drops what was submitted for an alert whose object is gone.
func (d *Dispatcher) forget(key alertKey) {
	d.submittedMu.Lock()
	defer d.submittedMu.Unlock()
	delete(d.submitted, key)
	delete(d.resolved, key)
}

// maxRetries is how often an alert that could not be sent is tried again before the next resync is left to it, and
// syncWait how soon an alert is looked at again while its cluster's informer has not synced.
const (
	maxRetries = 5
	syncWait   = time.Second
)

// processNext handles one queued alert; false once the queue is shut down. A failure is retried up to maxRetries.
func (d *Dispatcher) processNext(ctx context.Context) bool {
	key, quit := d.queue.Get()
	if quit {
		return false
	}
	defer d.queue.Done(key)
	if err := d.process(ctx, key); err != nil {
		if d.queue.NumRequeues(key) < maxRetries {
			d.queue.AddRateLimited(key)
			return true
		}
		klog.Warningf("[alert-dispatch] alert %s of cluster %s: %v; the next resync tries again", key.name, key.cluster, err)
	}
	d.queue.Forget(key)
	return true
}

// process dispatches one alert from its cluster's lister. Until the informer has synced the alert waits, since the
// node's critical alert that inhibits it may not have been listed yet.
func (d *Dispatcher) process(ctx context.Context, key alertKey) error {
	w := d.watcherOf(key.cluster)
	if w == nil {
		return nil
	}
	if w.synced != nil && !w.synced() {
		d.queue.AddAfter(key, syncWait)
		return nil
	}
	alert, err := w.lister.Get(key.name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return d.dispatch(ctx, key, alert, w.lister)
}

// dispatch submits the notifications of an alert in its state, unless it is silenced or inhibited. A firing goes to
// the alert's current destinations; a resolved goes to those its firing was sent to, read from the firing's delivery
// records, so a channel removed from the rule or the owner of a deleted workload still hears that it ended.
func (d *Dispatcher) dispatch(ctx context.Context, key alertKey, alert *v1.Alert, others amdlisters.AlertNamespaceLister) error {
	st := alert.Status
	if st.State != v1.AlertStateFiring && st.State != v1.AlertStateResolved {
		return nil
	}
	if isFaultSignal(alert) {
		return nil
	}
	cluster := key.cluster
	now := d.now()
	matchLabels := alertLabels(cluster, alert)
	silenced, err := d.silenced(ctx, matchLabels, now)
	if err != nil || silenced {
		return err
	}
	var rule *v1.AlertRule
	if st.Rule != "" {
		rule = &v1.AlertRule{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: st.Rule}, rule); apierrors.IsNotFound(err) {
			rule = nil
		} else if err != nil {
			return err
		}
	}
	if rule != nil {
		rule = rule.DeepCopy()
		rule.Spec = *rule.SpecFor(cluster)
	}
	ownersOnly := false
	if st.State == v1.AlertStateFiring && d.cfg.Inhibit {
		if ownersOnly, err = d.inhibited(ctx, cluster, alert, others); err != nil {
			return err
		}
	}
	alertID := AlertID(cluster, alert.Name)
	firing := alerttopic.FiringKey(st.FiringID, st.StartsAt.Time, st.Count)
	resolved := st.State == v1.AlertStateResolved
	if resolved && d.resolveDone(key, firing) {
		return nil
	}
	// Read before the firing's records: a firing held now, gathering or being stored, may have none yet.
	firingHeld := resolved && d.holdsAlert(key)
	var targets []target
	if resolved {
		targets, err = d.firedTargets(ctx, alertID, firing, rule)
	} else {
		targets, err = d.targets(ctx, alert, rule)
	}
	if err != nil {
		return err
	}
	data := templateData(cluster, alert, rule, now)
	for _, t := range targets {
		if ownersOnly && t.channel != "" {
			continue
		}
		uid := deliveryUID(alertID, firing, st.State, t.destination)
		if d.wasSubmitted(key, uid) || d.isHeld(uid) {
			continue
		}
		m := member{key: key, uid: uid, alertID: alertID, firing: firing, state: st.State, data: data}
		if group := groupKey(cluster, alert, t); d.cfg.GroupWait > 0 && group != "" {
			// A group's notification is stored under its first alert's uid, so an alert already told, as after a
			// restart, must stay out of it: it would hide the others' notification.
			told, err := d.db.NotificationExists(ctx, topicAlert, uid)
			if err != nil {
				return err
			}
			if told {
				d.markSubmitted(key, uid)
				continue
			}
			d.hold(group, t, m, now)
			continue
		}
		if _, err := d.submit(ctx, m, t, data, now, nil); err != nil {
			return fmt.Errorf("submit the notification to %s: %w", t.destination, err)
		}
		d.markSubmitted(key, uid)
	}
	// A firing still held has no record yet, and a resolved held has not been sent: the resolved is looked at again
	// after the flush.
	if resolved && !firingHeld && !d.holdsAlert(key) {
		d.markResolveDone(key, firing)
	}
	return nil
}

// isFaultSignal reports whether an alert is a signal of a FaultRule: its fault is what people are told of, not the
// signal. Only the rules of the platform carry their name as the rule label.
func isFaultSignal(alert *v1.Alert) bool {
	st := alert.Status
	return st.Rule != "" && st.Labels["rule"] == st.Rule && st.Labels[v1.FaultSourceLabel] != ""
}

// alertLabels are what silences match, as alerting.SilenceLabels gives them.
func alertLabels(cluster string, alert *v1.Alert) labels.Set {
	return alerting.SilenceLabels(cluster, alert.Status.Rule, alert.Status.Severity, alert.Status.Labels)
}

// inhibited reports whether an alert about a GPU, an RDMA device or a workload is held back from the channels: its node
// has a critical alert about the node itself, or a critical fault, which they are told of. So is an alert about the node
// that is not critical, by a fault. The owner of a workload is told
// all the same: that the node is broken does not tell the owner that the service is down.
func (d *Dispatcher) inhibited(ctx context.Context, cluster string, alert *v1.Alert, others amdlisters.AlertNamespaceLister) (bool, error) {
	if !inhibitable(alert) {
		return false, nil
	}
	broken, err := d.brokenNodes(ctx, cluster, others)
	if err != nil {
		return false, err
	}
	return d.heldBackBy(ctx, alert, broken)
}

// brokenNodes are the nodes of a cluster whose alerts are held back: names are those on the cluster, of the nodes with a
// critical alert or a critical fault, and faulty the names on the cluster, by those in SaFE, of the nodes with a critical
// fault.
type brokenNodes struct {
	names  map[string]bool
	faulty map[string]string
}

// brokenNodes reads the broken nodes of a cluster; a critical alert is missed when the alerts cannot be listed.
func (d *Dispatcher) brokenNodes(ctx context.Context, cluster string, others amdlisters.AlertNamespaceLister) (*brokenNodes, error) {
	b := &brokenNodes{names: map[string]bool{}}
	if all, err := others.List(labels.Everything()); err == nil {
		b.names = criticalNodes(all)
	}
	faulty, err := d.faultyNodes(ctx, cluster)
	if err != nil {
		return nil, err
	}
	b.faulty = faulty
	for _, name := range faulty {
		b.names[name] = true
	}
	return b, nil
}

// heldBackBy reports whether an inhibitable alert is about something on a broken node; a workload's nodes are looked up
// when its alert names none.
func (d *Dispatcher) heldBackBy(ctx context.Context, alert *v1.Alert, broken *brokenNodes) (bool, error) {
	node := nodeOf(alert)
	if alert.Status.Labels["entity_scope"] == "node" {
		return slices.Contains(slices.Collect(maps.Values(broken.faulty)), node), nil
	}
	if node != "" || len(broken.faulty) == 0 {
		return broken.names[node], nil
	}
	w := &v1.Workload{}
	if err := d.client.Get(ctx, client.ObjectKey{Name: alert.Status.Subject.ID}, w); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for admin := range broken.faulty {
		if commonworkload.RunsOnNode(w, admin) {
			return true, nil
		}
	}
	return false, nil
}

// faultyNodes are the nodes of a cluster with an open critical fault that is told of: their names on the cluster by those
// in SaFE.
func (d *Dispatcher) faultyNodes(ctx context.Context, cluster string) (map[string]string, error) {
	faults := &v1.FaultList{}
	if err := d.client.List(ctx, faults); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i := range faults.Items {
		f := &faults.Items[i]
		if !f.IsFromRule() || f.Spec.Node == nil || f.Spec.Node.ClusterName != cluster || f.Spec.Severity != string(v1.AlertSeverityCritical) ||
			f.Spec.StoppedBy != "" || f.Spec.NotIsolatedReason == v1.FaultVirtualNode || !f.DeletionTimestamp.IsZero() {
			continue
		}
		name := f.Spec.Node.AdminName
		node := &v1.Node{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: name}, node); client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		out[name] = firstOf(node.GetK8sNodeName(), name)
	}
	return out, nil
}

// inhibitable reports whether an alert is about a GPU, an RDMA device or a workload whose node is known, or can be found
// from the workload, or is about a node and not critical.
func inhibitable(alert *v1.Alert) bool {
	switch alert.Status.Labels["entity_scope"] {
	case "gpu", "rdma", "workload":
		return nodeOf(alert) != "" || alert.Status.Subject.ID != ""
	case "node":
		return nodeOf(alert) != "" && alert.Status.Severity != string(v1.AlertSeverityCritical)
	}
	return false
}

// criticalNodes are the nodes a critical alert about the node itself fires on.
func criticalNodes(alerts []*v1.Alert) map[string]bool {
	out := map[string]bool{}
	for _, o := range alerts {
		st := o.Status
		if st.State == v1.AlertStateFiring && st.Severity == string(v1.AlertSeverityCritical) && st.Labels["entity_scope"] == "node" {
			if node := nodeOf(o); node != "" {
				out[node] = true
			}
		}
	}
	return out
}

// nodeOf is the node an alert is about: its subject's node, else its node label.
func nodeOf(alert *v1.Alert) string {
	if n := alert.Status.Subject.Node; n != "" {
		return n
	}
	return alert.Status.Labels["node"]
}
