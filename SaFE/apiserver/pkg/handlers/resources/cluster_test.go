/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	testifyassert "github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/pointer"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// TestCvtToClusterResponseItem tests conversion from v1.Cluster to ClusterResponseItem
func TestCvtToClusterResponseItem(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name    string
		cluster *v1.Cluster
		want    view.ClusterResponseItem
	}{
		{
			name: "basic cluster",
			cluster: &v1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-cluster",
					CreationTimestamp: metav1.NewTime(now),
					Labels: map[string]string{
						v1.UserIdLabel: "user-123",
					},
				},
				Status: v1.ClusterStatus{
					ControlPlaneStatus: v1.ControlPlaneStatus{
						Phase: v1.ReadyPhase,
					},
				},
			},
			want: view.ClusterResponseItem{
				ClusterId:    "test-cluster",
				UserId:       "user-123",
				Phase:        string(v1.ReadyPhase),
				IsProtected:  false,
				CreationTime: now.Format("2006-01-02T15:04:05"),
			},
		},
		{
			name: "protected cluster",
			cluster: &v1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "prod-cluster",
					CreationTimestamp: metav1.NewTime(now),
					Labels: map[string]string{
						v1.UserIdLabel:  "admin-user",
						v1.ProtectLabel: "",
					},
				},
				Status: v1.ClusterStatus{
					ControlPlaneStatus: v1.ControlPlaneStatus{
						Phase: v1.ReadyPhase,
					},
				},
			},
			want: view.ClusterResponseItem{
				ClusterId:    "prod-cluster",
				UserId:       "admin-user",
				Phase:        string(v1.ReadyPhase),
				IsProtected:  true,
				CreationTime: now.Format("2006-01-02T15:04:05"),
			},
		},
		{
			name: "cluster without user",
			cluster: &v1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "no-user-cluster",
					CreationTimestamp: metav1.NewTime(now),
				},
				Status: v1.ClusterStatus{
					ControlPlaneStatus: v1.ControlPlaneStatus{
						Phase: v1.CreatingPhase,
					},
				},
			},
			want: view.ClusterResponseItem{
				ClusterId:    "no-user-cluster",
				UserId:       "",
				Phase:        string(v1.CreatingPhase),
				IsProtected:  false,
				CreationTime: now.Format("2006-01-02T15:04:05"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cvtToClusterResponseItem(tt.cluster)
			assert.Equal(t, tt.want.ClusterId, result.ClusterId)
			assert.Equal(t, tt.want.UserId, result.UserId)
			assert.Equal(t, tt.want.Phase, result.Phase)
			assert.Equal(t, tt.want.IsProtected, result.IsProtected)
			// Time comparison - format should match
			assert.Contains(t, result.CreationTime, now.Format("2006-01-02"))
		})
	}
}

// TestParseProcessNodesRequest tests parsing of process nodes request
func TestParseProcessNodesRequest(t *testing.T) {
	tests := []struct {
		name    string
		action  string
		nodeIds []string
		wantErr bool
	}{
		{
			name:    "add nodes",
			action:  "add",
			nodeIds: []string{"node1", "node2", "node3"},
			wantErr: false,
		},
		{
			name:    "remove nodes",
			action:  "remove",
			nodeIds: []string{"node1"},
			wantErr: false,
		},
		{
			name:    "empty node list",
			action:  "add",
			nodeIds: []string{},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &view.ProcessNodesRequest{
				Action:  tt.action,
				NodeIds: tt.nodeIds,
			}

			assert.Equal(t, tt.action, req.Action)
			assert.Equal(t, len(tt.nodeIds), len(req.NodeIds))
		})
	}
}

// --- merged from cluster_crud_test.go ---

func TestGenerateCluster(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	req := &view.CreateClusterRequest{
		Name:           "cluster-1",
		Description:    "desc",
		Labels:         map[string]string{"team": "infra", v1.PrimusSafePrefix + "x": "skip"},
		IsProtected:    true,
		IsControlPlane: true,
	}
	cluster, err := h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.NoError(t, err)
	assert.Equal(t, "cluster-1", cluster.Name)
	assert.Equal(t, "infra", cluster.Labels["team"])
	testifyassert.True(t, v1.IsProtected(cluster))
	testifyassert.True(t, v1.HasLabel(cluster, v1.ClusterControlPlaneLabel))
	assert.Empty(t, v1.GetAnnotation(cluster, v1.ClusterAdoptAnnotation))

	req.Adopt = true
	adopted, err := h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.NoError(t, err)
	assert.Equal(t, v1.TrueStr, v1.GetAnnotation(adopted, v1.ClusterAdoptAnnotation))
	assert.Equal(t, v1.TrueStr, v1.GetAnnotation(adopted, v1.ClusterAdoptWorkloadsAnnotation))
	testifyassert.False(t, v1.HasAnnotation(cluster, v1.ClusterAdoptWorkloadsAnnotation))
	testifyassert.False(t, v1.HasLabel(adopted, v1.ClusterControlPlaneLabel))
	testifyassert.Empty(t, v1.GetAdoptControlPlaneIPs(adopted))

	req.ControlPlaneIPs = []string{"10.235.225.238", "10.235.225.239", "10.235.225.240"}
	withIPs, err := h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.NoError(t, err)
	assert.Equal(t, []string{"10.235.225.238", "10.235.225.239", "10.235.225.240"}, v1.GetAdoptControlPlaneIPs(withIPs))
	// A nil slice is encoded as null, which the Cluster CRD rejects. An adopted cluster has no nodes yet.
	raw, err := json.Marshal(withIPs)
	testifyassert.NoError(t, err)
	testifyassert.Contains(t, string(raw), `"nodes":[]`)
	testifyassert.NotContains(t, string(raw), `"nodes":null`)
	assert.Empty(t, v1.GetAnnotation(withIPs, v1.ClusterApiserverPortAnnotation))
	assert.Equal(t, v1.DefaultApiserverPort, v1.GetApiserverPort(withIPs))

	req.ApiserverPort = 443
	req.ApiserverServerName = "lb-apiserver.kubernetes.local"
	gateway, err := h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.NoError(t, err)
	assert.Equal(t, 443, v1.GetApiserverPort(gateway))
	assert.Equal(t, "lb-apiserver.kubernetes.local", v1.GetApiserverServerName(gateway))
	detail := cvtToGetClusterResponse(context.Background(), h.Client, gateway)
	assert.Equal(t, 443, detail.ApiserverPort)
	assert.Equal(t, "lb-apiserver.kubernetes.local", detail.ApiserverServerName)
	assert.Empty(t, detail.NodeTemplateId)

	req.NodeTemplateId = "node-template"
	withTemplate, err := h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.NoError(t, err)
	assert.Equal(t, "node-template", v1.GetAnnotation(withTemplate, v1.ClusterAdoptNodeTemplateAnnotation))
	assert.Equal(t, "node-template", cvtToGetClusterResponse(context.Background(), h.Client, withTemplate).NodeTemplateId)

	req.Adopt = false
	_, err = h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.Error(t, err)

	req.ApiserverPort, req.ApiserverServerName = 0, ""
	_, err = h.generateCluster(context.Background(), user, req, []byte(`{}`))
	testifyassert.Error(t, err)
}

func TestCreateClusterHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects()

	body, _ := json.Marshal(view.CreateClusterRequest{Name: "cluster-new"})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	h.CreateCluster(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestListClusterHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects(
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "b-cluster"}},
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "a-cluster"}},
	)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	h.ListCluster(c)
	assert.Equal(t, http.StatusOK, rsp.Code)

	var resp view.ListClusterResponse
	testifyassert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &resp))
	assert.Equal(t, 2, resp.TotalCount)
	assert.Equal(t, "a-cluster", resp.Items[0].ClusterId)
}

func TestGetClusterHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "c1")
	h.GetCluster(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestDeleteClusterHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("protected cluster cannot be deleted", func(t *testing.T) {
		protected := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{
			Name:   "c-prot",
			Labels: map[string]string{v1.ProtectLabel: ""},
		}}
		h, user := newAdminHandlerWithObjects(protected)
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "c-prot")
		h.DeleteCluster(c)
		testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
	})

	t.Run("successful delete (no running workloads)", func(t *testing.T) {
		h, user := newAdminHandlerWithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c-del"}})
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "c-del")
		h.DeleteCluster(c)
		assert.Equal(t, http.StatusOK, rsp.Code)
	})
}

func TestPatchClusterHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})

	protected := true
	body, _ := json.Marshal(view.PatchClusterRequest{IsProtected: &protected})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "c1")
	h.PatchCluster(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestApplyClusterPatch(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{
		Name:   "c1",
		Labels: map[string]string{"old": "v"},
	}}

	// No-op patch.
	changed, err := applyClusterPatch(cluster, &view.PatchClusterRequest{})
	testifyassert.NoError(t, err)
	testifyassert.False(t, changed)

	// Set protected + control plane + label changes.
	protected := true
	cp := true
	newLabels := map[string]string{"team": "infra"}
	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		IsProtected:    &protected,
		IsControlPlane: &cp,
		Labels:         &newLabels,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	testifyassert.True(t, v1.IsProtected(cluster))
	assert.Equal(t, "infra", cluster.Labels["team"])
	// Old custom label removed.
	_, ok := cluster.Labels["old"]
	testifyassert.False(t, ok)

	img := "primussafe/kubespray:v2.31.0"
	ver := "1.35.4"
	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &img,
		KubeVersion:    &ver,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	assert.Equal(t, img, *cluster.Spec.ControlPlane.KubeSprayImage)
	assert.Equal(t, ver, *cluster.Spec.ControlPlane.KubeVersion)

	maxPods := uint32(250)
	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeletMaxPods: &maxPods,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	assert.Equal(t, maxPods, *cluster.Spec.ControlPlane.KubeletMaxPods)

	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &img,
		KubeVersion:    &ver,
		KubeletMaxPods: &maxPods,
	})
	testifyassert.NoError(t, err)
	testifyassert.False(t, changed)

	cluster.Status.ControlPlaneStatus.Phase = v1.UpgradeFailedPhase
	v1.SetAnnotation(cluster, v1.ClusterUpgradeRetryCountAnnotation, "3")
	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &img,
		KubeVersion:    &ver,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	assert.Equal(t, "0", v1.GetAnnotation(cluster, v1.ClusterUpgradeRetryCountAnnotation))

	cluster.Status.ControlPlaneStatus.Phase = v1.UpgradingPhase
	v1.SetAnnotation(cluster, v1.ClusterUpgradeRetryCountAnnotation, "2")
	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &img,
		KubeVersion:    &ver,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	assert.Equal(t, "0", v1.GetAnnotation(cluster, v1.ClusterUpgradeRetryCountAnnotation))
}

func TestValidateClusterUpgradePatchFillsAdoptedCluster(t *testing.T) {
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{v1.ClusterAdoptAnnotation: v1.TrueStr}},
		Status:     v1.ClusterStatus{ControlPlaneStatus: v1.ControlPlaneStatus{Phase: v1.ReadyPhase}},
	}
	image := " primussafe/kubespray:20200530 "
	version := "1.32.5"
	req := &view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &version}
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster, req))
	assert.Equal(t, "primussafe/kubespray:20200530", *req.KubeSprayImage)

	// The first record is not checked against the supported pairs, see TestValidateClusterUpgradePatchRecordsExistingInstallation.
	mismatched := "1.33.7"
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster,
		&view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &mismatched}))

	installed := cluster.DeepCopy()
	installed.SetAnnotations(nil)
	err := validateClusterUpgradePatch(installed, &view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &version})
	testifyassert.Error(t, err)
}

// TestValidateClusterUpgradePatchRecordsExistingInstallation verifies an adopted cluster can first record
// an installation whose KubeSpray image is outside the supported pairs.
func TestValidateClusterUpgradePatchRecordsExistingInstallation(t *testing.T) {
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{v1.ClusterAdoptAnnotation: v1.TrueStr}},
		Status:     v1.ClusterStatus{ControlPlaneStatus: v1.ControlPlaneStatus{Phase: v1.ReadyPhase}},
	}
	image := " quay.io/kubespray/kubespray:v2.24.0 "
	version := "1.32.5"
	req := &view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &version}
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster, req))
	assert.Equal(t, "quay.io/kubespray/kubespray:v2.24.0", *req.KubeSprayImage)

	malformed := "1.32.5; touch /tmp/unsafe"
	testifyassert.Error(t, validateClusterUpgradePatch(cluster,
		&view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &malformed}))
}

func TestValidateClusterUpgradePatch(t *testing.T) {
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			v1.ClusterAppliedKubeVersionAnnotation:    "1.32.5",
			v1.ClusterAppliedKubeSprayImageAnnotation: "primussafe/kubespray:20200530",
		}},
		Status: v1.ClusterStatus{ControlPlaneStatus: v1.ControlPlaneStatus{Phase: v1.ReadyPhase}},
	}
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")

	image := " primussafe/kubespray:v2.29.1 "
	version := " 1.33.7 "
	req := &view.PatchClusterRequest{KubeSprayImage: &image, KubeVersion: &version}
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster, req))
	assert.Equal(t, "primussafe/kubespray:v2.29.1", *req.KubeSprayImage)
	assert.Equal(t, "1.33.7", *req.KubeVersion)

	zero := uint32(0)
	err := validateClusterUpgradePatch(cluster, &view.PatchClusterRequest{KubeletMaxPods: &zero})
	testifyassert.Error(t, err)

	maxPods := uint32(250)
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster,
		&view.PatchClusterRequest{KubeletMaxPods: &maxPods}))

	tooManyPods := uint32(255)
	err = validateClusterUpgradePatch(cluster,
		&view.PatchClusterRequest{KubeletMaxPods: &tooManyPods})
	testifyassert.Error(t, err)

	noBaseline := cluster.DeepCopy()
	noBaseline.SetAnnotations(nil)
	err = validateClusterUpgradePatch(noBaseline,
		&view.PatchClusterRequest{KubeletMaxPods: &maxPods})
	testifyassert.Error(t, err)

	custom := cluster.DeepCopy()
	custom.Spec.ControlPlane.KubeSprayImage = pointer.String("custom/kubespray:installed")
	custom.Spec.ControlPlane.KubeVersion = pointer.String("1.31.9")
	v1.SetAnnotation(custom, v1.ClusterAppliedKubeSprayImageAnnotation, "custom/kubespray:installed")
	v1.SetAnnotation(custom, v1.ClusterAppliedKubeVersionAnnotation, "1.31.9")
	testifyassert.NoError(t, validateClusterUpgradePatch(custom,
		&view.PatchClusterRequest{KubeletMaxPods: &maxPods}))
	customImage := "custom/kubespray:installed"
	customVersion := "1.31.9"
	testifyassert.NoError(t, validateClusterUpgradePatch(custom, &view.PatchClusterRequest{
		KubeSprayImage: &customImage,
		KubeVersion:    &customVersion,
		KubeletMaxPods: &maxPods,
	}))
	changed, err := applyClusterPatch(custom, &view.PatchClusterRequest{
		KubeSprayImage: &customImage,
		KubeVersion:    &customVersion,
		KubeletMaxPods: &maxPods,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	assert.Equal(t, maxPods, *custom.Spec.ControlPlane.KubeletMaxPods)

	invalidVersion := "1.33.7; touch /tmp/unsafe"
	err = validateClusterUpgradePatch(cluster, &view.PatchClusterRequest{KubeVersion: &invalidVersion})
	testifyassert.Error(t, err)

	skippedVersion := "1.35.4"
	skippedImage := "primussafe/kubespray:v2.31.0"
	err = validateClusterUpgradePatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &skippedImage,
		KubeVersion:    &skippedVersion,
	})
	testifyassert.Error(t, err)

	mismatchedVersion := "1.33.7"
	err = validateClusterUpgradePatch(cluster, &view.PatchClusterRequest{KubeVersion: &mismatchedVersion})
	testifyassert.Error(t, err)

	cluster.Status.ControlPlaneStatus.Phase = v1.UpgradingPhase
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.29.1")
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7")
	invalidCurrentMaxPods := uint32(500)
	cluster.Spec.ControlPlane.KubeletMaxPods = &invalidCurrentMaxPods
	appliedImage := "primussafe/kubespray:20200530"
	appliedVersion := "1.32.5"
	v1.SetAnnotation(cluster, v1.ClusterAppliedKubeSprayImageAnnotation, appliedImage)
	v1.SetAnnotation(cluster, v1.ClusterAppliedKubeVersionAnnotation, appliedVersion)
	testifyassert.NoError(t, validateClusterUpgradePatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &appliedImage,
		KubeVersion:    &appliedVersion,
	}))

	changed, err = applyClusterPatch(cluster, &view.PatchClusterRequest{
		KubeSprayImage: &appliedImage,
		KubeVersion:    &appliedVersion,
	})
	testifyassert.NoError(t, err)
	testifyassert.True(t, changed)
	testifyassert.Nil(t, cluster.Spec.ControlPlane.KubeletMaxPods)

	delete(cluster.Annotations, v1.ClusterAppliedKubeVersionAnnotation)
	err = validateClusterUpgradePatch(cluster, req)
	testifyassert.Error(t, err)
}

// --- merged from cluster_more_test.go ---

// newFullHandler builds a Handler with both a fake controller-runtime client
// (admin plane) and a k8s fake clientSet (local pods/secrets), seeded with the
// admin user/role and any extra CR objects.
func newFullHandler(crObjs []client.Object, k8sObjs ...runtime.Object) (*Handler, *v1.User) {
	mockUser := genMockUser()
	mockRole := genMockRole()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)

	all := append([]client.Object{mockUser, mockRole}, crObjs...)
	ctrlClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(all...).Build()
	h := &Handler{
		Client:           ctrlClient,
		clientSet:        k8sfake.NewSimpleClientset(k8sObjs...),
		accessController: authority.NewAccessController(ctrlClient),
	}
	return h, mockUser
}

func TestGetAdminCluster(t *testing.T) {
	h, _ := newFullHandler([]client.Object{&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}})

	_, err := h.getAdminCluster(context.Background(), "")
	testifyassert.Error(t, err)

	c, err := h.getAdminCluster(context.Background(), "c1")
	testifyassert.NoError(t, err)
	assert.Equal(t, "c1", c.Name)

	_, err = h.getAdminCluster(context.Background(), "missing")
	testifyassert.Error(t, err)
}

func TestCvtToGetClusterResponse(t *testing.T) {
	h, _ := newFullHandler(nil)
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Labels: map[string]string{"team": "infra"}},
	}
	resp := cvtToGetClusterResponse(context.Background(), h.Client, cluster)
	assert.Equal(t, "c1", resp.ClusterId)
	assert.Equal(t, "infra", resp.Labels["team"])
}

func TestGetLatestPodName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	older := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "pod-old", Namespace: common.PrimusSafeNamespace,
		Labels:            map[string]string{v1.ClusterManageClusterLabel: "c1"},
		CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
	}}
	newer := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "pod-new", Namespace: common.PrimusSafeNamespace,
		Labels:            map[string]string{v1.ClusterManageClusterLabel: "c1"},
		CreationTimestamp: metav1.NewTime(now),
	}}
	h, _ := newFullHandler(nil, older, newer)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	sel := labels.SelectorFromSet(map[string]string{v1.ClusterManageClusterLabel: "c1"})
	name, err := h.getLatestPodName(c, sel)
	testifyassert.NoError(t, err)
	assert.Equal(t, "pod-new", name)

	// No matching pods -> not found.
	sel2 := labels.SelectorFromSet(map[string]string{v1.ClusterManageClusterLabel: "other"})
	_, err = h.getLatestPodName(c, sel2)
	testifyassert.Error(t, err)
}

// --- merged from cluster_nodes_test.go ---

func readyCluster(name string) *v1.Cluster {
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c.Status.ControlPlaneStatus.Phase = v1.ReadyPhase
	return c
}

func TestProcessClusterNode(t *testing.T) {
	cluster := readyCluster("c1")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	h, _ := newAdminHandlerWithObjects(cluster, node)

	// Add node to cluster.
	err := h.processClusterNode(context.Background(), cluster, "node-1", v1.NodeActionAdd)
	testifyassert.NoError(t, err)

	// Node not found -> error.
	err = h.processClusterNode(context.Background(), cluster, "missing", v1.NodeActionAdd)
	testifyassert.Error(t, err)
}

func TestRemoveNodesFromWorkspaceNoWorkspace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	h, user := newAdminHandlerWithObjects(node)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set(common.UserId, user.Name)

	// Node has no workspace -> no-op, no error.
	err := h.removeNodesFromWorkspace(c, []string{"node-1"}, false)
	testifyassert.NoError(t, err)
}

func TestProcessClusterNodesHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("cluster not ready", func(t *testing.T) {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c-notready"}}
		h, user := newAdminHandlerWithObjects(cluster)
		body, _ := json.Marshal(view.ProcessNodesRequest{NodeIds: []string{"node-1"}, Action: v1.NodeActionAdd})
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "c-notready")
		h.ProcessClusterNodes(c)
		testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
	})

	t.Run("successful add", func(t *testing.T) {
		cluster := readyCluster("c1")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
		h, user := newAdminHandlerWithObjects(cluster, node)
		body, _ := json.Marshal(view.ProcessNodesRequest{NodeIds: []string{"node-1"}, Action: v1.NodeActionAdd})
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "c1")
		h.ProcessClusterNodes(c)
		assert.Equal(t, http.StatusOK, rsp.Code)
	})
}

// --- merged from cluster_read_redact_test.go ---

// TestRedactClusterInfra verifies the redaction helper clears every field that
// must be hidden from non-admin cluster readers.
func TestRedactClusterInfra(t *testing.T) {
	subnet := "10.0.0.0/16"
	svcAddr := "10.254.0.0/16"
	kubeSpray := "docker.io/kubespray:v1"
	maxPods := uint32(110)
	nodePrefix := uint32(24)
	resp := view.GetClusterResponse{
		Endpoint:              "10.0.0.1:6443",
		SSHSecretId:           "ssh-secret",
		ImageSecretId:         "img-secret",
		KubePodsSubnet:        &subnet,
		KubeNetworkNodePrefix: &nodePrefix,
		KubeServiceAddress:    &svcAddr,
		KubeSprayImage:        &kubeSpray,
		KubeletMaxPods:        &maxPods,
		Nodes:                 []string{"node-a", "node-b"},
		KubeApiServerArgs:     map[string]string{"foo": "bar"},
	}
	redactClusterInfra(&resp)
	testifyassert.Empty(t, resp.Endpoint)
	testifyassert.Empty(t, resp.SSHSecretId)
	testifyassert.Empty(t, resp.ImageSecretId)
	testifyassert.Nil(t, resp.KubePodsSubnet)
	testifyassert.Nil(t, resp.KubeNetworkNodePrefix)
	testifyassert.Nil(t, resp.Nodes)
	testifyassert.Nil(t, resp.KubeServiceAddress)
	testifyassert.Nil(t, resp.KubeApiServerArgs)
	testifyassert.Nil(t, resp.KubeSprayImage)
	testifyassert.Nil(t, resp.KubeletMaxPods)
}

// TestGetClusterRedactsInfraForNonAdmin verifies #2: getCluster returns
// control-plane infrastructure details only to system administrators; other
// authenticated users see the cluster with those fields redacted.
func TestGetClusterRedactsInfraForNonAdmin(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	admin := &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-c"},
		Spec:       v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.SystemAdminRole}},
	}
	// An ordinary user holds the default role, which is what lets it read clusters.
	normal := &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "user-c"},
		Spec:       v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.DefaultRole}},
	}
	subnet := "10.0.0.0/16"
	svcAddr := "10.254.0.0/16"
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	cluster.Spec.ControlPlane.SSHSecret = &corev1.ObjectReference{Name: "ssh-secret"}
	cluster.Spec.ControlPlane.ImageSecret = &corev1.ObjectReference{Name: "img-secret"}
	cluster.Spec.ControlPlane.KubePodsSubnet = &subnet
	cluster.Spec.ControlPlane.KubeServiceAddress = &svcAddr
	cluster.Spec.ControlPlane.Nodes = []string{"node-a", "node-b"}
	cluster.Spec.ControlPlane.KubeApiServerArgs = map[string]string{"foo": "bar"}

	objs := append(authtest.ChartRoles(t), admin, normal, cluster)
	ctrlClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	h := &Handler{Client: ctrlClient, accessController: &authority.AccessController{Client: ctrlClient}}

	newReq := func(userID string) *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Set(common.Name, "c1")
		c.Set(common.UserId, userID)
		return c
	}

	// Non-admin: control-plane infra fields must be redacted.
	res, err := h.getCluster(newReq("user-c"))
	testifyassert.NoError(t, err)
	got, ok := res.(view.GetClusterResponse)
	testifyassert.True(t, ok)
	assert.Equal(t, "c1", got.ClusterId)
	testifyassert.Empty(t, got.SSHSecretId)
	testifyassert.Empty(t, got.ImageSecretId)
	testifyassert.Nil(t, got.KubePodsSubnet)
	testifyassert.Nil(t, got.Nodes)
	testifyassert.Nil(t, got.KubeServiceAddress)
	testifyassert.Nil(t, got.KubeApiServerArgs)

	// Admin: control-plane infra fields must be present.
	res2, err := h.getCluster(newReq("admin-c"))
	testifyassert.NoError(t, err)
	got2, ok := res2.(view.GetClusterResponse)
	testifyassert.True(t, ok)
	assert.Equal(t, "ssh-secret", got2.SSHSecretId)
	assert.Equal(t, "img-secret", got2.ImageSecretId)
	testifyassert.NotNil(t, got2.KubePodsSubnet)
	testifyassert.NotNil(t, got2.Nodes)
	testifyassert.NotNil(t, got2.KubeServiceAddress)
}

func TestGetClusterPodLog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "kubespray-pod", Namespace: common.PrimusSafeNamespace,
		Labels:            map[string]string{v1.ClusterManageClusterLabel: "c1"},
		CreationTimestamp: metav1.Now(),
	}}
	h, user := newFullHandler([]client.Object{cluster}, pod)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "c1")
	h.GetClusterPodLog(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetClusterPodLogNoPod(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	h, user := newFullHandler([]client.Object{cluster})

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "c1")
	h.GetClusterPodLog(c)
	// No pod found -> not-implemented error.
	assert.NotEqual(t, http.StatusOK, rsp.Code)
}
