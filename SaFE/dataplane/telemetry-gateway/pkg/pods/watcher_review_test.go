/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// countingWriter is a fakeWriter that counts the writes it was asked for.
type countingWriter struct {
	*fakeWriter
	mu     sync.Mutex
	writes int
}

func (c *countingWriter) Write(ctx context.Context, d *Derived) ([]AncestorRow, error) {
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
	return c.fakeWriter.Write(ctx, d)
}

func (c *countingWriter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

// The reconcile writes a Pod again only when it changed, its last write failed, or its owner chain was not resolved.
func TestReconcileWritesOnlyWhatChanged(t *testing.T) {
	ctx := context.Background()
	writer := &countingWriter{fakeWriter: &fakeWriter{}}
	w := newTestWatcher(t, writer, cache.NewWorkloadCache(nil, time.Hour))
	indexer := w.informer.GetIndexer()
	pod := safePod()
	pod.ResourceVersion = "1"
	if err := indexer.Add(pod); err != nil {
		t.Fatal(err)
	}
	reconcile := func() {
		w.reconcile(ctx)
		drain(ctx, w)
	}

	reconcile()
	reconcile()
	if n := writer.count(); n != 1 {
		t.Fatalf("an unchanged Pod was written %d times", n)
	}

	changed := pod.DeepCopy()
	changed.ResourceVersion = "2"
	changed.Status.Phase = corev1.PodSucceeded
	if err := indexer.Update(changed); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if n := writer.count(); n != 2 {
		t.Fatalf("a changed Pod: %d writes, want 2", n)
	}
	if state, _ := writer.state("pod-1"); state != "COMPLETED" {
		t.Errorf("written state %q", state)
	}

	// A failed write is tried again by the next reconcile, though the Pod is unchanged.
	writer.fakeWriter.mu.Lock()
	writer.fakeWriter.fail = true
	writer.fakeWriter.mu.Unlock()
	changed.ResourceVersion = "3"
	if err := indexer.Update(changed); err != nil {
		t.Fatal(err)
	}
	w.queue.Add("team-a/train-abc-master-0")
	w.processNext(ctx)
	writer.fakeWriter.mu.Lock()
	writer.fakeWriter.fail = false
	writer.fakeWriter.mu.Unlock()
	w.queue.Forget("team-a/train-abc-master-0")
	before := writer.count()
	reconcile()
	if n := writer.count(); n != before+1 {
		t.Errorf("after a failed write: %d writes, want %d", n, before+1)
	}

	// A Pod whose owner cannot be read is written by every reconcile, so it gets its chain once the owner reads.
	orphan := safePod()
	orphan.Name, orphan.UID, orphan.ResourceVersion = "other-0", "pod-2", "1"
	orphan.OwnerReferences[0].Name, orphan.OwnerReferences[0].UID = "gone", "pj-gone"
	if err := indexer.Add(orphan); err != nil {
		t.Fatal(err)
	}
	reconcile()
	before = writer.count()
	reconcile()
	if n := writer.count(); n != before+1 {
		t.Errorf("an unresolved Pod: %d writes, want %d", n, before+1)
	}
}

// An informer that cannot list the Pods, as without RBAC, leaves the watcher unsynced and warns after syncWarnAfter;
// it still stops when cancelled.
func TestAnInformerThatCannotListStaysUnsynced(t *testing.T) {
	saved := syncWarnAfter
	syncWarnAfter = 10 * time.Millisecond
	defer func() { syncWarnAfter = saved }()
	client := fake.NewClientset()
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
	})
	w := New(client, pytorchOwners(), &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour), Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	if w.Synced() {
		t.Error("synced without listing the Pods")
	}
	cancel()
	<-done
}

// The informer keeps of a Pod only what Derive reads: what it derives from a trimmed Pod is what it derives from the
// whole one.
func TestTrimPodKeepsWhatDeriveReads(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodFailed} {
		pod := safePod()
		pod.Status.Phase = phase
		pod.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubelet"}}
		pod.DeletionTimestamp = &metav1.Time{Time: now.Add(-time.Minute)}
		pod.Status.Reason, pod.Status.Message = "Evicted", "low on memory"
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.DisruptionTarget,
			Status: corev1.ConditionTrue, Reason: "EvictionByEvictionAPI"})
		pod.Spec.Volumes = []corev1.Volume{{Name: "data"}}
		pod.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox"}}
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init"}}
		for i := range pod.Spec.Containers {
			c := &pod.Spec.Containers[i]
			c.Env = []corev1.EnvVar{{Name: "TOKEN", Value: "x"}}
			c.VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
			c.LivenessProbe = &corev1.Probe{}
		}
		want := Derive(pod.DeepCopy(), pytorchChain(), tGPU, now)
		obj, err := trimPod(pod.DeepCopy())
		if err != nil {
			t.Fatal(err)
		}
		trimmed := obj.(*corev1.Pod)
		if got := Derive(trimmed, pytorchChain(), tGPU, now); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: derived from the trimmed Pod\n%+v\nwant\n%+v", phase, got, want)
		}
		if trimmed.ManagedFields != nil || trimmed.Spec.Volumes != nil || trimmed.Spec.InitContainers != nil ||
			trimmed.Spec.Containers[0].Env != nil || trimmed.Status.InitContainerStatuses != nil {
			t.Errorf("%s: kept %+v", phase, trimmed)
		}
	}
	if obj, _ := trimPod("not a Pod"); obj != "not a Pod" {
		t.Errorf("another object = %v", obj)
	}
}

// A LeaderWorkerSet's worker Pod is owned by the worker StatefulSet, whose owner is the leader Pod. The leader is read
// from the informer, which holds it, so the walk goes on to the leader's StatefulSet and the LeaderWorkerSet, and no
// Pod is read from the API server.
func TestTheOwnerChainGoesThroughALeaderPod(t *testing.T) {
	get := &fakeMetadata{}
	podRef := &metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: "infer-0", UID: "leader-pod", Controller: &yes}
	lwsRef := &metav1.OwnerReference{APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet", Name: "infer",
		UID: "lws-1", Controller: &yes}
	get.add("StatefulSet", "infer-0", "worker-sts", podRef, nil)
	get.add("StatefulSet", "infer", "leader-sts", lwsRef, nil)
	get.add("LeaderWorkerSet", "infer", "lws-1", nil, map[string]string{WorkloadIDLabel: "infer", WorkloadUIDLabel: "wl-infer"})
	w := New(fake.NewClientset(), NewOwnerResolver(get, time.Hour), &fakeWriter{}, cache.NewWorkloadCache(nil, time.Hour), Options{})

	leader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "infer-0", Namespace: "team-a", UID: "leader-pod",
		Labels:          map[string]string{WorkloadIDLabel: "infer"},
		OwnerReferences: []metav1.OwnerReference{*ref("StatefulSet", "infer", "leader-sts")}}}
	worker := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "infer-0-1", Namespace: "team-a", UID: "worker-pod",
		Labels:          map[string]string{WorkloadIDLabel: "infer"},
		OwnerReferences: []metav1.OwnerReference{*ref("StatefulSet", "infer-0", "worker-sts")}}}

	// Without the leader in the informer the Pod is read from the API server, which the Role does not allow.
	if chain := w.owners.Resolve(context.Background(), worker); chain.Resolved || chain.TopKind() != "Pod" {
		t.Fatalf("without the leader: resolved %v, top %s", chain.Resolved, chain.TopKind())
	}

	if err := w.informer.GetIndexer().Add(leader); err != nil {
		t.Fatal(err)
	}
	w.owners = NewOwnerResolver(w.owners.get, time.Hour)
	get.reads = 0
	chain := w.owners.Resolve(context.Background(), worker)
	if !chain.Resolved || chain.TopKind() != "LeaderWorkerSet" || len(chain.Owners) != 4 {
		t.Fatalf("chain = %+v", chain)
	}
	kinds := []string{}
	for _, o := range chain.Owners {
		kinds = append(kinds, o.Kind)
	}
	if want := []string{"StatefulSet", "Pod", "StatefulSet", "LeaderWorkerSet"}; len(kinds) != 4 || kinds[1] != want[1] || kinds[3] != want[3] {
		t.Errorf("kinds = %v, want %v", kinds, want)
	}
	if get.reads != 3 {
		t.Errorf("%d metadata reads, want 3: the leader Pod comes from the informer", get.reads)
	}
	d := Derive(worker, chain, tGPU, now)
	if d.Instance.Kind != "LeaderWorkerSet" || d.Instance.ParentID != "worker-sts" {
		t.Errorf("instance kind %s, parent %s", d.Instance.Kind, d.Instance.ParentID)
	}
}
