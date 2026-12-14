/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

func exec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// pushSQL is the statement robust-api's /api/v1/workloads/sync writes SaFE's
// push with (UpsertSyncedWorkload), for a versioned push.
const pushSQL = `
	INSERT INTO workload
		(uid, infra_type, kind, name, namespace, parent_uid, root_uid,
		 labels, annotations, origin, phase, gpu_request, created_at, end_at,
		 sync_version, updated_at, deleted_at)
	VALUES
		($1, 'kubernetes', 'Workload', $2, $3, $4,
		 COALESCE((SELECT COALESCE(NULLIF(root_uid, ''), uid) FROM workload WHERE uid = $4), $1),
		 $5, NULL, 'primus-safe', $6, $7, NOW(), NULL, $8, NOW(), NULL)
	ON CONFLICT (uid) DO UPDATE SET
		kind         = 'Workload',
		name         = COALESCE(NULLIF(EXCLUDED.name, ''), workload.name),
		namespace    = COALESCE(NULLIF(EXCLUDED.namespace, ''), workload.namespace),
		parent_uid   = COALESCE(NULLIF(EXCLUDED.parent_uid, ''), workload.parent_uid),
		root_uid     = COALESCE(NULLIF(EXCLUDED.root_uid, ''), workload.root_uid, workload.uid),
		labels       = COALESCE(EXCLUDED.labels, workload.labels),
		origin       = EXCLUDED.origin,
		phase        = EXCLUDED.phase,
		gpu_request  = EXCLUDED.gpu_request,
		sync_version = GREATEST(workload.sync_version, EXCLUDED.sync_version),
		deleted_at   = NULL,
		updated_at   = NOW()
	WHERE workload.sync_version < EXCLUDED.sync_version`

type workloadRow struct {
	Kind, Name, Namespace, Parent, Root, User, Labels, Phase, Origin string
	GPURequest, SyncVersion                                          int
}

func readWorkload(t *testing.T, db *sql.DB, uid string) workloadRow {
	t.Helper()
	var r workloadRow
	if err := db.QueryRow(`
		SELECT COALESCE(kind,''), COALESCE(name,''), COALESCE(namespace,''), COALESCE(parent_uid,''), COALESCE(root_uid,''),
		       COALESCE(user_name,''), COALESCE(labels::text,''), phase, origin, gpu_request, sync_version
		FROM workload WHERE uid = $1`, uid).Scan(&r.Kind, &r.Name, &r.Namespace, &r.Parent, &r.Root, &r.User,
		&r.Labels, &r.Phase, &r.Origin, &r.GPURequest, &r.SyncVersion); err != nil {
		t.Fatalf("read workload %s: %v", uid, err)
	}
	return r
}

func references(t *testing.T, db *sql.DB, podUID string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT workload_uid FROM workload_instance_reference WHERE infra_type = 'kubernetes' AND instance_id = $1`, podUID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// While SaFE's push still writes the workload row, the Pod's name, workspace
// and user win and the push fills what the Pod lacks: the display name (in
// labels), the requested GPUs and the phase. The kind of a pushed row stays
// 'Workload', which robust-api tells its rows by, both when a Pod event follows
// a push and when a push follows a Pod event; the Pod's kind is on the owner
// row.
func TestThePodWinsAndThePushFills(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewStore(db)
	if _, err := db.Exec(pushSQL, "root-1", "campaign", "team-a", "", `{"primus-safe.display.name":"Campaign"}`, "Running", 0, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(pushSQL, "wl-uid-1", "train-abc", "team-a", "root-1", `{"primus-safe.display.name":"Train"}`, "Running", 8, 5); err != nil {
		t.Fatal(err)
	}

	d := Derive(safePod(), pytorchChain(), tGPU, now)
	chain, err := s.Write(ctx, &d)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 2 || chain[0].UID != "wl-uid-1" || chain[1].UID != "root-1" {
		t.Fatalf("chain = %+v", chain)
	}
	got := readWorkload(t, db, "wl-uid-1")
	// A Pod event after a push leaves the pushed row's kind.
	want := workloadRow{Kind: "Workload", Name: "train-abc", Namespace: "team-a", Parent: "root-1", Root: "root-1", User: "alice",
		Labels: `{"primus-safe.display.name": "Train"}`, Phase: "Running", Origin: "primus-safe", GPURequest: 8, SyncVersion: 5}
	if got != want {
		t.Errorf("workload after the Pod write = %+v\nwant %+v", got, want)
	}
	if owner := readWorkload(t, db, "pj-1"); owner.Kind != "PyTorchJob" || owner.Parent != "wl-uid-1" || owner.Root != "root-1" || owner.Namespace != "team-a" {
		t.Errorf("owner = %+v", owner)
	}
	if refs := references(t, db, "pod-1"); !reflect.DeepEqual(refs, []string{"pj-1", "root-1", "wl-uid-1"}) {
		t.Errorf("references = %v", refs)
	}

	// A push after the Pod event leaves kind 'Workload' and brings its newer GPU
	// request and display name; the next Pod event keeps all three.
	if _, err := db.Exec(pushSQL, "wl-uid-1", "train-abc", "team-a", "root-1", `{"primus-safe.display.name":"Train v2"}`, "Running", 16, 6); err != nil {
		t.Fatal(err)
	}
	if got := readWorkload(t, db, "wl-uid-1"); got.Kind != "Workload" || got.GPURequest != 16 {
		t.Fatalf("after the push = %+v", got)
	}
	if _, err := s.Write(ctx, &d); err != nil {
		t.Fatal(err)
	}
	got = readWorkload(t, db, "wl-uid-1")
	if got.Kind != "Workload" || got.GPURequest != 16 || got.Labels != `{"primus-safe.display.name": "Train v2"}` {
		t.Errorf("workload = %+v", got)
	}

	// The database's own reconcile attributes the Pod as the event did: to the
	// root, with the workload and its owner as ancestors.
	wc := cache.NewWorkloadCache(db, time.Hour)
	ctxStart, cancel := context.WithCancel(ctx)
	go wc.Start(ctxStart)
	defer cancel()
	deadline := time.Now().Add(10 * time.Second)
	for wc.LookupByPodUID("pod-1") == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	info := wc.LookupByPodUID("pod-1")
	if info == nil || info.WorkloadUID != "root-1" || info.WorkloadName != "campaign" {
		t.Fatalf("info = %+v", info)
	}
	ancestors := append([]string{}, info.AncestorUIDs...)
	sort.Strings(ancestors)
	if !reflect.DeepEqual(ancestors, []string{"pj-1", "wl-uid-1"}) {
		t.Errorf("ancestors = %v", ancestors)
	}
	if info.WorkloadID != "train-abc" || info.Workspace != "team-a" {
		t.Errorf("SaFE id %q workspace %q from the database", info.WorkloadID, info.Workspace)
	}
	if fromEvent := d.Info(chain); fromEvent.WorkloadUID != info.WorkloadUID || fromEvent.WorkloadName != info.WorkloadName ||
		fromEvent.WorkloadID != info.WorkloadID || fromEvent.Workspace != info.Workspace {
		t.Errorf("the event's info %+v differs from the database's %+v", fromEvent, info)
	}
}

func readContainers(t *testing.T, db *sql.DB, podUID string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(`SELECT containers::text FROM workload_instances WHERE infra_type = 'kubernetes' AND instance_id = $1`, podUID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func containersAs(t *testing.T, db *sql.DB, cs []Container) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT $1::jsonb::text`, string(mustJSON(t, cs))).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The containers a Pod reports replace what is stored key by key: a state the
// kubelet has not reported, a last termination the status no longer carries and
// a container the Pod no longer lists keep what was recorded.
func TestTheContainersOfAnInstanceAreNeverErasedByLess(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewStore(db)
	write := func(pod *corev1.Pod) {
		t.Helper()
		d := Derive(pod, pytorchChain(), tGPU, now)
		if _, err := s.Write(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	running, prevStart, prevEnd := t0.Add(30*time.Minute), t0.Add(2*time.Minute), t0.Add(29*time.Minute)
	pod := safePod()
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(prevStart)}}},
		{Name: "pytorch", RestartCount: 1,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(running)}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, Reason: "OOMKilled", StartedAt: metav1.NewTime(prevStart), FinishedAt: metav1.NewTime(prevEnd)}}},
	}
	write(pod)
	first := Derive(pod, pytorchChain(), tGPU, now).Instance.Containers
	if got, want := readContainers(t, db, "pod-1"), containersAs(t, db, first); got != want {
		t.Fatalf("containers = %s\nwant %s", got, want)
	}

	// A status without containers leaves them as they were.
	pod.Status.ContainerStatuses = nil
	write(pod)
	if got, want := readContainers(t, db, "pod-1"), containersAs(t, db, first); got != want {
		t.Errorf("after an empty status = %s\nwant %s", got, want)
	}

	// The main container ends: its state now replaces the stored one as a whole
	// (no started_at of the running state is left behind), its last termination
	// stays although the status no longer carries one, and the sidecar, which the
	// Pod no longer lists, is kept after it.
	ended := t0.Add(50 * time.Minute)
	pod.Spec.Containers = pod.Spec.Containers[1:]
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "pytorch", RestartCount: 1,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error",
			StartedAt: metav1.NewTime(running), FinishedAt: metav1.NewTime(ended)}}}}
	write(pod)
	one := int32(1)
	want := []Container{
		{Name: "pytorch", Image: "train:2", RestartCount: 1,
			Current:         &ContainerState{State: ContainerTerminated, Reason: "Error", ExitCode: &one, StartedAt: &running, FinishedAt: &ended},
			LastTermination: first[1].LastTermination},
		first[0],
	}
	if got, want := readContainers(t, db, "pod-1"), containersAs(t, db, want); got != want {
		t.Errorf("after the end = %s\nwant %s", got, want)
	}
}

func readPodStatus(t *testing.T, db *sql.DB, podUID string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(`SELECT pod_status::text FROM workload_instances WHERE infra_type = 'kubernetes' AND instance_id = $1`, podUID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func podStatusAs(t *testing.T, db *sql.DB, ps PodStatus) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT $1::jsonb::text`, string(mustJSON(t, ps))).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The Pod's status is merged key by key: a Pod that no longer reports a reason or a condition
// keeps the stored ones, a reported condition replaces the stored one as a whole, and the first
// deletion recorded is kept when a later delete shortens the grace period.
func TestThePodStatusOfAnInstanceIsNeverErasedByLess(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewStore(db)
	write := func(pod *corev1.Pod) {
		t.Helper()
		d := Derive(pod, pytorchChain(), tGPU, now)
		if _, err := s.Write(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	pod := safePod()
	delete(pod.Labels, "training.kubeflow.org/replica-type")
	write(pod)
	if got := readPodStatus(t, db, "pod-1"); got != "" {
		t.Fatalf("pod_status of a Pod that says nothing = %s", got)
	}

	preempted, requested := t0.Add(40*time.Minute), t0.Add(41*time.Minute)
	grace := int64(30)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
		Reason: "PreemptionByScheduler", Message: "Preempted by a pod on node node-a", LastTransitionTime: metav1.NewTime(preempted)}}
	pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &metav1.Time{Time: requested.Add(30 * time.Second)}, &grace
	write(pod)
	want := PodStatus{
		DisruptionTarget: &PodCondition{Type: "DisruptionTarget", Status: "True", Reason: "PreemptionByScheduler",
			Message: "Preempted by a pod on node node-a", LastTransitionTime: &preempted},
		Deletion: &Deletion{RequestedAt: requested, Phase: "Running"},
	}
	if got, w := readPodStatus(t, db, "pod-1"), podStatusAs(t, db, want); got != w {
		t.Fatalf("pod_status = %s\nwant %s", got, w)
	}

	// The kubelet fails the Pod and a second delete shortens the grace period: the reason and the
	// message come in, the first deletion stays.
	zero := int64(0)
	pod.Status.Phase, pod.Status.Reason, pod.Status.Message = corev1.PodFailed, "Preempted", "the pod was preempted"
	pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &metav1.Time{Time: t0.Add(45 * time.Minute)}, &zero
	write(pod)
	want.Reason, want.Message = "Preempted", "the pod was preempted"
	if got, w := readPodStatus(t, db, "pod-1"), podStatusAs(t, db, want); got != w {
		t.Errorf("after the second delete = %s\nwant %s", got, w)
	}

	// A status that says nothing leaves everything as it was.
	pod.Status.Reason, pod.Status.Message, pod.Status.Conditions = "", "", nil
	pod.DeletionTimestamp = nil
	write(pod)
	if got, w := readPodStatus(t, db, "pod-1"), podStatusAs(t, db, want); got != w {
		t.Errorf("after an empty status = %s\nwant %s", got, w)
	}
}

// Each reason a Pod waits for is added once, with when it was first seen, in the order seen; the
// first container start is kept when a later restart reports a later one.
func TestTheWaitingReasonsAndTheFirstStartOfAnInstanceAccumulate(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewStore(db)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	write := func(pod *corev1.Pod, clock time.Time) {
		t.Helper()
		d := Derive(pod, pytorchChain(), tGPU, clock)
		if _, err := s.Write(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	waiting := func(reason string) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: "pytorch", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}}
	}
	pod := safePod()
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/12 nodes are available", LastTransitionTime: metav1.NewTime(at(0))}}
	write(pod, at(1))
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(at(3))}}
	pod.Status.ContainerStatuses = waiting("ErrImagePull")
	write(pod, at(4))
	pod.Status.ContainerStatuses = waiting("ImagePullBackOff")
	write(pod, at(5))
	pod.Status.ContainerStatuses = waiting("ErrImagePull")
	write(pod, at(6))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "pytorch", State: corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at(9))}}}}
	write(pod, at(10))
	// The container restarts; the kubelet now reports only the new run.
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "pytorch", State: corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at(30))}}}}
	write(pod, at(31))

	var stored struct {
		Waiting        []Waiting  `json:"waiting"`
		FirstRunningAt *time.Time `json:"first_running_at"`
		Scheduled      *Scheduled `json:"scheduled"`
	}
	if err := json.Unmarshal([]byte(readPodStatus(t, db, "pod-1")), &stored); err != nil {
		t.Fatal(err)
	}
	want := []Waiting{
		{Reason: "Unschedulable", Message: "0/12 nodes are available", Since: at(0)},
		{Reason: "ErrImagePull", Since: at(4)},
		{Reason: "ImagePullBackOff", Since: at(5)},
	}
	if !reflect.DeepEqual(stored.Waiting, want) {
		t.Errorf("waiting = %+v\nwant      %+v", stored.Waiting, want)
	}
	if stored.FirstRunningAt == nil || !stored.FirstRunningAt.Equal(at(9)) {
		t.Errorf("first running at = %v, want the first start kept", stored.FirstRunningAt)
	}
	if stored.Scheduled == nil || stored.Scheduled.Reason != "Scheduled" || !stored.Scheduled.Time.Equal(at(3)) {
		t.Errorf("scheduled = %+v", stored.Scheduled)
	}
}

// A Pod whose workload SaFE has not pushed writes the row itself: the Pod's
// kind, its own root, no parent, no labels and no GPU request until the push
// fills them. The push then writes kind 'Workload' over the Pod's kind, as
// robust-api does today, and from then on the row is a pushed row whose kind
// Pod events leave alone.
func TestThePodWritesAWorkloadThePushHasNot(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	pod := safePod()
	pod.Labels[WorkspaceIDLabel] = "team-a"
	pod.Labels[WorkloadKindLabel] = "UnifiedJob"
	d := Derive(pod, pytorchChain(), tGPU, now)
	if _, err := NewStore(db).Write(ctx, &d); err != nil {
		t.Fatal(err)
	}
	got := readWorkload(t, db, "wl-uid-1")
	if got != (workloadRow{Kind: "UnifiedJob", Name: "train-abc", Namespace: "team-a", Root: "wl-uid-1", User: "alice"}) {
		t.Errorf("workload = %+v", got)
	}

	var name, ns, kind, parent, user, image, state, nodes, ip, labels string
	var gpus int
	var start, created time.Time
	var end sql.NullTime
	if err := db.QueryRow(`
		SELECT name, namespace, kind, parent_id, user_name, image, state, nodes, gpu_allocated, ip, labels->>'primus-safe.workload.uid',
		       start_time, end_time, created_at
		FROM workload_instances WHERE infra_type = 'kubernetes' AND instance_id = 'pod-1'`).Scan(
		&name, &ns, &kind, &parent, &user, &image, &state, &nodes, &gpus, &ip, &labels, &start, &end, &created); err != nil {
		t.Fatal(err)
	}
	if name != "train-abc-master-0" || ns != "team-a" || kind != "PyTorchJob" || parent != "pj-1" || user != "alice" ||
		image != "train:2" || state != "RUNNING" || nodes != "node-a" || gpus != 8 || ip != "192.0.2.7" || labels != "wl-uid-1" ||
		!start.Equal(t0.Add(time.Minute)) || end.Valid || !created.Equal(t0) {
		t.Errorf("instance = %s %s %s %s %s %s %s %s %d %s %s %v %v %v", name, ns, kind, parent, user, image, state, nodes, gpus, ip, labels, start, end, created)
	}

	// Before any push the row is the Pod's, so a later Pod event's kind wins.
	pod.Labels[WorkloadKindLabel] = "PyTorchJob"
	d = Derive(pod, pytorchChain(), tGPU, now)
	if _, err := NewStore(db).Write(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if k := readWorkload(t, db, "wl-uid-1").Kind; k != "PyTorchJob" {
		t.Errorf("kind = %q before any push, want the Pod's", k)
	}

	// The push fills the display name and the GPU request, and its kind
	// 'Workload' wins over the Pod's, as robust-api writes it today.
	if _, err := db.Exec(pushSQL, "wl-uid-1", "train-abc", "team-a", "", `{"primus-safe.display.name":"Train"}`, "Running", 8, 1); err != nil {
		t.Fatal(err)
	}
	got = readWorkload(t, db, "wl-uid-1")
	if got.Kind != "Workload" || got.GPURequest != 8 || got.Labels == "" || got.User != "alice" {
		t.Errorf("after the push = %+v", got)
	}
	// A Pod event after the push leaves kind 'Workload'.
	if _, err := NewStore(db).Write(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if got := readWorkload(t, db, "wl-uid-1"); got.Kind != "Workload" || got.GPURequest != 8 {
		t.Errorf("after a Pod event following the push = %+v", got)
	}
	if k := readWorkload(t, db, "pj-1").Kind; k != "PyTorchJob" {
		t.Errorf("owner kind = %q, want the cluster object's", k)
	}

	// The Pod ends: the instance keeps its end and exit code; a later close keeps them.
	pod.Status.Phase = "Failed"
	d = Derive(pod, pytorchChain(), tGPU, now)
	if _, err := NewStore(db).Write(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(db).Close(ctx, "pod-1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT state, end_time FROM workload_instances WHERE instance_id = 'pod-1'`).Scan(&state, &end); err != nil {
		t.Fatal(err)
	}
	if state != "FAILED" || !end.Valid || !end.Time.Equal(now) {
		t.Errorf("state %s end %v, want FAILED at %v", state, end, now)
	}
}

func TestCloseMissingClosesOnlySafePodsThatAreGone(t *testing.T) {
	db := dbtest.Open(t)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, state, labels, updated_at) VALUES
		('gone', 'kubernetes', 'a', 'RUNNING', '{"primus-safe.workload.id":"w"}', NOW() - INTERVAL '10 minutes'),
		('live', 'kubernetes', 'b', 'RUNNING', '{"primus-safe.workload.id":"w"}', NOW() - INTERVAL '10 minutes'),
		('fresh', 'kubernetes', 'c', 'PENDING', '{"primus-safe.workload.id":"w"}', NOW()),
		('not-safe', 'kubernetes', 'd', 'RUNNING', '{"app":"x"}', NOW() - INTERVAL '10 minutes'),
		('slurm', 'slurm', 'e', 'RUNNING', '{"primus-safe.workload.id":"w"}', NOW() - INTERVAL '10 minutes')`)
	n, err := NewStore(db).CloseMissing(context.Background(), []string{"live"})
	if err != nil || n != 1 {
		t.Fatalf("closed %d, %v", n, err)
	}
	var state string
	var end sql.NullTime
	if err := db.QueryRow(`SELECT state, end_time FROM workload_instances WHERE instance_id = 'gone'`).Scan(&state, &end); err != nil || state != "COMPLETED" || !end.Valid {
		t.Errorf("gone = %s %v, %v", state, end, err)
	}
}
