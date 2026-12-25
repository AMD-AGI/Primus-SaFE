/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/policytest"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// wlResource builds a valid workload resource.
func wlResource() v1.WorkloadResource {
	return v1.WorkloadResource{Replica: 1, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}
}

// validWorkload builds a workload that passes required-params validation.
func validWorkload() *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w1"},
		Spec: v1.WorkloadSpec{
			Workspace:        "ws1",
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"},
			Resources:        []v1.WorkloadResource{wlResource()},
		},
	}
	v1.SetLabel(w, v1.ClusterIdLabel, "cluster1")
	v1.SetLabel(w, v1.DisplayNameLabel, "my-wl")
	return w
}

// TestWorkloadMutateGvk verifies default kind/version assignment.
func TestWorkloadMutateGvk(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{}
	m.mutateGvk(w)
	assert.Equal(t, w.Spec.Kind, common.PytorchJobKind)
	assert.Equal(t, w.Spec.Version, common.DefaultVersion)
}

// TestWorkloadMutatePriority verifies priority clamping.
func TestWorkloadMutatePriority(t *testing.T) {
	m := &WorkloadMutator{}
	high := &v1.Workload{Spec: v1.WorkloadSpec{Priority: 9999}}
	m.mutatePriority(high)
	assert.Equal(t, high.Spec.Priority, common.HighPriorityInt)

	low := &v1.Workload{Spec: v1.WorkloadSpec{Priority: -5}}
	m.mutatePriority(low)
	assert.Equal(t, low.Spec.Priority, common.LowPriorityInt)
}

// TestWorkloadMutateHostPath verifies workspace hostpath deduplication.
func TestWorkloadMutateHostPath(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Hostpath: []string{"/a", "/a", "/b"}}}
	ws := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.HOSTPATH, HostPath: "/b"},
	}}}
	m.mutateHostPath(w, ws)
	assert.Equal(t, len(w.Spec.Hostpath), 1)
	assert.Equal(t, w.Spec.Hostpath[0], "/a")
}

// TestWorkloadMutateHealthCheck verifies health check defaults and clearing.
func TestWorkloadMutateHealthCheck(t *testing.T) {
	m := &WorkloadMutator{}
	app := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.DeploymentKind},
		Readiness:        &v1.HealthCheck{Path: "/healthz", Port: 8080},
		Liveness:         &v1.HealthCheck{Path: "/healthz", Port: 8080},
	}}
	m.mutateHealthCheck(app)
	assert.Equal(t, app.Spec.Readiness.InitialDelaySeconds, DefaultInitialDelaySeconds)

	job := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
		Readiness:        &v1.HealthCheck{Path: "/x"},
	}}
	m.mutateHealthCheck(job)
	assert.Assert(t, job.Spec.Readiness == nil)
}

// TestWorkloadMutateService verifies service protocol and defaults.
func TestWorkloadMutateService(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "workload-a"},
		Spec:       v1.WorkloadSpec{Service: &v1.Service{TargetPort: 8080}},
	}
	m.mutateService(nil, w)
	assert.Equal(t, w.Spec.Service.Protocol, corev1.ProtocolTCP)
	assert.Equal(t, w.Spec.Service.Port, 8080)
	assert.Equal(t, w.Spec.Service.Name, "workload-a")
	assert.Equal(t, v1.GetLabel(w, v1.ServiceNameLabel), "workload-a")
	assert.Assert(t, w.Spec.Service.Extends != nil)
}

func TestLegacyDispatchedWorkloadAcceptsDefaultServiceNameBackfill(t *testing.T) {
	oldWorkload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy"},
		Spec: v1.WorkloadSpec{
			Service: &v1.Service{
				Protocol: corev1.ProtocolTCP,
				Port:     8080,
				Extends: map[string]string{
					"maxUnavailable": common.DefaultMaxUnavailable,
					"maxSurge":       common.DefaultMaxMaxSurge,
				},
			},
		},
	}
	v1.SetAnnotation(oldWorkload, v1.WorkloadDispatchedAnnotation, "now")
	newWorkload := oldWorkload.DeepCopy()

	(&WorkloadMutator{}).mutateService(oldWorkload, newWorkload)

	assert.Equal(t, newWorkload.Spec.Service.Name, "legacy")
	assert.NilError(t, (&WorkloadValidator{}).validateSpecChanged(newWorkload, oldWorkload))
}

func TestWorkloadMutateServiceNameLabelRemoval(t *testing.T) {
	mutator := &WorkloadMutator{}
	oldWorkload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "workload",
			Labels: map[string]string{v1.ServiceNameLabel: "custom-service"},
		},
		Spec: v1.WorkloadSpec{Service: &v1.Service{Name: "custom-service"}},
	}
	newWorkload := oldWorkload.DeepCopy()
	newWorkload.Spec.Service = nil

	mutator.mutateService(oldWorkload, newWorkload)
	assert.Equal(t, v1.GetLabel(newWorkload, v1.ServiceNameLabel), "")

	v1.SetAnnotation(oldWorkload, v1.WorkloadDispatchedAnnotation, "now")
	newWorkload = oldWorkload.DeepCopy()
	newWorkload.Spec.Service = nil
	mutator.mutateService(oldWorkload, newWorkload)
	assert.Equal(t, v1.GetLabel(newWorkload, v1.ServiceNameLabel), "custom-service")
}

// TestWorkloadMutateDeployment verifies deployment-specific resets.
func TestWorkloadMutateDeployment(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{IsSupervised: true, MaxRetry: 5}}
	m.mutateDeployment(w)
	assert.Assert(t, !w.Spec.IsSupervised)
	assert.Equal(t, w.Spec.MaxRetry, 0)
}

// TestWorkloadMutateAuthoring verifies authoring-specific mutations.
func TestWorkloadMutateAuthoring(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{wlResource(), wlResource()}}}
	m.mutateAuthoring(w)
	assert.Equal(t, len(w.Spec.Resources), 1)
	assert.Equal(t, len(w.Spec.EntryPoints), 1)
	// The exact command, not just its presence: the entrypoint has to keep the
	// container alive without holding a process that ignores signals.
	assert.Equal(t, w.Spec.EntryPoints[0], stringutil.Base64Encode("tail -f /dev/null"))
}

// TestWorkloadMutateCICDScaleSet verifies cicd scale set mutations.
func TestWorkloadMutateCICDScaleSet(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{IsSupervised: true, Resources: []v1.WorkloadResource{wlResource(), wlResource()}}}
	m.mutateCICDScaleSet(w)
	assert.Assert(t, !w.Spec.IsSupervised)
	assert.Equal(t, len(w.Spec.Resources), 1)
}

// TestWorkloadMutateGithubRunner truncates extra resources and preserves a custom entrypoint for validation.
func TestWorkloadMutateGithubRunner(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{
		IsSupervised: true,
		MaxRetry:     5,
		Resources:    []v1.WorkloadResource{wlResource(), wlResource()},
		EntryPoints:  []string{"one", "two"},
	}}
	m.mutateGithubRunner(w)
	assert.Assert(t, !w.Spec.IsSupervised)
	assert.Equal(t, w.Spec.MaxRetry, 0)
	assert.Equal(t, len(w.Spec.Resources), 1)
	assert.DeepEqual(t, w.Spec.EntryPoints, []string{"one", "two"})

	w.Spec.EntryPoints = nil
	m.mutateGithubRunner(w)
	assert.DeepEqual(t, w.Spec.EntryPoints, []string{commonworkload.GithubRunnerStartScript()})
}

// TestWorkloadMutateTorchFT verifies torchFT env defaulting.
func TestWorkloadMutateTorchFT(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Env: map[string]string{}}}
	m.mutateTorchFT(w)
	assert.Equal(t, w.Spec.Env[common.MinReplicaCount], "1")
}

// TestWorkloadMutateMonarchJob verifies monarch job mutations.
func TestWorkloadMutateMonarchJob(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Env: map[string]string{}, Resources: []v1.WorkloadResource{wlResource()}}}
	m.mutateMonarchJob(w)
	assert.Equal(t, w.Spec.Resources[0].Replica, 1)
}

// TestWorkloadMutateSandbox verifies sandbox mutations.
func TestWorkloadMutateSandbox(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{IsSupervised: true, Resources: []v1.WorkloadResource{wlResource(), wlResource()}}}
	m.mutateSandbox(w)
	assert.Assert(t, !w.Spec.IsSupervised)
	assert.Equal(t, len(w.Spec.Resources), 1)
}

// TestWorkloadMutateDynamoDeployment verifies dynamo annotation/env defaults.
func TestWorkloadMutateDynamoDeployment(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}
	m.mutateDynamoDeployment(w)
	assert.Equal(t, v1.GetAnnotation(w, v1.DynamoBackendFrameworkAnnotation), common.DynamoDefaultBackendFramework)
	assert.Equal(t, w.Spec.Env["DYN_NAMESPACE"], "w1")
}

// TestWorkloadMutateInferaDeployment verifies infera annotation/env defaults.
func TestWorkloadMutateInferaDeployment(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}
	m.mutateInferaDeployment(w)
	assert.Equal(t, v1.GetAnnotation(w, v1.InferaBackendFrameworkAnnotation), common.InferaDefaultBackendFramework)
	assert.Assert(t, w.Spec.Env["NATS_SERVER"] != "")
}

// TestWorkloadMutateImages verifies image trimming.
func TestWorkloadMutateImages(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Images: []string{"  img:1  "}}}
	m.mutateImages(w)
	assert.Equal(t, w.Spec.Images[0], "img:1")
}

// TestWorkloadMutateRayJob verifies ray job submitter injection.
func TestWorkloadMutateRayJob(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{
		Images:      []string{"img"},
		EntryPoints: []string{"cmd"},
		Resources:   []v1.WorkloadResource{{Replica: 1, CPU: "4", Memory: "8Gi"}},
	}}
	m.mutateRayJob(w)
	assert.Equal(t, len(w.Spec.Resources), 2)
}

// TestWorkloadMutateMaxRetry verifies max retry clamping.
func TestWorkloadMutateMaxRetry(t *testing.T) {
	m := &WorkloadMutator{}
	high := &v1.Workload{Spec: v1.WorkloadSpec{MaxRetry: 9999}}
	m.mutateMaxRetry(high)
	assert.Equal(t, high.Spec.MaxRetry, DefaultMaxFailover)

	low := &v1.Workload{Spec: v1.WorkloadSpec{MaxRetry: -1}}
	m.mutateMaxRetry(low)
	assert.Equal(t, low.Spec.MaxRetry, 0)
}

// TestWorkloadMutateEnv verifies env trimming and removal annotation.
func TestWorkloadMutateEnv(t *testing.T) {
	m := &WorkloadMutator{}
	oldW := &v1.Workload{Spec: v1.WorkloadSpec{Env: map[string]string{"OLD": "v"}}}
	newW := &v1.Workload{Spec: v1.WorkloadSpec{Env: map[string]string{" NEW ": "v"}}}
	m.mutateEnv(oldW, newW)
	_, ok := newW.Spec.Env["NEW"]
	assert.Assert(t, ok)
	assert.Assert(t, v1.HasAnnotation(newW, v1.EnvToBeRemovedAnnotation))
}

// TestWorkloadMutateTTLSeconds verifies default TTL assignment.
func TestWorkloadMutateTTLSeconds(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{}
	m.mutateTTLSeconds(w)
	assert.Assert(t, w.Spec.TTLSecondsAfterFinished != nil)
}

// TestWorkloadMutateEntryPoints verifies entry point base64 encoding.
func TestWorkloadMutateEntryPoints(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
		EntryPoints:      []string{"echo hi"},
	}}
	m.mutateEntryPoints(w)
	assert.Assert(t, w.Spec.EntryPoints[0] != "echo hi")
}

// TestWorkloadMutateRdmaResource verifies no-op without node flavor.
func TestWorkloadMutateRdmaResource(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{wlResource()}}}
	m.mutateRdmaResource(context.Background(), w)
	assert.Equal(t, w.Spec.Resources[0].RdmaResource, "")
}

// TestWorkloadMutateCustomerLabels verifies empty customer label removal.
func TestWorkloadMutateCustomerLabels(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{CustomerLabels: map[string]string{"k": "v", "empty": ""}}}
	m.mutateCustomerLabels(w)
	_, ok := w.Spec.CustomerLabels["empty"]
	assert.Assert(t, !ok)
}

// TestWorkloadMutateCronJobs verifies default cron action.
func TestWorkloadMutateCronJobs(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{CronJobs: []v1.CronJob{{Schedule: "x"}}}}
	m.mutateCronJobs(w)
	assert.Equal(t, w.Spec.CronJobs[0].Action, v1.CronStart)
}

// TestWorkloadMutateSecrets verifies image secret inheritance from workspace.
func TestWorkloadMutateSecrets(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := &v1.Workload{}
	ws := &v1.Workspace{Spec: v1.WorkspaceSpec{ImageSecrets: []corev1.ObjectReference{{Name: "sec1"}}}}
	m.mutateSecrets(context.Background(), w, ws)
	assert.Equal(t, len(w.Spec.Secrets), 1)
}

// TestWorkloadMutateTimeout verifies an empty timeout is filled from the workspace ceiling.
func TestWorkloadMutateTimeout(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "ws1", MaxRuntime: map[string]int{string(v1.TrainScope): 7200}}
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{}, qos)...).Build()}
	w := &v1.Workload{Spec: v1.WorkloadSpec{GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind}}}
	assert.NilError(t, m.mutateTimeout(context.Background(), w, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}))
	assert.Assert(t, w.Spec.Timeout != nil)
	assert.Equal(t, *w.Spec.Timeout, 7200)
}

// TestWorkloadTimeoutCeilingOnCreateOnly verifies the timeout ceiling is filled and checked on
// create, while an update keeps the stored timeout and leaves the ceiling to the apiserver.
func TestWorkloadTimeoutCeilingOnCreateOnly(t *testing.T) {
	ctx := context.Background()
	c := fullWorkloadEnvClient(t)
	for _, o := range policytest.Ceiling("ws1", v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): 7200}})[1:] {
		assert.NilError(t, c.Create(ctx, o))
	}
	v := &WorkloadValidator{Client: c}
	long := 9000
	w := fullValidWorkload()
	w.Spec.Timeout = &long
	assert.Assert(t, v.validateOnCreation(ctx, w) != nil)
	assert.NilError(t, v.validateOnUpdate(ctx, w, fullValidWorkload(), false))

	m := &WorkloadMutator{Client: c}
	updated := fullValidWorkload()
	assert.NilError(t, m.mutateOnUpdate(ctx, fullValidWorkload(), updated))
	assert.Assert(t, updated.Spec.Timeout == nil)
}

// TestWorkloadTimeoutExtendedMark verifies that only a workload the apiserver marked as extended
// may go past the timeout ceiling or have no timeout.
func TestWorkloadTimeoutExtendedMark(t *testing.T) {
	ctx := context.Background()
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qos := policytest.Quota{Workspace: "ws1", MaxRuntime: map[string]int{string(v1.TrainScope): 10800}}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(policytest.WithQuota([]client.Object{ws}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	m := &WorkloadMutator{Client: c}
	workload := func(timeout *int, extended bool) *v1.Workload {
		w := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{v1.ClusterIdLabel: "c1"}},
			Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
				Workspace:        "ws1",
				Timeout:          timeout,
			},
		}
		if extended {
			v1.SetAnnotation(w, v1.WorkloadRuntimeExtendedByAnnotation, "manager")
		}
		return w
	}

	filled := workload(nil, false)
	assert.NilError(t, m.mutateTimeout(ctx, filled, ws))
	assert.Equal(t, *filled.Spec.Timeout, 10800)
	zero := workload(pointer.Int(0), false)
	assert.NilError(t, m.mutateTimeout(ctx, zero, ws))
	assert.Equal(t, *zero.Spec.Timeout, 10800)
	assert.NilError(t, v.validateTimeout(ctx, zero))
	assert.NilError(t, v.validateTimeout(ctx, workload(pointer.Int(10800), false)))
	err := v.validateTimeout(ctx, workload(pointer.Int(20000), false))
	assert.ErrorContains(t, err, "exceeds the limit of 10800 seconds")
	assert.Assert(t, v.validateTimeout(ctx, workload(pointer.Int(0), false)) != nil)

	assert.NilError(t, v.validateTimeout(ctx, workload(pointer.Int(20000), true)))
	unlimited := workload(pointer.Int(0), true)
	assert.NilError(t, m.mutateTimeout(ctx, unlimited, ws))
	assert.Equal(t, *unlimited.Spec.Timeout, 0)
	assert.NilError(t, v.validateTimeout(ctx, unlimited))
}

// TestWorkloadTimeoutFromPolicies verifies the timeout ceilings come from the policies per kind.
func TestWorkloadTimeoutFromPolicies(t *testing.T) {
	ctx := context.Background()
	twelveHours, threeDays := 43200, 259200
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	cfg := &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws1"},
			AllOf: &v1.PolicyBindings{Default: []string{"rt-12h"}},
			OneOf: &v1.PolicyBindings{Default: []string{"pt-3d"}}},
	}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, cfg,
		&v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "rt-12h"}, Spec: v1.PolicySpec{
			Rules: v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): twelveHours, string(v1.InferScope): twelveHours}}}},
		&v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "pt-3d"}, Spec: v1.PolicySpec{
			WorkloadKinds: []string{common.PytorchJobKind}, Rules: v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): threeDays}}}},
	).Build()
	v := &WorkloadValidator{Client: c}
	m := &WorkloadMutator{Client: c}
	workload := func(kind string, timeout *int) *v1.Workload {
		return &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{v1.ClusterIdLabel: "c1"}},
			Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: kind},
				Workspace:        "ws1",
				Timeout:          timeout,
			},
		}
	}

	pytorch := workload(common.PytorchJobKind, nil)
	assert.NilError(t, m.mutateTimeout(ctx, pytorch, ws))
	assert.Equal(t, *pytorch.Spec.Timeout, threeDays)
	deployment := workload(common.DeploymentKind, nil)
	assert.NilError(t, m.mutateTimeout(ctx, deployment, ws))
	assert.Equal(t, *deployment.Spec.Timeout, twelveHours)

	assert.NilError(t, v.validateTimeout(ctx, workload(common.PytorchJobKind, pointer.Int(200000))))
	err := v.validateTimeout(ctx, workload(common.DeploymentKind, pointer.Int(50000)))
	assert.ErrorContains(t, err, "timeout 50000 exceeds the limit of 43200 seconds of Policy rt-12h")
}

func scaleQuotaWorkload(name, gpu string, scheduled bool) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			v1.WorkspaceIdLabel: "c1",
			v1.UserIdLabel:      "alice",
		}},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.DeploymentKind},
			Resources:        []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi", GPU: gpu, GPUName: common.AmdGpu}},
		},
	}
	if scheduled {
		v1.SetAnnotation(w, v1.WorkloadScheduledAnnotation, v1.TrueStr)
	}
	return w
}

func TestCreateRejectsARequestLargerThanTheCeiling(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	flavor := gpuFlavor("flavor1")
	flavor.Spec.Gpu.Quantity = resource.MustParse("32")
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 100, Cluster: "cluster1"}}
	rt := &v1.ResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "rt1",
			Labels:      map[string]string{v1.WorkloadVersionLabel: "v1"},
			Annotations: map[string]string{v1.WorkloadKindLabel: common.PytorchJobKind},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wt1",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.WorkloadVersionLabel: "v1",
				v1.WorkloadKindLabel:    common.PytorchJobKind,
				v1.WorkloadDefaultLabel: "true",
			},
		},
	}
	qos := policytest.Quota{Workspace: "ws1", MaxResources: &v1.ResourceCap{GPU: "8"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{ws, flavor, rt, cm}, qos)...).Build()
	v := &WorkloadValidator{Client: c}

	over := fullValidWorkload()
	v1.SetLabel(over, v1.UserIdLabel, "alice")
	over.Spec.Resources[0].GPU = "16"
	over.Spec.Resources[0].GPUName = common.AmdGpu
	if err := v.validateOnCreation(ctx, over); err == nil {
		t.Fatal("a create larger than the ceiling is rejected")
	}

	cron := fullValidWorkload()
	v1.SetLabel(cron, v1.UserIdLabel, "alice")
	cron.Spec.Resources[0].GPU = "4"
	cron.Spec.Resources[0].GPUName = common.AmdGpu
	cron.Spec.CronJobs = []v1.CronJob{{
		Action:   v1.CronStart,
		Schedule: time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
	}}
	assert.NilError(t, v.validateOnCreation(ctx, cron))
}

func TestDryRunUpdateDoesNotReserve(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	flavor := gpuFlavor("flavor1")
	flavor.Spec.Gpu.Quantity = resource.MustParse("32")
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 100, Cluster: "cluster1"}}
	rt := &v1.ResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "rt1",
			Labels:      map[string]string{v1.WorkloadVersionLabel: "v1"},
			Annotations: map[string]string{v1.WorkloadKindLabel: common.PytorchJobKind},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wt1",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.WorkloadVersionLabel: "v1",
				v1.WorkloadKindLabel:    common.PytorchJobKind,
				v1.WorkloadDefaultLabel: "true",
			},
		},
	}
	qos := policytest.Quota{Workspace: "ws1", MaxResources: &v1.ResourceCap{GPU: "10"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{ws, flavor, rt, cm}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	oldWorkload := fullValidWorkload()
	v1.SetLabel(oldWorkload, v1.UserIdLabel, "alice")
	v1.SetAnnotation(oldWorkload, v1.WorkloadScheduledAnnotation, v1.TrueStr)
	oldWorkload.Spec.Resources[0].GPU = "1"
	oldWorkload.Spec.Resources[0].GPUName = common.AmdGpu
	scaled := oldWorkload.DeepCopy()
	scaled.Spec.Resources[0].GPU = "8"

	assert.NilError(t, v.validateOnUpdate(ctx, scaled, oldWorkload, true))
	if len(v.scaleReserved) != 0 {
		t.Fatalf("a dry-run update must not reserve, got %d", len(v.scaleReserved))
	}
	assert.NilError(t, v.validateOnUpdate(ctx, scaled, oldWorkload, false))
	if len(v.scaleReserved) != 1 {
		t.Fatalf("a real update reserves the scale, got %d", len(v.scaleReserved))
	}
}

func TestScaleUpOverQuotaIsRejected(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "8"}}
	running := scaleQuotaWorkload("running", "6", true)
	self := scaleQuotaWorkload("self", "1", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{running, self}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()

	err := v.validateScaleQuota(ctx, scaleQuotaWorkload("self", "4", true), self, false)
	assert.Assert(t, err != nil)
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("self", "2", true), self, false))
	larger := self.DeepCopy()
	larger.Spec.Resources[0].GPU = "4"
	assert.NilError(t, v.validateScaleQuota(ctx, self, larger, false))

	open := fake.NewClientBuilder().WithScheme(scheme).WithObjects(self).Build()
	assert.NilError(t, (&WorkloadValidator{Client: open}).validateScaleQuota(ctx, scaleQuotaWorkload("self", "16", true), self, false))
}

func TestConcurrentScaleReservesOne(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "10"}}
	first := scaleQuotaWorkload("first", "1", true)
	second := scaleQuotaWorkload("second", "1", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{first, second}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()

	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, item := range []*v1.Workload{first, second} {
		wg.Add(1)
		go func(i int, item *v1.Workload) {
			defer wg.Done()
			<-start
			errs[i] = v.validateScaleQuota(ctx, scaleQuotaWorkload(item.Name, "8", true), item, false)
		}(i, item)
	}
	close(start)
	wg.Wait()

	passed := 0
	for _, err := range errs {
		if err == nil {
			passed++
		}
	}
	if passed != 1 {
		t.Fatalf("one scale must be allowed, got %d (%v)", passed, errs)
	}
}

func TestScaleCountsQueuedWorkAheadOfIt(t *testing.T) {
	scheme := newScheme(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "8"}}
	queued := scaleQuotaWorkload("queued", "6", false)
	queued.CreationTimestamp = metav1.NewTime(base)
	running := scaleQuotaWorkload("running", "1", true)
	running.CreationTimestamp = metav1.NewTime(base.Add(time.Minute))
	running.Spec.Priority = common.HighPriorityInt
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{queued, running}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("running", "4", true), running, false))

	running.Spec.Priority = queued.Spec.Priority
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{queued, running}, qos)...).Build()
	v = &WorkloadValidator{Client: c}
	err := v.validateScaleQuota(ctx, scaleQuotaWorkload("running", "4", true), running, false)
	assert.Assert(t, err != nil)

	later := scaleQuotaWorkload("later", "6", false)
	later.CreationTimestamp = metav1.NewTime(base.Add(time.Hour))
	older := scaleQuotaWorkload("older", "1", true)
	older.CreationTimestamp = metav1.NewTime(base)
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{later, older}, qos)...).Build()
	v = &WorkloadValidator{Client: c}
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("older", "4", true), older, false))

	high := scaleQuotaWorkload("z-high", "6", false)
	high.CreationTimestamp = metav1.NewTime(base)
	high.Spec.Priority = 10
	low := scaleQuotaWorkload("a-low", "1", true)
	low.CreationTimestamp = metav1.NewTime(base)
	low.Spec.Priority = 1
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{high, low}, qos)...).Build()
	v = &WorkloadValidator{Client: c}
	err = v.validateScaleQuota(ctx, scaleQuotaWorkload("a-low", "4", true), low, false)
	assert.Assert(t, err != nil)

	left := scaleQuotaWorkload("m-left", "6", false)
	left.CreationTimestamp = metav1.NewTime(base)
	left.Spec.Priority = 5
	right := scaleQuotaWorkload("m-right", "1", true)
	right.CreationTimestamp = metav1.NewTime(base)
	right.Spec.Priority = 5
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{left, right}, qos)...).Build()
	v = &WorkloadValidator{Client: c}
	err = v.validateScaleQuota(ctx, scaleQuotaWorkload("m-right", "4", true), right, false)
	assert.Assert(t, err != nil)
}

func TestRememberRunningResourcesKeepsTheOriginalSize(t *testing.T) {
	oldWorkload := scaleQuotaWorkload("running", "1", true)
	updated := scaleQuotaWorkload("running", "8", true)
	rememberRunningResources(oldWorkload, updated)
	if updated.Annotations[v1.QosRunningResourcesAnnotation] == "" {
		t.Fatal("a scale records the size that is still running")
	}
	again := scaleQuotaWorkload("running", "9", true)
	v1.SetAnnotation(again, v1.QosRunningResourcesAnnotation, updated.Annotations[v1.QosRunningResourcesAnnotation])
	grown := scaleQuotaWorkload("running", "10", true)
	rememberRunningResources(again, grown)
	if grown.Annotations[v1.QosRunningResourcesAnnotation] != again.Annotations[v1.QosRunningResourcesAnnotation] {
		t.Fatal("a second scale keeps the original running size")
	}
	same := scaleQuotaWorkload("running", "10", true)
	rememberRunningResources(grown, same)
	if same.Annotations[v1.QosRunningResourcesAnnotation] != "" {
		t.Fatal("an unchanged size does not record a running size")
	}
}

func TestQueuedResizeAboveCeilingIsRejected(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "8"}}
	queued := scaleQuotaWorkload("queued", "1", false)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{queued}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()

	scale, create := policytest.Rejections("c1", commonpolicy.RejectScale), policytest.Rejections("c1", commonpolicy.RejectCreate)
	err := v.validateScaleQuota(ctx, scaleQuotaWorkload("queued", "16", false), queued, false)
	assert.Assert(t, err != nil)
	assert.Equal(t, policytest.Rejections("c1", commonpolicy.RejectScale), scale+1)
	assert.Equal(t, policytest.Rejections("c1", commonpolicy.RejectCreate), create)
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("queued", "8", false), queued, false))
}

func TestUnscheduledScaleSkipsQuota(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "8"}}
	running := scaleQuotaWorkload("running", "4", true)
	queued := scaleQuotaWorkload("queued", "4", false)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{running, queued}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	grown := scaleQuotaWorkload("queued", "8", false)
	assert.NilError(t, v.validateScaleQuota(context.Background(), grown, queued, false))
}

func TestDryRunScaleDoesNotReserve(t *testing.T) {
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", MaxResources: &v1.ResourceCap{GPU: "10"}}
	first := scaleQuotaWorkload("first", "1", true)
	second := scaleQuotaWorkload("second", "1", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{first, second}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("first", "8", true), first, true))
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("second", "8", true), second, false))
	if len(v.scaleReserved) != 1 {
		t.Fatalf("only the real scale is reserved, got %d", len(v.scaleReserved))
	}
}

func TestScaleReservationDropsWhenLandedOrExpired(t *testing.T) {
	scheme := newScheme(t)
	landed := scaleQuotaWorkload("landed", "2", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(landed).Build()
	v := &WorkloadValidator{Client: c}
	v.scaleReserved = map[string]scaleReservation{
		scaleReservationKey("alice", "c1", "landed"): {at: time.Now(), resources: landed.Spec.Resources},
		scaleReservationKey("alice", "c1", "gone"):   {at: time.Now().Add(-time.Hour), resources: landed.Spec.Resources},
		scaleReservationKey("bob", "c2", "other"):    {at: time.Now().Add(-time.Hour), resources: landed.Spec.Resources},
	}
	used, err := v.scaleUsage(context.Background(), []string{"alice"}, "c1", "someone", nil)
	assert.NilError(t, err)
	cpu := used[corev1.ResourceCPU]
	assert.Equal(t, cpu.String(), "1")
	if _, ok := v.scaleReserved[scaleReservationKey("alice", "c1", "landed")]; ok {
		t.Fatal("a reservation matching the cache must be dropped")
	}
	if _, ok := v.scaleReserved[scaleReservationKey("alice", "c1", "gone")]; ok {
		t.Fatal("an expired reservation must be dropped")
	}
	if _, ok := v.scaleReserved[scaleReservationKey("bob", "c2", "other")]; !ok {
		t.Fatal("another user's reservation stays")
	}
	empty, err := v.scaleUsage(context.Background(), []string{""}, "c1", "someone", nil)
	assert.NilError(t, err)
	assert.Equal(t, len(empty), 0)
}

// TestWorkloadMutateMeta verifies labels and finalizer on workload.
func TestWorkloadMutateMeta(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "W1"}, Spec: v1.WorkloadSpec{
		Workspace:        "ws1",
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"},
	}}
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}
	m.mutateMeta(context.Background(), w, ws)
	assert.Equal(t, v1.GetWorkspaceId(w), "ws1")
	assert.Equal(t, v1.GetClusterId(w), "cluster1")
}

// TestWorkloadMutateOwnerReference verifies default owner reference assignment.
func TestWorkloadMutateOwnerReference(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
	}}
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1", UID: "uid-1"}}
	m.mutateOwnerReference(context.Background(), w, ws)
	assert.Assert(t, len(w.OwnerReferences) > 0)
}

// TestWorkloadMutateOnCreation verifies the full create mutation path.
func TestWorkloadMutateOnCreation(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	m := &WorkloadMutator{Client: k8sClient}
	assert.NilError(t, m.mutateOnCreation(context.Background(), validWorkload()))
}

// TestWorkloadMutateOnUpdate verifies the update mutation path.
func TestWorkloadMutateOnUpdate(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &WorkloadMutator{Client: k8sClient}
	assert.NilError(t, m.mutateOnUpdate(context.Background(), validWorkload(), validWorkload()))
}

// TestWorkloadMutatorHandle verifies the workload mutator admission handler.
func TestWorkloadMutatorHandle(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &WorkloadMutator{Client: k8sClient, decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, validWorkload(), nil))
	assert.Assert(t, resp.Allowed)

	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Delete, validWorkload(), nil))
	assert.Assert(t, resp.Allowed)
}

// TestWorkloadValidateResource verifies workload resource validation.
func TestWorkloadValidateResource(t *testing.T) {
	assert.NilError(t, validateResource(nil, "ws1"))
	assert.NilError(t, validateResource(&v1.WorkloadResource{}, corev1.NamespaceDefault))
	r := wlResource()
	assert.NilError(t, validateResource(&r, "ws1"))
	assert.Assert(t, validateResource(&v1.WorkloadResource{}, "ws1") != nil)
}

// TestWorkloadValidateService verifies service validation.
func TestWorkloadValidateService(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.NilError(t, v.validateService(context.Background(), &v1.Workload{}))

	ok := &v1.Workload{Spec: v1.WorkloadSpec{Service: &v1.Service{
		Port: 80, TargetPort: 8080, Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP,
	}}}
	assert.NilError(t, v.validateService(context.Background(), ok))
}

// TestWorkloadValidateSecretsAsEnv allows asEnv only on general secrets.
func TestWorkloadValidateSecretsAsEnv(t *testing.T) {
	scheme := newScheme(t)
	secret := func(name string, typ v1.SecretType) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{v1.SecretTypeLabel: string(typ)}}}
	}
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(secret("wandb", v1.SecretGeneral), secret("pull", v1.SecretImage)).Build()}
	with := func(entries ...v1.SecretEntity) *v1.Workload {
		return &v1.Workload{Spec: v1.WorkloadSpec{Secrets: entries}}
	}
	ctx := context.Background()
	assert.NilError(t, v.validateSecretsAsEnv(ctx, with(v1.SecretEntity{Id: "wandb", Type: v1.SecretGeneral, AsEnv: true})))
	assert.NilError(t, v.validateSecretsAsEnv(ctx, with(v1.SecretEntity{Id: "pull", Type: v1.SecretImage})))
	assert.Assert(t, v.validateSecretsAsEnv(ctx, with(v1.SecretEntity{Id: "pull", Type: v1.SecretImage, AsEnv: true})) != nil)
	assert.Assert(t, v.validateSecretsAsEnv(ctx, with(v1.SecretEntity{Id: "pull", Type: v1.SecretGeneral, AsEnv: true})) != nil,
		"the Secret's own label decides its type")
	assert.Assert(t, v.validateSecretsAsEnv(ctx, with(v1.SecretEntity{Id: "missing", Type: v1.SecretGeneral, AsEnv: true})) != nil)
}

// TestWorkloadValidateServiceNameDuplicate rejects a Service name already used
// by another service-bearing workload in the same workspace.
func TestWorkloadValidateServiceNameDuplicate(t *testing.T) {
	scheme := newScheme(t)
	existing := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wl-a",
			Labels: map[string]string{
				v1.WorkspaceIdLabel: "ws1",
				v1.ServiceNameLabel: "shared-svc",
			},
		},
		Spec: v1.WorkloadSpec{
			Workspace: "ws1",
			Service: &v1.Service{
				Name: "shared-svc", Port: 80, TargetPort: 8080,
				Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP,
			},
		},
	}
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()}

	dup := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl-b", Labels: map[string]string{v1.WorkspaceIdLabel: "ws1"}},
		Spec: v1.WorkloadSpec{
			Workspace: "ws1",
			Service: &v1.Service{
				Name: "shared-svc", Port: 80, TargetPort: 8080,
				Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP,
			},
		},
	}
	err := v.validateService(context.Background(), dup)
	assert.Assert(t, err != nil)
	assert.ErrorContains(t, err, "already used")

	otherWs := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl-c", Labels: map[string]string{v1.WorkspaceIdLabel: "ws2"}},
		Spec: v1.WorkloadSpec{
			Workspace: "ws2",
			Service: &v1.Service{
				Name: "shared-svc", Port: 80, TargetPort: 8080,
				Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP,
			},
		},
	}
	assert.NilError(t, v.validateService(context.Background(), otherWs))
}

// TestWorkloadValidateHealthCheck verifies health check validation.
func TestWorkloadValidateHealthCheck(t *testing.T) {
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateHealthCheck(&v1.Workload{}))

	bad := &v1.Workload{Spec: v1.WorkloadSpec{Liveness: &v1.HealthCheck{}}}
	assert.Assert(t, v.validateHealthCheck(bad) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{Readiness: &v1.HealthCheck{Path: "/h", Port: 80}}}
	assert.NilError(t, v.validateHealthCheck(ok))
}

// TestWorkloadValidateRequiredParams verifies required parameter validation.
func TestWorkloadValidateRequiredParams(t *testing.T) {
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateRequiredParams(validWorkload()))
	assert.Assert(t, v.validateRequiredParams(&v1.Workload{}) != nil)
}

// TestWorkloadValidateAuthoring verifies authoring validation.
func TestWorkloadValidateAuthoring(t *testing.T) {
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateAuthoring(&v1.Workload{}))
}

// TestWorkloadValidateSandbox verifies sandbox validation.
func TestWorkloadValidateSandbox(t *testing.T) {
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateSandbox(context.Background(), validWorkload(), nil))
}

// replicaEnv returns env with valid replica count settings.
func replicaEnv() map[string]string {
	return map[string]string{
		common.ReplicaCount:    "2",
		common.MaxReplicaCount: "4",
		common.MinReplicaCount: "1",
	}
}

// TestWorkloadValidateCICDScalingRunnerSet verifies cicd validation.
func TestWorkloadValidateCICDScalingRunnerSet(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateCICDScalingRunnerSet(context.Background(), &v1.Workload{}, nil) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{
		Workspace: "ws1",
		Env: map[string]string{
			ResourcesEnv:           `{"replica":1,"cpu":"1","memory":"2Gi","ephemeralStorage":"3Gi"}`,
			EntrypointEnv:          "cmd",
			ImageEnv:               "img",
			common.GithubConfigUrl: "http://x",
		},
	}}
	assert.NilError(t, v.validateCICDScalingRunnerSet(context.Background(), ok, nil))
}

// TestWorkloadValidateTorchFT verifies torchFT validation.
func TestWorkloadValidateTorchFT(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateTorchFT(&v1.Workload{}, nil) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{
		Resources: []v1.WorkloadResource{wlResource(), {Replica: 4, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}},
		Images:    []string{"a", "b"},
		Env:       replicaEnv(),
	}}
	assert.NilError(t, v.validateTorchFT(ok, nil))
}

// TestWorkloadValidateRayJob verifies rayJob validation.
func TestWorkloadValidateRayJob(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateRayJob(&v1.Workload{}, nil) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{
		Resources: []v1.WorkloadResource{wlResource(), wlResource()},
		Images:    []string{"a", "b"},
		Env:       map[string]string{common.RayJobEntrypoint: "python main.py"},
	}}
	assert.NilError(t, v.validateRayJob(ok, nil))
}

// TestWorkloadValidateMonarchJob verifies monarch validation.
func TestWorkloadValidateMonarchJob(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateMonarchJob(&v1.Workload{}, nil) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{
		Resources:   []v1.WorkloadResource{wlResource(), {Replica: 4, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}},
		EntryPoints: []string{"cmd"},
		Env:         replicaEnv(),
	}}
	assert.NilError(t, v.validateMonarchJob(ok, nil))
}

// TestWorkloadValidateReplicaCount verifies replica count validation.
func TestWorkloadValidateReplicaCount(t *testing.T) {
	v := &WorkloadValidator{}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{wlResource(), wlResource()}}}
	assert.Assert(t, v.validateReplicaCount(w, nil) != nil)

	ok := &v1.Workload{Spec: v1.WorkloadSpec{
		Resources: []v1.WorkloadResource{wlResource(), {Replica: 4}},
		Env:       replicaEnv(),
	}}
	assert.NilError(t, v.validateReplicaCount(ok, nil))
}

// TestWorkloadValidateDynamoDeployment verifies dynamo validation.
func TestWorkloadValidateDynamoDeployment(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateDynamoDeployment(&v1.Workload{}) != nil)

	w := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.DynamoDeploymentKind},
		Resources:        []v1.WorkloadResource{wlResource()},
	}}
	v1.SetAnnotation(w, v1.DynamoBackendFrameworkAnnotation, "sglang")
	v1.SetAnnotation(w, v1.DynamoKVTransferBackendAnnotation, common.DynamoKVBackendNixl)
	v1.SetAnnotation(w, v1.DynamoServiceRolesAnnotation, common.DynamoRoleFrontend)
	assert.NilError(t, v.validateDynamoDeployment(w))
}

// TestWorkloadValidateInferaDeployment verifies infera validation.
func TestWorkloadMutateAndValidateAtom(t *testing.T) {
	m := &WorkloadMutator{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "atom1"}, Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.AtomKind},
		IsSupervised:     true,
		MaxRetry:         3,
	}}
	m.mutateAtom(w)
	assert.Equal(t, w.Spec.IsSupervised, false)
	assert.Equal(t, w.Spec.MaxRetry, 0)
	assert.Assert(t, w.Spec.Service != nil)
	assert.Equal(t, w.Spec.Service.TargetPort, common.AtomRouterPort)
	assert.Equal(t, w.Spec.Service.ServiceType, corev1.ServiceTypeClusterIP)

	v := &WorkloadValidator{}
	assert.Assert(t, v.validateAtom(w) != nil)
	res := wlResource()
	res.Replica = 2
	w.Spec.Resources = []v1.WorkloadResource{res, res, res}
	w.Spec.Images = []string{"router", "prefill", "decode"}
	w.Spec.EntryPoints = []string{"r", "p", "d"}
	assert.NilError(t, v.validateAtom(w))
	w.Spec.Service.TargetPort = 9000
	w.Spec.EntryPoints[0] = "python --port 8000"
	assert.Assert(t, v.validateAtom(w) != nil)

	w.Spec.Service.TargetPort = 8000
	w.Spec.EntryPoints = []string{"python --port 8000", "python --port 8000", "d"}
	assert.NilError(t, v.validateAtom(w))

	w.Spec.Service.TargetPort = 18000
	w.Spec.EntryPoints = []string{
		"python --port 18000",
		"python --port 18010 --disaggregation-bootstrap-port 18998",
		"python --port 18020 --disaggregation-bootstrap-port 19098",
	}
	assert.NilError(t, v.validateAtom(w))
	w.Spec.EntryPoints[2] = "python --port 18010 --disaggregation-bootstrap-port 19098"
	assert.NilError(t, v.validateAtom(w))
	w.Spec.EntryPoints[1] = "python --port 18010 --disaggregation-bootstrap-port 18010"
	assert.Assert(t, v.validateAtom(w) != nil)

	w.Spec.EntryPoints[1] = "python --port 18010 --disaggregation-bootstrap-port 18998"
	w.Spec.Resources[1].Replica = 1
	w.Spec.Resources[2].Replica = 1
	w.Spec.Resources[1].RdmaResource = "1k"
	w.Spec.Resources[2].RdmaResource = "1k"
	assert.Assert(t, v.validateAtom(w) != nil)
}

// atomWorkloadNamed builds an Atom workload whose only variable is the object name.
func atomWorkloadNamed(name string) *v1.Workload {
	res := wlResource()
	return &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.AtomKind},
			Resources:        []v1.WorkloadResource{res, res, res},
			Images:           []string{"router", "prefill", "decode"},
			EntryPoints:      []string{"r", "p", "d"},
		},
	}
}

// TestValidateAtomNameLength verifies the prefill Deployment name keeps the pod-suffix margin.
func TestValidateAtomNameLength(t *testing.T) {
	v := &WorkloadValidator{}
	roleSuffix := "-" + common.AtomRolePrefill
	podSuffix := commonutils.MaxGeneratedNameLength - commonutils.MaxDeploymentNameLen
	maxRoleName := commonutils.MaxNameLength - podSuffix
	okName := strings.Repeat("a", maxRoleName-len(roleSuffix))
	assert.NilError(t, v.validateAtom(atomWorkloadNamed(okName)))
	assert.Assert(t, v.validateAtom(atomWorkloadNamed(okName+"b")) != nil)
}

// TestValidateSGLangRouter accepts any non-empty entryPoints in the three-role shape.
func TestValidateSGLangRouter(t *testing.T) {
	v := &WorkloadValidator{}
	w := atomWorkloadNamed("sglang1")
	w.Spec.Kind = common.SGLangRouterKind
	assert.NilError(t, v.validateSGLangRouter(w))

	w.Spec.EntryPoints = w.Spec.EntryPoints[:2]
	err := v.validateSGLangRouter(w)
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), common.SGLangRouterKind))
	assert.Assert(t, !strings.Contains(err.Error(), "atom"))

	w = atomWorkloadNamed("sglang-ports")
	w.Spec.Kind = common.SGLangRouterKind
	w.Spec.Service = &v1.Service{TargetPort: 9000}
	w.Spec.EntryPoints[0] = "python --port 8000"
	err = v.validateSGLangRouter(w)
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), common.SGLangRouterKind))
	assert.Assert(t, !strings.Contains(err.Error(), "atom"))
}

func TestWorkloadValidateInferaDeployment(t *testing.T) {
	v := &WorkloadValidator{}
	assert.Assert(t, v.validateInferaDeployment(&v1.Workload{}) != nil)

	w := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.InferaDeploymentKind},
		Resources:        []v1.WorkloadResource{wlResource()},
	}}
	v1.SetAnnotation(w, v1.InferaBackendFrameworkAnnotation, "sglang")
	v1.SetAnnotation(w, v1.InferaKVTransferBackendAnnotation, common.DynamoKVBackendNixl)
	v1.SetAnnotation(w, v1.InferaServiceRolesAnnotation, common.DynamoRoleFrontend)
	assert.NilError(t, v.validateInferaDeployment(w))
}

// TestWorkloadValidateWorkspace verifies workspace existence validation.
func TestWorkloadValidateWorkspace(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 10}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &WorkloadValidator{Client: k8sClient}
	assert.NilError(t, v.validateWorkspace(context.Background(), validWorkload()))

	missing := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.Assert(t, missing.validateWorkspace(context.Background(), validWorkload()) != nil)
}

// TestWorkloadValidateResourceEnough verifies node flavor resource validation.
func TestWorkloadValidateResourceEnough(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	// no flavor id -> nil flavor and nil error returned, total replica > 0
	assert.NilError(t, v.validateResourceEnough(context.Background(), validWorkload()))
}

// TestWorkloadValidateTemplate verifies template existence validation error path.
func TestWorkloadValidateTemplate(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.Assert(t, v.validateTemplate(context.Background(), validWorkload()) != nil)
}

// TestWorkloadValidateImmutableFields verifies immutable field checks.
func TestWorkloadValidateImmutableFields(t *testing.T) {
	v := &WorkloadValidator{}
	oldW := validWorkload()
	assert.NilError(t, v.validateImmutableFields(validWorkload(), oldW))

	changed := validWorkload()
	changed.Spec.Workspace = "other"
	assert.Assert(t, v.validateImmutableFields(changed, oldW) != nil)

	// idle-roles is applied at create only.
	idleOld := validWorkload()
	v1.SetAnnotation(idleOld, v1.InferaIdleRolesAnnotation, "decode")
	idleSame := validWorkload()
	v1.SetAnnotation(idleSame, v1.InferaIdleRolesAnnotation, "decode")
	assert.NilError(t, v.validateImmutableFields(idleSame, idleOld))
	idleChanged := validWorkload()
	v1.SetAnnotation(idleChanged, v1.InferaIdleRolesAnnotation, "prefill,decode")
	assert.Assert(t, v.validateImmutableFields(idleChanged, idleOld) != nil)
	assert.Assert(t, v.validateImmutableFields(validWorkload(), idleOld) != nil,
		"removing idle-roles is a change too")

	accountOld := validWorkload()
	v1.SetAnnotation(accountOld, v1.UserAccountAnnotation, "jdoe")
	accountSame := validWorkload()
	v1.SetAnnotation(accountSame, v1.UserAccountAnnotation, "jdoe")
	assert.NilError(t, v.validateImmutableFields(accountSame, accountOld))
	accountChanged := validWorkload()
	v1.SetAnnotation(accountChanged, v1.UserAccountAnnotation, "other")
	assert.Assert(t, v.validateImmutableFields(accountChanged, accountOld) != nil)

	marked := validWorkload()
	v1.SetAnnotation(marked, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	assert.NilError(t, v.validateImmutableFields(marked.DeepCopy(), marked))
	assert.ErrorContains(t, v.validateImmutableFields(marked, validWorkload()), v1.WorkloadNodeVolumesOffAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(validWorkload(), marked), v1.WorkloadNodeVolumesOffAnnotation)
	readOnly := validWorkload()
	v1.SetAnnotation(readOnly, v1.WorkloadHostPathReadOnlyAnnotation, `["/a"]`)
	assert.ErrorContains(t, v.validateImmutableFields(readOnly, validWorkload()), v1.WorkloadHostPathReadOnlyAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(validWorkload(), readOnly), v1.WorkloadHostPathReadOnlyAnnotation)
	v1.SetAnnotation(readOnly, v1.WorkloadHostPathReadOnlyAnnotation, "")
	assert.ErrorContains(t, v.validateImmutableFields(readOnly, validWorkload()), v1.WorkloadHostPathReadOnlyAnnotation)
	// The mark of a directory key only opens the workload to such keys, so it can be taken off.
	key := validWorkload()
	v1.SetAnnotation(key, v1.WorkloadDirectoryKeyAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateImmutableFields(key, validWorkload()), v1.WorkloadDirectoryKeyAnnotation)
	assert.NilError(t, v.validateImmutableFields(validWorkload(), key))
}

// TestWorkloadMutateNodeVolumes verifies that the workloads of an isolated user get no node paths of the template, that
// those of other users do, and that a workload is refused while its user cannot be read.
func TestWorkloadMutateNodeVolumes(t *testing.T) {
	userWith := func(name string, role v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: []v1.UserRole{role}}}
	}
	readable := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(userWith("isolated", v1.IsolatedUserRole), userWith("member", v1.DefaultRole)).Build()
	for user, want := range map[string]bool{"isolated": true, "member": false, "unknown": false, "": false} {
		w := validWorkload()
		v1.SetLabel(w, v1.UserIdLabel, user)
		assert.NilError(t, (&WorkloadMutator{Client: readable}).mutateOnCreation(context.Background(), w))
		assert.Equal(t, v1.IsNodeVolumesOff(w), want, "user %q", user)
	}
	unreadable := interceptor.NewClient(readable, interceptor.Funcs{
		Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1.User); ok {
				return errors.New("not reachable")
			}
			return cli.Get(ctx, key, obj, opts...)
		}})
	w := validWorkload()
	v1.SetLabel(w, v1.UserIdLabel, "member")
	assert.ErrorContains(t, (&WorkloadMutator{Client: unreadable}).mutateOnCreation(context.Background(), w), "not reachable")
}

// TestWorkloadOfAnIsolatedUserIsRefused verifies that an isolated user gets no workload that reaches the containers of
// others, whoever creates it: of a kind whose Pods read the Pods of the workspace, or with privileged containers.
func TestWorkloadOfAnIsolatedUserIsRefused(t *testing.T) {
	kind := func(k string) func(*v1.Workload) {
		return func(w *v1.Workload) { w.Spec.GroupVersionKind.Kind = k }
	}
	dockerIn := func(workspace string) func(*v1.Workload) {
		return func(w *v1.Workload) {
			w.Spec.Workspace = workspace
			v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
		}
	}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "external"}}
	v1.SetLabel(external, v1.WorkspaceExternalLabel, v1.TrueStr)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "own"}}, external).Build()}
	for name, tt := range map[string]struct {
		change  func(*v1.Workload)
		refused bool
	}{
		"plain":            {func(*v1.Workload) {}, false},
		"MonarchJob":       {kind(common.MonarchJob), true},
		"InferaDeployment": {kind(common.InferaDeploymentKind), true},
		"DynamoDeployment": {kind(common.DynamoDeploymentKind), true},
		"privileged kind":  {kind(common.UnifiedJobKind), true},
		"privileged":       {func(w *v1.Workload) { v1.SetAnnotation(w, v1.WorkloadPrivilegedAnnotation, v1.TrueStr) }, true},
		"Docker in Pod":    {dockerIn("own"), true},
		"Docker of a node": {dockerIn("external"), false},
	} {
		for _, isolated := range []bool{true, false} {
			w := fullValidWorkload()
			tt.change(w)
			if isolated {
				v1.SetAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
			}
			err := v.validateIsolation(context.Background(), w)
			assert.Equal(t, err != nil, isolated && tt.refused, "%s, isolated %v: %v", name, isolated, err)
		}
	}
	w := fullValidWorkload()
	kind(common.MonarchJob)(w)
	v1.SetAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateOnCreation(context.Background(), w), "isolated user")
}

// TestWorkloadValidateScope verifies scope validation.
func TestWorkloadValidateScope(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &WorkloadValidator{Client: k8sClient}
	assert.NilError(t, v.validateScope(context.Background(), validWorkload()))
}

// TestWorkloadValidateSpecChanged verifies dispatched spec change validation.
func TestWorkloadValidateSpecChanged(t *testing.T) {
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateSpecChanged(validWorkload(), validWorkload()))
}

// TestWorkloadValidateOwnerWorkload verifies owner workload validation.
func TestWorkloadValidateOwnerWorkload(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.NilError(t, v.validateOwnerWorkload(context.Background(), validWorkload()))

	selfRef := validWorkload()
	v1.SetLabel(selfRef, v1.OwnerLabel, selfRef.Name)
	assert.Assert(t, v.validateOwnerWorkload(context.Background(), selfRef) != nil)
}

// TestGetWorkload verifies workload retrieval helper.
func TestGetWorkload(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(validWorkload()).Build()
	got, err := getWorkload(ctx, k8sClient, "w1")
	assert.NilError(t, err)
	assert.Assert(t, got != nil)
}

// TestWorkloadValidatorHandle verifies the workload validator admission handler.
func TestWorkloadValidatorHandle(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	v := &WorkloadValidator{Client: k8sClient, decoder: newDecoder(t)}
	// missing template -> validation fails, but handler returns a response
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, validWorkload(), nil))
	assert.Assert(t, !resp.Allowed)
}

// fullWorkloadEnvClient builds a client with all objects required for full workload validation.
func fullWorkloadEnvClient(t *testing.T) client.Client {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 100}}
	flavor := gpuFlavor("flavor1")
	flavor.Spec.Gpu = nil
	rt := &v1.ResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "rt1",
			Labels:      map[string]string{v1.WorkloadVersionLabel: "v1"},
			Annotations: map[string]string{v1.WorkloadKindLabel: common.PytorchJobKind},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wt1",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.WorkloadVersionLabel: "v1",
				v1.WorkloadKindLabel:    common.PytorchJobKind,
				v1.WorkloadDefaultLabel: "true",
			},
		},
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, flavor, rt, cm).Build()
}

// fullValidWorkload builds a workload that passes full create validation.
func fullValidWorkload() *v1.Workload {
	w := validWorkload()
	v1.SetLabel(w, v1.NodeFlavorIdLabel, "flavor1")
	return w
}

// TestWorkloadValidateFullChain verifies the full create/update validation chain succeeds.
func TestWorkloadValidateFullChain(t *testing.T) {
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c}
	assert.NilError(t, v.validateOnCreation(context.Background(), fullValidWorkload()))
	assert.NilError(t, v.validateOnUpdate(context.Background(), fullValidWorkload(), fullValidWorkload(), false))
}

// TestWorkloadValidateCreationDuplicateServiceName verifies creation is denied
// when another workload in the workspace already owns the service name.
func TestWorkloadValidateCreationDuplicateServiceName(t *testing.T) {
	owner := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wl-owner",
			Labels: map[string]string{
				v1.WorkspaceIdLabel: "ws1",
				v1.ServiceNameLabel: "shared-svc",
			},
		},
		Spec: v1.WorkloadSpec{
			Workspace: "ws1",
			Service:   &v1.Service{Name: "shared-svc"},
		},
	}
	c := fullWorkloadEnvClient(t)
	assert.NilError(t, c.Create(context.Background(), owner))

	w := fullValidWorkload()
	w.Name = "wl-new"
	w.Spec.Service = &v1.Service{
		Name: "shared-svc", Port: 80, TargetPort: 8080,
		Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP,
	}

	v := &WorkloadValidator{Client: c, decoder: newDecoder(t)}
	err := v.validateOnCreation(context.Background(), w)
	assert.Assert(t, err != nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))

	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, w, nil))
	assert.Assert(t, !resp.Allowed)
	assert.Equal(t, resp.Result.Code, int32(http.StatusConflict))

	// A free name in the same workspace still passes.
	w.Spec.Service.Name = "other-svc"
	assert.NilError(t, v.validateOnCreation(context.Background(), w))
}

func githubRunnerForLabelTest(name, runnerLabels string) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.WorkloadSpec{
			Workspace:        "ws1",
			GroupVersionKind: v1.GroupVersionKind{Kind: common.CICDGithubRunnerKind, Version: "v1"},
			Env:              map[string]string{common.GithubConfigUrl: "https://github.com/org/repo", common.RunnerLabels: runnerLabels},
			Secrets:          []v1.SecretEntity{{Id: "runner-secret", Type: v1.SecretGeneral}},
			Resources:        []v1.WorkloadResource{wlResource()},
		},
	}
	v1.SetLabel(w, v1.WorkloadKindLabel, common.CICDGithubRunnerKind)
	v1.SetLabel(w, v1.DisplayNameLabel, name)
	v1.SetAnnotation(w, v1.GithubSecretIdAnnotation, "runner-secret")
	v1.SetAnnotation(w, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	return w
}

func TestGithubRunnerPoolLabelsRejectsDuplicates(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "autopilot-hosted")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}

	dup := githubRunnerForLabelTest("runner-b", "autopilot-hosted")
	err := v.validateGithubRunner(context.Background(), dup, nil)
	assert.Assert(t, err != nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))

	unique := githubRunnerForLabelTest("runner-d", "other-pool")
	assert.NilError(t, v.validateGithubRunner(context.Background(), unique, nil))

	// Updating the same workload keeps its labels.
	assert.NilError(t, v.validateGithubRunner(context.Background(), existing, nil))
}

func TestGithubRunnerPoolLabelsAllowSharedCapabilityLabels(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "linux,pool-a")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}

	otherPool := githubRunnerForLabelTest("runner-b", "linux,pool-b")
	assert.NilError(t, v.validateGithubRunner(context.Background(), otherPool, nil))
}

func TestGithubRunnerPoolLabelsRejectsSamePoolIdentity(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "linux,My-Pool")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}

	duplicate := githubRunnerForLabelTest("runner-b", "x64,my-pool")
	err := v.validateGithubRunner(context.Background(), duplicate, nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
}

func TestGithubRunnerPoolLabelsIgnoresTrailingCapabilityLabels(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "my-pool,linux")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}

	otherPool := githubRunnerForLabelTest("runner-b", "linux,other-pool")
	assert.NilError(t, v.validateGithubRunner(context.Background(), otherPool, nil))

	duplicate := githubRunnerForLabelTest("runner-c", "linux,x64,my-pool")
	err := v.validateGithubRunner(context.Background(), duplicate, nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
}

func TestGithubRunnerPoolLabelsRejectsCapabilityOnly(t *testing.T) {
	scheme := newScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	v := &WorkloadValidator{Client: c}

	err := v.validateGithubRunner(context.Background(), githubRunnerForLabelTest("runner-a", "linux,x64"), nil)
	assert.ErrorContains(t, err, "non-capability identity")

	onlyLinux := githubRunnerForLabelTest("runner-b", "")
	v1.SetLabel(onlyLinux, v1.DisplayNameLabel, "linux")
	err = v.validateGithubRunner(context.Background(), onlyLinux, nil)
	assert.ErrorContains(t, err, "non-capability identity")
}

func cicdScaleSetForLabelTest(name, displayName string) *v1.Workload {
	w := githubRunnerForLabelTest(name, "")
	w.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind
	v1.SetLabel(w, v1.WorkloadKindLabel, common.CICDScaleRunnerSetKind)
	v1.SetLabel(w, v1.DisplayNameLabel, displayName)
	return w
}

func TestGithubRunnerPoolLabelsRejectsScaleSetName(t *testing.T) {
	scheme := newScheme(t)
	scaleSet := cicdScaleSetForLabelTest("ars-generated-id", "shared-label")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scaleSet).Build()
	v := &WorkloadValidator{Client: c}

	runner := githubRunnerForLabelTest("runner-b", "shared-label")
	err := v.validateGithubRunner(context.Background(), runner, nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
}

func TestScaleSetDisplayNameRejectsGithubRunnerLabel(t *testing.T) {
	scheme := newScheme(t)
	runner := githubRunnerForLabelTest("runner-a", "shared-label")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(runner).Build()
	v := &WorkloadValidator{Client: c}

	scaleSet := cicdScaleSetForLabelTest("ars-generated-id", "shared-label")
	err := v.validateCICDRunnerLabelsUnique(context.Background(), scaleSet)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
}

func TestValidateGithubRunnerRejectsCustomEntryPoint(t *testing.T) {
	w := githubRunnerForLabelTest("runner", "runner-label")
	w.Spec.EntryPoints = []string{"custom"}
	v := &WorkloadValidator{}
	err := v.validateGithubRunner(context.Background(), w, nil)
	assert.ErrorContains(t, err, "entrypoint is managed")
}

// TestValidateGithubRunnerLegacyEntryPoint allows only an unchanged single runner script.
func TestValidateGithubRunnerLegacyEntryPoint(t *testing.T) {
	ctx := context.Background()
	v := &WorkloadValidator{}
	old := githubRunnerForLabelTest("runner", "runner-label")
	old.Spec.EntryPoints = []string{"legacy-start.sh\n"}
	next := old.DeepCopy()
	next.Spec.EntryPoints = []string{" legacy-start.sh"}
	assert.NilError(t, v.validateGithubRunner(ctx, next, old))

	next.Spec.Secrets = nil
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), "not attached")
	next = old.DeepCopy()
	next.Spec.EntryPoints = []string{"custom"}
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), "entrypoint is managed")
	next = old.DeepCopy()
	old.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), "entrypoint is managed")
	old = next.DeepCopy()
	old.Spec.EntryPoints = append(old.Spec.EntryPoints, "extra")
	assert.ErrorContains(t, v.validateGithubRunner(ctx, old.DeepCopy(), old), "entrypoint is managed")
}

// TestValidateGithubRunnerConfigURL locks the registration scope only after external dispatch.
func TestValidateGithubRunnerConfigURL(t *testing.T) {
	ctx := context.Background()
	v := &WorkloadValidator{}
	old := githubRunnerForLabelTest("runner", "runner-label")
	old.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	next := old.DeepCopy()
	next.Spec.Env[common.GithubConfigUrl] = "https://github.com/other/repo"
	assert.NilError(t, v.validateGithubRunner(ctx, next, old))

	v1.SetAnnotation(old, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	assert.NilError(t, v.validateGithubRunner(ctx, old.DeepCopy(), old))
	v1.SetAnnotation(next, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), common.GithubConfigUrl)
	v1.RemoveAnnotation(next, v1.WorkloadDispatchedAnnotation)
	next.Status.ExternalExecution = nil
	old.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "claim-1"}
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), common.GithubConfigUrl)

	// Regular runners keep their registration too, and between two dispatches as well.
	old.Status.ExternalExecution = nil
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), common.GithubConfigUrl)
	v1.RemoveAnnotation(old, v1.WorkloadDispatchedAnnotation)
	v1.SetLabel(old, v1.WorkloadDispatchCntLabel, "1")
	assert.ErrorContains(t, v.validateGithubRunner(ctx, next, old), common.GithubConfigUrl)
}

// TestValidateGithubRunnerAcceptsAnyImageTag covers floating tags and the empty
// image that makes the dispatcher keep the chart default.
func TestValidateGithubRunnerAcceptsAnyImageTag(t *testing.T) {
	v := &WorkloadValidator{}
	for _, image := range []string{"ghcr.io/actions/actions-runner:latest", "ghcr.io/actions/actions-runner", ""} {
		w := githubRunnerForLabelTest("runner", "runner-label")
		w.Spec.Images = []string{image}
		assert.NilError(t, v.validateGithubRunner(context.Background(), w, nil))
	}
}

// TestValidateGithubRunnerAcceptsMutatedEntryPoint verifies canonical whitespace handling.
func TestValidateGithubRunnerAcceptsMutatedEntryPoint(t *testing.T) {
	w := githubRunnerForLabelTest("runner", "runner-label")
	m := &WorkloadMutator{}
	m.mutateGithubRunner(w)
	m.mutateEntryPoints(w)
	v := &WorkloadValidator{}
	assert.NilError(t, v.validateGithubRunner(context.Background(), w, nil))
}

// TestGithubRunnerPoolLabelsUsesAPIReaderAndConfigURLScope verifies fresh scoped lookup.
func TestGithubRunnerPoolLabelsUsesAPIReaderAndConfigURLScope(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "shared-label")
	cachedClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	apiReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: cachedClient, secretReader: apiReader}

	duplicate := githubRunnerForLabelTest("runner-b", "shared-label")
	err := v.validateGithubRunner(context.Background(), duplicate, nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
	assert.Assert(t, !strings.Contains(err.Error(), existing.Name))

	otherConfig := githubRunnerForLabelTest("runner-c", "shared-label")
	otherConfig.Spec.Env[common.GithubConfigUrl] = "https://github.com/other/repo"
	assert.NilError(t, v.validateGithubRunner(context.Background(), otherConfig, nil))
}

func TestGithubRunnerPoolLabelsFallbackToDisplayName(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "")
	v1.SetLabel(existing, v1.DisplayNameLabel, "shared-name")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}

	dup := githubRunnerForLabelTest("runner-b", "")
	v1.SetLabel(dup, v1.DisplayNameLabel, "shared-name")
	err := v.validateGithubRunner(context.Background(), dup, nil)
	assert.Assert(t, err != nil)
	assert.Assert(t, commonerrors.IsAlreadyExist(err))
}

func TestGithubRunnerPoolLabelsIgnoresDeletingWorkloads(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "shared-label")
	now := metav1.Now()
	existing.SetDeletionTimestamp(&now)
	existing.SetFinalizers([]string{"primus-safe/workload.finalizer"})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}
	assert.NilError(t, v.validateGithubRunner(context.Background(), githubRunnerForLabelTest("runner-b", "shared-label"), nil))
}

func TestGithubRunnerPoolLabelsIgnoresStoppedWorkloads(t *testing.T) {
	scheme := newScheme(t)
	existing := githubRunnerForLabelTest("runner-a", "shared-label")
	existing.Status.Phase = v1.WorkloadStopped
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &WorkloadValidator{Client: c}
	assert.NilError(t, v.validateGithubRunner(context.Background(), githubRunnerForLabelTest("runner-b", "shared-label"), nil))
}

// TestWorkloadValidatorHandleFull verifies the validator handler with a complete environment.
func TestWorkloadValidatorHandleFull(t *testing.T) {
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c, decoder: newDecoder(t)}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, fullValidWorkload(), nil))
	assert.Assert(t, resp.Allowed)

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, fullValidWorkload(), fullValidWorkload()))
	assert.Assert(t, resp.Allowed)
}

func TestValidateCronJobs(t *testing.T) {
	nowTime := time.Now().UTC()
	tests := []struct {
		name   string
		t      time.Time
		result bool
	}{
		{"Past time", nowTime.Add(-time.Hour), false},
		{"Future 1 minute", nowTime.Add(time.Minute), true},
		{"Future 6 months", nowTime.AddDate(0, 6, 0), true},
		{"Almost 1 year but less 1 minute", nowTime.AddDate(1, 0, 0).Add(-time.Minute), true},
		{"Exactly 1 year", nowTime.AddDate(1, 0, 0), false},
		{"Over 1 year", nowTime.AddDate(1, 0, 0).Add(time.Minute), false},
		{"now", nowTime, false},
	}

	var validator WorkloadValidator
	for _, tt := range tests {
		workload := &v1.Workload{
			Spec: v1.WorkloadSpec{
				CronJobs: []v1.CronJob{{
					Schedule: tt.t.Format(timeutil.TimeRFC3339Milli),
					Action:   v1.CronStart,
				}},
			},
		}
		err := validator.validateCronJobs(workload)
		assert.Equal(t, tt.result, err == nil)
	}
}

func TestMutateResources(t *testing.T) {
	gpuResourceName := "amd.com/gpu"
	workspaceWithGpu := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				v1.GpuResourceNameAnnotation: gpuResourceName,
			},
		},
	}

	tests := []struct {
		name              string
		workload          *v1.Workload
		workspace         *v1.Workspace
		expectedChanged   bool
		expectedResources []v1.WorkloadResource
	}{
		{
			name: "Replica 0 is filtered out",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{
						{Replica: 0, CPU: "8", Memory: "64Gi"},
						{Replica: 1, CPU: "16", Memory: "128Gi"},
					},
				},
			},
			workspace:       nil,
			expectedChanged: true,
			expectedResources: []v1.WorkloadResource{
				{Replica: 1, CPU: "16", Memory: "128Gi", SharedMemory: "64Gi", EphemeralStorage: DefaultEphemeralStorage},
			},
		},
		{
			name: "GPU '0' cleared and GPUName set from workspace",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{
						{Replica: 1, CPU: "8", GPU: "0", Memory: "64Gi"},
						{Replica: 1, CPU: "8", GPU: "4", Memory: "64Gi"},
					},
				},
			},
			workspace:       workspaceWithGpu,
			expectedChanged: true,
			expectedResources: []v1.WorkloadResource{
				{Replica: 1, CPU: "8", GPU: "", Memory: "64Gi", SharedMemory: "32Gi", EphemeralStorage: DefaultEphemeralStorage},
				{Replica: 1, CPU: "8", GPU: "4", GPUName: gpuResourceName, Memory: "64Gi", SharedMemory: "32Gi", EphemeralStorage: DefaultEphemeralStorage},
			},
		},
		{
			name: "SharedMemory and EphemeralStorage get defaults",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{
						{Replica: 1, CPU: "8", Memory: "100Gi"},
					},
				},
			},
			workspace:       nil,
			expectedChanged: true,
			expectedResources: []v1.WorkloadResource{
				{Replica: 1, CPU: "8", Memory: "100Gi", SharedMemory: "50Gi", EphemeralStorage: DefaultEphemeralStorage},
			},
		},
		{
			name: "SharedMemory and EphemeralStorage not overwritten if set",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{
						{Replica: 1, CPU: "8", Memory: "64Gi", SharedMemory: "16Gi", EphemeralStorage: "200Gi"},
					},
				},
			},
			workspace:       nil,
			expectedChanged: false,
			expectedResources: []v1.WorkloadResource{
				{Replica: 1, CPU: "8", Memory: "64Gi", SharedMemory: "16Gi", EphemeralStorage: "200Gi"},
			},
		},
		{
			name: "Multiple resources with mixed scenarios",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{
						{Replica: 0, CPU: "4", Memory: "32Gi"},                                                            // filtered out
						{Replica: 2, CPU: "8", GPU: "4", Memory: "64Gi"},                                                  // GPU + defaults
						{Replica: 1, CPU: "16", GPU: "0", Memory: "128Gi", SharedMemory: "64Gi", EphemeralStorage: "1Ti"}, // GPU=0 cleared
					},
				},
			},
			workspace:       workspaceWithGpu,
			expectedChanged: true,
			expectedResources: []v1.WorkloadResource{
				{Replica: 2, CPU: "8", GPU: "4", GPUName: gpuResourceName, Memory: "64Gi", SharedMemory: "32Gi", EphemeralStorage: DefaultEphemeralStorage},
				{Replica: 1, CPU: "16", GPU: "", Memory: "128Gi", SharedMemory: "64Gi", EphemeralStorage: "1Ti"},
			},
		},
	}

	var mutator WorkloadMutator
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mutator.mutateResources(context.Background(), tt.workload, tt.workspace)
			assert.Equal(t, len(tt.expectedResources), len(tt.workload.Spec.Resources), "resources count mismatch")
			for i, expected := range tt.expectedResources {
				actual := tt.workload.Spec.Resources[i]
				assert.Equal(t, expected.Replica, actual.Replica, "Replica mismatch at index %d", i)
				assert.Equal(t, expected.CPU, actual.CPU, "CPU mismatch at index %d", i)
				assert.Equal(t, expected.GPU, actual.GPU, "GPU mismatch at index %d", i)
				assert.Equal(t, expected.GPUName, actual.GPUName, "GPUName mismatch at index %d", i)
				assert.Equal(t, expected.Memory, actual.Memory, "Memory mismatch at index %d", i)
				assert.Equal(t, expected.SharedMemory, actual.SharedMemory, "SharedMemory mismatch at index %d", i)
				assert.Equal(t, expected.EphemeralStorage, actual.EphemeralStorage, "EphemeralStorage mismatch at index %d", i)
			}
		})
	}
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	err := v1.AddToScheme(s)
	assert.NilError(t, err)
	return s
}

func newWorkloadWithOwner(name, workspace, ownerId string) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.WorkloadSpec{Workspace: workspace},
	}
	if ownerId != "" {
		v1.SetLabel(w, v1.OwnerLabel, ownerId)
	}
	return w
}

func TestValidateOwnerWorkload(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	tests := []struct {
		name      string
		workload  *v1.Workload
		objects   []client.Object
		expectErr bool
	}{
		{
			name:      "no owner label is allowed",
			workload:  newWorkloadWithOwner("child", "ws1", ""),
			expectErr: false,
		},
		{
			name:      "self reference is rejected",
			workload:  newWorkloadWithOwner("child", "ws1", "child"),
			expectErr: true,
		},
		{
			// Regression test for issue #588: the apiserver creates an
			// owner-labeled preheat child before its owner workload is
			// persisted, so a missing owner must not block admission.
			name:      "missing owner is tolerated",
			workload:  newWorkloadWithOwner("child", "ws1", "owner-not-yet-created"),
			expectErr: false,
		},
		{
			name:     "existing owner in same workspace is allowed",
			workload: newWorkloadWithOwner("child", "ws1", "owner"),
			objects: []client.Object{
				newWorkloadWithOwner("owner", "ws1", ""),
			},
			expectErr: false,
		},
		{
			name:     "owner in different workspace is rejected",
			workload: newWorkloadWithOwner("child", "ws1", "owner"),
			objects: []client.Object{
				newWorkloadWithOwner("owner", "ws2", ""),
			},
			expectErr: true,
		},
		{
			name:     "cycle is rejected",
			workload: newWorkloadWithOwner("child", "ws1", "owner"),
			objects: []client.Object{
				newWorkloadWithOwner("owner", "ws1", "child"),
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			v := &WorkloadValidator{Client: k8sClient}
			err := v.validateOwnerWorkload(ctx, tt.workload)
			assert.Equal(t, tt.expectErr, err != nil)
		})
	}
}

// TestValidateOwnerWorkload_LookupError ensures that a non-NotFound owner
// lookup error (e.g. RBAC/connection) fails closed instead of silently
// skipping the workspace/cycle checks.
func TestValidateOwnerWorkload_LookupError(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return apierrors.NewServiceUnavailable("apiserver unreachable")
			},
		}).
		Build()
	v := &WorkloadValidator{Client: k8sClient}

	err := v.validateOwnerWorkload(ctx, newWorkloadWithOwner("child", "ws1", "owner"))
	assert.Assert(t, err != nil)
}

func TestMutateStickyNodes_EnablePreempt(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Annotations: map[string]string{
				v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				v1.NodesAffinityAnnotation:        common.NodesAffinityRequired,
			},
		},
		Spec: v1.WorkloadSpec{
			MaxRetry:         1,
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
		},
	}

	workspace := &v1.Workspace{
		Spec: v1.WorkspaceSpec{
			EnablePreempt: true,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &WorkloadMutator{Client: k8sClient}

	m.mutateStickNodes(ctx, workload, workspace)

	// Should remove sticky nodes annotation when preempt is enabled
	assert.Equal(t, v1.GetAnnotation(workload, v1.RetryOnOriginalNodesAnnotation), "")
}

func TestMutateStickyNodes_UnsupportedKind(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Annotations: map[string]string{
				v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				v1.NodesAffinityAnnotation:        common.NodesAffinityRequired,
			},
		},
		Spec: v1.WorkloadSpec{
			MaxRetry:         1,
			GroupVersionKind: v1.GroupVersionKind{Kind: "Deployment"}, // unsupported kind
		},
	}

	workspace := &v1.Workspace{
		Spec: v1.WorkspaceSpec{
			EnablePreempt: false,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &WorkloadMutator{Client: k8sClient}

	m.mutateStickNodes(ctx, workload, workspace)

	// Should remove sticky nodes annotation for unsupported kind
	assert.Equal(t, v1.GetAnnotation(workload, v1.RetryOnOriginalNodesAnnotation), "")
}

func TestMutateStickyNodes_GpuCountMismatch(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	nodeFlavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nf1",
		},
		Spec: v1.NodeFlavorSpec{
			Gpu: &v1.GpuChip{
				Quantity: resource.MustParse("8"),
			},
		},
	}

	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Labels: map[string]string{
				v1.NodeFlavorIdLabel: "nf1",
			},
			Annotations: map[string]string{
				v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				v1.NodesAffinityAnnotation:        common.NodesAffinityRequired,
			},
		},
		Spec: v1.WorkloadSpec{
			MaxRetry:         1,
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
			Resources: []v1.WorkloadResource{
				{GPU: "4"}, // mismatch: 4 != 8
			},
		},
	}

	workspace := &v1.Workspace{
		Spec: v1.WorkspaceSpec{
			EnablePreempt: false,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeFlavor).Build()
	m := &WorkloadMutator{Client: k8sClient}

	m.mutateStickNodes(ctx, workload, workspace)

	// Should remove sticky nodes annotation when GPU count mismatch
	assert.Equal(t, v1.GetAnnotation(workload, v1.RetryOnOriginalNodesAnnotation), "")
}

func TestMutateStickyNodes_AllConditionsPass(t *testing.T) {
	ctx := context.TODO()
	scheme := newTestScheme(t)

	nodeFlavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nf1",
		},
		Spec: v1.NodeFlavorSpec{
			Gpu: &v1.GpuChip{
				Quantity: resource.MustParse("8"),
			},
		},
	}

	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Labels: map[string]string{
				v1.NodeFlavorIdLabel: "nf1",
			},
			Annotations: map[string]string{
				v1.NodesAffinityAnnotation: common.NodesAffinityRequired,
			},
		},
		Spec: v1.WorkloadSpec{
			MaxRetry:         1,
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
			Resources: []v1.WorkloadResource{
				{GPU: "8"}, // matches node flavor GPU count
			},
		},
	}

	workspace := &v1.Workspace{
		Spec: v1.WorkspaceSpec{
			EnablePreempt: false,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeFlavor).Build()
	m := &WorkloadMutator{Client: k8sClient}

	m.mutateStickNodes(ctx, workload, workspace)

	// Should keep sticky nodes annotation when all conditions pass
	assert.Equal(t, v1.GetAnnotation(workload, v1.RetryOnOriginalNodesAnnotation), v1.TrueStr)
}

func TestValidateResourceEnough_CpuFlavorWithGpuRequest(t *testing.T) {
	// NodeFlavor: CPU-only (no GPU)
	nf := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "amd-cpu"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("32")},
			Memory: resource.MustParse("256Gi"),
			ExtendResources: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceEphemeralStorage: resource.MustParse("990Gi"),
			},
		},
	}

	tests := []struct {
		name    string
		res     *v1.WorkloadResource
		wantErr bool
	}{
		{
			name: "gpu request on cpu-only flavor should fail",
			res: &v1.WorkloadResource{
				CPU:              "1",
				GPU:              "1",
				GPUName:          "amd.com/gpu",
				Memory:           "2Gi",
				SharedMemory:     "1Gi",
				EphemeralStorage: "3Gi",
				Replica:          1,
			},
			wantErr: true,
		},
		{
			name: "cpu-only request on cpu flavor should pass",
			res: &v1.WorkloadResource{
				CPU:              "1",
				Memory:           "2Gi",
				EphemeralStorage: "3Gi",
				Replica:          1,
			},
			wantErr: false,
		},
		{
			name: "cpu request exceeding flavor should fail",
			res: &v1.WorkloadResource{
				CPU:              "64",
				Memory:           "2Gi",
				EphemeralStorage: "3Gi",
				Replica:          1,
			},
			wantErr: true,
		},
		{
			name: "memory request exceeding flavor should fail",
			res: &v1.WorkloadResource{
				CPU:              "1",
				Memory:           "512Gi",
				EphemeralStorage: "3Gi",
				Replica:          1,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateResourceEnough(nf, tt.res)
			if tt.wantErr {
				assert.Assert(t, err != nil, "expected error but got nil")
			} else {
				assert.NilError(t, err)
			}
		})
	}
}

// --- merged from final2_test.go ---

// TestWorkspaceMutatorHandleBranches covers workspace mutator deletion and error branches.
func TestWorkspaceMutatorHandleBranches(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkspaceMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}

	// deletion timestamp -> allowed
	now := metav1.Now()
	deleting := validWorkspace("ws1")
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"x"}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, deleting, nil))
	assert.Assert(t, resp.Allowed)

	// creation error: cluster lookup fails
	ws := validWorkspace("ws1")
	ws.Spec.Cluster = "missing"
	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Create, ws, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestWorkspaceValidateVolumeRemovedNoWorkload covers volume removal with no running workloads.
func TestWorkspaceValidateVolumeRemovedNoWorkload(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkspaceValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{
		Cluster: "cluster1",
		Volumes: []v1.WorkspaceVolume{
			{Id: 1, Type: v1.HOSTPATH, MountPath: "/h", HostPath: "/h"},
			{Id: 2, Type: v1.PFS, MountPath: "/pfs", StorageClass: "sc", Capacity: "100Gi"},
		},
	}}
	v1.SetLabel(oldWs, v1.ClusterIdLabel, "cluster1")
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{
		Cluster: "cluster1",
		Volumes: []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/h", HostPath: "/h"}},
	}}
	v1.SetLabel(newWs, v1.ClusterIdLabel, "cluster1")
	assert.NilError(t, v.validateVolumeRemoved(context.Background(), newWs, oldWs))
}

// TestNodeMutatorHandleDeletion covers the node mutator deletion-timestamp branch.
func TestNodeMutatorHandleDeletion(t *testing.T) {
	scheme := newScheme(t)
	m := &NodeMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}
	now := metav1.Now()
	node := validNode()
	node.DeletionTimestamp = &now
	node.Finalizers = []string{"x"}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Update, node, node))
	assert.Assert(t, resp.Allowed)
}

// TestNodeMutateLabelsRemoveEmpty covers empty workspace/cluster label removal.
func TestNodeMutateLabelsRemoveEmpty(t *testing.T) {
	scheme := newScheme(t)
	m := &NodeMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		v1.WorkspaceIdLabel: "",
		v1.ClusterIdLabel:   "",
	}}, Spec: v1.NodeSpec{Hostname: pointer.String("h1")}}
	assert.Assert(t, m.mutateLabels(context.Background(), node))
}

// TestNodeValidateNodeSpecWorkspaceMissing covers node workspace existence error in spec validation.
func TestNodeValidateNodeSpecWorkspaceMissing(t *testing.T) {
	scheme := newScheme(t)
	v := &NodeValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	node := validNode()
	node.Spec.Workspace = pointer.String("missing")
	assert.Assert(t, v.validateNodeSpec(context.Background(), node) != nil)
}

// TestNodeValidateOnUpdateImmutable covers node update immutable validation.
func TestNodeValidateOnUpdateImmutable(t *testing.T) {
	scheme := newScheme(t)
	v := &NodeValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldNode := validNode()
	newNode := validNode()
	newNode.Spec.Hostname = pointer.String("changed")
	assert.Assert(t, v.validateOnUpdate(context.Background(), newNode, oldNode) != nil)
}

// TestUserValidateOnUpdateImmutable covers user update immutable validation.
func TestUserValidateOnUpdateImmutable(t *testing.T) {
	scheme := newScheme(t)
	v := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldUser := validUser("u1")
	newUser := validUser("u1")
	newUser.Spec.Type = v1.SSOUserType
	assert.Assert(t, v.validateOnUpdate(context.Background(), newUser, oldUser) != nil)
}

// TestFaultValidatorHandleUpdateDeleting covers fault validator update deletion branch.
func TestFaultValidatorHandleUpdateDeleting(t *testing.T) {
	v := &FaultValidator{decoder: newDecoder(t)}
	now := metav1.Now()
	fault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1"}, Spec: v1.FaultSpec{MonitorId: "m1"}}
	fault.DeletionTimestamp = &now
	fault.Finalizers = []string{"x"}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, fault, fault))
	assert.Assert(t, resp.Allowed)
}

// --- merged from final3_test.go ---

// TestWorkspaceValidateOnUpdateVolumeRemoved covers the volume-removed update branch.
func TestWorkspaceValidateOnUpdateVolumeRemoved(t *testing.T) {
	scheme := newScheme(t)
	wl := dispatchedWorkload("w1", "cluster1", "ws1", "node1")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl).Build()
	v := &WorkspaceValidator{Client: c}

	oldWs := validWorkspace("ws1")
	oldWs.Spec.Volumes = []v1.WorkspaceVolume{
		{Id: 1, Type: v1.PFS, MountPath: "/pfs", StorageClass: "sc", Capacity: "100Gi"},
	}
	newWs := validWorkspace("ws1")
	assert.Assert(t, v.validateOnUpdate(context.Background(), newWs, oldWs) != nil)
}

// TestWorkspaceMutateCommonGpuProductError covers the gpu product mutation error branch.
func TestWorkspaceMutateCommonGpuProductError(t *testing.T) {
	scheme := newScheme(t)
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	m := &WorkspaceMutator{Client: c}
	ws := validWorkspace("ws1")
	ws.Spec.NodeFlavor = "missing"
	v1.SetAnnotation(ws, v1.GpuResourceNameAnnotation, "amd.com/gpu") // skip mutateByNodeFlavor lookup
	assert.Assert(t, m.mutateOnCreation(context.Background(), ws) != nil)
}

// TestOpsJobValidateOnUpdateImmutable covers the ops job update immutable branch.
func TestOpsJobValidateOnUpdateImmutable(t *testing.T) {
	scheme := newScheme(t)
	v := &OpsJobValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldJob := opsJobWithDisplayName("job1", v1.OpsJobCDType)
	newJob := opsJobWithDisplayName("job1", v1.OpsJobDownloadType) // type changed
	assert.Assert(t, v.validateOnUpdate(context.Background(), newJob, oldJob) != nil)
}

// --- merged from final4_test.go ---

// TestNodeMutateOnUpdateSubnet covers the subnet annotation action branch.
func TestNodeMutateOnUpdateSubnet(t *testing.T) {
	scheme := newScheme(t)
	m := &NodeMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldNode := validNode()
	newNode := validNode()
	v1.SetAnnotation(newNode, v1.NodeSubnetAnnotation, "10.0.0.0/16")
	assert.Assert(t, m.mutateOnUpdate(context.Background(), newNode, oldNode))
	assert.Assert(t, v1.HasAnnotation(newNode, v1.NodeAnnotationAction))
}

// TestFaultValidateOnUpdateSpecError covers fault spec validation on update.
func TestFaultValidateOnUpdateSpecError(t *testing.T) {
	v := &FaultValidator{}
	newFault := &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "f1"}}
	assert.Assert(t, v.validateOnUpdate(newFault, newFault) != nil)
}

// --- merged from final5_test.go ---

// TestWorkspaceMutateOnUpdateScaleDownRoute covers the scale-down routing branch.
func TestWorkspaceMutateOnUpdateScaleDownRoute(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkspaceMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldWs := validWorkspace("ws1")
	oldWs.Spec.Replica = 1
	newWs := validWorkspace("ws1")
	newWs.Spec.Replica = 1
	assert.NilError(t, m.mutateOnUpdate(context.Background(), oldWs, newWs))
}

// TestNodeValidateOnCreationFlavorMissing covers node creation with a missing flavor.
func TestNodeValidateOnCreationFlavorMissing(t *testing.T) {
	scheme := newScheme(t)
	v := &NodeValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	node := validNode()
	assert.Assert(t, v.validateOnCreation(context.Background(), node) != nil)
}

// TestOpsJobValidateOnUpdateRequiredParams covers ops update required-param validation.
func TestOpsJobValidateOnUpdateRequiredParams(t *testing.T) {
	scheme := newScheme(t)
	v := &OpsJobValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldJob := opsJobWithDisplayName("job1", v1.OpsJobCDType)
	newJob := &v1.OpsJob{} // missing required params
	assert.Assert(t, v.validateOnUpdate(context.Background(), newJob, oldJob) != nil)
}

// --- merged from final_test.go ---

// TestClusterValidateOnCreationBadDisplayName covers the display name error branch.
func TestClusterValidateOnCreationBadDisplayName(t *testing.T) {
	scheme := newScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: c}
	cl := validControlPlaneCluster()
	v1.SetLabel(cl, v1.DisplayNameLabel, "Bad_Name")
	assert.Assert(t, v.validateOnCreation(context.Background(), cl) != nil)
}

// TestClusterValidateControlPlaneNodesInUse covers the nodes-in-use error branch.
func TestClusterValidateControlPlaneNodesInUse(t *testing.T) {
	scheme := newScheme(t)
	other := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(other, readyNode("node1")).Build()
	v := &ClusterValidator{Client: c}
	assert.Assert(t, v.validateControlPlane(context.Background(), validControlPlaneCluster()) != nil)
}

// TestClusterValidateControlPlaneNodesNotReady covers the nodes-not-ready error branch.
func TestClusterValidateControlPlaneNodesNotReady(t *testing.T) {
	scheme := newScheme(t)
	notReady := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(notReady).Build()
	v := &ClusterValidator{Client: c}
	assert.Assert(t, v.validateControlPlane(context.Background(), validControlPlaneCluster()) != nil)
}

// TestClusterValidateOnUpdateBadLabels covers the update label validation branch.
func TestClusterValidateOnUpdateBadLabels(t *testing.T) {
	v := &ClusterValidator{}
	oldCluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	newCluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	newCluster.Labels = map[string]string{"Bad Key": "v"}
	assert.Assert(t, v.validateOnUpdate(newCluster, oldCluster) != nil)
}

// TestNodeValidateCommonBadDisplayName covers display name validation in node common.
func TestNodeValidateCommonBadDisplayName(t *testing.T) {
	scheme := newScheme(t)
	v := &NodeValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	node := validNode()
	v1.SetLabel(node, v1.DisplayNameLabel, "Bad_Name")
	assert.Assert(t, v.validateCommon(context.Background(), node) != nil)
}

// TestNodeValidateTaintsBadLabelKey covers the taint key validation branch.
func TestNodeValidateTaintsBadLabelKey(t *testing.T) {
	v := &NodeValidator{}
	node := &v1.Node{Spec: v1.NodeSpec{Taints: []corev1.Taint{
		{Key: "Bad Key", Effect: corev1.TaintEffectNoSchedule},
	}}}
	assert.Assert(t, v.validateNodeTaints(node) != nil)
}

// TestNodeValidateImmutablePrivateIP covers the control-plane private IP immutability branch.
func TestNodeValidateImmutablePrivateIP(t *testing.T) {
	v := &NodeValidator{}
	oldNode := &v1.Node{Spec: v1.NodeSpec{Hostname: pointer.String("h1"), PrivateIP: "1.1.1.1"}}
	newNode := &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.KubernetesControlPlane: ""}},
		Spec: v1.NodeSpec{Hostname: pointer.String("h1"), PrivateIP: "2.2.2.2"}}
	assert.Assert(t, v.validateImmutableFields(newNode, oldNode) != nil)
}

// TestNodeValidatorHandleDeletion covers the node validator deletion-timestamp branch.
func TestNodeValidatorHandleDeletion(t *testing.T) {
	scheme := newScheme(t)
	v := &NodeValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}
	now := metav1.Now()
	node := validNode()
	node.DeletionTimestamp = &now
	node.Finalizers = []string{"x"}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, node, node))
	assert.Assert(t, resp.Allowed)
}

// TestUserValidatorHandleDeletion covers the user validator deletion-timestamp branch.
func TestUserValidatorHandleDeletion(t *testing.T) {
	scheme := newScheme(t)
	v := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}
	now := metav1.Now()
	user := validUser("u1")
	user.DeletionTimestamp = &now
	user.Finalizers = []string{"x"}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, user, user))
	assert.Assert(t, resp.Allowed)
}

// TestUserValidateOnCreationReserved covers reserved-name validation in user creation.
func TestUserValidateOnCreationReserved(t *testing.T) {
	scheme := newScheme(t)
	v := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	user := validUser(common.UserSelf)
	assert.Assert(t, v.validateOnCreation(context.Background(), user) != nil)
}

// --- merged from scenarios2_test.go ---

// dispatchedWorkload builds a dispatched, running workload bound to a node.
func dispatchedWorkload(name, cluster, ws, node string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{v1.ClusterIdLabel: cluster, v1.WorkspaceIdLabel: ws},
	}}
	v1.SetAnnotation(w, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	w.Status.Pods = []v1.WorkloadPod{{AdminNodeName: node}}
	return w
}

// TestWorkspaceValidateNodesRemoved covers running-workload node removal validation.
func TestWorkspaceValidateNodesRemoved(t *testing.T) {
	scheme := newScheme(t)
	wl := dispatchedWorkload("w1", "cluster1", "ws1", "node1")
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl).Build()
	v := &WorkspaceValidator{Client: k8sClient}
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}

	assert.NilError(t, v.validateNodesRemoved(context.Background(), ws, nil))
	assert.Assert(t, v.validateNodesRemoved(context.Background(), ws, []string{"node1"}) != nil)
}

// TestWorkspaceValidateVolumeRemovedConflict covers pvc-in-use removal validation.
func TestWorkspaceValidateVolumeRemovedConflict(t *testing.T) {
	scheme := newScheme(t)
	wl := dispatchedWorkload("w1", "cluster1", "ws1", "node1")
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl).Build()
	v := &WorkspaceValidator{Client: k8sClient}

	oldWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{
		Cluster: "cluster1",
		Volumes: []v1.WorkspaceVolume{{Type: v1.PFS, MountPath: "/pfs", StorageClass: "sc", Capacity: "100Gi"}},
	}}
	v1.SetLabel(oldWs, v1.ClusterIdLabel, "cluster1")
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}
	v1.SetLabel(newWs, v1.ClusterIdLabel, "cluster1")
	assert.Assert(t, v.validateVolumeRemoved(context.Background(), newWs, oldWs) != nil)
}

// TestWorkspaceValidateNodesActionRemove covers node remove action validation.
func TestWorkspaceValidateNodesActionRemove(t *testing.T) {
	scheme := newScheme(t)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{v1.ClusterIdLabel: "cluster1"}},
		Spec:       v1.NodeSpec{Workspace: pointer.String("ws1")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	v := &WorkspaceValidator{Client: k8sClient}
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}
	v1.SetAnnotation(newWs, v1.WorkspaceNodesAction, `{"node1":"remove"}`)
	assert.NilError(t, v.validateNodesAction(context.Background(), newWs, &v1.Workspace{}, false))
}

// TestWorkspaceMutateNodesActionRemove covers node remove action mutation.
func TestWorkspaceMutateNodesActionRemove(t *testing.T) {
	scheme := newScheme(t)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{
			v1.ClusterIdLabel:    "cluster1",
			v1.NodeFlavorIdLabel: "flavor1",
		}},
		Spec: v1.NodeSpec{Workspace: pointer.String("ws1")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	m := &WorkspaceMutator{Client: k8sClient}
	oldWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1", NodeFlavor: "flavor1", Replica: 2}}
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1", NodeFlavor: "flavor1", Replica: 2}}
	v1.SetAnnotation(newWs, v1.WorkspaceNodesAction, `{"node1":"remove"}`)
	assert.NilError(t, m.mutateNodesAction(context.Background(), oldWs, newWs))
	assert.Equal(t, newWs.Spec.Replica, 1)
}

// TestWorkspaceMutateScaleDownSuccess covers successful scale-down node selection.
func TestWorkspaceMutateScaleDownSuccess(t *testing.T) {
	scheme := newScheme(t)
	// Claim and label both, as a settled binding leaves it: scale-down offers the nodes the
	// workspace can actually release, and that is decided on the claim.
	idleNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node1",
			Labels: map[string]string{v1.WorkspaceIdLabel: "ws1"},
		},
		Spec: v1.NodeSpec{Workspace: pointer.String("ws1")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(idleNode).Build()
	m := &WorkspaceMutator{Client: k8sClient}
	oldWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 2}}
	oldWs.Status.AvailableReplica = 1
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 0}}
	assert.NilError(t, m.mutateScaleDown(context.Background(), oldWs, newWs))
	assert.Assert(t, v1.GetWorkspaceNodesAction(newWs) != "")
}

// TestWorkspaceValidateScaleDownSourceWorkload covers scale-down against a source workload.
func TestWorkspaceValidateScaleDownSourceWorkload(t *testing.T) {
	scheme := newScheme(t)
	src := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "src"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(src).Build()
	v := &WorkspaceValidator{Client: k8sClient}
	oldWs := &v1.Workspace{Spec: v1.WorkspaceSpec{Replica: 2}}
	newWs := &v1.Workspace{Spec: v1.WorkspaceSpec{Replica: 1}}
	v1.SetLabel(newWs, v1.SourceWorkloadIdLabel, "src")
	assert.Assert(t, v.validateScaleDown(context.Background(), newWs, oldWs) != nil)
}

// TestWorkloadValidateSpecChangedDispatched covers dispatched spec change rejection.
func TestWorkloadValidateSpecChangedDispatched(t *testing.T) {
	v := &WorkloadValidator{}
	oldW := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
		Resources:        []v1.WorkloadResource{wlResource()},
	}}
	v1.SetAnnotation(oldW, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	newW := &v1.Workload{Spec: v1.WorkloadSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
		Resources:        []v1.WorkloadResource{{Replica: 2, CPU: "2", Memory: "4Gi", EphemeralStorage: "5Gi"}},
	}}
	v1.SetAnnotation(newW, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	assert.Assert(t, v.validateSpecChanged(newW, oldW) != nil)
}

// TestOpsJobMutateMetaWithNode covers cluster/flavor label derivation from node.
func TestOpsJobMutateMetaWithNode(t *testing.T) {
	scheme := newScheme(t)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{v1.ClusterIdLabel: "cluster1"}},
		Spec:       v1.NodeSpec{NodeFlavor: &corev1.ObjectReference{Name: "flavor1"}},
	}
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, cluster).Build()
	m := &OpsJobMutator{Client: k8sClient}
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{Name: "job1"},
		Spec: v1.OpsJobSpec{
			Type:   v1.OpsJobPreflightType,
			Inputs: []v1.Parameter{{Name: v1.ParameterNode, Value: "node1"}},
		},
	}
	m.mutateMeta(context.Background(), job)
	assert.Equal(t, v1.GetClusterId(job), "cluster1")
	assert.Equal(t, v1.GetNodeFlavorId(job), "flavor1")
}

// TestOpsJobMutateJobSpecWithResource covers resource gpu/replica mutation.
func TestOpsJobMutateJobSpecWithResource(t *testing.T) {
	scheme := newScheme(t)
	flavor := gpuFlavor("flavor1")
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
	m := &OpsJobMutator{Client: k8sClient}
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodeFlavorIdLabel: "flavor1"}},
		Spec: v1.OpsJobSpec{
			Resource: &v1.WorkloadResource{CPU: "1", GPU: "8", Memory: "2Gi"},
			Inputs:   []v1.Parameter{{Name: v1.ParameterNode, Value: "n1"}},
		},
	}
	m.mutateJobSpec(context.Background(), job)
	assert.Equal(t, job.Spec.Resource.GPUName, common.AmdGpu)
	assert.Equal(t, job.Spec.Resource.Replica, 1)
}

// TestWorkspaceMutatorHandleFull covers the workspace mutator full update path.
func TestWorkspaceMutatorHandleFull(t *testing.T) {
	scheme := newScheme(t)
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	m := &WorkspaceMutator{Client: k8sClient, decoder: newDecoder(t)}

	oldWs := validWorkspace("ws1")
	newWs := validWorkspace("ws1")
	newWs.Spec.EnablePreempt = true
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Update, newWs, oldWs))
	assert.Assert(t, resp.Allowed)
}

// TestNodeFlavorValidatorHandleUpdate covers the node flavor validator update path.
func TestNodeFlavorValidatorHandleUpdate(t *testing.T) {
	v := &NodeFlavorValidator{decoder: newDecoder(t)}
	nf := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "nf1"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("8")},
			Memory: resource.MustParse("16Gi"),
		},
	}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, nf, nf))
	assert.Assert(t, resp.Allowed)

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// --- merged from scenarios3_test.go ---

// TestWorkloadMutateSecretsClusterConfig covers cluster default image secret injection.
func TestWorkloadMutateSecretsClusterConfig(t *testing.T) {
	commonconfig.SetValue("global.image_secret", "imgsec")
	defer commonconfig.SetValue("global.image_secret", "")
	scheme := newScheme(t)
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := validWorkload()
	m.mutateSecrets(context.Background(), w, nil)
	assert.Equal(t, len(w.Spec.Secrets), 1)
}

// TestWorkloadMutateRdmaResourceEnabled covers the rdma assignment branch.
func TestWorkloadMutateRdmaResourceEnabled(t *testing.T) {
	commonconfig.SetValue("net.rdma_name", "rdma/hca")
	defer commonconfig.SetValue("net.rdma_name", "")
	scheme := newScheme(t)
	flavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "flavor1"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("8")},
			Memory: resource.MustParse("16Gi"),
			Gpu:    &v1.GpuChip{ResourceName: common.AmdGpu, Quantity: resource.MustParse("8")},
			ExtendResources: corev1.ResourceList{
				"rdma/hca": resource.MustParse("4"),
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
	m := &WorkloadMutator{Client: k8sClient}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{
		{Replica: 2, CPU: "1", GPU: "8", Memory: "2Gi"},
	}}}
	v1.SetLabel(w, v1.NodeFlavorIdLabel, "flavor1")
	m.mutateRdmaResource(context.Background(), w)
	assert.Equal(t, w.Spec.Resources[0].RdmaResource, "4")
}

// TestWorkloadValidateResourceEnoughEphemeral covers the ephemeral storage limit branch.
func TestWorkloadValidateResourceEnoughEphemeral(t *testing.T) {
	commonconfig.SetValue("workload.max_ephemeral_store_percent", "0.99")
	defer commonconfig.SetValue("workload.max_ephemeral_store_percent", "0")
	nf := &v1.NodeFlavor{Spec: v1.NodeFlavorSpec{
		Cpu:    v1.CpuChip{Quantity: resource.MustParse("8")},
		Memory: resource.MustParse("16Gi"),
		ExtendResources: corev1.ResourceList{
			corev1.ResourceEphemeralStorage: resource.MustParse("100Gi"),
		},
	}}
	res := &v1.WorkloadResource{Replica: 1, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}
	assert.NilError(t, validateResourceEnough(nf, res))
}

// TestClusterValidateControlPlaneErrors covers control plane field error branches.
func TestClusterValidateControlPlaneErrors(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient}

	noSubnet := validControlPlaneCluster()
	noSubnet.Spec.ControlPlane.KubePodsSubnet = nil
	assert.Assert(t, v.validateControlPlane(context.Background(), noSubnet) != nil)

	noSvc := validControlPlaneCluster()
	noSvc.Spec.ControlPlane.KubeServiceAddress = nil
	assert.Assert(t, v.validateControlPlane(context.Background(), noSvc) != nil)

	noDNS := validControlPlaneCluster()
	noDNS.Spec.ControlPlane.NodeLocalDNSIP = nil
	assert.Assert(t, v.validateControlPlane(context.Background(), noDNS) != nil)

	noImg := validControlPlaneCluster()
	noImg.Spec.ControlPlane.KubeSprayImage = nil
	assert.Assert(t, v.validateControlPlane(context.Background(), noImg) != nil)
}

// TestWorkspaceValidateVolumesErrors covers volume validation error branches.
func TestWorkspaceValidateVolumesErrors(t *testing.T) {
	v := &WorkspaceValidator{}
	badType := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: "invalid", MountPath: "/x"},
	}}}
	assert.Assert(t, v.validateVolumes(badType, nil) != nil)

	noStorage := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/x"},
	}}}
	assert.Assert(t, v.validateVolumes(noStorage, nil) != nil)

	noCapacity := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/x", StorageClass: "sc"},
	}}}
	assert.Assert(t, v.validateVolumes(noCapacity, nil) != nil)
}

// TestNodeFlavorValidateCommonDisks covers disk and extend-resource validation branches.
func TestNodeFlavorValidateCommonDisks(t *testing.T) {
	v := &NodeFlavorValidator{}
	base := func() *v1.NodeFlavor {
		return &v1.NodeFlavor{Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("8")},
			Memory: resource.MustParse("16Gi"),
		}}
	}
	badRoot := base()
	badRoot.Spec.RootDisk = &v1.DiskFlavor{Count: 0}
	assert.Assert(t, v.validateCommon(badRoot) != nil)

	badData := base()
	badData.Spec.DataDisk = &v1.DiskFlavor{Count: 0}
	assert.Assert(t, v.validateCommon(badData) != nil)

	badEph := base()
	badEph.Spec.ExtendResources = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("0")}
	assert.Assert(t, v.validateCommon(badEph) != nil)

	okDisk := base()
	okDisk.Spec.RootDisk = &v1.DiskFlavor{Count: 1, Quantity: resource.MustParse("100Gi")}
	okDisk.Spec.DataDisk = &v1.DiskFlavor{Count: 2, Quantity: resource.MustParse("200Gi")}
	assert.NilError(t, v.validateCommon(okDisk))
}

// TestWorkloadValidateServiceErrors covers service validation error branches.
func TestWorkloadValidateServiceErrors(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}

	badProto := &v1.Workload{Spec: v1.WorkloadSpec{Service: &v1.Service{
		Port: 80, TargetPort: 8080, Protocol: "ICMP", ServiceType: corev1.ServiceTypeClusterIP,
	}}}
	assert.Assert(t, v.validateService(context.Background(), badProto) != nil)

	nodePortMissing := &v1.Workload{Spec: v1.WorkloadSpec{Service: &v1.Service{
		Port: 80, TargetPort: 8080, Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeNodePort,
	}}}
	assert.Assert(t, v.validateService(context.Background(), nodePortMissing) != nil)
}

// TestOpsJobValidateOnCreationTypes covers the create validation switch arms.
func TestOpsJobValidateOnCreationTypes(t *testing.T) {
	scheme := newScheme(t)
	v := &OpsJobValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}

	dumplog := opsJobWithDisplayName("job1", v1.OpsJobDumpLogType)
	dumplog.Spec.Inputs = []v1.Parameter{{Name: v1.ParameterWorkload, Value: "w1"}}
	assert.NilError(t, v.validateOnCreation(context.Background(), dumplog))

	download := opsJobWithDisplayName("job2", v1.OpsJobDownloadType)
	download.Spec.Inputs = []v1.Parameter{
		{Name: v1.ParameterEndpoint, Value: "http://x"},
		{Name: v1.ParameterDestPath, Value: "/data"},
		{Name: v1.ParameterSecret, Value: "secret"},
		{Name: v1.ParameterWorkspace, Value: "ws1"},
	}
	assert.NilError(t, v.validateOnCreation(context.Background(), download))
}

// TestFaultMutateOnCreationWithOwner covers owner reference assignment from node.
func TestFaultMutateOnCreationWithOwner(t *testing.T) {
	scheme := newScheme(t)
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", UID: "uid-1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	m := &FaultMutator{Client: k8sClient}
	fault := &v1.Fault{
		ObjectMeta: metav1.ObjectMeta{Name: "fault1"},
		Spec: v1.FaultSpec{
			MonitorId: "m1",
			Node:      &v1.FaultNode{ClusterName: "cluster1", AdminName: "node1"},
		},
	}
	m.mutateOnCreation(context.Background(), fault)
	assert.Assert(t, len(fault.OwnerReferences) > 0)
}

// TestUserValidateOnUpdateAccessRemoved covers the update validation chain.
func TestUserValidateOnUpdateAccessRemoved(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultRole()).Build()
	v := &UserValidator{Client: k8sClient}
	oldUser := validUser("u1")
	newUser := validUser("u1")
	assert.NilError(t, v.validateOnUpdate(context.Background(), newUser, oldUser))
}

// TestNodeMutatorHandleUpdateChanged covers the node mutator update patch path.
func TestNodeMutatorHandleUpdateChanged(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gpuFlavor("flavor1")).Build()
	m := &NodeMutator{Client: k8sClient, decoder: newDecoder(t)}
	oldNode := validNode()
	newNode := validNode()
	v1.SetLabel(newNode, v1.NodeGpuCountLabel, "8")
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Update, newNode, oldNode))
	assert.Assert(t, resp.Allowed)
}

// TestUserMutatorHandleUpdate covers the user mutator update patch path.
func TestUserMutatorHandleUpdate(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &UserMutator{Client: k8sClient, decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Update, validUser("u1"), validUser("u1")))
	assert.Assert(t, resp.Allowed)
}

// TestFaultValidatorHandleDecodeError covers fault validator decode-error path.
func TestFaultValidatorHandleDecodeError(t *testing.T) {
	v := &FaultValidator{decoder: newDecoder(t)}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestNodeValidateNodeWorkspace covers node workspace existence validation.
func TestNodeValidateNodeWorkspace(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &NodeValidator{Client: k8sClient}
	node := validNode()
	node.Spec.Workspace = pointer.String("ws1")
	assert.NilError(t, v.validateNodeWorkspace(context.Background(), node))

	missing := validNode()
	missing.Spec.Workspace = pointer.String("missing")
	assert.Assert(t, v.validateNodeWorkspace(context.Background(), missing) != nil)
}

// --- merged from scenarios_test.go ---

// TestClusterValidatorHandleBranches covers update and decode-error handler branches.
func TestClusterValidatorHandleBranches(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient, decoder: newDecoder(t)}

	oldCluster := validControlPlaneCluster()
	newCluster := validControlPlaneCluster()
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, newCluster, oldCluster))
	assert.Assert(t, resp.Allowed)

	// decode error path
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestNodeHandleBranches covers node handler update and decode-error branches.
func TestNodeHandleBranches(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gpuFlavor("flavor1")).Build()
	m := &NodeMutator{Client: k8sClient, decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Update, validNode(), validNode()))
	assert.Assert(t, resp.Allowed)

	v := &NodeValidator{Client: k8sClient, decoder: newDecoder(t)}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, validNode(), validNode()))
	assert.Assert(t, resp.Allowed)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestOpsJobValidatorHandleBranches covers ops job handler update and decode-error branches.
func TestOpsJobValidatorHandleBranches(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	v := &OpsJobValidator{Client: k8sClient, decoder: newDecoder(t)}
	job := opsJobWithDisplayName("job1", v1.OpsJobCDType)
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, job, job))
	assert.Assert(t, resp.Allowed)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestWorkspaceHandleDecodeError covers workspace handler decode-error branches.
func TestWorkspaceHandleDecodeError(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &WorkspaceMutator{Client: k8sClient, decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// richWorkspace builds a workspace that exercises gpu/manager/default mutation branches.
func richWorkspace() *v1.Workspace {
	ws := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec: v1.WorkspaceSpec{
			Cluster:     "cluster1",
			NodeFlavor:  "flavor1",
			Replica:     2,
			QueuePolicy: v1.QueueFifoPolicy,
			IsDefault:   true,
			Managers:    []string{"u1"},
			Volumes: []v1.WorkspaceVolume{
				{Type: v1.PFS, MountPath: "/pfs", StorageClass: "sc", Capacity: "100Gi", AccessMode: corev1.ReadWriteMany},
			},
		},
	}
	v1.SetLabel(ws, v1.ClusterIdLabel, "cluster1")
	v1.SetLabel(ws, v1.DisplayNameLabel, "my-ws")
	return ws
}

// TestWorkspaceRichMutateAndValidate covers gpu/manager/default workspace branches.
func TestWorkspaceRichMutateAndValidate(t *testing.T) {
	scheme := newScheme(t)
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	flavor := gpuFlavor("flavor1")
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, flavor, user).Build()

	m := &WorkspaceMutator{Client: k8sClient}
	assert.NilError(t, m.mutateOnCreation(context.Background(), richWorkspace()))

	v := &WorkspaceValidator{Client: k8sClient}
	assert.NilError(t, v.validateOnCreation(context.Background(), richWorkspace()))
}

// TestNodeRichMutate covers node label/subnet/flavor mutation branches.
func TestNodeRichMutate(t *testing.T) {
	scheme := newScheme(t)
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1"},
		Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{
			KubePodsSubnet: pointer.String("10.0.0.0/16"),
		}},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, gpuFlavor("flavor1")).Build()
	m := &NodeMutator{Client: k8sClient}
	node := validNode()
	node.Spec.Cluster = pointer.String("cluster1")
	v1.SetLabel(node, v1.NodeFlavorIdLabel, "flavor1")
	assert.Assert(t, m.mutateOnCreation(context.Background(), node))
	assert.Equal(t, v1.GetGpuResourceName(node), common.AmdGpu)
}

// TestWorkloadValidateServiceNodePort covers nodePort service validation branches.
func TestWorkloadValidateServiceNodePort(t *testing.T) {
	scheme := newScheme(t)
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Service: &v1.Service{
		Port: 80, TargetPort: 8080, NodePort: 30080,
		Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeNodePort,
	}}}
	assert.NilError(t, v.validateService(context.Background(), w))

	badType := &v1.Workload{Spec: v1.WorkloadSpec{Service: &v1.Service{
		Port: 80, TargetPort: 8080, Protocol: corev1.ProtocolTCP, ServiceType: "Bad",
	}}}
	assert.Assert(t, v.validateService(context.Background(), badType) != nil)
}

// A hostNetwork workload's Service targetPort may not take a host port that SaFE's own hostNetwork workloads
// bind, unless the workload is of a kind that binds it; the serving frontend port is left out, and an update
// that keeps the port is not checked again.
func TestWorkloadValidateServiceTargetPort(t *testing.T) {
	workload := func(kind string, targetPort int, hostNetwork bool) *v1.Workload {
		w := &v1.Workload{Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Version: common.DefaultVersion, Kind: kind},
			Resources:        []v1.WorkloadResource{{Replica: 1}},
			Service: &v1.Service{Port: 80, TargetPort: targetPort, Protocol: corev1.ProtocolTCP,
				ServiceType: corev1.ServiceTypeClusterIP},
		}}
		if hostNetwork {
			w.Spec.Resources[0].RdmaResource = "rdma/hca"
		}
		return w
	}

	for _, port := range []int{common.RayJobGcsServerPort, common.RayJobDashboardPort, common.RayJobMetricsPort,
		common.MonarchMeshPortNum} {
		err := validateServiceTargetPort(workload(common.PytorchJobKind, port, true), nil)
		assert.ErrorContains(t, err, fmt.Sprintf("targetPort %d", port))
	}
	assert.ErrorContains(t, validateServiceTargetPort(workload(common.DeploymentKind, common.RayJobMetricsPort, true), nil),
		common.RayJobKind)

	for name, w := range map[string]*v1.Workload{
		"another port":                  workload(common.PytorchJobKind, 9000, true),
		"no host network":               workload(common.PytorchJobKind, common.RayJobMetricsPort, false),
		"the serving frontend port":     workload(common.DeploymentKind, common.DynamoFrontendPort, true),
		"a RayJob on its own port":      workload(common.RayJobKind, common.RayJobDashboardPort, true),
		"a Monarch mesh on its port":    workload(common.MonarchMesh, common.MonarchMeshPortNum, true),
		"a Monarch job on its own port": workload(common.MonarchJob, common.MonarchMeshPortNum, true),
	} {
		assert.NilError(t, validateServiceTargetPort(w, nil), name)
	}
	noService := workload(common.PytorchJobKind, 0, true)
	noService.Spec.Service = nil
	assert.NilError(t, validateServiceTargetPort(noService, nil))

	// An update is checked only when it moves the workload onto the port or onto the host network.
	existing := workload(common.PytorchJobKind, common.RayJobMetricsPort, true)
	assert.NilError(t, validateServiceTargetPort(existing.DeepCopy(), existing), "an unchanged port stays editable")
	assert.Assert(t, validateServiceTargetPort(existing.DeepCopy(), workload(common.PytorchJobKind, 9000, true)) != nil,
		"a port changed onto a fixed one is refused")
	assert.Assert(t, validateServiceTargetPort(existing.DeepCopy(),
		workload(common.PytorchJobKind, common.RayJobMetricsPort, false)) != nil,
		"a workload moved onto the host network is checked")
}

// The webhook runs the target port check on every workload it admits: a hostNetwork workload is refused on a
// fixed host port and gets past the check on another.
func TestWorkloadValidateCommonChecksServiceTargetPort(t *testing.T) {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec: v1.WorkspaceSpec{Cluster: "cluster1", Replica: 10}}
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws).Build()}
	workload := func(targetPort int) *v1.Workload {
		w := validWorkload()
		w.Spec.Images = []string{"img:1"}
		w.Spec.EntryPoints = []string{"c2xlZXAgNjA="}
		w.Spec.Resources[0].RdmaResource = "rdma/hca"
		w.Spec.Service = &v1.Service{Port: 80, TargetPort: targetPort, Protocol: corev1.ProtocolTCP,
			ServiceType: corev1.ServiceTypeClusterIP}
		return w
	}
	err := v.validateCommon(context.Background(), workload(common.RayJobDashboardPort), nil)
	assert.ErrorContains(t, err, fmt.Sprintf("targetPort %d", common.RayJobDashboardPort))
	// Another port passes the check; a later check may still stop this minimal workload.
	err = v.validateCommon(context.Background(), workload(9000), nil)
	assert.Assert(t, err == nil || !strings.Contains(err.Error(), "targetPort"), "%v", err)
}

// TestWorkloadValidateWorkspaceQuota covers the quota-insufficient branch.
func TestWorkloadValidateWorkspaceQuota(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 0}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &WorkloadValidator{Client: k8sClient}
	w := validWorkload()
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 5, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}}
	assert.Assert(t, v.validateWorkspace(context.Background(), w) != nil)
}

// TestWorkloadValidateResourceEnoughWithFlavor covers per-node resource validation with a flavor.
func TestWorkloadValidateResourceEnoughWithFlavor(t *testing.T) {
	scheme := newScheme(t)
	flavor := gpuFlavor("flavor1")
	flavor.Spec.Gpu = nil
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
	v := &WorkloadValidator{Client: k8sClient}
	w := validWorkload()
	v1.SetLabel(w, v1.NodeFlavorIdLabel, "flavor1")
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "2Gi", SharedMemory: "1Gi", EphemeralStorage: "3Gi"}}
	assert.NilError(t, v.validateResourceEnough(context.Background(), w))
}

// TestWorkloadMutateSecretsClusterSecret covers the secret dedup branch.
func TestWorkloadMutateSecretsClusterSecret(t *testing.T) {
	scheme := newScheme(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec1", Namespace: common.PrimusSafeNamespace}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	m := &WorkloadMutator{Client: k8sClient}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Secrets: []v1.SecretEntity{
		{Id: "sec1"}, {Id: "sec1"}, {Id: "missing"},
	}}}
	m.mutateSecrets(context.Background(), w, nil)
	assert.Equal(t, len(w.Spec.Secrets), 1)
}

// TestWorkloadMutateRdmaResourceWithFlavor covers the rdma loop over gpu resources.
func TestWorkloadMutateRdmaResourceWithFlavor(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gpuFlavor("flavor1")).Build()
	m := &WorkloadMutator{Client: k8sClient}
	w := &v1.Workload{Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{
		{Replica: 2, CPU: "1", GPU: "8", Memory: "2Gi"},
	}}}
	v1.SetLabel(w, v1.NodeFlavorIdLabel, "flavor1")
	m.mutateRdmaResource(context.Background(), w)
	assert.Equal(t, w.Spec.Resources[0].RdmaResource, "")
}

// TestWorkspaceMutateScaleDownActual covers the scale-down node selection error branch.
func TestWorkspaceMutateScaleDownActual(t *testing.T) {
	scheme := newScheme(t)
	m := &WorkspaceMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	oldWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 3}}
	oldWs.Status.AvailableReplica = 3
	newWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 1}}
	// not enough nodes available -> error
	assert.Assert(t, m.mutateScaleDown(context.Background(), oldWs, newWs) != nil)
}

// --- merged from workload5_test.go ---

// TestWorkloadValidateCommonStepErrors covers each downstream validation return-error branch.
func TestWorkloadValidateCommonStepErrors(t *testing.T) {
	ctx := context.Background()
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c}

	// service error
	svc := fullValidWorkload()
	svc.Spec.Service = &v1.Service{Port: 0, TargetPort: 80, Protocol: corev1.ProtocolTCP, ServiceType: corev1.ServiceTypeClusterIP}
	assert.Assert(t, v.validateCommon(ctx, svc, nil) != nil)

	// health check error
	hc := fullValidWorkload()
	hc.Spec.Liveness = &v1.HealthCheck{Port: 80}
	assert.Assert(t, v.validateCommon(ctx, hc, nil) != nil)

	// resource exceeds flavor
	res := fullValidWorkload()
	res.Spec.Resources = []v1.WorkloadResource{{Replica: 1, CPU: "100", Memory: "2Gi", EphemeralStorage: "3Gi"}}
	assert.Assert(t, v.validateCommon(ctx, res, nil) != nil)

	// labels error
	lbl := fullValidWorkload()
	lbl.Spec.CustomerLabels = map[string]string{"Bad Key": "v"}
	assert.Assert(t, v.validateCommon(ctx, lbl, nil) != nil)

	// owner self-reference (a NotFound owner is intentionally tolerated per
	// issue #588, so use a self-referential owner to hit the error branch).
	owner := fullValidWorkload()
	v1.SetLabel(owner, v1.OwnerLabel, owner.Name)
	assert.Assert(t, v.validateCommon(ctx, owner, nil) != nil)
}

// TestWorkloadValidateCommonTemplateMissing covers the template-not-found branch.
func TestWorkloadValidateCommonTemplateMissing(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 100}}
	flavor := gpuFlavor("flavor1")
	flavor.Spec.Gpu = nil
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, flavor).Build()
	v := &WorkloadValidator{Client: c}
	w := fullValidWorkload()
	assert.Assert(t, v.validateCommon(context.Background(), w, nil) != nil)
}

// TestWorkloadValidateOnCreationCronJobs covers the cron job validation branch.
func TestWorkloadValidateOnCreationCronJobs(t *testing.T) {
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c}
	w := fullValidWorkload()
	w.Spec.CronJobs = []v1.CronJob{{Schedule: "", Action: v1.CronStart}}
	assert.Assert(t, v.validateOnCreation(context.Background(), w) != nil)
}

// TestWorkloadValidateOnUpdateBranches covers immutable and spec-change update branches.
func TestWorkloadValidateOnUpdateBranches(t *testing.T) {
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c}

	// immutable workspace change
	oldW := fullValidWorkload()
	newW := fullValidWorkload()
	newW.Spec.Workspace = "other"
	assert.Assert(t, v.validateOnUpdate(context.Background(), newW, oldW, false) != nil)

	// spec changed on dispatched workload
	oldD := fullValidWorkload()
	v1.SetAnnotation(oldD, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	newD := fullValidWorkload()
	v1.SetAnnotation(newD, v1.WorkloadDispatchedAnnotation, v1.TrueStr)
	newD.Spec.Resources = []v1.WorkloadResource{{Replica: 2, CPU: "2", Memory: "4Gi", EphemeralStorage: "5Gi"}}
	assert.Assert(t, v.validateOnUpdate(context.Background(), newD, oldD, false) != nil)
}

// TestWorkloadValidateOnUpdateCronJobs covers cron change validation on update.
func TestWorkloadValidateOnUpdateCronJobs(t *testing.T) {
	c := fullWorkloadEnvClient(t)
	v := &WorkloadValidator{Client: c}
	oldW := fullValidWorkload()
	newW := fullValidWorkload()
	newW.Spec.CronJobs = []v1.CronJob{{Schedule: "", Action: v1.CronStart}}
	assert.Assert(t, v.validateOnUpdate(context.Background(), newW, oldW, false) != nil)
}

// TestWorkloadValidateWorkspaceQuotaOk covers the quota sub-resource success branch.
func TestWorkloadValidateWorkspaceQuotaOk(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Replica: 0}}
	ws.Status.TotalResources = corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("100"),
		corev1.ResourceMemory:           resource.MustParse("1000Gi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("1000Gi"),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &WorkloadValidator{Client: c}
	w := validWorkload()
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "2Gi", EphemeralStorage: "3Gi"}}
	assert.NilError(t, v.validateWorkspace(context.Background(), w))
}

// TestWorkloadValidateExternalRefusesPrivileges rejects privileged / force-host-network
// submissions against an external workspace when the feature is enabled.
func TestWorkloadValidateExternalRefusesPrivileges(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-ext",
			Labels: map[string]string{v1.WorkspaceExternalLabel: "true"},
		},
		Spec: v1.WorkspaceSpec{Replica: 1, Cluster: "crusoe"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	v := &WorkloadValidator{Client: c}

	viper.Set("external_execution.enabled", true)
	t.Cleanup(func() { viper.Set("external_execution.enabled", false) })

	missingNtid := validWorkload()
	missingNtid.Spec.Workspace = "ws-ext"
	assert.ErrorContains(t, v.validateWorkspace(context.Background(), missingNtid), "log in via SSO")

	ok := validWorkload()
	ok.Spec.Workspace = "ws-ext"
	v1.SetAnnotation(ok, v1.UserAccountAnnotation, "jdoe")
	assert.NilError(t, v.validateWorkspace(context.Background(), ok))

	priv := validWorkload()
	priv.Spec.Workspace = "ws-ext"
	v1.SetAnnotation(priv, v1.UserAccountAnnotation, "jdoe")
	v1.SetAnnotation(priv, v1.WorkloadPrivilegedAnnotation, v1.TrueStr)
	assert.Assert(t, v.validateWorkspace(context.Background(), priv) != nil)

	hostNet := validWorkload()
	hostNet.Spec.Workspace = "ws-ext"
	v1.SetAnnotation(hostNet, v1.UserAccountAnnotation, "jdoe")
	v1.SetAnnotation(hostNet, v1.ForceHostNetworkAnnotation, v1.TrueStr)
	assert.Assert(t, v.validateWorkspace(context.Background(), hostNet) != nil)

	tolerateAll := validWorkload()
	tolerateAll.Spec.Workspace = "ws-ext"
	tolerateAll.Spec.IsTolerateAll = true
	v1.SetAnnotation(tolerateAll, v1.UserAccountAnnotation, "jdoe")
	assert.NilError(t, v.validateWorkspace(context.Background(), tolerateAll))

	fracCPU := validWorkload()
	fracCPU.Spec.Workspace = "ws-ext"
	fracCPU.Spec.Resources[0].CPU = "1500m"
	v1.SetAnnotation(fracCPU, v1.UserAccountAnnotation, "jdoe")
	assert.ErrorContains(t, v.validateWorkspace(context.Background(), fracCPU), "whole-core")
}

func TestWorkloadMutateExternalClearsTolerateAll(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-ext",
			Labels: map[string]string{v1.WorkspaceExternalLabel: "true"},
		},
		Spec: v1.WorkspaceSpec{Replica: 1, Cluster: "crusoe"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	m := &WorkloadMutator{Client: c}

	w := validWorkload()
	w.Spec.Workspace = "ws-ext"
	w.Spec.IsTolerateAll = true
	assert.NilError(t, m.mutateCommon(context.Background(), nil, w, ws))
	assert.Equal(t, w.Spec.IsTolerateAll, false)
}

func proxyAdmissionWorkload() *v1.Workload {
	w := validWorkload()
	w.Spec.Kind = common.CICDScaleRunnerSetKind
	w.Spec.Env = map[string]string{
		ResourcesEnv:  `{"replica":1,"cpu":"1","memory":"2Gi","ephemeralStorage":"3Gi"}`,
		EntrypointEnv: "echo example", ImageEnv: "example/runner:latest", common.GithubConfigUrl: "https://github.com/example",
	}
	return w
}

func proxyAdmissionSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-auth", Namespace: common.PrimusSafeNamespace,
			Labels:      map[string]string{v1.SecretTypeLabel: string(v1.SecretGeneral)},
			Annotations: map[string]string{v1.WorkspaceIdsAnnotation: `["ws1"]`}},
		Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"username": []byte("user"), "password": []byte("pass")},
	}
}

func proxyAdmissionClient(objects ...client.Object) client.WithWatch {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func admitCICDProxy(ctx context.Context, cli client.Client, w, old *v1.Workload) error {
	m := &WorkloadMutator{Client: cli, secretReader: cli}
	if err := m.mutateEnv(old, w); err != nil {
		return err
	}
	if err := m.mutateCICDProxyOptIn(ctx, old, w); err != nil {
		return err
	}
	v := &WorkloadValidator{Client: cli, secretReader: cli}
	return v.validateCICDScalingRunnerSet(ctx, w, old)
}

func TestWorkloadValidateCICDProxy_CreateAndUpdate(t *testing.T) {
	for _, update := range []bool{false, true} {
		for _, tc := range []struct {
			endpoint, secret string
			valid            bool
		}{
			{"http://proxy.example.com:3128", "", true}, {"http://proxy.example.com:8080", "proxy-auth", true},
			{"http://sample@example.com", "", false}, {"https://example.com/path", "", false},
		} {
			w := proxyAdmissionWorkload()
			var old *v1.Workload
			if update {
				old = w.DeepCopy()
			}
			w.Spec.Env[common.ProxyUrl], w.Spec.Env[common.ProxyCredentialSecret] = tc.endpoint, tc.secret
			err := admitCICDProxy(context.Background(), proxyAdmissionClient(proxyAdmissionSecret()), w, old)
			assert.Equal(t, err == nil, tc.valid)
			if !tc.valid {
				assert.Assert(t, !strings.Contains(err.Error(), tc.endpoint))
			}
		}
	}
}

func TestWorkloadValidateCICDProxy_SecretReference(t *testing.T) {
	cases := []struct {
		name   string
		change func(*corev1.Secret)
	}{
		{"deleting", func(s *corev1.Secret) {
			now := metav1.Now()
			s.DeletionTimestamp = &now
			s.Finalizers = []string{"example.com/hold"}
		}},
		{"wrong workspace", func(s *corev1.Secret) { s.Annotations[v1.WorkspaceIdsAnnotation] = `["other-workspace"]` }},
		{"wrong type", func(s *corev1.Secret) { s.Type = corev1.SecretTypeTLS }},
		{"wrong category", func(s *corev1.Secret) { s.Labels[v1.SecretTypeLabel] = string(v1.SecretImage) }},
		{"missing username", func(s *corev1.Secret) { delete(s.Data, "username") }},
		{"empty password", func(s *corev1.Secret) { s.Data["password"] = nil }},
		{"malformed binding", func(s *corev1.Secret) { s.Annotations[v1.WorkspaceIdsAnnotation] = "{" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secret := proxyAdmissionSecret()
			tc.change(secret)
			w := proxyAdmissionWorkload()
			w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
			w.Spec.Env[common.ProxyCredentialSecret] = secret.Name
			err := admitCICDProxy(context.Background(), proxyAdmissionClient(secret), w, nil)
			assert.ErrorContains(t, err, commonworkload.CICDProxySecretInvalid)
		})
	}
	for _, name := range []string{"workspace/proxy-auth", " proxy-auth", strings.Repeat("a", 254)} {
		w := proxyAdmissionWorkload()
		w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
		w.Spec.Env[common.ProxyCredentialSecret] = name
		assert.ErrorContains(t, admitCICDProxy(context.Background(), proxyAdmissionClient(), w, nil), "expected a Kubernetes Secret name")
	}
	w := proxyAdmissionWorkload()
	w.Spec.Env[common.ProxyCredentialSecret] = "proxy-auth"
	assert.ErrorContains(t, admitCICDProxy(context.Background(), proxyAdmissionClient(), w, nil), "requires a nonempty PROXY_URL")
	secret := proxyAdmissionSecret()
	secret.Name = strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	w.Spec.Env[common.ProxyCredentialSecret], w.Spec.Env[common.ProxyUrl] = secret.Name, "http://proxy.example.com:3128"
	assert.NilError(t, admitCICDProxy(context.Background(), proxyAdmissionClient(secret), w, nil))
}

func TestWorkloadValidateCICDProxy_LookupFailure(t *testing.T) {
	for _, lookupError := range []error{apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "proxy-auth"),
		apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "proxy-auth", fmt.Errorf("denied")), context.DeadlineExceeded} {
		cli := interceptor.NewClient(proxyAdmissionClient(), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return lookupError
		}})
		w := proxyAdmissionWorkload()
		w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
		w.Spec.Env[common.ProxyCredentialSecret] = "proxy-auth"
		err := admitCICDProxy(context.Background(), cli, w, nil)
		if apierrors.IsNotFound(lookupError) {
			assert.ErrorContains(t, err, commonworkload.CICDProxySecretMissing)
		} else {
			assert.ErrorContains(t, err, commonworkload.CICDProxySecretUnavailable)
		}
	}
}

func TestWorkloadValidateCICDProxy_StatusAfterSecretDeletion(t *testing.T) {
	w := proxyAdmissionWorkload()
	w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
	w.Spec.Env[common.ProxyCredentialSecret] = "proxy-auth"
	assert.NilError(t, admitCICDProxy(context.Background(), proxyAdmissionClient(proxyAdmissionSecret()), w, nil))
	old := w.DeepCopy()
	w.Status.Phase, w.Status.Message = v1.WorkloadFailed, "registration failed"
	cli := proxyAdmissionClient()
	assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
	old = w.DeepCopy()
	v1.SetAnnotation(w, "example.com/note", "metadata")
	assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
	w.Spec.Priority++
	assert.ErrorContains(t, admitCICDProxy(context.Background(), cli, w, old), commonworkload.CICDProxySecretMissing)
}

func TestWorkloadMutateCICDProxy_KeysAndRemoval(t *testing.T) {
	m := &WorkloadMutator{}
	w := proxyAdmissionWorkload()
	w.Spec.Env[" PROXY_URL "] = "http://sample@example.com"
	assert.NilError(t, m.mutateEnv(nil, w))
	assert.ErrorContains(t, m.mutateCICDProxyOptIn(context.Background(), nil, w), "userinfo is not allowed")
	w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
	w.Spec.Env[" PROXY_URL "] = ""
	assert.ErrorContains(t, m.mutateEnv(nil, w), "multiple keys")
	delete(w.Spec.Env, " PROXY_URL ")
	old := w.DeepCopy()
	delete(w.Spec.Env, common.ProxyUrl)
	assert.NilError(t, m.mutateEnv(old, w))
	assert.DeepEqual(t, v1.GetEnvToBeRemoved(w), []string{common.ProxyUrl})
}

func TestCICDProxyOptIn_Admission(t *testing.T) {
	cli := proxyAdmissionClient()
	for _, key := range append(commonworkload.CICDProxyEnvKeys(), "") {
		w := proxyAdmissionWorkload()
		if key != "" {
			w.Spec.Env[key] = ""
		}
		assert.NilError(t, admitCICDProxy(context.Background(), cli, w, nil))
		assert.Equal(t, commonworkload.IsCICDProxyManaged(w), key != "")
	}
	w := proxyAdmissionWorkload()
	w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
	old := w.DeepCopy()
	w.Spec.Priority++
	assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
	assert.Assert(t, !commonworkload.IsCICDProxyManaged(w))
	old = w.DeepCopy()
	w.Spec.Env[common.ProxyUrl] = "http://new-proxy.example.com:3128"
	assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
	assert.Assert(t, commonworkload.IsCICDProxyManaged(w))
	old = w.DeepCopy()
	delete(w.Spec.Env, common.ProxyUrl)
	assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
	assert.Assert(t, commonworkload.IsCICDProxyManaged(w))
	legacy := proxyAdmissionWorkload()
	legacy.Spec.Env[common.ProxyUrl] = "arbitrary legacy string"
	unchanged := legacy.DeepCopy()
	unchanged.Status.Message = "pending"
	assert.NilError(t, admitCICDProxy(context.Background(), cli, unchanged, legacy))
	assert.Assert(t, !commonworkload.IsCICDProxyManaged(unchanged))
	removed := legacy.DeepCopy()
	delete(removed.Spec.Env, common.ProxyUrl)
	assert.NilError(t, admitCICDProxy(context.Background(), cli, removed, legacy))
	assert.Assert(t, commonworkload.IsCICDProxyManaged(removed))
}

func TestCICDProxyOptIn_ReservedMarker(t *testing.T) {
	cli := proxyAdmissionClient()
	for _, wasManaged := range []bool{false, true} {
		old := proxyAdmissionWorkload()
		if wasManaged {
			v1.SetAnnotation(old, v1.CICDProxyManagedAnnotation, v1.TrueStr)
		}
		w := old.DeepCopy()
		if wasManaged {
			v1.RemoveAnnotation(w, v1.CICDProxyManagedAnnotation)
		} else {
			v1.SetAnnotation(w, v1.CICDProxyManagedAnnotation, v1.TrueStr)
		}
		assert.ErrorContains(t, validateCICDProxyAdmission(context.Background(), cli, cli, w, old), "reserved admission marker")
		assert.NilError(t, admitCICDProxy(context.Background(), cli, w, old))
		assert.Equal(t, commonworkload.IsCICDProxyManaged(w), wasManaged)
	}
}

func TestCICDEphemeralRunnerProxy_RejectsOverrides(t *testing.T) {
	parent := proxyAdmissionWorkload()
	parent.UID = "parent-uid"
	parent.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
	v1.SetAnnotation(parent, v1.CICDProxyManagedAnnotation, v1.TrueStr)
	child := validWorkload()
	child.Spec.Kind = common.CICDEphemeralRunnerKind
	child.Spec.Env = map[string]string{common.ScaleRunnerSetID: parent.Name}
	child.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1.SchemeGroupVersion.String(), Kind: v1.WorkloadKind, Name: parent.Name, UID: parent.UID, Controller: pointer.Bool(true)}}
	cli := proxyAdmissionClient(parent)
	assert.NilError(t, validateCICDProxyAdmission(context.Background(), cli, cli, child, nil))
	child.Spec.Env[common.ProxyUrl] = "http://different.example.com:3128"
	assert.ErrorContains(t, validateCICDProxyAdmission(context.Background(), cli, cli, child, nil), "must match the owning scale set")
}

func TestCICDEphemeralRunnerWithoutProxy_DoesNotRequireOwner(t *testing.T) {
	cli := proxyAdmissionClient()

	for _, proxyEnv := range []map[string]string{
		{},
		{common.ProxyUrl: "", common.NoProxy: ""},
		{common.NoProxy: "localhost"},
	} {
		child := validWorkload()
		child.Spec.Kind = common.CICDEphemeralRunnerKind
		child.Spec.Env = map[string]string{common.ScaleRunnerSetID: "unresolved-scale-set"}
		for key, value := range proxyEnv {
			child.Spec.Env[key] = value
		}
		assert.NilError(t, validateCICDProxyAdmission(context.Background(), cli, cli, child, nil))
	}
}

// An idle role that is not a declared service role would silently do nothing,
// and naming the frontend suggests the setting applies there when it does not.
func TestWorkloadValidateInferaIdleRoles(t *testing.T) {
	v := &WorkloadValidator{}
	pd := func(idle string) *v1.Workload {
		w := dynamoWorkload(common.InferaDeploymentKind, "sglang", common.DynamoKVBackendNixl,
			"frontend,prefill,decode", 3)
		v1.SetAnnotation(w, v1.InferaIdleRolesAnnotation, idle)
		return w
	}

	assert.NilError(t, v.validateInferaDeployment(pd("prefill,decode")))
	assert.NilError(t, v.validateInferaDeployment(pd("")))
	assert.Assert(t, v.validateInferaDeployment(pd("worker")) != nil,
		"a role outside service-roles must be rejected, not silently ignored")
	assert.Assert(t, v.validateInferaDeployment(pd("frontend")) != nil,
		"the frontend gets no readiness probe injected anyway")
}

// A readiness port in the shared env reaches every worker, so two worker slots
// co-located on one hostNetwork node would contend for it.
func TestWorkloadValidateInferaSharedReadinessPort(t *testing.T) {
	withEnv := func(roles string, n int, port string, hostNetwork bool) *v1.Workload {
		w := dynamoWorkload(common.InferaDeploymentKind, "sglang", common.DynamoKVBackendNixl, roles, n)
		w.Spec.Env = map[string]string{common.InferaReadinessPortEnv: port}
		if hostNetwork {
			for i := range w.Spec.Resources {
				w.Spec.Resources[i].RdmaResource = "1"
			}
		}
		return w
	}
	pd := func(port string, hostNetwork bool) *v1.Workload {
		return withEnv("frontend,prefill,decode", 3, port, hostNetwork)
	}

	assert.NilError(t, validateInferaSharedReadinessPort(withEnv("frontend,worker", 2, "31000", true), nil),
		"a single worker slot may take a shared port")
	assert.Assert(t, validateInferaSharedReadinessPort(pd("31000", true), nil) != nil,
		"prefill and decode on hostNetwork would share one node port")
	assert.NilError(t, validateInferaSharedReadinessPort(pd("31000", false), nil),
		"pods with their own network namespace do not contend for the port")
	assert.NilError(t, validateInferaSharedReadinessPort(pd("31000", true), pd("31000", true)),
		"an update that keeps the value leaves an existing workload updatable")
	assert.Assert(t, validateInferaSharedReadinessPort(pd("32000", true), pd("31000", true)) != nil,
		"changing the value is checked like a create")
}

// newEphemeralRunnerStorageFixture builds an AutoscalingRunnerSet parent and an
// EphemeralRunner child the way runner-proxy submits it through the apiserver: the
// child names its parent in SCALE_RUNNER_SET_ID and arrives with the apiserver's
// default workspace storage annotation (true).
func newEphemeralRunnerStorageFixture(parentStorage string) (*v1.Workspace, *v1.Workload, *v1.Workload) {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "cluster1"}}
	parent := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "ars-1", UID: "ars-uid-1"},
		Spec: v1.WorkloadSpec{
			Workspace:        "ws1",
			GroupVersionKind: v1.GroupVersionKind{Kind: common.CICDScaleRunnerSetKind, Version: "v1"},
			Resources:        []v1.WorkloadResource{wlResource()},
		},
	}
	v1.SetLabel(parent, v1.ClusterIdLabel, "cluster1")
	if parentStorage != "" {
		v1.SetAnnotation(parent, v1.UseWorkspaceStorageAnnotation, parentStorage)
	}
	child := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "runner-1"},
		Spec: v1.WorkloadSpec{
			Workspace:        "ws1",
			GroupVersionKind: v1.GroupVersionKind{Kind: common.CICDEphemeralRunnerKind, Version: "v1"},
			Resources:        []v1.WorkloadResource{wlResource()},
			Env:              map[string]string{common.ScaleRunnerSetID: parent.Name},
		},
	}
	v1.SetAnnotation(child, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	return ws, parent, child
}

// TestWorkloadMutateEphemeralRunnerInheritsWorkspaceStorage verifies that a CI job
// created by runner-proxy takes the workspace storage setting of its scale set
// instead of the apiserver default.
func TestWorkloadMutateEphemeralRunnerInheritsWorkspaceStorage(t *testing.T) {
	tests := []struct {
		name          string
		parentStorage string
		want          string
	}{
		{name: "parent false gives child false", parentStorage: "false", want: "false"},
		{name: "parent true gives child true", parentStorage: v1.TrueStr, want: v1.TrueStr},
		{name: "parent without the annotation keeps the child default", parentStorage: "", want: v1.TrueStr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, parent, child := newEphemeralRunnerStorageFixture(tt.parentStorage)
			m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
			assert.NilError(t, m.mutateOnCreation(context.Background(), child))
			owner := metav1.GetControllerOf(child)
			assert.Assert(t, owner != nil && owner.Name == parent.Name)
			assert.Equal(t, v1.GetAnnotation(child, v1.UseWorkspaceStorageAnnotation), tt.want)
		})
	}
}

// TestWorkloadMutateEphemeralRunnerWorkspaceStorageUnresolvedParent verifies that a
// child whose SCALE_RUNNER_SET_ID does not resolve to a matching scale set keeps its
// own setting, and that one without any setting still gets the default.
func TestWorkloadMutateEphemeralRunnerWorkspaceStorageUnresolvedParent(t *testing.T) {
	// The named parent lives in another workspace, so it is not trusted.
	ws, parent, child := newEphemeralRunnerStorageFixture("false")
	parent.Spec.Workspace = "ws2"
	// The child carries its own Docker in Pod value, which admission needs from such a child.
	v1.SetAnnotation(child, v1.WorkloadDockerInPodAnnotation, "false")
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
	assert.NilError(t, m.mutateOnCreation(context.Background(), child))
	assert.Equal(t, v1.GetAnnotation(child, v1.UseWorkspaceStorageAnnotation), v1.TrueStr)

	// No parent at all and no annotation: the existing default applies.
	ws, _, child = newEphemeralRunnerStorageFixture("false")
	v1.RemoveAnnotation(child, v1.UseWorkspaceStorageAnnotation)
	v1.SetAnnotation(child, v1.WorkloadDockerInPodAnnotation, "false")
	m = &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws).Build()}
	assert.NilError(t, m.mutateOnCreation(context.Background(), child))
	assert.Equal(t, v1.GetAnnotation(child, v1.UseWorkspaceStorageAnnotation), v1.TrueStr)
}

// TestValidateEphemeralStorageLimit verifies an ephemeralStorageLimit must be a
// positive quantity no smaller than ephemeralStorage, and that it is optional.
func TestValidateEphemeralStorageLimit(t *testing.T) {
	r := wlResource()
	r.EphemeralStorageLimit = "100Gi"
	assert.NilError(t, validateResource(&r, "ws1"))

	r.EphemeralStorageLimit = r.EphemeralStorage
	assert.NilError(t, validateResource(&r, "ws1"))

	r.EphemeralStorageLimit = "1Gi"
	err := validateResource(&r, "ws1")
	assert.ErrorContains(t, err, "smaller than the ephemeralStorage")

	r.EphemeralStorageLimit = "lots"
	assert.ErrorContains(t, validateResource(&r, "ws1"), "invalid ephemeralStorageLimit")

	r.EphemeralStorageLimit = "0"
	assert.ErrorContains(t, validateResource(&r, "ws1"), "must be positive")
}

// TestValidateResourceEnoughEphemeralStorageLimit verifies the limit, like the
// request, may not exceed the per-node maximum ephemeral storage.
func TestValidateResourceEnoughEphemeralStorageLimit(t *testing.T) {
	commonconfig.SetValue("workload.max_ephemeral_store_percent", "0.5")
	defer commonconfig.SetValue("workload.max_ephemeral_store_percent", "0")
	nf := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "amd-cpu"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("32")},
			Memory: resource.MustParse("256Gi"),
			ExtendResources: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceEphemeralStorage: resource.MustParse("400Gi"),
			},
		},
	}
	res := &v1.WorkloadResource{CPU: "1", Memory: "2Gi", EphemeralStorage: "20Gi",
		EphemeralStorageLimit: "100Gi", Replica: 1}
	assert.NilError(t, validateResourceEnough(nf, res))

	res.EphemeralStorageLimit = "300Gi"
	assert.ErrorContains(t, validateResourceEnough(nf, res), "Resource limit exceeds maximum available")
}

func TestScaleQuotaCountsTheTeamMembers(t *testing.T) {
	commonconfig.SetValue("auth.mode", "external")
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")
	scheme := newScheme(t)
	qos := policytest.Quota{Workspace: "c1", Teams: map[string]v1.ResourceCap{
		"infra": {GPU: "8"},
	}}
	teamUser := func(name string) *v1.User {
		user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}}
		v1.SetAnnotation(user, v1.ScimTeamsAnnotation, `["infra"]`)
		return user
	}
	mate := scaleQuotaWorkload("mate", "6", true)
	mate.Labels[v1.UserIdLabel] = "bob"
	mine := scaleQuotaWorkload("mine", "1", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policytest.WithQuota([]client.Object{teamUser("alice"), teamUser("bob"), mate, mine}, qos)...).Build()
	v := &WorkloadValidator{Client: c}
	ctx := context.Background()

	if err := v.validateScaleQuota(ctx, scaleQuotaWorkload("mine", "4", true), mine, true); err == nil {
		t.Fatal("a scale past the team total must be rejected")
	}
	assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("mine", "2", true), mine, true))
}
