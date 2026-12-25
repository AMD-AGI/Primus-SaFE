/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	testifyassert "github.com/stretchr/testify/assert"

	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/lib/pq"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

func genMockWorkload(clusterId, workspaceId string) *v1.Workload {
	return &v1.Workload{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.WorkloadKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName("workload"),
			Labels: map[string]string{
				v1.WorkspaceIdLabel: workspaceId,
				v1.ClusterIdLabel:   clusterId,
				v1.DisplayNameLabel: "test-workload",
			},
			Annotations: map[string]string{
				v1.MainContainerAnnotation:      "main",
				v1.WorkloadDispatchedAnnotation: "",
			},
			CreationTimestamp: metav1.NewTime(time.Now()),
		},
		Spec: v1.WorkloadSpec{
			Workspace:   workspaceId,
			MaxRetry:    3,
			Priority:    1,
			Images:      []string{"image"},
			EntryPoints: []string{"sh -c test.sh"},
			GroupVersionKind: v1.GroupVersionKind{
				Group:   "kubeflow.org",
				Version: "v1",
				Kind:    "PyTorchJob",
			},
			Resources: []v1.WorkloadResource{{
				Replica: 2,
				CPU:     "16",
				GPU:     "4",
				GPUName: common.AmdGpu,
				Memory:  "1Gi",
			}},
		},
		Status: v1.WorkloadStatus{
			Phase: v1.WorkloadRunning,
		},
	}
}

// Test_modifyWorkload_UpdateResources tests updating workload resources
func Test_modifyWorkload_UpdateResources(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)

	newCPU := "32"
	newMemory := "64Gi"
	newGPU := "8"
	newReplica := 4

	req := &view.PatchWorkloadRequest{
		Resources: &[]v1.WorkloadResource{{
			CPU:     newCPU,
			Memory:  newMemory,
			GPU:     newGPU,
			Replica: newReplica,
		}},
	}

	err := applyWorkloadPatch(workload, req)
	assert.NilError(t, err)
	assert.Equal(t, len(workload.Spec.Resources), 1)
	assert.Equal(t, workload.Spec.Resources[0].CPU, "32")
	assert.Equal(t, workload.Spec.Resources[0].Memory, "64Gi")
	assert.Equal(t, workload.Spec.Resources[0].GPU, "8")
	assert.Equal(t, workload.Spec.Resources[0].Replica, 4)
}

// Test_modifyWorkload_UpdateImage tests updating workload image
func Test_modifyWorkload_UpdateImage(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Images = []string{"old-image:v1"}

	newImage := "new-image:v2"
	req := &view.PatchWorkloadRequest{
		Images: &[]string{newImage},
	}

	err := applyWorkloadPatch(workload, req)
	assert.NilError(t, err)
	assert.Equal(t, len(workload.Spec.Images), 1)
	assert.Equal(t, workload.Spec.Images[0], "new-image:v2")
}

// Test_modifyWorkload_UpdateMultipleFields tests updating multiple fields at once
func Test_modifyWorkload_UpdateMultipleFields(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)

	newPriority := 10
	newCPU := "64"
	newImage := "updated-image:latest"
	newDesc := "updated description"
	newTimeout := 7200

	req := &view.PatchWorkloadRequest{
		Priority: &newPriority,
		Resources: &[]v1.WorkloadResource{{
			CPU: newCPU,
		}},
		Images:      &[]string{newImage},
		Description: &newDesc,
		Timeout:     &newTimeout,
	}

	err := applyWorkloadPatch(workload, req)
	assert.NilError(t, err)
	assert.Equal(t, workload.Spec.Priority, 10)
	assert.Equal(t, len(workload.Spec.Resources), 1)
	assert.Equal(t, workload.Spec.Resources[0].CPU, "64")
	assert.Equal(t, len(workload.Spec.Images), 1)
	assert.Equal(t, workload.Spec.Images[0], "updated-image:latest")
	assert.Equal(t, v1.GetDescription(workload), "updated description")
	assert.Equal(t, *workload.Spec.Timeout, 7200)
}

// Test_modifyWorkload_ReplicaWithSpecifiedNodes tests that replica update fails with specified nodes
func Test_modifyWorkload_ReplicaWithSpecifiedNodes(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.CustomerLabels = map[string]string{
		v1.K8sHostName: "node1 node2",
	}

	newReplica := 5
	req := &view.PatchWorkloadRequest{
		Resources: &[]v1.WorkloadResource{{
			Replica: newReplica,
		}},
	}

	err := applyWorkloadPatch(workload, req)
	assert.Assert(t, err != nil, "Should return error when updating replica with specified nodes")
}

// Test_genCustomerLabelsByNodes tests generating customer labels from node list
func Test_genCustomerLabelsByNodes(t *testing.T) {
	workload := genMockWorkload("cluster1", "workspace1")

	// Test with specified nodes
	nodes := []string{"node1", "node2", "node3"}
	genCustomerLabelsByNodes(workload, nodes, v1.K8sHostName)

	assert.Assert(t, workload.Spec.CustomerLabels != nil)
	assert.Equal(t, workload.Spec.CustomerLabels[v1.K8sHostName], "node1 node2 node3")

	// Test with empty node list
	workload2 := genMockWorkload("cluster1", "workspace1")
	genCustomerLabelsByNodes(workload2, []string{}, v1.K8sHostName)
	assert.Equal(t, len(workload2.Spec.CustomerLabels), 0)

	// Test with excluded nodes
	workload3 := genMockWorkload("cluster1", "workspace1")
	excludedNodes := []string{"bad-node1", "bad-node2"}
	genCustomerLabelsByNodes(workload3, excludedNodes, common.ExcludedNodes)
	assert.Equal(t, workload3.Spec.CustomerLabels[common.ExcludedNodes], "bad-node1 bad-node2")
}

// Test_generateWorkloadNodesAffinity tests which nodesAffinity value reaches the workload annotation
// and which node lists reach the customer labels.
func Test_generateWorkloadNodesAffinity(t *testing.T) {
	controlPlane := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane", Labels: map[string]string{common.KubernetesControlPlane: ""}},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}},
	}
	h := &Handler{Client: ctrlruntimefake.NewClientBuilder().WithObjects(controlPlane).Build()}

	required, preferred := common.NodesAffinityRequired, common.NodesAffinityPreferred
	tests := []struct {
		name         string
		specified    []string
		excluded     []string
		affinity     *string
		wantAffinity string
		wantLabels   map[string]string
	}{
		{
			name:         "no node lists: the value is ignored",
			affinity:     &preferred,
			wantAffinity: "",
		},
		{
			name:         "specified nodes default to required",
			specified:    []string{"node-c"},
			wantAffinity: common.NodesAffinityRequired,
			wantLabels:   map[string]string{common.SpecifiedNodes: "node-c"},
		},
		{
			name:         "specified nodes preferred",
			specified:    []string{"node-c"},
			affinity:     &preferred,
			wantAffinity: common.NodesAffinityPreferred,
			wantLabels:   map[string]string{common.SpecifiedNodes: "node-c"},
		},
		{
			name:         "excluded nodes alone without a value stay hard",
			excluded:     []string{"node-a", "node-b"},
			wantAffinity: "",
			wantLabels:   map[string]string{common.ExcludedNodes: "node-a node-b"},
		},
		{
			name:         "excluded nodes alone required",
			excluded:     []string{"node-a", "node-b"},
			affinity:     &required,
			wantAffinity: common.NodesAffinityRequired,
			wantLabels:   map[string]string{common.ExcludedNodes: "node-a node-b"},
		},
		{
			name:         "excluded nodes alone preferred",
			excluded:     []string{"node-a", "node-b"},
			affinity:     &preferred,
			wantAffinity: common.NodesAffinityPreferred,
			wantLabels:   map[string]string{common.ExcludedNodes: "node-a node-b"},
		},
		{
			name:         "required specified nodes ignore excluded nodes",
			specified:    []string{"node-c"},
			excluded:     []string{"node-a"},
			wantAffinity: common.NodesAffinityRequired,
			wantLabels:   map[string]string{common.SpecifiedNodes: "node-c"},
		},
		{
			name:         "preferred specified nodes keep excluded nodes",
			specified:    []string{"node-c"},
			excluded:     []string{"node-a"},
			affinity:     &preferred,
			wantAffinity: common.NodesAffinityPreferred,
			wantLabels:   map[string]string{common.SpecifiedNodes: "node-c", common.ExcludedNodes: "node-a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &view.CreateWorkloadRequest{
				DisplayName:    "w",
				SpecifiedNodes: tt.specified,
				ExcludedNodes:  tt.excluded,
				NodesAffinity:  tt.affinity,
			}
			workload, err := h.generateWorkload(context.Background(), req, []byte("{}"), nil)
			assert.NilError(t, err)
			got, ok := workload.Annotations[v1.NodesAffinityAnnotation]
			assert.Equal(t, ok, true)
			assert.Equal(t, got, tt.wantAffinity)
			assert.DeepEqual(t, workload.Spec.CustomerLabels, tt.wantLabels)
		})
	}
}

// Test_generateWorkloadDropsTheTimeoutAnnotation tests that a request cannot set the pod timeout
// annotation, which is derived from the workload's timeout.
func Test_generateWorkloadDropsTheTimeoutAnnotation(t *testing.T) {
	controlPlane := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane", Labels: map[string]string{common.KubernetesControlPlane: ""}},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}},
	}
	h := &Handler{Client: ctrlruntimefake.NewClientBuilder().WithObjects(controlPlane).Build()}
	req := &view.CreateWorkloadRequest{DisplayName: "w"}
	req.Annotations = map[string]string{v1.WorkloadTimeoutSecondsAnnotation: "999999", "note": "kept"}
	workload, err := h.generateWorkload(context.Background(), req, []byte("{}"), nil)
	assert.NilError(t, err)
	_, found := workload.Annotations[v1.WorkloadTimeoutSecondsAnnotation]
	assert.Equal(t, found, false)
	assert.Equal(t, workload.Annotations["note"], "kept")
}

// Test_deleteWorkload tests deleting a workload through handler
func Test_deleteWorkload(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-delete"

	user := genMockUser()
	role := genMockRole()

	// Create running workload in etcd
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context with workload name set in context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId) // deleteWorkload gets name from context
	c.Request = httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/workloads/%s", workloadId), nil)

	// Call deleteWorkload handler (it will call getAndSetUsername and GetRoles internally)
	result, err := h.deleteWorkload(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result == nil, "Delete should return nil")

	// Verify workload was deleted from etcd
	deletedWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: workloadId}, deletedWorkload)
	assert.Assert(t, err != nil, "Workload should be deleted from etcd after delete")
}

// Test_cleanUpWorkloads_KeepsExistingOnConflict verifies that a failed create caused by a
// same-name workload does not delete the workload that already exists.
func Test_cleanUpWorkloads_KeepsExistingOnConflict(t *testing.T) {
	ctx := context.Background()
	user := genMockUser()
	role := genMockRole()

	existing := genMockWorkload("test-cluster", "test-workspace")
	existing.Name = "test-workload-conflict"
	v1.SetLabel(existing, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, existing).
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// A second request with the same name fails at Create with AlreadyExists.
	duplicate := genMockWorkload("test-cluster", "test-workspace")
	duplicate.Name = existing.Name
	err := h.Create(ctx, duplicate)
	assert.Assert(t, apierrors.IsAlreadyExists(err))

	h.cleanUpWorkloads(ctx, duplicate, nil)

	got := &v1.Workload{}
	assert.NilError(t, h.Get(ctx, client.ObjectKey{Name: existing.Name}, got),
		"The existing workload must survive a conflicting create")
}

// Test_cleanUpWorkloads_DeletesCreatedWorkload verifies that a workload created by the
// failed request itself is still rolled back.
func Test_cleanUpWorkloads_DeletesCreatedWorkload(t *testing.T) {
	ctx := context.Background()
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:    fakeCtrlClient,
		clientSet: k8sfake.NewSimpleClientset(),
	}

	created := genMockWorkload("test-cluster", "test-workspace")
	created.Name = "test-workload-rollback"
	assert.NilError(t, h.Create(ctx, created))
	created.UID = "created-by-this-request"

	h.cleanUpWorkloads(ctx, created, nil)

	err := h.Get(ctx, client.ObjectKey{Name: created.Name}, &v1.Workload{})
	assert.Assert(t, apierrors.IsNotFound(err), "A workload created by the failed request must be removed")
}

// Test_updateWorkloadPhase tests updating workload phase
func Test_updateWorkloadPhase(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Status.Phase = v1.WorkloadPending
	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Update phase to running
	err := h.updateWorkloadPhase(ctx, workload, v1.WorkloadRunning, nil)
	assert.NilError(t, err)
	assert.Equal(t, workload.Status.Phase, v1.WorkloadRunning)

	// Update phase to succeeded
	err = h.updateWorkloadPhase(ctx, workload, v1.WorkloadSucceeded, nil)
	assert.NilError(t, err)
	assert.Equal(t, workload.Status.Phase, v1.WorkloadSucceeded)
}

// Test_updateWorkloadPhase_PendingKeepsAdvancedPhase verifies that setting Pending on a stale
// copy does not overwrite a phase already written by a controller.
func Test_updateWorkloadPhase_PendingKeepsAdvancedPhase(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Status.Phase = ""
	conflicted := false
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if conflicted {
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				}
				conflicted = true
				failed := &v1.Workload{}
				if err := c.Get(ctx, client.ObjectKey{Name: obj.GetName()}, failed); err != nil {
					return err
				}
				failed.Status.Phase = v1.WorkloadFailed
				if err := c.Status().Update(ctx, failed); err != nil {
					return err
				}
				return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, obj.GetName(), nil)
			},
		}).
		Build()
	h := Handler{Client: fakeCtrlClient}

	stale := &v1.Workload{}
	assert.NilError(t, fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, stale))
	assert.NilError(t, h.updateWorkloadPhase(ctx, stale, v1.WorkloadPending, nil))

	current := &v1.Workload{}
	assert.NilError(t, fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, current))
	assert.Equal(t, current.Status.Phase, v1.WorkloadFailed)
}

// Test_updateWorkloadPhase_EndedPhaseIsFinal verifies that an ended phase is never moved back to Pending.
func Test_updateWorkloadPhase_EndedPhaseIsFinal(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Status.Phase = v1.WorkloadFailed
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()
	h := Handler{Client: fakeCtrlClient}

	current := &v1.Workload{}
	assert.NilError(t, fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, current))
	assert.NilError(t, h.updateWorkloadPhase(ctx, current, v1.WorkloadPending, nil))

	assert.NilError(t, fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, current))
	assert.Equal(t, current.Status.Phase, v1.WorkloadFailed)
}

// Test_updateWorkloadPhase_WithCondition tests updating workload phase with condition
func Test_updateWorkloadPhase_WithCondition(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Status.Phase = v1.WorkloadRunning
	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Update phase with condition
	cond := &metav1.Condition{
		Type:               string(v1.AdminStopped),
		Status:             metav1.ConditionTrue,
		Message:            "Stopped by admin",
		LastTransitionTime: metav1.NewTime(time.Now()),
		Reason:             "AdminAction",
	}

	err := h.updateWorkloadPhase(ctx, workload, v1.WorkloadStopped, cond)
	assert.NilError(t, err)
	assert.Equal(t, workload.Status.Phase, v1.WorkloadStopped)
	assert.Equal(t, len(workload.Status.Conditions), 1)
	assert.Equal(t, workload.Status.Conditions[0].Type, string(v1.AdminStopped))
	assert.Assert(t, workload.Status.EndTime != nil, "EndTime should be set for stopped workload")
}

// Test_modifyWorkload_EmptyValues tests that empty values are ignored
func Test_modifyWorkload_EmptyValues(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Images = []string{"original-image:v1"}
	workload.Spec.EntryPoints = []string{"original-script.sh"}

	// Try to update with empty strings (should be ignored)
	req := &view.PatchWorkloadRequest{
		Images:      &[]string{},
		EntryPoints: &[]string{},
	}

	err := applyWorkloadPatch(workload, req)
	assert.NilError(t, err)
	// Empty values should be ignored, original values should remain
	assert.Equal(t, workload.Spec.Images[0], "original-image:v1")
	assert.Equal(t, workload.Spec.EntryPoints[0], "original-script.sh")
}

// Test_createPreheatWorkload tests creating preheat workload
func Test_createPreheatWorkload(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	mainWorkload := genMockWorkload(clusterId, workspaceId)
	mainWorkload.Spec.Images = []string{"main-image:v1"}
	mainWorkload.Spec.EntryPoints = []string{"main-script.sh"}
	mainWorkload.Spec.IsSupervised = true
	mainWorkload.Spec.MaxRetry = 5

	user := genMockUser()
	role := genMockRole()
	workspace := genMockWorkspace(clusterId, "")
	workspace.Name = workspaceId
	workspace.Status.AvailableReplica = 3

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(mainWorkload, user, role, workspace).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&v1.Workload{}).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	mainQuery := &view.CreateWorkloadRequest{
		DisplayName: "test-workload",
	}
	roles := []*v1.Role{role}

	preHeatWorkload, err := h.createPreheatWorkload(c, mainWorkload, mainQuery, "test-image", user, roles)
	assert.NilError(t, err)
	assert.Assert(t, preHeatWorkload != nil, "Preheat workload should be created")

	// Verify preheat workload properties
	assert.Assert(t, preHeatWorkload.Name != mainWorkload.Name, "Preheat workload should have different name")
	assert.Equal(t, v1.GetDisplayName(preHeatWorkload), "preheat-"+v1.GetDisplayName(mainWorkload))
	assert.Equal(t, preHeatWorkload.Spec.IsSupervised, false)
	assert.Equal(t, preHeatWorkload.Spec.MaxRetry, 0)
	assert.Equal(t, *preHeatWorkload.Spec.TTLSecondsAfterFinished, 10)
	assert.Assert(t, preHeatWorkload.Spec.CronJobs == nil, "CronJobs should be nil")
	assert.Assert(t, preHeatWorkload.Spec.Dependencies == nil, "Dependencies should be nil")

	// Verify resource requirements are minimal
	assert.Equal(t, len(preHeatWorkload.Spec.Resources), 1)
	assert.Equal(t, preHeatWorkload.Spec.Resources[0].CPU, "1")
	assert.Equal(t, preHeatWorkload.Spec.Resources[0].Memory, "8Gi")
	assert.Equal(t, preHeatWorkload.Spec.Resources[0].EphemeralStorage, "50Gi")
	assert.Equal(t, preHeatWorkload.Spec.Resources[0].Replica, 3) // From workspace.Status.AvailableReplica
}

// Test_createWorkloadImpl tests creating workload implementation
func Test_createWorkloadImpl(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Priority = 5
	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	roles := []*v1.Role{role}
	resp, err := h.createWorkloadImpl(c, workload, user, roles)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, resp != nil, "Response should not be nil")
	assert.Equal(t, resp.WorkloadId, workload.Name)

	// Verify workload was created
	createdWorkload := &v1.Workload{}
	err = h.Get(ctx, client.ObjectKey{Name: workload.Name}, createdWorkload)
	assert.NilError(t, err)
	assert.Equal(t, createdWorkload.Name, workload.Name)
	assert.Equal(t, v1.GetUserId(createdWorkload), user.Name)
	assert.Equal(t, v1.GetUserName(createdWorkload), v1.GetUserName(user))

	// Verify phase is set to pending
	assert.Equal(t, createdWorkload.Status.Phase, v1.WorkloadPending)
}

// TestCreateWorkloadImplWithHook verifies that the hook runs only after the
// workload exists, so a failed Create cannot run destructive archive work.
func TestCreateWorkloadImplWithHookKeepsCreatedWorkloadOnHookFailure(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		accessController: authority.NewAccessController(fakeCtrlClient),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	hookCalled := false
	resp, err := h.createWorkloadImplWithHook(c, workload, user, []*v1.Role{role}, func(ctx context.Context) error {
		hookCalled = true
		stored := &v1.Workload{}
		err := h.Get(ctx, client.ObjectKey{Name: workload.Name}, stored)
		if err != nil {
			t.Fatalf("workload must be visible before hook: %v", err)
		}
		return fmt.Errorf("archive failed")
	})

	assert.NilError(t, err)
	assert.Assert(t, resp != nil, "Response should not be nil")
	assert.Assert(t, hookCalled, "Hook should be called")
	stored := &v1.Workload{}
	assert.NilError(t, h.Get(context.Background(), client.ObjectKey{Name: workload.Name}, stored))
}

// TestCreateWorkloadImplWithHookCreateFailureDoesNotArchive reproduces a CREATE
// admission or storage failure and proves the archive hook is never called.
func TestCreateWorkloadImplWithHookCreateFailureDoesNotArchive(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	createErr := fmt.Errorf("create rejected")
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return createErr
			},
		}).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		accessController: authority.NewAccessController(fakeCtrlClient),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	hookCalled := false
	_, err := h.createWorkloadImplWithHook(c, workload, user, []*v1.Role{role}, func(context.Context) error {
		hookCalled = true
		return nil
	})
	assert.ErrorContains(t, err, createErr.Error())
	assert.Assert(t, !hookCalled, "archive hook must not run after a failed Create")
}

// TestCreateWorkloadImplWithHookSkipsWhenCRExists relies on the authoritative
// Create result before the archive hook runs.
func TestCreateWorkloadImplWithHookSkipsWhenCRExists(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		accessController: authority.NewAccessController(fakeCtrlClient),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	hookCalled := false
	_, err := h.createWorkloadImplWithHook(c, workload, user, []*v1.Role{role}, func(ctx context.Context) error {
		hookCalled = true
		return nil
	})
	assert.Assert(t, err != nil)
	assert.Assert(t, !hookCalled, "archive hook must not run while the CR exists")
}

// Test_createWorkloadImpl_WithSecrets tests creating workload with secrets
func Test_createWorkloadImpl_WithSecrets(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()

	// Create a secret
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-secret",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel: string(v1.SecretGeneral),
				v1.UserIdLabel:     user.Name,
			},
		},
		Data: map[string][]byte{
			"key": []byte("value"),
		},
		Type: corev1.SecretTypeOpaque,
	}

	// Add secret reference to workload
	workload.Spec.Secrets = []v1.SecretEntity{
		{
			Id:   "test-secret",
			Type: v1.SecretGeneral,
		},
	}

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	// Create fake kubernetes clientset with the old secret
	fakeClientSet := k8sfake.NewSimpleClientset(secret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	roles := []*v1.Role{role}
	resp, err := h.createWorkloadImpl(c, workload, user, roles)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, resp != nil, "Response should not be nil")

	// Verify workload was created with secret type set
	createdWorkload := &v1.Workload{}
	err = h.Get(ctx, client.ObjectKey{Name: workload.Name}, createdWorkload)
	assert.NilError(t, err)
	assert.Equal(t, len(createdWorkload.Spec.Secrets), 1)
	assert.Equal(t, createdWorkload.Spec.Secrets[0].Id, "test-secret")
	assert.Equal(t, string(createdWorkload.Spec.Secrets[0].Type), string(v1.SecretGeneral))
}

// Test_listWorkload tests basic workload listing
func Test_listWorkload(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	defer commonconfig.SetValue("db.enable", "")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"

	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Mock database response
	now := time.Now()
	mockWorkloads := []*dbclient.Workload{
		{
			WorkloadId:   "workload-1",
			Workspace:    workspaceId,
			Cluster:      clusterId,
			DisplayName:  "Test Workload 1",
			Phase:        sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
			Priority:     5,
			CreationTime: pq.NullTime{Time: now, Valid: true},
		},
		{
			WorkloadId:   "workload-2",
			Workspace:    workspaceId,
			Cluster:      clusterId,
			DisplayName:  "Test Workload 2",
			Phase:        sql.NullString{String: string(v1.WorkloadPending), Valid: true},
			Priority:     3,
			CreationTime: pq.NullTime{Time: now, Valid: true},
		},
	}

	mockDBClient.EXPECT().SelectWorkloadsForList(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(mockWorkloads, nil).AnyTimes()
	mockDBClient.EXPECT().CountWorkloads(gomock.Any(), gomock.Any()).Return(2, nil).AnyTimes()
	mockDBClient.EXPECT().GetWorkloadStatisticsByWorkloadIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/workloads?workspaceId=%s", workspaceId), nil)

	// Call listWorkload
	result, err := h.listWorkload(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result != nil)

	listResp, ok := result.(*view.ListWorkloadResponse)
	assert.Equal(t, ok, true)
	assert.Equal(t, listResp.TotalCount, 2)
	assert.Equal(t, len(listResp.Items), 2)
	assert.Equal(t, listResp.Items[0].WorkloadId, "workload-1")
	assert.Equal(t, listResp.Items[0].Phase, string(v1.WorkloadRunning))
	assert.Equal(t, listResp.Items[0].AvgGpuUsage, float64(-1)) // No statistics
	assert.Equal(t, listResp.Items[1].WorkloadId, "workload-2")
}

// Test_getWorkload tests getting a single workload by ID
func Test_getWorkload(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	defer commonconfig.SetValue("db.enable", "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-123"

	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Mock database workload response
	now := time.Now()
	gvkJSON := `{"group":"kubeflow.org","version":"v1","kind":"PyTorchJob"}`
	resourceJSON := `[{"replica":2,"cpu":"16","gpu":"4","memory":"64Gi"}]`
	mockDBWorkload := &dbclient.Workload{
		WorkloadId:   workloadId,
		Workspace:    workspaceId,
		Cluster:      clusterId,
		DisplayName:  "Test Workload",
		Description:  sql.NullString{String: "Test workload description", Valid: true},
		Phase:        sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
		UserId:       sql.NullString{String: user.Name, Valid: true},
		UserName:     sql.NullString{String: "TestUser", Valid: true},
		Priority:     5,
		Images:       sql.NullString{String: "[\"test-image:v1\"]", Valid: true},
		EntryPoints:  sql.NullString{String: "[\"echo 'test'\"]", Valid: true},
		GVK:          gvkJSON,
		Resources:    sql.NullString{String: resourceJSON, Valid: true},
		IsSupervised: true,
		MaxRetry:     3,
		CreationTime: pq.NullTime{Time: now, Valid: true},
		StartTime:    pq.NullTime{Time: now.Add(time.Minute), Valid: true},
	}

	mockDBClient.EXPECT().GetWorkload(gomock.Any(), workloadId).Return(mockDBWorkload, nil).AnyTimes()
	mockDBClient.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	mockDBClient.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId)
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/workloads/%s", workloadId), nil)

	// Call getWorkload
	result, err := h.getWorkload(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result != nil)

	getResp, ok := result.(*view.GetWorkloadResponse)
	assert.Equal(t, ok, true)
	assert.Equal(t, getResp.WorkloadId, workloadId)
	assert.Equal(t, getResp.Phase, string(v1.WorkloadRunning))
	assert.Equal(t, getResp.DisplayName, "Test Workload")
	assert.Equal(t, getResp.Description, "Test workload description")
	assert.Equal(t, getResp.UserId, user.Name)
	assert.Equal(t, getResp.UserName, "TestUser")
	assert.Equal(t, getResp.Priority, 5)
	assert.Equal(t, getResp.Images[0], "test-image:v1")
	assert.Equal(t, getResp.IsSupervised, true)
	assert.Equal(t, getResp.MaxRetry, 3)
	assert.Equal(t, getResp.GroupVersionKind.Kind, "PyTorchJob")
	assert.Equal(t, len(getResp.Resources), 1)
	assert.Equal(t, getResp.Resources[0].Replica, 2)
	assert.Equal(t, getResp.Resources[0].CPU, "16")
	assert.Equal(t, getResp.Resources[0].GPU, "4")
	assert.Equal(t, getResp.Resources[0].Memory, "64Gi")
}

// Test_deleteWorkloadImpl tests deleting a workload
func Test_deleteWorkloadImpl(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	defer commonconfig.SetValue("db.enable", "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-delete"

	user := genMockUser()
	role := genMockRole()

	// Create workload in etcd
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Mock database workload
	mockDBWorkload := &dbclient.Workload{
		WorkloadId: workloadId,
		Workspace:  workspaceId,
		Cluster:    clusterId,
		UserId:     sql.NullString{String: user.Name, Valid: true},
		Phase:      sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
	}

	// Expect database calls
	mockDBClient.EXPECT().GetWorkload(gomock.Any(), workloadId).Return(mockDBWorkload, nil).AnyTimes()
	mockDBClient.EXPECT().SetWorkloadDeleted(gomock.Any(), workloadId).Return(nil).AnyTimes()

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/workloads/%s", workloadId), nil)

	roles := []*v1.Role{role}

	// Call deleteWorkloadImpl
	result, err := h.deleteWorkloadImpl(c, workloadId, user, roles)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result == nil, "Delete should return nil")

	// Verify workload was deleted from etcd
	deletedWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: workloadId}, deletedWorkload)
	assert.Assert(t, err != nil, "Workload should be deleted from etcd")

	// Verify phase was updated to stopped before deletion
	updatedWorkload := &v1.Workload{}
	h.Get(context.Background(), client.ObjectKey{Name: workloadId}, updatedWorkload)
	// The workload should be deleted, so we can't check the phase
	// But the test verifies the deletion logic executed successfully
}

// Test_stopWorkload tests stopping a running workload through handler
func Test_stopWorkload(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-stop"

	user := genMockUser()
	role := genMockRole()

	// Create running workload in etcd
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context with workload name set in context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId) // stopWorkload gets name from context
	c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/workloads/%s/stop", workloadId), nil)

	// Call stopWorkload handler (it will call getAndSetUsername and GetRoles internally)
	result, err := h.stopWorkload(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result == nil, "Stop should return nil")

	// Verify workload was deleted from etcd (stopped workloads are deleted)
	stoppedWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: workloadId}, stoppedWorkload)
	assert.Assert(t, err != nil, "Workload should be deleted from etcd after stop")
}

// Test_stopWorkloadImpl_OnlyInDatabase tests stopping a workload that only exists in database
// This scenario happens when workload was accidentally deleted from etcd but still exists in DB
func Test_stopWorkloadImpl_OnlyInDatabase(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	defer commonconfig.SetValue("db.enable", "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-db-only"
	userId := "test-user"

	user := genMockUser()
	role := genMockRole()

	// DO NOT create workload in etcd - simulating accidental deletion
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, userId)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/workloads/%s/stop", workloadId), nil)

	// Mock database workload - still in Running phase
	dbWorkload := &dbclient.Workload{
		WorkloadId: workloadId,
		Workspace:  workspaceId,
		Cluster:    clusterId,
		UserId:     sql.NullString{String: userId, Valid: true},
		Phase:      sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
	}

	// Expect GetWorkload to return the database workload
	mockDBClient.EXPECT().
		GetWorkload(gomock.Any(), workloadId).
		Return(dbWorkload, nil)

	// Expect SetWorkloadStopped to be called
	mockDBClient.EXPECT().
		SetWorkloadStopped(gomock.Any(), workloadId).
		Return(nil)

	// Call stopWorkloadImpl directly
	result, err := h.stopWorkloadImpl(c, workloadId, user, []*v1.Role{role})

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result == nil, "Stop should return nil")

	// Verify workload does not exist in etcd (was never there)
	etcdWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: workloadId}, etcdWorkload)
	assert.Assert(t, err != nil, "Workload should not exist in etcd")
}

// Test_patchWorkload tests patching a workload through handler
func Test_patchWorkload(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-patch"

	user := genMockUser()
	role := genMockRole()

	// Create running workload in etcd
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	workload.Spec.Priority = 0
	workload.Spec.Images = []string{"old-image:v1"}
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Prepare patch request - update priority and image
	newPriority := 1
	newImage := "new-image:v2"
	patchReq := view.PatchWorkloadRequest{
		Priority: &newPriority,
		Images:   &[]string{newImage},
	}
	reqBody, _ := json.Marshal(patchReq)

	// Create gin context with workload name set in context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId) // patchWorkload gets name from context
	c.Request = httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/v1/workloads/%s", workloadId), bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	// Call patchWorkload handler
	result, err := h.patchWorkload(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result == nil, "Patch should return nil")

	// Verify workload was updated in etcd
	updatedWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: workloadId}, updatedWorkload)
	assert.NilError(t, err)
	assert.Equal(t, updatedWorkload.Spec.Priority, newPriority, "Priority should be updated")
	assert.Equal(t, len(updatedWorkload.Spec.Images), 1)
	assert.Equal(t, updatedWorkload.Spec.Images[0], newImage, "Image should be updated")
}

// Test_getWorkloadPodLog tests getting pod logs
func Test_getWorkloadPodLog(t *testing.T) {
	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-log"
	podName := "test-pod-123"

	user := genMockUser()
	role := genMockRole()
	otherUser := &v1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-user",
		},
	}

	// Create workload in etcd owned by a different user
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, otherUser.Name) // Owned by other user

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, otherUser, workload).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload).
		Build()

	podOf := func(name, workloadId string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: workspaceId,
			Labels: map[string]string{v1.WorkloadIdLabel: workloadId}}}
	}
	fakeClientSet := k8sfake.NewSimpleClientset(podOf(podName, workloadId), podOf("pod-of-another", "another-workload"))

	// Create clientManager with cluster's clientset
	clientManager := commonutils.NewObjectManager()
	clientFactory := k8sclient.NewClientFactoryWithOnlyClient(context.Background(), clusterId, fakeClientSet)
	clientManager.Add(clusterId, clientFactory)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		clientManager:    clientManager,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context with workload name and pod ID
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name) // Current user
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId)
	c.Params = gin.Params{
		{Key: common.PodId, Value: podName},
	}
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/v1/workloads/%s/pods/%s/logs", workloadId, podName), nil)

	// Call getWorkloadPodLog handler
	resp, err := h.getWorkloadPodLog(c)
	assert.NilError(t, err)
	podlog, ok := resp.(*view.GetWorkloadPodLogResponse)
	assert.Equal(t, ok, true)
	assert.Equal(t, podlog.WorkloadId, "test-workload-log")
	assert.Equal(t, podlog.PodId, "test-pod-123")
	assert.Equal(t, podlog.Namespace, "test-workspace")
	assert.Equal(t, len(podlog.Logs), 1)
	assert.Equal(t, podlog.Logs[0], "fake logs")

	// The pod of another workload is not found, though it is in the same workspace.
	c.Params = gin.Params{{Key: common.PodId, Value: "pod-of-another"}}
	_, err = h.getWorkloadPodLog(c)
	assert.Assert(t, commonerrors.IsNotFound(err), "%v", err)
	_, err = h.getWorkloadPodContainers(c)
	assert.Assert(t, commonerrors.IsNotFound(err), "%v", err)
}

// Test_getWorkloadPodContainers tests getting pod containers for a workload
func Test_getWorkloadPodContainers(t *testing.T) {
	workspaceId := "test-workspace"
	clusterId := "test-cluster"
	workloadId := "test-workload-containers"
	podName := "test-pod-123"

	user := genMockUser()
	role := genMockRole()

	// Create workload in etcd
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)
	v1.SetLabel(workload, v1.ClusterIdLabel, clusterId)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		Build()

	// Create fake pod with multiple containers
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: workspaceId,
			Labels:    map[string]string{v1.WorkloadIdLabel: workloadId},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main-container"},
				{Name: "sidecar-container"},
				{Name: "init-container"},
			},
		},
	}
	fakeClientSet := k8sfake.NewSimpleClientset(pod)

	// Create clientManager with cluster's clientset
	clientManager := commonutils.NewObjectManager()
	clientFactory := k8sclient.NewClientFactoryWithOnlyClient(context.Background(), clusterId, fakeClientSet)
	clientManager.Add(clusterId, clientFactory)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		clientManager:    clientManager,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, workloadId)
	c.Params = gin.Params{
		{Key: common.PodId, Value: podName},
	}
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/v1/workloads/%s/pods/%s/containers", workloadId, podName), nil)

	// Call getWorkloadPodContainers handler
	result, err := h.getWorkloadPodContainers(c)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, result != nil, "Result should not be nil")

	// Verify response structure
	response, ok := result.(*view.GetWorkloadPodContainersResponse)
	assert.Assert(t, ok, "Result should be GetWorkloadPodContainersResponse type")
	assert.Equal(t, len(response.Containers), 3, "Should have 3 containers")
	assert.Equal(t, response.Containers[0].Name, "main-container")
	assert.Equal(t, response.Containers[1].Name, "sidecar-container")
	assert.Equal(t, response.Containers[2].Name, "init-container")
	assert.Equal(t, len(response.Shells), 3, "Should have 3 shells")
}

// Test_createWorkload_NormalWorkload tests creating a normal workload
func Test_createWorkload_NormalWorkload(t *testing.T) {
	workspaceId := "test-workspace"

	user := genMockUser()
	role := genMockRole()
	controlPlaneNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "control-plane-node-1",
			Labels: map[string]string{
				common.KubernetesControlPlane: "",
			},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "192.168.1.100",
				},
			},
		},
	}
	mockScheme := scheme.Scheme
	_ = corev1.AddToScheme(mockScheme)
	_ = v1.AddToScheme(mockScheme)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, controlPlaneNode).
		WithScheme(mockScheme).
		WithStatusSubresource(&v1.Workload{}, controlPlaneNode).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	reqBody := fmt.Sprintf(`{
		"displayName": "Normal Workload",
		"description": "A normal PyTorch job",
		"workspaceId": "%s",
		"images": ["pytorch/pytorch:latest"],
		"entryPoints": ["python train.py"],
		"groupVersionKind": {
			"version": "v1",
			"kind": "PyTorchJob"
		},
		"resources": [{
			"replica": 2,
			"cpu": "16",
			"gpu": "4",
			"memory": "64Gi"
		}],
		"priority": 5,
		"isSupervised": true,
		"maxRetry": 3,
		"env": {
			"NCCL_DEBUG": "INFO",
			"MASTER_PORT": "29500"
		}
	}`, workspaceId)

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	// Call createWorkload
	result, err := h.createWorkload(c)

	// Should succeed
	assert.NilError(t, err, "Creating normal workload should succeed")
	assert.Assert(t, result != nil, "Result should not be nil")

	createResp, ok := result.(*view.CreateWorkloadResponse)
	assert.Equal(t, ok, true, "Result should be CreateWorkloadResponse")
	assert.Assert(t, createResp.WorkloadId != "", "Workload ID should be generated")

	// Verify workload was created in etcd
	createdWorkload := &v1.Workload{}
	err = h.Get(context.Background(), client.ObjectKey{Name: createResp.WorkloadId}, createdWorkload)
	assert.NilError(t, err, "Workload should exist in etcd")

	// Verify workload specifications
	assert.Equal(t, v1.GetDisplayName(createdWorkload), "Normal Workload")
	assert.Equal(t, v1.GetDescription(createdWorkload), "A normal PyTorch job")
	assert.Equal(t, createdWorkload.Spec.Workspace, workspaceId)
	assert.Equal(t, len(createdWorkload.Spec.Images), 1)
	assert.Equal(t, createdWorkload.Spec.Images[0], "pytorch/pytorch:latest")
	assert.Equal(t, len(createdWorkload.Spec.EntryPoints), 1)
	assert.Equal(t, createdWorkload.Spec.EntryPoints[0], "python train.py")
	assert.Equal(t, createdWorkload.Spec.Priority, 5)
	assert.Equal(t, createdWorkload.Spec.IsSupervised, true)
	assert.Equal(t, createdWorkload.Spec.MaxRetry, 3)
	assert.Equal(t, createdWorkload.Spec.GroupVersionKind.Kind, "PyTorchJob")
	assert.Equal(t, len(createdWorkload.Spec.Resources), 1)
	assert.Equal(t, createdWorkload.Spec.Resources[0].Replica, 2)
	assert.Equal(t, createdWorkload.Spec.Resources[0].CPU, "16")
	assert.Equal(t, createdWorkload.Spec.Resources[0].GPU, "4")
	assert.Equal(t, createdWorkload.Spec.Resources[0].Memory, "64Gi")

	// Verify user labels are set
	assert.Equal(t, v1.GetUserId(createdWorkload), user.Name)
	assert.Equal(t, v1.GetUserName(createdWorkload), v1.GetUserName(user))

	// Verify phase is set to pending
	assert.Equal(t, createdWorkload.Status.Phase, v1.WorkloadPending)

	// Verify environment variables are set
	assert.Equal(t, createdWorkload.Spec.Env["NCCL_DEBUG"], "INFO")
	assert.Equal(t, createdWorkload.Spec.Env["MASTER_PORT"], "29500")

	// Verify it's not a preheat workload (no dependencies)
	assert.Equal(t, len(createdWorkload.Spec.Dependencies), 0, "Normal workload should have no dependencies")
}

// Test_getAdminControlPlaneIp tests getting control plane IP successfully
func Test_getAdminControlPlaneIp(t *testing.T) {
	ctx := context.Background()

	// Create a control plane node with internal IP
	controlPlaneNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "control-plane-node-1",
			Labels: map[string]string{
				common.KubernetesControlPlane: "",
			},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "192.168.1.100",
				},
				{
					Type:    corev1.NodeHostName,
					Address: "control-plane-1",
				},
			},
		},
	}
	// Create scheme with Kubernetes core types
	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(controlPlaneNode).
		WithScheme(testScheme).
		Build()

	h := Handler{
		Client: fakeCtrlClient,
	}

	// Call getAdminControlPlaneIp
	ip, err := h.getAdminControlPlaneIp(ctx)

	// Should succeed and return the internal IP
	assert.NilError(t, err, "Should successfully get control plane IP")
	assert.Equal(t, ip, "192.168.1.100", "Should return correct internal IP")
}

// Test_handleBatchWorkloads_BatchDelete tests batch delete operation
func Test_handleBatchWorkloads_BatchDelete(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	defer commonconfig.SetValue("db.enable", "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	workspaceId := "test-workspace"
	clusterId := "test-cluster"

	user := genMockUser()
	role := genMockRole()

	// Create multiple workloads to delete
	workload1 := genMockWorkload(clusterId, workspaceId)
	workload1.Name = "workload-to-delete-1"
	workload1.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload1, v1.UserIdLabel, user.Name)

	workload2 := genMockWorkload(clusterId, workspaceId)
	workload2.Name = "workload-to-delete-2"
	workload2.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload2, v1.UserIdLabel, user.Name)

	workload3 := genMockWorkload(clusterId, workspaceId)
	workload3.Name = "workload-to-delete-3"
	workload3.Status.Phase = v1.WorkloadPending
	v1.SetLabel(workload3, v1.UserIdLabel, user.Name)

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload1, workload2, workload3).
		WithScheme(scheme.Scheme).
		WithStatusSubresource(workload1, workload2, workload3).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	// Create mock database client
	mockDBClient := mockdb.NewMockInterface(ctrl)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		dbClient:         mockDBClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Mock database workloads
	mockDBWorkload1 := &dbclient.Workload{
		WorkloadId: "workload-to-delete-1",
		Workspace:  workspaceId,
		Cluster:    clusterId,
		UserId:     sql.NullString{String: user.Name, Valid: true},
		Phase:      sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
	}
	mockDBWorkload2 := &dbclient.Workload{
		WorkloadId: "workload-to-delete-2",
		Workspace:  workspaceId,
		Cluster:    clusterId,
		UserId:     sql.NullString{String: user.Name, Valid: true},
		Phase:      sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
	}
	mockDBWorkload3 := &dbclient.Workload{
		WorkloadId: "workload-to-delete-3",
		Workspace:  workspaceId,
		Cluster:    clusterId,
		UserId:     sql.NullString{String: user.Name, Valid: true},
		Phase:      sql.NullString{String: string(v1.WorkloadPending), Valid: true},
	}

	// Expect database calls for all workloads
	mockDBClient.EXPECT().GetWorkload(gomock.Any(), "workload-to-delete-1").Return(mockDBWorkload1, nil).AnyTimes()
	mockDBClient.EXPECT().GetWorkload(gomock.Any(), "workload-to-delete-2").Return(mockDBWorkload2, nil).AnyTimes()
	mockDBClient.EXPECT().GetWorkload(gomock.Any(), "workload-to-delete-3").Return(mockDBWorkload3, nil).AnyTimes()
	mockDBClient.EXPECT().SetWorkloadDeleted(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	// Create batch delete request
	reqBody := `{
		"workloadIds": [
			"workload-to-delete-1",
			"workload-to-delete-2",
			"workload-to-delete-3"
		]
	}`

	// Create gin context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads/batch-delete", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	// Call handleBatchWorkloads with BatchDelete action
	result, err := h.handleBatchWorkloads(c, BatchDelete)

	// Should succeed
	assert.NilError(t, err, "Batch delete should succeed")
	assert.Assert(t, result == nil, "Result should be nil for successful batch operation")

	// Verify all workloads were deleted from etcd
	for _, name := range []string{"workload-to-delete-1", "workload-to-delete-2", "workload-to-delete-3"} {
		deletedWorkload := &v1.Workload{}
		err = h.Get(context.Background(), client.ObjectKey{Name: name}, deletedWorkload)
		assert.Assert(t, err != nil, "Workload %s should be deleted from etcd", name)
	}
}

// Test_cvtToListWorkloadSql tests converting list workload query to SQL
func Test_cvtToListWorkloadSql(t *testing.T) {
	// Test basic query with multiple filters
	query := &view.ListWorkloadRequest{
		ClusterId:   "test-cluster",
		WorkspaceId: "test-workspace",
		Phase:       "running,pending",
		Description: "test workload",
		UserName:    "testuser",
		UserId:      "user-123",
		Kind:        "PyTorchJob,TFJob",
		WorkloadId:  "workload-123",
		SortBy:      "CreationTime",
		Order:       "desc",
	}

	dbSql, orderBy := cvtToListWorkloadSql(query)

	// Verify SQL query is generated
	assert.Assert(t, dbSql != nil, "SQL query should be generated")
	assert.Assert(t, len(orderBy) > 0, "OrderBy should be generated")

	// Convert to SQL string to verify structure
	sqlStr, args, err := dbSql.ToSql()
	assert.NilError(t, err, "Should convert to SQL successfully")

	// Verify key conditions are in SQL structure (with placeholders)
	assert.Assert(t, strings.Contains(sqlStr, "is_deleted"), "Should include IsDeleted condition")
	assert.Assert(t, strings.Contains(sqlStr, "LIKE"), "Should use LIKE for description and other fields")

	// Verify parameter values are in args array
	argsStr := fmt.Sprintf("%v", args)
	assert.Assert(t, strings.Contains(argsStr, "false"), "Args should contain false for is_deleted")
	assert.Assert(t, strings.Contains(argsStr, "test-cluster"), "Args should contain cluster value")
	assert.Assert(t, strings.Contains(argsStr, "test-workspace"), "Args should contain workspace value")
	assert.Assert(t, strings.Contains(argsStr, "user-123"), "Args should contain userId value")
	assert.Assert(t, strings.Contains(argsStr, "%test workload%"), "Args should contain LIKE pattern for description")

	// Verify orderBy contains sorting
	assert.Assert(t, len(orderBy) > 0, "Should have order by clauses")
	orderByStr := strings.Join(orderBy, " ")
	assert.Assert(t, strings.Contains(strings.ToLower(orderByStr), "desc"), "Should include DESC order")
}

// Test_cvtToListWorkloadSql_EmptyQuery tests with empty query
func Test_cvtToListWorkloadSql_EmptyQuery(t *testing.T) {
	// Test empty query (only default filters)
	query := &view.ListWorkloadRequest{}

	dbSql, orderBy := cvtToListWorkloadSql(query)

	// Verify SQL query is generated with defaults
	assert.Assert(t, dbSql != nil, "SQL query should be generated")
	assert.Assert(t, len(orderBy) > 0, "OrderBy should be generated with defaults")

	// Convert to SQL string
	sqlStr, _, err := dbSql.ToSql()
	assert.NilError(t, err, "Should convert to SQL successfully")

	// Verify default conditions
	assert.Assert(t, strings.Contains(sqlStr, "is_deleted"), "Should include IsDeleted condition by default")
}

// Test_cvtDBWorkloadToResponseItem tests converting database workload to response item
func Test_cvtDBWorkloadToResponseItem(t *testing.T) {
	ctx := context.Background()

	// Create test workload in etcd for pending phase message retrieval
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	workloadId := "test-workload-123"

	user := genMockUser()
	role := genMockRole()

	// Create workload in etcd (for pending message test)
	etcdWorkload := genMockWorkload(clusterId, workspaceId)
	etcdWorkload.Name = workloadId
	etcdWorkload.Status.Phase = v1.WorkloadPending
	etcdWorkload.Status.Message = "Waiting for resources"

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, etcdWorkload).
		WithScheme(scheme.Scheme).
		Build()

	h := Handler{
		Client: fakeCtrlClient,
	}

	// Create database workload with comprehensive data
	now := time.Now()
	startTime := now.Add(-1 * time.Hour)
	gvkJSON := `{"group":"kubeflow.org","version":"v1","kind":"PyTorchJob"}`
	resourceJSON := `[{"replica":2,"cpu":"16","gpu":"4","memory":"64Gi"}]`

	dbWorkload := &dbclient.Workload{
		WorkloadId:     workloadId,
		Workspace:      workspaceId,
		Cluster:        clusterId,
		DisplayName:    "Test Workload",
		Description:    sql.NullString{String: "Test description", Valid: true},
		Phase:          sql.NullString{String: string(v1.WorkloadPending), Valid: true},
		UserId:         sql.NullString{String: "user-123", Valid: true},
		UserName:       sql.NullString{String: "TestUser", Valid: true},
		Priority:       5,
		IsTolerateAll:  true,
		WorkloadUId:    sql.NullString{String: "uid-123", Valid: true},
		ScaleRunnerSet: sql.NullString{String: "runner-set-1", Valid: true},
		ScaleRunnerId:  sql.NullString{String: "runner-id-1", Valid: true},
		QueuePosition:  3,
		DispatchCount:  2,
		CreationTime:   pq.NullTime{Time: now.Add(-2 * time.Hour), Valid: true},
		StartTime:      pq.NullTime{Time: startTime, Valid: true},
		EndTime:        pq.NullTime{Time: now, Valid: true},
		Timeout:        3600, // 1 hour timeout
		GVK:            gvkJSON,
		Resources:      sql.NullString{String: resourceJSON, Valid: true},
	}

	// Call cvtDBWorkloadToResponseItem
	result := h.cvtDBWorkloadToResponseItem(ctx, dbWorkload)

	// Verify basic fields
	assert.Equal(t, result.WorkloadId, workloadId)
	assert.Equal(t, result.WorkspaceId, workspaceId)
	assert.Equal(t, result.ClusterId, clusterId)
	assert.Equal(t, result.DisplayName, "Test Workload")
	assert.Equal(t, result.Description, "Test description")
	assert.Equal(t, result.Phase, string(v1.WorkloadPending))
	assert.Equal(t, result.UserId, "user-123")
	assert.Equal(t, result.UserName, "TestUser")
	assert.Equal(t, result.Priority, 5)
	assert.Equal(t, result.IsTolerateAll, true)
	assert.Equal(t, result.WorkloadUid, "uid-123")
	assert.Equal(t, result.ScaleRunnerSet, "runner-set-1")
	assert.Equal(t, result.ScaleRunnerId, "runner-id-1")
	assert.Equal(t, result.QueuePosition, 3)
	assert.Equal(t, result.DispatchCount, 2)

	// Verify AvgGpuUsage default value
	assert.Equal(t, result.AvgGpuUsage, float64(-1))

	// Verify time fields are not empty
	assert.Assert(t, result.CreationTime != "", "CreationTime should be set")
	assert.Assert(t, result.StartTime != "", "StartTime should be set")
	assert.Assert(t, result.EndTime != "", "EndTime should be set")

	// Verify duration is calculated
	assert.Assert(t, result.Duration != "0s", "Duration should be calculated")
	assert.Assert(t, strings.Contains(result.Duration, "h") || strings.Contains(result.Duration, "m") ||
		strings.Contains(result.Duration, "s"), "Duration should have time units")

	// Verify GVK is parsed
	assert.Equal(t, result.GroupVersionKind.Kind, "PyTorchJob")
	assert.Equal(t, result.GroupVersionKind.Group, "kubeflow.org")
	assert.Equal(t, result.GroupVersionKind.Version, "v1")

	// Verify resource is parsed
	assert.Equal(t, len(result.Resources), 1)
	assert.Equal(t, result.Resources[0].Replica, 2)
	assert.Equal(t, result.Resources[0].CPU, "16")
	assert.Equal(t, result.Resources[0].GPU, "4")
	assert.Equal(t, result.Resources[0].Memory, "64Gi")

	// Verify timeout fields
	assert.Assert(t, result.Timeout != nil, "Timeout should be set")
	assert.Equal(t, *result.Timeout, 3600)
	assert.Assert(t, result.SecondsUntilTimeout >= 0 || result.SecondsUntilTimeout == -1,
		"SecondsUntilTimeout should be valid")

	// Verify message is retrieved for pending phase
	assert.Equal(t, result.Message, "Waiting for resources", "Should retrieve message from etcd for pending workload")
}

// A dispatched workload whose Pod no node has taken (NotReady) carries the scale-up
// wait on the live object; list and detail both serve it, so a caller can tell a node
// being added from a Pod no node will take. Running does not read the live object.
func TestNotReadyWorkloadMessage_ListAndDetail(t *testing.T) {
	const waiting = "In queue - waiting for scale-up - Scheduling is blocked due to non-empty scheduling gates" +
		" - TriggeredScaleUp: pod triggered scale-up: job 1 queued in pool p"
	for _, tc := range []struct {
		phase v1.WorkloadPhase
		want  string
	}{
		{phase: v1.WorkloadNotReady, want: waiting},
		{phase: v1.WorkloadPending, want: waiting},
		{phase: v1.WorkloadRunning, want: ""},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			user := genMockUser()
			role := genMockRole()
			live := genMockWorkload("test-cluster", "test-workspace")
			live.Name = "wait-" + strings.ToLower(string(tc.phase))
			live.Status.Phase = tc.phase
			live.Status.Message = waiting
			h := Handler{Client: ctrlruntimefake.NewClientBuilder().
				WithObjects(user, role, live).WithScheme(scheme.Scheme).Build()}
			row := &dbclient.Workload{
				WorkloadId: live.Name,
				Workspace:  "test-workspace",
				Cluster:    "test-cluster",
				Phase:      sql.NullString{String: string(tc.phase), Valid: true},
				GVK:        `{"group":"agents.x-k8s.io","version":"v1alpha1","kind":"Sandbox"}`,
			}
			assert.Equal(t, h.cvtDBWorkloadToResponseItem(context.Background(), row).Message, tc.want)
			assert.Equal(t, h.cvtDBWorkloadToGetResponse(context.Background(), user, []*v1.Role{role}, row).Message, tc.want)
		})
	}
}

// Test_cvtDBWorkloadToGetResponse tests converting database workload to detailed response
func Test_cvtDBWorkloadToGetResponse(t *testing.T) {
	ctx := context.Background()

	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(scheme.Scheme).
		Build()

	h := Handler{
		Client:           fakeCtrlClient,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create comprehensive database workload
	now := time.Now()
	gvkJSON := `{"group":"kubeflow.org","version":"v1","kind":"PyTorchJob"}`
	resourceJSON := `[{"replica":2,"cpu":"16","gpu":"4","memory":"64Gi"}]`
	conditionsJSON := `[{"type":"Ready","status":"True","message":"Workload is ready"}]`
	podsJSON := `[{"podId":"pod-1","phase":"Running"}]`
	nodesJSON := `[["node-1","node-2"]]`
	ranksJSON := `[["0","1"]]`
	customerLabelsJSON := `{"kubernetes.io/hostname":"node1 node2","custom-key":"custom-value"}`
	livenessJSON := `{"httpGet":{"path":"/healthz","port":8080}}`
	readinessJSON := `{"httpGet":{"path":"/ready","port":8080}}`
	serviceJSON := `{"type":"ClusterIP","port":8080}`
	envJSON := `{"ENV_VAR":"value","ANOTHER_VAR":"another_value"}`
	cronJobsJSON := `[{"schedule":"0 0 * * *","command":"backup"}]`
	secretsJSON := `[{"id":"secret-1","type":"general"}]`

	dbWorkload := &dbclient.Workload{
		WorkloadId:     "test-workload-get",
		Workspace:      "test-workspace",
		Cluster:        "test-cluster",
		DisplayName:    "Test Workload",
		Description:    sql.NullString{String: "Test description", Valid: true},
		Phase:          sql.NullString{String: string(v1.WorkloadRunning), Valid: true},
		UserId:         sql.NullString{String: user.Name, Valid: true},
		UserName:       sql.NullString{String: "TestUser", Valid: true},
		Priority:       5,
		Images:         sql.NullString{String: "[\"test-image:v1\"]", Valid: true},
		EntryPoints:    sql.NullString{String: fmt.Sprintf("[\"%s\"]", stringutil.Base64Encode("python train.py")), Valid: true},
		IsSupervised:   true,
		MaxRetry:       3,
		TTLSecond:      300,
		CreationTime:   pq.NullTime{Time: now.Add(-1 * time.Hour), Valid: true},
		StartTime:      pq.NullTime{Time: now.Add(-30 * time.Minute), Valid: true},
		GVK:            gvkJSON,
		Resources:      sql.NullString{String: resourceJSON, Valid: true},
		Conditions:     sql.NullString{String: conditionsJSON, Valid: true},
		Pods:           sql.NullString{String: podsJSON, Valid: true},
		Nodes:          sql.NullString{String: nodesJSON, Valid: true},
		Ranks:          sql.NullString{String: ranksJSON, Valid: true},
		CustomerLabels: sql.NullString{String: customerLabelsJSON, Valid: true},
		Liveness:       sql.NullString{String: livenessJSON, Valid: true},
		Readiness:      sql.NullString{String: readinessJSON, Valid: true},
		Service:        sql.NullString{String: serviceJSON, Valid: true},
		Env:            sql.NullString{String: envJSON, Valid: true},
		CronJobs:       sql.NullString{String: cronJobsJSON, Valid: true},
		Secrets:        sql.NullString{String: secretsJSON, Valid: true},
		Hostpath:       sql.NullString{String: `["/shared_nfs/team-a","/shared_nfs/data/x"]`, Valid: true},
	}

	roles := []*v1.Role{role}

	// Call cvtDBWorkloadToGetResponse
	result := h.cvtDBWorkloadToGetResponse(ctx, user, roles, dbWorkload)

	// Verify basic fields from WorkloadResponseItem
	assert.Equal(t, result.WorkloadId, "test-workload-get")
	assert.Equal(t, result.WorkspaceId, "test-workspace")
	assert.Equal(t, result.DisplayName, "Test Workload")

	// Verify additional fields
	assert.Equal(t, len(result.Images), 1)
	assert.Equal(t, result.Images[0], "test-image:v1")
	assert.Equal(t, result.IsSupervised, true)
	assert.Equal(t, result.MaxRetry, 3)

	// Verify EntryPoint is Base64 decoded
	assert.Equal(t, len(result.EntryPoints), 1)
	assert.Equal(t, result.EntryPoints[0], "python train.py", "EntryPoint should be Base64 decoded")

	// Verify TTLSecondsAfterFinished
	assert.Assert(t, result.TTLSecondsAfterFinished != nil, "TTLSecondsAfterFinished should be set")
	assert.Equal(t, *result.TTLSecondsAfterFinished, 300)

	// Verify Conditions are parsed
	assert.Equal(t, len(result.Conditions), 1)
	assert.Equal(t, result.Conditions[0].Type, "Ready")

	// Verify spec.hostpath is returned, so a clone or resume can keep it
	assert.DeepEqual(t, result.Hostpath, []string{"/shared_nfs/team-a", "/shared_nfs/data/x"})

	// Verify Pods are parsed
	assert.Equal(t, len(result.Pods), 1)
	assert.Equal(t, result.Pods[0].PodId, "pod-1")

	// Verify Nodes are parsed (2D array: retry attempts × nodes)
	assert.Equal(t, len(result.Nodes), 1)
	assert.Equal(t, len(result.Nodes[0]), 2)
	assert.Equal(t, result.Nodes[0][0], "node-1")
	assert.Equal(t, result.Nodes[0][1], "node-2")

	// Verify Ranks are parsed (2D array: retry attempts × ranks)
	assert.Equal(t, len(result.Ranks), 1)
	assert.Equal(t, len(result.Ranks[0]), 2)
	assert.Equal(t, result.Ranks[0][0], "0")
	assert.Equal(t, result.Ranks[0][1], "1")

	// Verify CustomerLabels are parsed and separated
	assert.Assert(t, result.CustomerLabels != nil, "CustomerLabels should be set")
	assert.Equal(t, result.CustomerLabels["custom-key"], "custom-value")
	assert.Equal(t, len(result.SpecifiedNodes), 2, "SpecifiedNodes should be parsed from hostname label")

	// Verify Liveness is parsed
	assert.Assert(t, result.Liveness != nil, "Liveness should be set")

	// Verify Readiness is parsed
	assert.Assert(t, result.Readiness != nil, "Readiness should be set")

	// Verify Service is parsed
	assert.Assert(t, result.Service != nil, "Service should be set")

	// Verify Env is parsed
	assert.Equal(t, len(result.Env), 2)
	assert.Equal(t, result.Env["ENV_VAR"], "value")
	assert.Equal(t, result.Env["ANOTHER_VAR"], "another_value")

	// Verify CronJobs are parsed
	assert.Equal(t, len(result.CronJobs), 1)

	// Verify Secrets are parsed (user is owner, so should have access)
	assert.Equal(t, len(result.Secrets), 1)
	assert.Equal(t, result.Secrets[0].Id, "secret-1")
}

// Test_buildSSHCommand tests building SSH command
func Test_buildSSHCommand(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		sshEnable      string
		subDomain      string
		domain         string
		sshPort        string
		userId         string
		workspace      string
		pod            *v1.WorkloadPod
		gvk            v1.GroupVersionKind
		templateKind   string
		mainContainer  string
		expectedResult string
	}{
		{
			name:      "SSH disabled returns empty",
			sshEnable: "false",
			pod: &v1.WorkloadPod{
				PodId: "test-pod",
				Phase: corev1.PodRunning,
			},
			gvk:            v1.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"},
			expectedResult: "",
		},
		{
			name:      "Pod not running returns empty",
			sshEnable: "true",
			subDomain: "ssh",
			domain:    "example.com",
			sshPort:   "2222",
			pod: &v1.WorkloadPod{
				PodId: "test-pod",
				Phase: corev1.PodPending,
			},
			gvk:            v1.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"},
			expectedResult: "",
		},
		{
			name:          "Valid SSH address with all parameters",
			sshEnable:     "true",
			subDomain:     "ssh",
			domain:        "example.com",
			sshPort:       "2222",
			userId:        "test-user",
			workspace:     "test-workspace",
			mainContainer: "pytorch",
			pod: &v1.WorkloadPod{
				PodId: "workload-abc123-master-0",
				Phase: corev1.PodRunning,
			},
			gvk:            v1.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"},
			expectedResult: "ssh -o ServerAliveInterval=60 test-user.workload-abc123-master-0.pytorch.bash.test-workspace@ssh.example.com -p 2222",
		},
		{
			name:          "Atom uses the Deployment template",
			sshEnable:     "true",
			subDomain:     "ssh",
			domain:        "example.com",
			sshPort:       "2222",
			userId:        "test-user",
			workspace:     "test-workspace",
			mainContainer: "main",
			templateKind:  common.DeploymentKind,
			pod: &v1.WorkloadPod{
				PodId: "atom-qwen-prefill-0",
				Phase: corev1.PodRunning,
			},
			gvk:            v1.GroupVersionKind{Group: "amd.com", Version: "v1", Kind: common.AtomKind},
			expectedResult: "ssh -o ServerAliveInterval=60 test-user.atom-qwen-prefill-0.main.bash.test-workspace@ssh.example.com -p 2222",
		},
		{
			name:          "SGLangRouter uses the Deployment template",
			sshEnable:     "true",
			subDomain:     "ssh",
			domain:        "example.com",
			sshPort:       "2222",
			userId:        "test-user",
			workspace:     "test-workspace",
			mainContainer: "main",
			templateKind:  common.DeploymentKind,
			pod: &v1.WorkloadPod{
				PodId: "sglang-router-0",
				Phase: corev1.PodRunning,
			},
			gvk:            v1.GroupVersionKind{Group: "amd.com", Version: "v1", Kind: common.SGLangRouterKind},
			expectedResult: "ssh -o ServerAliveInterval=60 test-user.sglang-router-0.main.bash.test-workspace@ssh.example.com -p 2222",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup config
			commonconfig.SetValue("ssh.enable", tt.sshEnable)
			commonconfig.SetValue("global.sub_domain", tt.subDomain)
			commonconfig.SetValue("global.domain", tt.domain)
			commonconfig.SetValue("ssh.server_port", tt.sshPort)
			defer func() {
				commonconfig.SetValue("ssh.enable", "")
				commonconfig.SetValue("global.sub_domain", "")
				commonconfig.SetValue("global.domain", "")
				commonconfig.SetValue("ssh.server_port", "")
			}()

			// Create workload template ConfigMap
			templateKind := tt.templateKind
			if templateKind == "" {
				templateKind = tt.gvk.Kind
			}
			templateCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload-template-" + strings.ToLower(templateKind),
					Namespace: common.PrimusSafeNamespace,
					Labels: map[string]string{
						v1.WorkloadVersionLabel: tt.gvk.Version,
						v1.WorkloadKindLabel:    templateKind,
						v1.WorkloadDefaultLabel: "true",
					},
					Annotations: map[string]string{
						v1.MainContainerAnnotation: tt.mainContainer,
					},
				},
			}

			testScheme := runtime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
			utilruntime.Must(scheme.AddToScheme(testScheme))

			fakeClient := ctrlruntimefake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(templateCM).
				Build()

			h := Handler{
				Client: fakeClient,
			}

			// Call buildSSHCommand
			result := h.buildSSHCommand(ctx, tt.pod, tt.userId, tt.workspace, "", tt.gvk)

			assert.Equal(t, result, tt.expectedResult)
		})
	}
}

// Test_buildSSHCommand_NoTemplate tests buildSSHCommand when workload template is not found
func Test_buildSSHCommand_NoTemplate(t *testing.T) {
	ctx := context.Background()

	// Setup config
	commonconfig.SetValue("ssh.enable", "true")
	commonconfig.SetValue("global.sub_domain", "ssh")
	commonconfig.SetValue("global.domain", "example.com")
	commonconfig.SetValue("ssh.server_port", "2222")
	defer func() {
		commonconfig.SetValue("ssh.enable", "")
		commonconfig.SetValue("global.sub_domain", "")
		commonconfig.SetValue("global.domain", "")
		commonconfig.SetValue("ssh.server_port", "")
	}()

	pod := &v1.WorkloadPod{
		PodId: "test-pod",
		Phase: corev1.PodRunning,
	}
	gvk := v1.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "NonExistentJob"}

	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(scheme.AddToScheme(testScheme))

	fakeClient := ctrlruntimefake.NewClientBuilder().
		WithScheme(testScheme).
		Build()

	h := Handler{
		Client: fakeClient,
	}

	// Call buildSSHCommand - should return empty string when template not found
	result := h.buildSSHCommand(ctx, pod, "test-user", "test-workspace", "", gvk)

	assert.Equal(t, result, "")
}

// --- merged from workload_mutate_test.go ---

// newWorkloadMutateHandler builds a handler seeded with a running workload owned
// by the admin user, with status subresource enabled for updates.
func newWorkloadMutateHandler(workloadId string) (*Handler, *v1.User, *v1.Workload) {
	user := genMockUser()
	role := genMockRole()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Name = workloadId
	workload.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)

	sch := runtime.NewScheme()
	_ = v1.AddToScheme(sch)
	ctrlClient := ctrlruntimefake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(user, role, workload).
		WithStatusSubresource(workload).
		Build()
	h := &Handler{
		Client:           ctrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		accessController: authority.NewAccessController(ctrlClient),
	}
	return h, user, workload
}

func TestStopWorkloadWrapper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user, _ := newWorkloadMutateHandler("wl-stop")

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, "wl-stop")
	h.StopWorkload(c)
	assert.Equal(t, http.StatusOK, rsp.Code)

	// Workload should be removed from etcd after stop.
	got := &v1.Workload{}
	err := h.Get(c.Request.Context(), client.ObjectKey{Name: "wl-stop"}, got)
	testifyassert.Error(t, err)
}

// A workload that a user stops carries the manual stop reason and the user's id when it is deleted, and an
// earlier reason is kept without a user.
func TestDeleteAdminWorkloadRecordsManualStop(t *testing.T) {
	var atDelete, byAtDelete string
	workload := genMockWorkload("c1", "ws1")
	cli := ctrlruntimefake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(workload).
		WithStatusSubresource(workload).
		WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, cl client.WithWatch,
			obj client.Object, opts ...client.DeleteOption) error {
			atDelete = v1.GetAnnotation(obj, v1.WorkloadStopReasonAnnotation)
			byAtDelete = v1.GetAnnotation(obj, v1.WorkloadStoppedByAnnotation)
			return cl.Delete(ctx, obj, opts...)
		}}).Build()
	h := &Handler{Client: cli}
	stored := &v1.Workload{}
	assert.NilError(t, cli.Get(context.Background(), client.ObjectKey{Name: workload.Name}, stored))
	assert.NilError(t, h.deleteAdminWorkload(context.Background(), stored, "alice", "the workload is stopped by alice"))
	assert.Equal(t, atDelete, "manual")
	assert.Equal(t, byAtDelete, "alice")

	kept := genMockWorkload("c1", "ws1")
	v1.SetAnnotation(kept, v1.WorkloadStopReasonAnnotation, "timeout")
	assert.NilError(t, cli.Create(context.Background(), kept))
	h.recordManualStop(context.Background(), kept, "alice")
	assert.Equal(t, v1.GetAnnotation(kept, v1.WorkloadStopReasonAnnotation), "timeout")
	assert.Equal(t, v1.GetAnnotation(kept, v1.WorkloadStoppedByAnnotation), "")

	// A workload that has already ended was not stopped by the user, and gets no reason.
	ended := genMockWorkload("c1", "ws1")
	ended.Status.Phase = v1.WorkloadSucceeded
	assert.NilError(t, cli.Create(context.Background(), ended))
	h.recordManualStop(context.Background(), ended, "alice")
	assert.Equal(t, v1.GetAnnotation(ended, v1.WorkloadStopReasonAnnotation), "")
	assert.Equal(t, v1.GetAnnotation(ended, v1.WorkloadStoppedByAnnotation), "")
}

// The stop and the delete APIs record the requesting user's id, not the display name, as the one who stopped the
// workload.
func TestStopAndDeleteWorkloadRecordStoppingUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	type impl func(h *Handler, c *gin.Context, name string, user *v1.User, roles []*v1.Role) (interface{}, error)
	for name, call := range map[string]impl{"stop": (*Handler).stopWorkloadImpl, "delete": (*Handler).deleteWorkloadImpl} {
		h, user, _ := newWorkloadMutateHandler("wl-by")
		var by string
		h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context,
			cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			by = v1.GetAnnotation(obj, v1.WorkloadStoppedByAnnotation)
			return cl.Delete(ctx, obj, opts...)
		}})
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.UserName, "alice")
		_, err := call(h, c, "wl-by", user, []*v1.Role{genMockRole()})
		assert.NilError(t, err, name)
		assert.Equal(t, by, user.Name, name)
	}
}

func TestRequestUserId(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "9f2c41d07ab3"}}
	assert.Equal(t, requestUserId(c, nil), "", "nothing known")
	assert.Equal(t, requestUserId(c, user), "9f2c41d07ab3", "the User's name is its id")
	c.Set(common.UserId, "from-context")
	assert.Equal(t, requestUserId(c, user), "from-context")
}

func TestPatchWorkloadWrapper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user, _ := newWorkloadMutateHandler("wl-patch")

	newPriority := 1
	body, _ := json.Marshal(view.PatchWorkloadRequest{Priority: &newPriority})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.UserName, v1.GetUserName(user))
	c.Set(common.Name, "wl-patch")
	h.PatchWorkload(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

// --- merged from workload_wrappers_test.go ---

func newWorkloadDBHandler(t *testing.T, ctrl *gomock.Controller) (*Handler, *v1.User, *mockdb.MockInterface) {
	t.Helper()
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("db.enable", "") })

	user := genMockUser()
	role := genMockRole()
	sch := runtime.NewScheme()
	_ = v1.AddToScheme(sch)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().WithObjects(user, role).WithScheme(sch).Build()
	mockDB := mockdb.NewMockInterface(ctrl)
	h := &Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(),
		dbClient:         mockDB,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}
	return h, user, mockDB
}

func TestListWorkloadWrapper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, user, mockDB := newWorkloadDBHandler(t, ctrl)
	mockDB.EXPECT().SelectWorkloadsForList(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]*dbclient.Workload{{WorkloadId: "wl-1", Workspace: "ws-1", Cluster: "c1"}}, nil).AnyTimes()
	mockDB.EXPECT().CountWorkloads(gomock.Any(), gomock.Any()).Return(1, nil).AnyTimes()
	mockDB.EXPECT().GetWorkloadStatisticsByWorkloadIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/?workspaceId=ws-1", nil)
	c.Set(common.UserId, user.Name)
	h.ListWorkload(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetWorkloadWrapper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, user, mockDB := newWorkloadDBHandler(t, ctrl)
	mockDB.EXPECT().GetWorkload(gomock.Any(), "wl-1").Return(&dbclient.Workload{
		WorkloadId:  "wl-1",
		Workspace:   "ws-1",
		Cluster:     "c1",
		DisplayName: "WL One",
		UserId:      sql.NullString{String: user.Name, Valid: true},
		GVK:         `{"group":"kubeflow.org","version":"v1","kind":"PyTorchJob"}`,
	}, nil).AnyTimes()
	mockDB.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	mockDB.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-1")
	h.GetWorkload(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetWorkloadCleansEmptyDispatchNodes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, user, mockDB := newWorkloadDBHandler(t, ctrl)
	mockDB.EXPECT().GetWorkload(gomock.Any(), "wl-clean").Return(&dbclient.Workload{
		WorkloadId:  "wl-clean",
		Workspace:   "ws-1",
		Cluster:     "c1",
		UserId:      sql.NullString{String: user.Name, Valid: true},
		WorkloadUId: sql.NullString{String: "uid-clean", Valid: true},
		GVK:         `{"group":"kubeflow.org","version":"v1","kind":"PyTorchJob"}`,
		Nodes:       sql.NullString{String: `[["","n1"],["n2"]]`, Valid: true},
		Ranks:       sql.NullString{String: `[["skip","0"],["1"]]`, Valid: true},
	}, nil)
	mockDB.EXPECT().ListWorkloadPods(gomock.Any(), "wl-clean", "uid-clean").Return(nil, nil)
	mockDB.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), "wl-clean", "uid-clean").Return(nil, nil)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-clean")
	h.GetWorkload(c)
	assert.Equal(t, http.StatusOK, rsp.Code)

	var body view.GetWorkloadResponse
	testifyassert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body))
	testifyassert.Equal(t, [][]string{{"n1"}, {"n2"}}, body.Nodes)
	testifyassert.Equal(t, [][]string{{"0"}, {"1"}}, body.Ranks)
}

func TestCompactDispatchNodesAndRanks(t *testing.T) {
	nodes, ranks := compactDispatchNodesAndRanks([]string{"", "n1", "n2"}, []string{"skip", "0", "1"})
	testifyassert.Equal(t, []string{"n1", "n2"}, nodes)
	testifyassert.Equal(t, []string{"0", "1"}, ranks)
}

func TestWorkloadProxyValidation_ErrorResponses(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		for _, tc := range []struct {
			name string
			code int
		}{
			{"userinfo", 400}, {"missing", 400}, {"unauthorized", 403}, {"unavailable", 503}, {"configuration", 500},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				h, user, w, cs := proxyAPIHandler(t)
				env := w.DeepCopy().Spec.Env
				env[common.ProxyUrl] = "http://proxy.example.com:3128"
				env[common.ProxyCredentialSecret] = "proxy-auth"
				if tc.name == "userinfo" {
					env[common.ProxyUrl] = "http://sample@example.com"
				}
				if tc.name == "unauthorized" {
					createProxyAPISecret(t, h, user)
					role := genMockRole()
					// May change the runner scale set (which runs privileged), but not read the secret.
					role.Rules = []v1.PolicyRule{{Resources: []string{strings.ToLower(v1.WorkloadKind), authority.WorkloadCICDPrivilegedKind}, Verbs: []v1.RoleVerb{v1.AllVerb}, GrantedUsers: []string{authority.GrantedAllUser}}}
					stored := &v1.Role{}
					assert.NilError(t, h.Get(context.Background(), client.ObjectKeyFromObject(role), stored))
					stored.Rules = role.Rules
					assert.NilError(t, h.Update(context.Background(), stored))
				}
				if tc.name == "unavailable" {
					cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, context.DeadlineExceeded })
				}
				if tc.name == "configuration" {
					h.clientSet = nil
				}
				var body []byte
				if method == http.MethodPost {
					body, _ = json.Marshal(view.CreateWorkloadRequest{WorkloadSpec: v1.WorkloadSpec{GroupVersionKind: w.Spec.GroupVersionKind, Workspace: w.Spec.Workspace, Env: env}, GitHubAuth: patAuth("example-auth-value")})
				} else {
					body, _ = json.Marshal(view.PatchWorkloadRequest{Env: &env})
				}
				writer := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(method, "/", bytes.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(common.UserId, user.Name)
				c.Set(common.Name, w.Name)
				if method == http.MethodPost {
					h.CreateWorkload(c)
				} else {
					h.PatchWorkload(c)
				}
				assert.Equal(t, writer.Code, tc.code)
				assert.Assert(t, strings.Contains(writer.Body.String(), "env.PROXY_"))
				assert.Assert(t, !strings.Contains(writer.Body.String(), "sample@example.com"))
				current := &v1.Workload{}
				assert.NilError(t, h.Get(context.Background(), client.ObjectKeyFromObject(w), current))
				assert.DeepEqual(t, current.Spec.Env, w.Spec.Env)
			})
		}
	}
}

func TestFailedWorkloadMessage_ListAndDetail(t *testing.T) {
	h, user, _, _ := proxyAPIHandler(t)
	reads := 0
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		reads++
		return fmt.Errorf("live object reclaimed")
	}})
	conditions := []metav1.Condition{
		{Type: string(v1.AdminFailed), Status: metav1.ConditionTrue, Reason: commonworkload.GenerateDispatchReason(1), Message: "previous attempt", LastTransitionTime: metav1.Now()},
		{Type: string(v1.K8sFailed), Status: metav1.ConditionTrue, Reason: commonworkload.GenerateDispatchReason(2), Message: "registration timed out ARC controller: proxy connection refused", LastTransitionTime: metav1.Now()},
	}
	data, err := json.Marshal(conditions)
	assert.NilError(t, err)
	row := &dbclient.Workload{WorkloadId: "reclaimed-workload", Phase: sql.NullString{String: string(v1.WorkloadFailed), Valid: true}, DispatchCount: 2, Conditions: sql.NullString{String: string(data), Valid: true}, GVK: `{"kind":"AutoscalingRunnerSet"}`}
	list := h.cvtDBWorkloadToResponseItem(context.Background(), row)
	detail := h.cvtDBWorkloadToGetResponse(context.Background(), user, []*v1.Role{genMockRole()}, row)
	assert.Equal(t, list.Message, conditions[1].Message)
	assert.Equal(t, detail.Message, list.Message)
	assert.Equal(t, reads, 0)
}

func TestFailedWorkloadMessage_LegacyAndMalformed(t *testing.T) {
	h, user, _, _ := proxyAPIHandler(t)
	for _, tc := range []struct {
		conditions string
		want       string
	}{
		{"", commonworkload.WorkloadFailureFallback}, {"[]", commonworkload.WorkloadFailureFallback}, {"null", commonworkload.WorkloadFailureFallback},
		{"{invalid json", "Workload failed; stored failure details could not be read."},
	} {
		row := &dbclient.Workload{Phase: sql.NullString{String: string(v1.WorkloadFailed), Valid: true}, Conditions: sql.NullString{String: tc.conditions, Valid: true}, GVK: `{"kind":"AutoscalingRunnerSet"}`}
		assert.Equal(t, h.cvtDBWorkloadToResponseItem(context.Background(), row).Message, tc.want)
		assert.Equal(t, h.cvtDBWorkloadToGetResponse(context.Background(), user, []*v1.Role{genMockRole()}, row).Message, tc.want)
	}
}

func TestWorkloadProxyValidation_ConflictRetry(t *testing.T) {
	h, user, w, cs := proxyAPIHandler(t)
	source := createProxyAPISecret(t, h, user)
	env := w.DeepCopy().Spec.Env
	env[common.ProxyUrl] = "http://proxy.example.com:3128"
	env[common.ProxyCredentialSecret] = source.Name
	attempts := 0
	reads := 0
	cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads > 1 {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, source.Name)
		}
		return false, nil, nil
	})
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{Update: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		attempts++
		return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, w.Name, fmt.Errorf("concurrent workload update"))
	}})
	body, _ := json.Marshal(view.PatchWorkloadRequest{Env: &env, GitHubAuth: patAuth("example-rotation-auth")})
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader(body))
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, w.Name)
	h.PatchWorkload(c)
	assert.Equal(t, writer.Code, http.StatusBadRequest)
	assert.Equal(t, reads, 2)
	assert.Equal(t, attempts, 1)
	current := &v1.Workload{}
	assert.NilError(t, h.Get(context.Background(), client.ObjectKeyFromObject(w), current))
	assert.DeepEqual(t, current.Spec.Env, w.Spec.Env)
	secrets, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(secrets.Items), 1)
}

func TestWorkloadProxyValidation_SafeErrorLogs(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	var captured bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&captured)
	h, user, w, _ := proxyAPIHandler(t)
	endpoint := "http://example-user:example-value@proxy.example.com"
	env := w.DeepCopy().Spec.Env
	env[common.ProxyUrl] = endpoint
	body, _ := json.Marshal(view.PatchWorkloadRequest{Env: &env})
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader(body))
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, w.Name)
	h.PatchWorkload(c)
	klog.Flush()
	assert.Equal(t, writer.Code, http.StatusBadRequest)
	assert.Assert(t, strings.Contains(captured.String(), "userinfo is not allowed"))
	assert.Assert(t, !strings.Contains(captured.String(), endpoint))
	assert.Assert(t, !strings.Contains(captured.String(), "example-value"))
}

func TestSanitizePatchWorkloadRequestForLog(t *testing.T) {
	req := &view.PatchWorkloadRequest{
		GitHubAuth: &view.GitHubAuthRequest{Token: "github-token", PrivateKey: "private-key"},
		GitHubApp:  &view.GitHubAppRequest{AppId: "123", PrivateKey: "app-key"},
		ProxyAuth:  &view.ProxyAuthRequest{Username: "proxy-user", Password: "proxy-password"},
	}

	sanitized := sanitizePatchWorkloadRequestForLog(req)

	assert.Equal(t, sanitized.GitHubAuth.Token, "")
	assert.Equal(t, sanitized.GitHubAuth.PrivateKey, "")
	assert.Equal(t, sanitized.GitHubApp.AppId, "123")
	assert.Equal(t, sanitized.GitHubApp.PrivateKey, "")
	assert.Equal(t, sanitized.ProxyAuth.Username, req.ProxyAuth.Username)
	assert.Equal(t, sanitized.ProxyAuth.Password, "")
	assert.Equal(t, req.GitHubAuth.Token, "github-token")
	assert.Equal(t, req.GitHubAuth.PrivateKey, "private-key")
	assert.Equal(t, req.GitHubApp.PrivateKey, "app-key")
	assert.Equal(t, req.ProxyAuth.Password, "proxy-password")
}

func TestFailedWorkloadMessage_MalformedDecodeLog(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	var captured bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&captured)
	message := failedDBWorkloadMessage(&dbclient.Workload{Conditions: sql.NullString{String: "invalid-sensitive-payload", Valid: true}})
	klog.Flush()
	assert.Equal(t, message, "Workload failed; stored failure details could not be read.")
	assert.Assert(t, strings.Contains(captured.String(), "failed to decode stored workload failure conditions"))
	assert.Assert(t, !strings.Contains(captured.String(), "invalid-sensitive-payload"))
}

func TestValidateWorkloadId(t *testing.T) {
	assert.NilError(t, validateWorkloadId("runner-ci"))
	assert.NilError(t, validateWorkloadId("a"))

	for _, id := range []string{
		"Runner-CI", // uppercase is not a DNS subdomain
		"bad_name!", // underscore and bang
		"-leading",  // must start alphanumeric
		strings.Repeat("x", 254),
	} {
		assert.Assert(t, validateWorkloadId(id) != nil, "expected rejection for %q", id)
	}

	// Long enough for an object name but too long for the owner label it becomes.
	assert.Assert(t, validateWorkloadId(strings.Repeat("x", 100)) != nil)
}

func TestGetWorkloadForAuthDBDisabled(t *testing.T) {
	// DB disabled -> falls back to admin (controller-runtime) workload lookup.
	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}}
	h, _ := newAdminHandlerWithObjects(wl)
	got, err := h.getWorkloadForAuth(context.Background(), "wl-1")
	testifyassert.NoError(t, err)
	assert.Equal(t, "wl-1", got.Name)
}

func TestParseGetPodLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Defaults applied.
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	q, err := parseGetPodLogQuery(c, "main")
	testifyassert.NoError(t, err)
	assert.Equal(t, "main", q.Container)
	assert.Assert(t, q.TailLines > 0)

	// Explicit container/tailLines from query.
	rsp2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rsp2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/?container=side&tailLines=50", nil)
	q2, err := parseGetPodLogQuery(c2, "main")
	testifyassert.NoError(t, err)
	assert.Equal(t, "side", q2.Container)
	assert.Equal(t, int64(50), q2.TailLines)
}

// idleRoles reaches the workload as the idle-roles annotation; an empty list
// writes nothing, so the workload keeps the default of probing every worker.
func TestApplyInferaOptionsWritesIdleRoles(t *testing.T) {
	workload := &v1.Workload{}
	applyInferaOptions(workload, &view.DynamoOptions{IdleRoles: []string{"prefill", "decode"}})
	assert.Equal(t, v1.GetAnnotation(workload, v1.InferaIdleRolesAnnotation), "prefill,decode")

	empty := &v1.Workload{}
	applyInferaOptions(empty, &view.DynamoOptions{IdleRoles: []string{}})
	assert.Equal(t, v1.HasAnnotation(empty, v1.InferaIdleRolesAnnotation), false)
}

// Test_createWorkloadImpl_CICDKeyFailureCreatesNothing checks that a CICD workload whose API key
// cannot be attached is refused and never written.
func Test_createWorkloadImpl_CICDKeyFailureCreatesNothing(t *testing.T) {
	setAuthMode(t, "builtin")
	stubCICDPlatformKey(t, "")
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind
	user := genMockUser()
	role := genMockRole()
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().WithObjects(user, role).WithScheme(scheme.Scheme).Build()
	h := Handler{Client: fakeCtrlClient, clientSet: k8sfake.NewSimpleClientset(), accessController: authority.NewAccessController(fakeCtrlClient)}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

	_, err := h.createWorkloadImpl(c, workload, user, []*v1.Role{role})
	assert.ErrorContains(t, err, "failed to resolve an API key")
	got := &v1.Workload{}
	assert.Assert(t, fakeCtrlClient.Get(context.Background(), client.ObjectKeyFromObject(workload), got) != nil)
}
