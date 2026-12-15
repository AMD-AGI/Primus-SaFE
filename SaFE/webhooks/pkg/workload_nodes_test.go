/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"gotest.tools/assert"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/policytest"
)

// nodeCapClient returns the workload environment with a flavor mi of 8 GPUs per node, and, when
// bound, a config of ws1 that binds a policy capping one workload at 4 nodes.
func nodeCapClient(t *testing.T, bound bool) client.Client {
	c := fullWorkloadEnvClient(t)
	objects := []client.Object{gpuFlavor("mi")}
	if bound {
		four := 4
		objects = append(objects,
			&v1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "spur-4-nodes"},
				Spec:       v1.PolicySpec{Rules: v1.PolicyRules{WorkloadMaxNodes: &four}},
			},
			&v1.PolicyConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, "ws1")},
				Spec: v1.PolicyConfigSpec{
					Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws1"},
					AllOf:  &v1.PolicyBindings{Default: []string{"spur-4-nodes"}},
				},
			})
	}
	for _, object := range objects {
		if err := c.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// gpuJob returns a PyTorchJob of one master and workers, each pod asking for gpus cards.
func gpuJob(workers int, gpus string) *v1.Workload {
	pod := v1.WorkloadResource{Replica: 1, CPU: "1", Memory: "1Gi", GPU: gpus, GPUName: common.AmdGpu, EphemeralStorage: "3Gi"}
	worker := pod
	worker.Replica = workers
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "job"},
		Spec: v1.WorkloadSpec{
			Workspace:        "ws1",
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"},
			Resources:        []v1.WorkloadResource{pod, worker},
		},
	}
	v1.SetLabel(w, v1.NodeFlavorIdLabel, "mi")
	v1.SetLabel(w, v1.UserIdLabel, "alice")
	v1.SetLabel(w, v1.ClusterIdLabel, "cluster1")
	v1.SetLabel(w, v1.DisplayNameLabel, "job")
	return w
}

func TestScaleQuotaCountsBookedAndReclaimingWork(t *testing.T) {
	qos := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "c1"},
		Spec:       v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}},
	}
	booking := &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler, ProvisioningRequest: "pr"}
	booked := scaleQuotaWorkload("booked", "4", false)
	booked.CreationTimestamp = metav1.Now()
	booked.Status.ExternalExecution = booking.DeepCopy()
	ended := scaleQuotaWorkload("ended", "4", true)
	ended.Status.Phase = v1.WorkloadFailed
	ended.Status.ExternalExecution = booking.DeepCopy()
	mine := scaleQuotaWorkload("mine", "1", true)
	ctx := context.Background()

	for _, held := range []*v1.Workload{booked, ended} {
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(policytest.FromQos(t, newScheme(t), qos, held, mine.DeepCopy())...).Build()
		v := &WorkloadValidator{Client: c}
		if err := v.validateScaleQuota(ctx, scaleQuotaWorkload("mine", "5", true), mine, true); err == nil {
			t.Fatalf("%s holds a booking and counts toward the ceiling", held.Name)
		}
		assert.NilError(t, v.validateScaleQuota(ctx, scaleQuotaWorkload("mine", "4", true), mine, true))
	}
}

func TestWorkloadNodesWithinThePolicy(t *testing.T) {
	v := &WorkloadValidator{Client: nodeCapClient(t, true)}
	ctx := context.Background()
	assert.NilError(t, v.validateWorkloadNodes(ctx, gpuJob(3, "8")))
	assert.NilError(t, v.validateWorkloadNodes(ctx, gpuJob(7, "4")))

	err := v.validateWorkloadNodes(ctx, gpuJob(4, "8"))
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
	assert.Assert(t, strings.Contains(err.Error(), "Policy spur-4-nodes allows at most 4 nodes per workload"), err)

	// 30 cards, but two 5-card pods never share a node of 8.
	err = v.validateWorkloadNodes(ctx, gpuJob(5, "5"))
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
}

// An external workspace may request the whole flavor. The CPU and memory reserve stays on a native workspace.
func TestExternalFlavorKeepsNodeReserveOff(t *testing.T) {
	viper.Set("workspace.cpu_reserve_percent", 0.1)
	viper.Set("workspace.mem_reserve_percent", 0.2)
	t.Cleanup(func() {
		viper.Set("workspace.cpu_reserve_percent", nil)
		viper.Set("workspace.mem_reserve_percent", nil)
	})
	one := 1
	flavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "mi355x"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: resource.MustParse("100")},
			Memory: resource.MustParse("100Gi"),
		},
	}
	workspace := func(name string, external bool) *v1.Workspace {
		ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if external {
			ws.Labels = map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}
		}
		return ws
	}
	policy := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: "one-node"},
		Spec:       v1.PolicySpec{Rules: v1.PolicyRules{WorkloadMaxNodes: &one}},
	}
	config := func(name string) *v1.PolicyConfig {
		return &v1.PolicyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, name)},
			Spec: v1.PolicyConfigSpec{
				Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: name},
				AllOf:  &v1.PolicyBindings{Default: []string{"one-node"}},
			},
		}
	}
	job := func(name, cpu string, replica int) *v1.Workload {
		w := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "job"},
			Spec: v1.WorkloadSpec{
				Workspace:        name,
				GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"},
				Resources:        []v1.WorkloadResource{{Replica: replica, CPU: cpu, Memory: "1Gi"}},
			},
		}
		v1.SetLabel(w, v1.NodeFlavorIdLabel, flavor.Name)
		v1.SetLabel(w, v1.UserIdLabel, "alice")
		return w
	}
	clientFor := func(name string, external bool) client.Client {
		return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(
			flavor.DeepCopy(), workspace(name, external), policy.DeepCopy(), config(name)).Build()
	}

	ctx := context.Background()
	external := &WorkloadValidator{Client: clientFor("ext", true)}
	assert.NilError(t, external.validateResourceEnough(ctx, job("ext", "100", 1)))
	assert.NilError(t, external.validateWorkloadNodes(ctx, job("ext", "50", 2)))
	assert.Assert(t, external.validateResourceEnough(ctx, job("ext", "101", 1)) != nil)

	native := &WorkloadValidator{Client: clientFor("native", false)}
	assert.Assert(t, native.validateResourceEnough(ctx, job("native", "100", 1)) != nil)
	err := native.validateWorkloadNodes(ctx, job("native", "50", 2))
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
}

func TestWorkloadNodesWithoutThePolicy(t *testing.T) {
	v := &WorkloadValidator{Client: nodeCapClient(t, false)}
	assert.NilError(t, v.validateWorkloadNodes(context.Background(), gpuJob(15, "8")))
}

func TestWorkloadNodesOnUpdateOnlyWhenResourcesChange(t *testing.T) {
	v := &WorkloadValidator{Client: nodeCapClient(t, true)}
	ctx := context.Background()
	old := gpuJob(3, "8")
	grown := gpuJob(4, "8")
	err := v.validateOnUpdate(ctx, grown, old, false)
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
	assert.Assert(t, strings.Contains(err.Error(), "nodes per workload"), err)

	big := gpuJob(4, "8")
	assert.NilError(t, v.validateOnUpdate(ctx, big, gpuJob(4, "8"), false))
}

func TestWorkloadNodesOnUpdateWhenNodeSpreadTurnsOn(t *testing.T) {
	v := &WorkloadValidator{Client: nodeCapClient(t, true)}
	ctx := context.Background()
	old := gpuJob(4, "4")
	spread := gpuJob(4, "4")
	v1.SetAnnotation(spread, v1.RequireNodeSpreadAnnotation, v1.TrueStr)
	err := v.validateOnUpdate(ctx, spread, old, false)
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
	assert.Assert(t, strings.Contains(err.Error(), "nodes per workload"), err)
}

func TestRejectedNodeUpdateKeepsNoScaleReservation(t *testing.T) {
	ctx := context.Background()
	c := nodeCapClient(t, true)
	assert.NilError(t, c.Create(ctx, &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-64"},
		Spec:       v1.PolicySpec{Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "64"}}},
	}))
	cfg := &v1.PolicyConfig{}
	assert.NilError(t, c.Get(ctx, client.ObjectKey{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, "ws1")}, cfg))
	cfg.Spec.AllOf.Default = append(cfg.Spec.AllOf.Default, "gpu-64")
	assert.NilError(t, c.Update(ctx, cfg))
	v := &WorkloadValidator{Client: c}
	old := gpuJob(3, "8")
	v1.SetLabel(old, v1.WorkspaceIdLabel, "ws1")
	v1.SetAnnotation(old, v1.WorkloadScheduledAnnotation, v1.TrueStr)
	grown := old.DeepCopy()
	grown.Spec.Resources[1].Replica = 4

	err := v.validateOnUpdate(ctx, grown, old, false)
	assert.Assert(t, commonerrors.IsBadRequest(err), err)
	assert.Assert(t, strings.Contains(err.Error(), "nodes per workload"), err)
	assert.Equal(t, len(v.scaleReserved), 0)
}

func TestScaleQuotaOfARunningGangCountsLaterBookings(t *testing.T) {
	qos := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "c1"},
		Spec:       v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}},
	}
	booking := &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler, ProvisioningRequest: "pr"}
	later := scaleQuotaWorkload("later", "4", false)
	later.CreationTimestamp = metav1.Now()
	later.Status.ExternalExecution = booking.DeepCopy()
	mine := scaleQuotaWorkload("mine", "1", true)
	mine.Status.ExternalExecution = booking.DeepCopy()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(policytest.FromQos(t, newScheme(t), qos, later, mine.DeepCopy())...).Build()
	v := &WorkloadValidator{Client: c}

	grown := scaleQuotaWorkload("mine", "5", true)
	grown.Status.ExternalExecution = booking.DeepCopy()
	err := v.validateScaleQuota(context.Background(), grown, mine, true)
	assert.Assert(t, commonerrors.IsBadRequest(err), "a running gang keeps its request name and still counts later bookings: %v", err)
}
