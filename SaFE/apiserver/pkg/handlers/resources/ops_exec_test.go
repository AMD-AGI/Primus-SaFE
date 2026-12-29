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
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func TestOpsAgentCallerAllowed(t *testing.T) {
	viper.Reset()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(common.VerifiedActorClient, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c), "empty allowlist refuses everyone")

	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	assert.True(t, opsAgentCallerAllowed(c))

	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Set(common.UserId, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c2), "UserId must never unlock ops-exec")

	c3, _ := gin.CreateTestContext(httptest.NewRecorder())
	c3.Set(common.ActorClientId, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c3), "Actor alone (audit subject) is not a verified client")

	c4, _ := gin.CreateTestContext(httptest.NewRecorder())
	c4.Set(common.UserType, "delegated")
	c4.Set(common.ActorClientId, "svc-ops")
	c4.Set(common.UserId, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c4), "subject-only act leaves VerifiedActorClient empty")
}

func TestOpsExecCommandSummary(t *testing.T) {
	assert.Equal(t, "uptime", opsExecCommandSummary("uptime"))
	assert.Equal(t, "kubectl (+5 args)", opsExecCommandSummary("kubectl --token=SECRET get nodes -o wide"))
	assert.Equal(t, "uptime", opsExecCommandSummary("OPS_TOKEN=secret uptime"))
	assert.Equal(t, "kubectl (+1 args)", opsExecCommandSummary("A=1 B=2 kubectl get"))
	assert.Equal(t, "", opsExecCommandSummary("   "))
}

func TestValidateOpsExecCommand(t *testing.T) {
	assert.NoError(t, validateOpsExecCommand("uptime", opsExecOnNode))
	assert.NoError(t, validateOpsExecCommand("journalctl -n 200 --no-pager", opsExecOnNode))
	assert.NoError(t, validateOpsExecCommand("journalctl -u kubelet -n 100 --no-pager --since 1h ago", opsExecOnNode))
	assert.NoError(t, validateOpsExecCommand("dmesg -T --level=err,warn", opsExecOnNode))
	assert.NoError(t, validateOpsExecCommand("crictl logs abc123 --tail 100", opsExecOnNode))
	assert.Error(t, validateOpsExecCommand("journalctl -f", opsExecOnNode))
	assert.Error(t, validateOpsExecCommand("rm -rf /", opsExecOnNode))
	assert.Error(t, validateOpsExecCommand("reboot", opsExecOnNode))
	assert.Error(t, validateOpsExecCommand("uptime; id", opsExecOnNode))

	assert.NoError(t, validateOpsExecCommand("kubectl get nodes -o wide", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl describe node worker-1", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl get pods -n ws-1 -o wide", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl logs -n ws-1 pod-1 --tail=200", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl logs -n ws-1 pod-1 -c worker --since=1h", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl -n autopilot logs deploy/autopilot-provisioner --tail=200", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl -n autopilot logs -l app.kubernetes.io/name=autopilot-gateway --tail=100", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("kubectl -n autopilot get pods -o wide", opsExecOnMaster))
	assert.NoError(t, validateOpsExecCommand("autopilot status", opsExecOnMaster))
	assert.Error(t, validateOpsExecCommand("autopilot apply something", opsExecOnMaster), "autopilot is exact-only")
	assert.Error(t, validateOpsExecCommand("kubectl logs -n ws-1 pod-1 -f", opsExecOnMaster))
	assert.Error(t, validateOpsExecCommand("kubectl -n autopilot delete pod x", opsExecOnMaster))
	assert.Error(t, validateOpsExecCommand("kubectl delete pod x", opsExecOnMaster))
	assert.Error(t, validateOpsExecCommand("kubectl get nodes; rm -rf /", opsExecOnMaster))
	assert.Error(t, validateOpsExecCommand("uptime", opsExecOnMaster), "host commands stay on the node allowlist")
	assert.Error(t, validateOpsExecCommand("", opsExecOnNode))
	assert.Error(t, validateOpsExecCommand(strings.Repeat("a", 513), opsExecOnNode), "over the length cap")
}

func TestNodeOpsExec_ForbiddenWithoutClient(t *testing.T) {
	viper.Reset()
	port := int32(22)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1", Port: &port},
	}
	h, user := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsExecRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.NodeOpsExec(c)
	assert.Equal(t, http.StatusForbidden, rsp.Code)
}

func TestNodeOpsExec_RejectsExternal(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	port := int32(22)
	cluster := "ccs300"
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "ext-1"},
		Spec: v1.NodeSpec{
			PrivateIP:     "10.0.0.9",
			Port:          &port,
			Cluster:       &cluster,
			LifecycleMode: v1.NodeLifecycleExternal,
			ExternalRef:   &v1.NodeExternalRef{Provider: "spur", AllocationId: "a", Generation: 1},
			SSHSecret:     &corev1.ObjectReference{Name: "ssh", Namespace: "default"},
		},
	}
	h, _ := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsExecRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.Name, "ext-1")
	h.NodeOpsExec(c)
	assert.Equal(t, http.StatusForbidden, rsp.Code)
}

func TestNodeOpsExec_RejectsShellMetacharacters(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	port := int32(22)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1", Port: &port},
	}
	h, _ := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsExecRequest{Command: "uptime; id"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.Name, "node-1")
	h.NodeOpsExec(c)
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
}

func TestNodeOpsExec_RunsAllowlistedCommandViaMaster(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	port := int32(22)
	clusterName := "ccs300"
	master := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master-1"},
		Spec: v1.NodeSpec{
			PrivateIP: "10.0.0.2",
			Port:      &port,
			SSHSecret: &corev1.ObjectReference{Name: "ssh", Namespace: "default"},
		},
	}
	worker := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec: v1.NodeSpec{
			PrivateIP: "10.0.0.1",
			Port:      &port,
			Cluster:   &clusterName,
			SSHSecret: &corev1.ObjectReference{Name: "ssh", Namespace: "default"},
		},
	}
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName},
		Spec: v1.ClusterSpec{
			ControlPlane: v1.ControlPlane{Nodes: []string{"master-1"}},
		},
	}
	h, _ := newAdminHandlerWithObjects(master, worker, cluster)
	orig := opsExecRunner
	t.Cleanup(func() { opsExecRunner = orig })
	opsExecRunner = func(_ context.Context, _ client.Client, jump, target *v1.Node, _ *v1.Cluster, command string) (*view.OpsExecResponse, error) {
		require.Equal(t, "master-1", jump.Name)
		require.Equal(t, "node-1", target.Name)
		require.Equal(t, "uptime", command)
		return &view.OpsExecResponse{ExitCode: 0, Stdout: "up 1 day\n", Target: target.Name}, nil
	}

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsExecRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.Name, "node-1")
	h.NodeOpsExec(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.OpsExecResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, 0, got.ExitCode)
	assert.Equal(t, "up 1 day\n", got.Stdout)
	assert.Equal(t, "node-1", got.Target)
}

func TestClusterOpsExec_RunsOnMaster(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	port := int32(22)
	master := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master-1"},
		Spec: v1.NodeSpec{
			PrivateIP: "10.0.0.2",
			Port:      &port,
			SSHSecret: &corev1.ObjectReference{Name: "ssh", Namespace: "default"},
		},
	}
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "ccs300"},
		Spec: v1.ClusterSpec{
			ControlPlane: v1.ControlPlane{Nodes: []string{"master-1"}},
		},
	}
	h, _ := newAdminHandlerWithObjects(master, cluster)
	orig := opsExecRunner
	t.Cleanup(func() { opsExecRunner = orig })
	opsExecRunner = func(_ context.Context, _ client.Client, jump, target *v1.Node, _ *v1.Cluster, command string) (*view.OpsExecResponse, error) {
		require.Nil(t, jump)
		require.Equal(t, "master-1", target.Name)
		require.Equal(t, "kubectl get nodes -o wide", command)
		return &view.OpsExecResponse{ExitCode: 0, Stdout: "NAME Ready\n", Target: target.Name}, nil
	}

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsExecRequest{Command: "kubectl get nodes -o wide"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.Name, "ccs300")
	h.ClusterOpsExec(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.OpsExecResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "NAME Ready\n", got.Stdout)
	assert.Equal(t, "master-1", got.Target)
}

func TestLimitedWriter(t *testing.T) {
	var buf bytes.Buffer
	w := &limitedWriter{buf: &buf, limit: 4}
	n, err := w.Write([]byte("abcdef"))
	require.NoError(t, err)
	assert.Equal(t, 6, n)
	assert.Equal(t, "abcd", buf.String())
}
