/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

// noticeTest is a dispatcher whose faults, workloads and clock a test sets.
type noticeTest struct {
	*Dispatcher
	t  *testing.T
	db *fakeStore
	at time.Time
}

func newNoticeTest(t *testing.T, objs ...client.Object) *noticeTest {
	d, db := newDispatcher(t, objs...)
	n := &noticeTest{Dispatcher: d, t: t, db: db, at: t0}
	d.now = func() time.Time { return n.at }
	return n
}

// after looks over the faults once d has passed, and returns what was told since the last time: "<channel or address>: <title>".
func (n *noticeTest) after(d time.Duration) []string {
	n.t.Helper()
	n.at = n.at.Add(d)
	before := len(n.db.order)
	require.NoError(n.t, n.noticeFaults(context.Background()))
	return n.since(before)
}

func (n *noticeTest) since(before int) []string {
	var out []string
	for _, del := range n.db.deliveries(n.t)[before:] {
		to := del.Channel
		if to == "" {
			to = strings.Join(del.Recipients, ",")
		}
		title := del.Title
		if del.MergedInto != "" {
			title = "merged into " + del.MergedInto
		}
		out = append(out, to+": "+title)
	}
	sort.Strings(out)
	return out
}

func (n *noticeTest) lastBody() string {
	all := n.db.deliveries(n.t)
	return all[len(all)-1].Body
}

// row is the row of a fault that began at t0.
func row(uid, rule, node string, spec v1.FaultSpec, status v1.FaultStatus) *dbclient.Fault {
	spec.Source = v1.FaultSourceRule
	r := &dbclient.Fault{Uid: uid, Rule: dbutils.NullString(rule), Node: dbutils.NullString(node), Cluster: dbutils.NullString("c1"), Severity: dbutils.NullString("critical"),
		Message: dbutils.NullString("8 GPUs hung"), CreationTime: pq.NullTime{Time: t0, Valid: true}, Action: dbutils.NullString(spec.Action)}
	r.Detail = dbutils.NullString(commonfaults.EncodeDetail(&v1.Fault{Spec: spec, Status: status}))
	return r
}

func (n *noticeTest) end(r *dbclient.Fault) { r.DeletionTime = pq.NullTime{Time: n.at, Valid: true} }

func defaultChannel(name string) *v1.NotificationChannel {
	ch := channel(name, v1.NotificationChannelTeams, nil)
	ch.Labels = map[string]string{v1.NotificationChannelDefaultLabel: "true"}
	return ch
}

func tellingRule(name string, n *v1.FaultNotification) *v1.FaultRule {
	r := faultRule(name, v1.AlertSeverityCritical, "5m", isolates(metricSignal("m")))
	r.Spec.Notification = n
	return r
}

func owner(id string, platform string) *v1.User {
	u := user(id, id+"@example.com", false)
	if platform != "" {
		u.Annotations[v1.UserPlatformNoticeAnnotation] = platform
	}
	return u
}

func runningOn(id, ownerID, node string) *v1.Workload {
	return &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: id, UID: types.UID("uid-" + id), Labels: map[string]string{v1.ClusterIdLabel: "c1", v1.UserIdLabel: ownerID}},
		Spec:   v1.WorkloadSpec{Workspace: "ws", GroupVersionKind: v1.GroupVersionKind{Kind: "PyTorchJob"}},
		Status: v1.WorkloadStatus{Phase: v1.WorkloadRunning, NodeUsage: []v1.NodePodUsage{{Node: node, Running: map[string]int{"0": 1}}}}}
}

func affected(ids ...string) (out []v1.FaultAffectedWorkload) {
	for _, id := range ids {
		out = append(out, v1.FaultAffectedWorkload{ID: id, UID: "uid-" + id, OwnerID: "alice", Workspace: "ws"})
	}
	return out
}

// A fault is told to the default channels when it begins and when it ends, once each, also by another process.
func TestAFaultIsToldTwice(t *testing.T) {
	objs := []client.Object{defaultChannel("ops"), readyNode("n01"), tellingRule("gpu-lost", nil)}
	n := newNoticeTest(t, objs...)
	r := row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{Action: "taint"}, v1.FaultStatus{IsolatedAt: &metav1.Time{Time: t0}})
	n.db.faults = []*dbclient.Fault{r}
	assert.Equal(t, []string{"ops: [FAULT] gpu-lost"}, n.after(0))
	assert.Contains(t, n.lastBody(), "The node is isolated")
	assert.Contains(t, n.lastBody(), `"n01"`)
	assert.Empty(t, n.after(time.Hour))
	n.noticed = map[string]map[string]bool{}
	assert.Empty(t, n.after(time.Minute), "after a restart")

	n.end(r)
	assert.Equal(t, []string{"ops: [RESOLVED] gpu-lost"}, n.after(0))
	assert.Contains(t, n.lastBody(), "Recovered")
	n.noticed = map[string]map[string]bool{}
	assert.Empty(t, n.after(time.Minute))
	del := n.db.deliveries(t)[0]
	assert.Equal(t, []string{"f1", "fault", "firing"}, []string{del.FaultID, del.Kind, del.State})
}

// The faults of a rule that are due at once are one message to a channel, and one each to a webhook.
func TestFaultsAreMerged(t *testing.T) {
	n := newNoticeTest(t, channel("ops", v1.NotificationChannelTeams, nil), channel("hook", v1.NotificationChannelWebhook, nil), readyNode("n01"), readyNode("n02"),
		tellingRule("gpu-lost", &v1.FaultNotification{Channels: []string{"hook", "ops"}}))
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{NotIsolatedReason: v1.FaultClusterLimit}, v1.FaultStatus{}),
		row("f2", "gpu-lost", "sf-n02", v1.FaultSpec{NotIsolatedReason: v1.FaultClusterLimit}, v1.FaultStatus{})}
	assert.Equal(t, []string{"hook: [FAULT] gpu-lost", "hook: [FAULT] gpu-lost", "ops: [FAULT] gpu-lost", "ops: merged into f1"}, n.after(0))
	assert.Contains(t, n.db.deliveries(t)[2].Body, "2 faults on 2 node(s)")
	assert.Contains(t, n.db.deliveries(t)[2].Body, "NOT isolated")
	// Each ends where it was told, the merged one too.
	n.end(n.db.faults[1])
	assert.Equal(t, []string{"hook: [RESOLVED] gpu-lost", "ops: [RESOLVED] gpu-lost"}, n.after(time.Hour))
}

func TestFaultsThatAreNotTold(t *testing.T) {
	silence := &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Spec: v1.AlertSilenceSpec{StartsAt: metav1.NewTime(t0), EndsAt: metav1.NewTime(t0.Add(time.Hour)),
		Matchers: []v1.AlertMatcher{{Name: "node", Value: "n02"}}}}
	n := newNoticeTest(t, defaultChannel("ops"), readyNode("n01"), readyNode("n02"), silence, tellingRule("silent", &v1.FaultNotification{Silent: true}),
		tellingRule("later", &v1.FaultNotification{After: &metav1.Duration{Duration: 5 * time.Minute}}), tellingRule("plain", nil))
	n.db.faults = []*dbclient.Fault{
		row("silent", "silent", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{}),
		row("virtual", "plain", "sf-n01", v1.FaultSpec{NotIsolatedReason: v1.FaultVirtualNode}, v1.FaultStatus{}),
		row("no-rule", "gone", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{}),
		row("later", "later", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{}),
		row("short", "later", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{}),
		row("silenced", "plain", "sf-n02", v1.FaultSpec{}, v1.FaultStatus{}),
	}
	assert.Empty(t, n.after(0))
	n.end(n.db.faults[4])
	assert.Empty(t, n.after(time.Minute), "the end of a fault nobody was told of")
	assert.Equal(t, []string{"ops: [FAULT] later"}, n.after(4*time.Minute))
	assert.Equal(t, []string{"ops: [FAULT] plain"}, n.after(time.Hour), "still open when the silence ended")
}

func TestALostSignalAndAStopAreTold(t *testing.T) {
	n := newNoticeTest(t, defaultChannel("ops"), readyNode("n01"), tellingRule("gpu-lost", nil))
	status := v1.FaultStatus{Signals: []v1.FaultSignal{{Source: "m", Kind: "metric", Active: true, Lost: true, StartsAt: metav1.NewTime(t0)}}}
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{}, status)}
	assert.Equal(t, []string{"ops: [FAULT] gpu-lost"}, n.after(0))
	assert.Equal(t, []string{"ops: [SIGNAL LOST] gpu-lost"}, n.after(time.Minute))
	assert.Empty(t, n.after(time.Minute))
	n.db.faults[0] = row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{StoppedBy: "admin", StoppedAt: &metav1.Time{Time: n.at}}, status)
	assert.Equal(t, []string{"ops: [RESOLVED] gpu-lost"}, n.after(time.Minute))
	assert.Contains(t, n.lastBody(), "Stopped by admin")
}

// Ten minutes into a fault the owner and the managers of a workload that still runs on the node are told, once for the
// node; not of one that moved, ended or is looked after by whoever made it.
func TestTheOwnersOfWorkloadsOnAFaultyNode(t *testing.T) {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{Managers: []string{"bob", "carol"}}}
	ended := runningOn("ended", "alice", "sf-n01")
	ended.Status.Phase = v1.WorkloadFailed
	again := runningOn("again", "alice", "sf-n01")
	again.UID = "another"
	n := newNoticeTest(t, readyNode("n01"), ws, owner("alice", ""), owner("bob", "true"), owner("carol", "false"),
		runningOn("here", "alice", "sf-n01"), runningOn("moved", "alice", "sf-n02"), runningOn("sandbox", "alice", "sf-n01"), ended, again,
		tellingRule("gpu-lost", &v1.FaultNotification{Owners: true}), tellingRule("nic", &v1.FaultNotification{Owners: true}))
	workloads := append(affected("here", "moved", "ended", "gone", "again"), v1.FaultAffectedWorkload{ID: "sandbox", UID: "uid-sandbox", OwnerID: "alice", Unattended: true})
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{Affected: workloads}),
		row("f2", "nic", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{Affected: workloads})}
	assert.Empty(t, n.after(9*time.Minute))
	assert.Equal(t, []string{"alice@example.com: [NODE FAULT] here", "bob@example.com: [NODE FAULT] here"}, n.after(time.Minute))
	assert.Contains(t, n.lastBody(), "does not move the workload")
	assert.Empty(t, n.after(time.Minute))
	n.noticed = map[string]map[string]bool{}
	assert.Empty(t, n.after(time.Minute), "after a restart")
	del := n.db.deliveries(t)[0]
	assert.Equal(t, []string{"here", alerttopic.NoticeStillRunning, ""}, []string{del.WorkloadID, del.Notice, del.State})

	// The default is the installation's.
	n.cfg.PlatformNotice = false
	n.db.faults = []*dbclient.Fault{row("f3", "gpu-lost", "sf-n02", v1.FaultSpec{}, v1.FaultStatus{Affected: affected("moved")})}
	assert.Equal(t, []string{"bob@example.com: [NODE FAULT] moved"}, n.after(time.Minute))
}

// A fault that is recovering when the ten minutes are over is not told to the owners.
func TestOwnersAreNotToldOfAFaultThatRecovers(t *testing.T) {
	n := newNoticeTest(t, readyNode("n01"), owner("alice", ""), runningOn("here", "alice", "sf-n01"), tellingRule("gpu-lost", &v1.FaultNotification{Owners: true}))
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{Affected: affected("here"), RecoveredAt: &metav1.Time{Time: t0}})}
	assert.Empty(t, n.after(20*time.Minute))
}

// The owner of a workload the platform ended is told the cause, without the default channels and without an end.
func TestTheOwnerOfAWorkloadThePlatformEnded(t *testing.T) {
	n := newNoticeTest(t, defaultChannel("ops"), owner("alice", ""), tellingRule("killed", &v1.FaultNotification{Owners: true}))
	r := row("f1", "killed", "", v1.FaultSpec{Workload: &v1.FaultWorkload{ID: "w1", DisplayName: "train", OwnerID: "alice", Cause: v1.FailurePreempted, NodeName: "n9", EndedAt: metav1.NewTime(t0)}},
		v1.FaultStatus{EndReason: v1.FaultEndWorkloadEnded})
	n.end(r)
	n.db.faults = []*dbclient.Fault{r}
	assert.Equal(t, []string{"alice@example.com: [ENDED BY THE PLATFORM] train"}, n.after(0))
	for _, want := range []string{"it was preempted", "on node n9", "not restarted on its own"} {
		assert.Contains(t, n.lastBody(), want)
	}
	n.noticed = map[string]map[string]bool{}
	assert.Empty(t, n.after(time.Minute))
}

// A workload that failed on its own while its node had a critical fault may have failed for it.
func TestAWorkloadThatFailedOnAFaultyNode(t *testing.T) {
	n := newNoticeTest(t, readyNode("n01"), owner("alice", ""), tellingRule("gpu-lost", &v1.FaultNotification{Owners: true}))
	failed := func(id string, at time.Duration) *dbclient.Workload {
		return &dbclient.Workload{WorkloadId: id, WorkloadUId: dbutils.NullString("uid-" + id), DisplayName: id, EndTime: pq.NullTime{Time: t0.Add(at), Valid: true}}
	}
	killed := row("f2", "killed", "", v1.FaultSpec{Workload: &v1.FaultWorkload{ID: "killed", OwnerID: "nobody", Cause: v1.FailureNodeLost}}, v1.FaultStatus{})
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{Affected: affected("mine", "before", "killed")}), killed}
	n.db.workloads = []*dbclient.Workload{failed("mine", 3*time.Minute), failed("before", -time.Minute)}
	assert.Empty(t, n.after(4*time.Minute), "it is not known yet whether the platform ended it")
	assert.Equal(t, []string{"alice@example.com: [FAILED ON A FAULTY NODE] mine"}, n.after(time.Minute))
	assert.Empty(t, n.after(time.Minute))
}

func TestARuleWithTooManyFaultsIsTold(t *testing.T) {
	r := tellingRule("wrong", nil)
	r.UID, r.Status.FaultsNotRecorded = "u", 7
	n := newNoticeTest(t, defaultChannel("ops"), readyNode("n01"), r)
	n.db.faults = []*dbclient.Fault{row("f1", "wrong", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{})}
	assert.Equal(t, []string{"ops: [FAULT] wrong", "ops: [RULE PROBLEM] wrong"}, n.after(0))
	assert.Empty(t, n.after(time.Hour))
}

// What could not be stored is told in the next round.
func TestANoticeThatFailsIsToldLater(t *testing.T) {
	n := newNoticeTest(t, defaultChannel("ops"), readyNode("n01"), tellingRule("gpu-lost", nil))
	n.db.faults = []*dbclient.Fault{row("f1", "gpu-lost", "sf-n01", v1.FaultSpec{}, v1.FaultStatus{})}
	n.db.err = errors.New("down")
	assert.ErrorContains(t, n.noticeFaults(context.Background()), "down")
	n.db.err = nil
	assert.Equal(t, []string{"ops: [FAULT] gpu-lost"}, n.after(time.Minute))
}

// The engine notes the workloads on the node when the fault begins, and not those that come later.
func TestTheEngineRecordsTheAffectedWorkloads(t *testing.T) {
	sandbox := runningOn("sbx", "alice", "sf-n01")
	sandbox.Spec.Kind = "Sandbox"
	other := runningOn("other", "alice", "sf-n02")
	e := newEngineTest(t, append(readyNodes(10), notReadyRule(), runningOn("w1", "alice", "sf-n01"), sandbox, other)...)
	e.condition("n01", "Ready", "False")
	e.after(0)
	require.NoError(t, e.client.Create(context.Background(), runningOn("late", "alice", "sf-n01")))
	e.after(time.Minute)
	st := e.faults()["sf-n01-notready"].Status
	assert.EqualValues(t, 2, st.AffectedCount)
	assert.Equal(t, []v1.FaultAffectedWorkload{{ID: "sbx", UID: "uid-sbx", Kind: "Sandbox", Workspace: "ws", OwnerID: "alice", Unattended: true},
		{ID: "w1", UID: "uid-w1", Kind: "PyTorchJob", Workspace: "ws", OwnerID: "alice"}}, st.Affected)
}
