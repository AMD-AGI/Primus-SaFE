/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

func gangWorkload() *v1.Workload {
	w := gpuWorkload()
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"}
	w.Spec.Resources[0].RdmaResource = "1k"
	worker := w.Spec.Resources[0]
	worker.Replica = 2
	w.Spec.Resources = append(w.Spec.Resources, worker)
	w.Spec.JobPort = 23456
	return w
}

func TestAdmitExternalViaSchedulerSingle(t *testing.T) {
	sch := runtime.NewScheme()
	_ = v1.AddToScheme(sch)

	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default", UID: types.UID("abcd1234-uuid")},
		Spec: v1.WorkloadSpec{
			Workspace: "ws-ext",
			Images:    []string{"harbor.example/app:v1"},
			Resources: []v1.WorkloadResource{{Replica: 1}},
		},
	}
	w.Spec.GroupVersionKind.Kind = common.AuthoringKind
	ws := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ws-ext",
			Labels: map[string]string{
				v1.WorkspaceExternalLabel:      "true",
				v1.WorkspaceKubeSchedulerLabel: "true",
			},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(w).WithObjects(w).Build()
	r := &SchedulerReconciler{Client: cli}

	ok, wait, err := r.admitExternalViaScheduler(context.Background(), w, ws)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if !ok || wait != (queueWait{}) {
		t.Fatalf("want admitted, got ok=%v wait=%+v", ok, wait)
	}
	stored := &v1.Workload{}
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(w), stored); err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.Status.ExternalExecution == nil ||
		stored.Status.ExternalExecution.PlacementMode != v1.ExternalPlacementKubeScheduler {
		t.Fatalf("placement mode not set: %+v", stored.Status.ExternalExecution)
	}
}

func TestInterpretProvisioningRequest(t *testing.T) {
	pr := &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "Provisioned", "status": "True", "reason": "CapacityIsProvisioned",
				},
			},
		},
	}}
	if got := interpretProvisioningRequest(pr); got.action != prAdmit {
		t.Fatalf("want admit, got %+v", got)
	}

	pr = &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "Failed", "status": "True", "reason": "CapacityExceedsLimit", "message": "too big",
				},
			},
		},
	}}
	if got := interpretProvisioningRequest(pr); got.action != prFail ||
		!strings.HasPrefix(got.reason, ExternalPRFailedReason) {
		t.Fatalf("want fail, got %+v", got)
	}

	pr = &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "BookingExpired", "status": "True", "reason": "CapacityReservationTimeExpired",
				},
			},
		},
	}}
	if got := interpretProvisioningRequest(pr); got.action != prRebuild {
		t.Fatalf("want rebuild, got %+v", got)
	}

	pr = &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "Provisioned", "status": "False", "reason": "CapacityUnavailable", "message": "busy",
				},
			},
		},
	}}
	if got := interpretProvisioningRequest(pr); got.action != prWait ||
		!strings.HasPrefix(got.reason, ExternalCapacityUnavailableReason) {
		t.Fatalf("want capacity-unavailable wait, got %+v", got)
	}

	if got := interpretProvisioningRequest(&unstructured.Unstructured{Object: map[string]interface{}{}}); got.action != prWait ||
		got.reason != ExternalWaitingPRAcceptReason {
		t.Fatalf("want accept wait, got %+v", got)
	}
}

func TestEnsureExternalProvisioningProvisioned(t *testing.T) {
	sch := runtime.NewScheme()
	_ = v1.AddToScheme(sch)

	w := gangWorkload()
	w.UID = types.UID("ganguid1-uuid")
	w.Spec.Workspace = "ws-ext"
	w.Spec.Images = []string{"harbor.example/app:v1"}
	w.Spec.Resources[0].CPU = "12"
	w.Spec.Resources[0].Memory = "64Gi"
	w.Spec.Resources[0].GPU = "8"
	w.Spec.Resources[1].CPU = "12"
	w.Spec.Resources[1].Memory = "64Gi"
	w.Spec.Resources[1].GPU = "8"
	v1.SetLabel(w, v1.ClusterIdLabel, "crusoe")

	cli := fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(w).WithObjects(w).Build()
	listKinds := map[schema.GroupVersionResource]string{
		podTemplateGVR:         "PodTemplateList",
		provisioningRequestGVR: "ProvisioningRequestList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
	r := &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: dyn}
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-ext"}}

	ok, wait, err := r.admitExternalViaScheduler(context.Background(), w, ws)
	if err != nil {
		t.Fatalf("first admit: %v", err)
	}
	if ok || wait.reason != jmmetrics.QueueReasonExternalCapacity {
		t.Fatalf("want an external capacity wait before Provisioned, got ok=%v wait=%+v", ok, wait)
	}

	stored := &v1.Workload{}
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(w), stored); err != nil {
		t.Fatalf("get: %v", err)
	}
	prName := stored.Status.ExternalExecution.ProvisioningRequest
	if prName == "" {
		t.Fatal("missing PR name")
	}
	got, err := dyn.Resource(provisioningRequestGVR).Namespace("ws-ext").Get(
		context.Background(), prName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pr: %v", err)
	}
	_ = unstructured.SetNestedSlice(got.Object, []interface{}{
		map[string]interface{}{"type": "Provisioned", "status": "True", "reason": "CapacityIsProvisioned"},
	}, "status", "conditions")
	if _, err = dyn.Resource(provisioningRequestGVR).Namespace("ws-ext").Update(
		context.Background(), got, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pr: %v", err)
	}

	ok, wait, err = r.admitExternalViaScheduler(context.Background(), stored, ws)
	if err != nil {
		t.Fatalf("second admit: %v", err)
	}
	if !ok || wait != (queueWait{}) {
		t.Fatalf("want admitted after Provisioned, got ok=%v wait=%+v", ok, wait)
	}
}

func TestBuildGangPodTemplate(t *testing.T) {
	w := gangWorkload()
	w.UID = types.UID("abcd1234")
	w.Spec.Workspace = "ws-ext"
	w.Spec.Images = []string{"harbor.example/app:v1"}
	w.Spec.Priority = common.HighPriorityInt
	timeout := 3600
	w.Spec.Timeout = &timeout
	w.Spec.CustomerLabels = map[string]string{common.SpecifiedNodes: "node-a node-b"}
	w.Spec.Resources[0].CPU = "4"
	w.Spec.Resources[0].Memory = "32Gi"
	w.Spec.Resources[0].GPU = "4"
	w.Spec.Resources[1].CPU = "12"
	w.Spec.Resources[1].Memory = "64Gi"
	w.Spec.Resources[1].GPU = "8"
	pt, err := buildGangPodTemplate(w, "ws-ext", "pt-1", "pr-1")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	spec, _, _ := unstructured.NestedMap(pt.Object, "template", "spec")
	if spec["priorityClassName"] != v1.ExternalPriorityClassHigh {
		t.Fatalf("priorityClassName=%v", spec["priorityClassName"])
	}
	if _, found := spec["activeDeadlineSeconds"]; found {
		t.Fatalf("activeDeadlineSeconds=%v want none", spec["activeDeadlineSeconds"])
	}
	annotations, _, _ := unstructured.NestedStringMap(pt.Object, "template", "metadata", "annotations")
	if annotations[v1.WorkloadTimeoutSecondsAnnotation] != "3600" {
		t.Fatalf("timeout annotation=%q want 3600", annotations[v1.WorkloadTimeoutSecondsAnnotation])
	}
	tols, _, _ := unstructured.NestedSlice(spec, "tolerations")
	if len(tols) < 2 {
		t.Fatalf("want VK + booking tolerations, got %d", len(tols))
	}
	containers, _, _ := unstructured.NestedSlice(spec, "containers")
	c0, _ := containers[0].(map[string]interface{})
	reqs, _, _ := unstructured.NestedMap(c0, "resources", "requests")
	if fmt.Sprint(reqs["cpu"]) != "12" || fmt.Sprint(reqs["memory"]) != "64Gi" {
		t.Fatalf("want max of roles in booking template, got %v", reqs)
	}
	terms, _, _ := unstructured.NestedSlice(spec, "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if len(terms) != 2 {
		t.Fatalf("want current+legacy workspace terms, got %d", len(terms))
	}
	for i, raw := range terms {
		exprs := raw.(map[string]interface{})["matchExpressions"].([]interface{})
		keys := map[string]bool{}
		for _, e := range exprs {
			keys[e.(map[string]interface{})["key"].(string)] = true
		}
		if keys[v1.ExternalLeaseEndLabel] || keys[v1.ExternalLeaseEndLabelLegacy] {
			t.Fatalf("term %d must not carry lease-end", i)
		}
		if !keys[v1.K8sHostName] {
			t.Fatalf("term %d missing specified_nodes hostname", i)
		}
		if !(keys[v1.ExternalWorkspaceLabel] || keys[v1.ExternalWorkspaceLabelLegacy]) {
			t.Fatalf("term %d missing workspace", i)
		}
	}
}

// TestBuildGangPodTemplateUserAccount checks that the gang PodTemplate and its pod template carry the
// submitter account annotation when the workload has one, and no such annotation otherwise.
func TestBuildGangPodTemplateUserAccount(t *testing.T) {
	w := gangWorkload()
	w.UID = types.UID("abcd1234")
	w.Spec.Workspace = "ws-ext"
	v1.SetAnnotation(w, v1.UserAccountAnnotation, "jdoe")
	pt, err := buildGangPodTemplate(w, "ws-ext", "pt-1", "pr-1")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got := pt.GetAnnotations()[v1.UserAccountAnnotation]; got != "jdoe" {
		t.Fatalf("metadata %s=%q want jdoe", v1.UserAccountAnnotation, got)
	}
	podAnnos, _, _ := unstructured.NestedStringMap(pt.Object, "template", "metadata", "annotations")
	if got := podAnnos[v1.UserAccountAnnotation]; got != "jdoe" {
		t.Fatalf("template.metadata %s=%q want jdoe", v1.UserAccountAnnotation, got)
	}

	v1.RemoveAnnotation(w, v1.UserAccountAnnotation)
	pt, err = buildGangPodTemplate(w, "ws-ext", "pt-1", "pr-1")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if _, ok := pt.GetAnnotations()[v1.UserAccountAnnotation]; ok {
		t.Fatalf("want no metadata %s without a submitter account", v1.UserAccountAnnotation)
	}
	podAnnos, _, _ = unstructured.NestedStringMap(pt.Object, "template", "metadata", "annotations")
	if _, ok := podAnnos[v1.UserAccountAnnotation]; ok {
		t.Fatalf("want no template.metadata %s without a submitter account", v1.UserAccountAnnotation)
	}
}

// TestBuildGangPodTemplateWorkloadUid checks that the pod template of the gang PodTemplate carries the
// workload uid label that the gang's real pods carry, and no such label without a uid.
func TestBuildGangPodTemplateWorkloadUid(t *testing.T) {
	w := gangWorkload()
	w.UID = types.UID("abcd1234")
	w.Spec.Workspace = "ws-ext"
	pt, err := buildGangPodTemplate(w, "ws-ext", "pt-1", "pr-1")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	labels, _, _ := unstructured.NestedStringMap(pt.Object, "template", "metadata", "labels")
	if got := labels[v1.WorkloadUidLabel]; got != "abcd1234" {
		t.Fatalf("template.metadata %s=%q want abcd1234", v1.WorkloadUidLabel, got)
	}

	w.UID = ""
	pt, err = buildGangPodTemplate(w, "ws-ext", "pt-1", "pr-1")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	labels, _, _ = unstructured.NestedStringMap(pt.Object, "template", "metadata", "labels")
	if _, ok := labels[v1.WorkloadUidLabel]; ok {
		t.Fatalf("want no template.metadata %s without a workload uid", v1.WorkloadUidLabel)
	}
}

// TestBuildProvisioningRequestUserAccount checks that the ProvisioningRequest carries the submitter account
// annotation when one is given, and no such annotation otherwise.
func TestBuildProvisioningRequestUserAccount(t *testing.T) {
	pr := buildProvisioningRequest("ws-ext", "pr-1", "pt-1", 2, "w1", "jdoe")
	if got := pr.GetAnnotations()[v1.UserAccountAnnotation]; got != "jdoe" {
		t.Fatalf("%s=%q want jdoe", v1.UserAccountAnnotation, got)
	}
	pr = buildProvisioningRequest("ws-ext", "pr-1", "pt-1", 2, "w1", "")
	if _, ok := pr.GetAnnotations()[v1.UserAccountAnnotation]; ok {
		t.Fatalf("want no %s without a submitter account", v1.UserAccountAnnotation)
	}
}

func TestExternalObjectKeyStableAndDistinct(t *testing.T) {
	a := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1", UID: "11111111-1111-1111-1111-111111111111"}}
	b := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w2", UID: "11111111-1111-1111-1111-111111111111"}}
	if externalObjectKey(a) == externalObjectKey(b) {
		t.Fatal("same UID different name must not collide")
	}
	if externalObjectKey(a) != externalObjectKey(a) {
		t.Fatal("key must be stable")
	}
}

// opsJobDownloadWorkload has the shape the model download OpsJob gives its workload.
func opsJobDownloadWorkload(scheduled bool) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "download-m1",
			Labels: map[string]string{
				v1.ClusterIdLabel:   "c1",
				v1.WorkspaceIdLabel: "ws-ext",
				v1.OpsJobIdLabel:    "download-m1",
				v1.OpsJobTypeLabel:  string(v1.OpsJobDownloadType),
			},
			Annotations: map[string]string{v1.DescriptionAnnotation: v1.OpsJobKind},
		},
		Spec: v1.WorkloadSpec{
			Workspace: "ws-ext",
			Images:    []string{"registry.example/downloader:v1"},
			Resources: []v1.WorkloadResource{{
				Replica: 1, CPU: "6", Memory: "8Gi", EphemeralStorage: "50Gi",
			}},
			GroupVersionKind: v1.GroupVersionKind{Version: common.DefaultVersion, Kind: common.JobKind},
		},
	}
	if scheduled {
		w.Annotations[v1.WorkloadScheduledAnnotation] = "2026-01-01T00:00:00Z"
	}
	return w
}

// TestScheduleOpsJobWorkloadOnExternalWorkspace: an OpsJob workload in an external
// workspace gets its external execution state from the scheduler, the field the dispatcher
// keys the virtual-kubelet toleration on. A workload created already scheduled is never
// admitted, so it never gets that state.
func TestScheduleOpsJobWorkloadOnExternalWorkspace(t *testing.T) {
	budget := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("100"),
		corev1.ResourceMemory:           resource.MustParse("100Gi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("1Ti"),
	}
	for _, tc := range []struct {
		name      string
		scheduled bool
		wantState bool
	}{
		{name: "queued", scheduled: false, wantState: true},
		{name: "created scheduled", scheduled: true, wantState: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &v1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ws-ext",
					Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr},
				},
				Spec:   v1.WorkspaceSpec{Cluster: "c1"},
				Status: v1.WorkspaceStatus{TotalResources: budget, AvailableResources: budget.DeepCopy()},
			}
			w := opsJobDownloadWorkload(tc.scheduled)
			sch := runtime.NewScheme()
			_ = v1.AddToScheme(sch)
			cli := fake.NewClientBuilder().WithScheme(sch).
				WithStatusSubresource(&v1.Workload{}, &v1.Workspace{}).WithObjects(ws, w).Build()
			r := &SchedulerReconciler{Client: cli}

			if err := r.scheduleWorkloads(context.Background(), &SchedulerMessage{
				ClusterId: "c1", WorkspaceId: "ws-ext"}); err != nil {
				t.Fatalf("schedule: %v", err)
			}
			stored := &v1.Workload{}
			if err := cli.Get(context.Background(), client.ObjectKeyFromObject(w), stored); err != nil {
				t.Fatalf("get: %v", err)
			}
			state := stored.Status.ExternalExecution
			if !tc.wantState {
				if state != nil {
					t.Fatalf("a workload created scheduled is not admitted, got %+v", state)
				}
				return
			}
			if state == nil || state.PlacementMode != v1.ExternalPlacementKubeScheduler ||
				state.DispatchGeneration != 1 {
				t.Fatalf("want kube-scheduler placement at generation 1, got %+v", state)
			}
			if !v1.IsWorkloadScheduled(stored) {
				t.Fatal("admitted workload is not marked scheduled")
			}
		})
	}
}
