/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
)

var podT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func podMeta(ns, name, uid string, created time.Time) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid),
			CreationTimestamp: metav1.NewTime(created)},
	}
}

// testPodIndex returns an index whose clock the test moves.
func testPodIndex(now *time.Time) *podIndex {
	x := newPodIndex()
	x.now = func() time.Time { return *now }
	return x
}

func TestPodIndexFindsTheLivePod(t *testing.T) {
	now := podT0
	x := testPodIndex(&now)
	x.upsert(podMeta("team", "rs-abcde", "uid-1", podT0.Add(-time.Second)))
	if got := x.lookup("team", "rs-abcde", podT0, podCreated); got != "uid-1" {
		t.Errorf("lookup = %q, want uid-1", got)
	}
	if got := x.lookup("other", "rs-abcde", podT0, podCreated); got != "" {
		t.Errorf("lookup in another namespace = %q", got)
	}
	// A pod created after the event, past the clock skew, is not the one it names.
	if got := x.lookup("team", "rs-abcde", podT0.Add(-time.Minute), podCreated); got != "" {
		t.Errorf("lookup before the pod existed = %q", got)
	}
	if got := x.lookup("team", "rs-abcde", podT0.Add(-2*time.Second), podCreated); got != "uid-1" {
		t.Errorf("lookup within the clock skew = %q, want uid-1", got)
	}
}

// A StatefulSet pod keeps its name across incarnations: a deletion names the pod that went away, and the
// creation that follows names the new one.
func TestPodIndexTellsIncarnationsOfOneNameApart(t *testing.T) {
	now := podT0
	x := testPodIndex(&now)
	old := podMeta("team", "web-0", "uid-old", podT0.Add(-time.Hour))
	x.upsert(old)
	deleting := old.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: podT0}
	x.upsert(deleting)
	if got := x.lookup("team", "web-0", podT0, podDeleted); got != "uid-old" {
		t.Errorf("deletion while terminating = %q, want uid-old", got)
	}
	now = podT0.Add(time.Second)
	x.remove(deleting)
	x.upsert(podMeta("team", "web-0", "uid-new", podT0.Add(time.Second)))

	// The deletion event at T0; the new pod, created within the clock skew, still loses to the gone one.
	if got := x.lookup("team", "web-0", podT0, podDeleted); got != "uid-old" {
		t.Errorf("deletion = %q, want uid-old", got)
	}
	if got := x.lookup("team", "web-0", podT0.Add(time.Second), podCreated); got != "uid-new" {
		t.Errorf("creation = %q, want uid-new", got)
	}
	// A pod event that is no deletion names the incarnation created last.
	if got := x.lookup("team", "web-0", podT0.Add(time.Minute), podNamed); got != "uid-new" {
		t.Errorf("named = %q, want uid-new", got)
	}
	if got := x.lookup("team", "web-0", podT0.Add(-time.Minute), podNamed); got != "uid-old" {
		t.Errorf("named before the new one = %q, want uid-old", got)
	}
}

// A deletion the watch saw only as a later pod of the same name still marks the earlier one gone.
func TestPodIndexMissedDeletion(t *testing.T) {
	now := podT0
	x := testPodIndex(&now)
	x.upsert(podMeta("team", "web-0", "uid-old", podT0.Add(-time.Hour)))
	x.upsert(podMeta("team", "web-0", "uid-new", podT0.Add(time.Second)))
	if got := x.lookup("team", "web-0", podT0, podDeleted); got != "uid-old" {
		t.Errorf("deletion = %q, want uid-old", got)
	}
}

func TestPodIndexForgetsDeletedPodsAfterTheTTL(t *testing.T) {
	now := podT0
	x := testPodIndex(&now)
	x.upsert(podMeta("team", "job-x", "uid-1", podT0.Add(-time.Hour)))
	x.upsert(podMeta("team", "live", "uid-2", podT0.Add(-time.Hour)))
	x.remove(podMeta("team", "job-x", "uid-1", podT0.Add(-time.Hour)))
	// A pod the index never saw is remembered by its deletion too.
	x.remove(podMeta("team", "unseen", "uid-3", podT0.Add(-time.Hour)))

	now = podT0.Add(deletedPodTTL - time.Minute)
	x.prune()
	if got := x.lookup("team", "job-x", podT0, podDeleted); got != "uid-1" {
		t.Errorf("deleted within the TTL = %q, want uid-1", got)
	}
	if got := x.lookup("team", "unseen", podT0, podDeleted); got != "uid-3" {
		t.Errorf("unseen deleted pod = %q, want uid-3", got)
	}
	now = podT0.Add(deletedPodTTL + time.Minute)
	x.prune()
	if got := x.lookup("team", "job-x", podT0, podDeleted); got != "" {
		t.Errorf("deleted past the TTL = %q", got)
	}
	if got := x.lookup("team", "live", podT0, podNamed); got != "uid-2" {
		t.Errorf("live pod = %q, want uid-2", got)
	}
	if len(x.pods) != 1 {
		t.Errorf("index keeps %d names, want the live one", len(x.pods))
	}
}

func TestPodIndexResolveFillsOnlyWhatIsMissing(t *testing.T) {
	now := podT0
	x := testPodIndex(&now)
	x.upsert(podMeta("team", "p", "uid-p", podT0.Add(-time.Minute)))
	events := []ContainerEvent{
		{Namespace: "team", PodName: "p", LastTimestamp: podT0, podLookup: podCreated},
		{Namespace: "team", PodName: "p", PodUID: "kept", LastTimestamp: podT0, podLookup: podCreated},
		{Namespace: "team", PodName: "p", LastTimestamp: podT0},
		{Namespace: "team", PodName: "missing", LastTimestamp: podT0, podLookup: podCreated},
	}
	x.resolve(events)
	for i, want := range []string{"uid-p", "kept", "", ""} {
		if events[i].PodUID != want {
			t.Errorf("event %d uid = %q, want %q", i, events[i].PodUID, want)
		}
	}
}

func TestPodMetadataOnlyKeepsWhatTheIndexReads(t *testing.T) {
	pod := podMeta("team", "p", "uid-p", podT0)
	pod.Labels = map[string]string{"app": "x"}
	pod.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubelet"}}
	pod.DeletionTimestamp = &metav1.Time{Time: podT0}
	got, err := podMetadataOnly(pod)
	if err != nil {
		t.Fatal(err)
	}
	m := got.(*metav1.PartialObjectMetadata)
	if m.Name != "p" || m.Namespace != "team" || m.UID != "uid-p" || !m.CreationTimestamp.Equal(&pod.CreationTimestamp) ||
		m.DeletionTimestamp == nil || m.Labels != nil || m.ManagedFields != nil {
		t.Errorf("transformed = %+v", m)
	}
	if other, _ := podMetadataOnly("x"); other != "x" {
		t.Errorf("an object of another type was changed: %v", other)
	}
}

// End to end: a controller event's pod gets its uid from the watched pods when the batch is flushed, in the
// watched namespaces only.
func TestWatcherFillsControllerEventPodUid(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pods := metadatafake.NewSimpleMetadataClient(scheme,
		podMeta("team", "nginx-deployment-7c5ddbdf54-x8f2k", "uid-rs-pod", podT0.Add(-time.Second)))
	client := fake.NewClientset()
	var f flushes
	w := NewEventWatcher(client, []string{"team"}, 100, f.fn)
	w.WatchPods(pods)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		w.Stop()
	}()
	w.Start(ctx)

	ev := controllerEvent("ReplicaSet", "Created pod: nginx-deployment-7c5ddbdf54-x8f2k")
	ev.Name, ev.LastTimestamp = "rs.1", ev.FirstTimestamp
	if _, err := client.CoreV1().Events("team").Create(ctx, ev, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the event to be buffered", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.buffer) == 1
	})
	w.Flush()
	got := f.events()
	if len(got) != 1 || got[0].PodName != "nginx-deployment-7c5ddbdf54-x8f2k" || got[0].PodUID != "uid-rs-pod" ||
		got[0].InvolvedKind != "ReplicaSet" {
		t.Errorf("flushed %+v", got)
	}

	// The pod is deleted; its "Deleted pod" event still finds the uid.
	if err := pods.Resource(corev1.SchemeGroupVersion.WithResource("pods")).Namespace("team").
		Delete(ctx, "nginx-deployment-7c5ddbdf54-x8f2k", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the deletion to reach the index", func() bool {
		w.pods.mu.Lock()
		defer w.pods.mu.Unlock()
		records := w.pods.pods[podKey("team", "nginx-deployment-7c5ddbdf54-x8f2k")]
		return len(records) == 1 && !records[0].deletedAt.IsZero()
	})
	del := controllerEvent("ReplicaSet", "Deleted pod: nginx-deployment-7c5ddbdf54-x8f2k")
	del.Name, del.UID, del.Reason, del.LastTimestamp = "rs.2", "ev-2", "SuccessfulDelete", del.FirstTimestamp
	if _, err := client.CoreV1().Events("team").Create(ctx, del, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second event to be buffered", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.buffer) == 1
	})
	w.Flush()
	if got = f.events(); len(got) != 2 || got[1].PodUID != "uid-rs-pod" {
		t.Errorf("flushed %+v", got)
	}
}
