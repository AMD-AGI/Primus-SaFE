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
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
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
	assert.False(t, opsAgentCallerAllowed(c2), "UserId must never unlock ops-read")

	c3, _ := gin.CreateTestContext(httptest.NewRecorder())
	c3.Set(common.ActorClientId, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c3), "Actor alone (audit subject) is not a verified client")

	c4, _ := gin.CreateTestContext(httptest.NewRecorder())
	c4.Set(common.UserType, "delegated")
	c4.Set(common.ActorClientId, "svc-ops")
	c4.Set(common.UserId, "svc-ops")
	assert.False(t, opsAgentCallerAllowed(c4), "subject-only act leaves VerifiedActorClient empty")
}

func TestOpsReadCommandSummary(t *testing.T) {
	assert.Equal(t, "uptime", opsReadCommandSummary("uptime"))
	assert.Equal(t, "kubectl (+5 args)", opsReadCommandSummary("kubectl --token=SECRET get nodes -o wide"))
	assert.Equal(t, "uptime", opsReadCommandSummary("OPS_TOKEN=secret uptime"))
	assert.Equal(t, "kubectl (+1 args)", opsReadCommandSummary("A=1 B=2 kubectl get"))
	assert.Equal(t, "", opsReadCommandSummary("   "))
}

func TestValidateOpsReadCommand(t *testing.T) {
	assert.NoError(t, validateOpsReadCommand("uptime", opsReadOnNode))
	assert.NoError(t, validateOpsReadCommand("journalctl -n 200 --no-pager", opsReadOnNode))
	assert.NoError(t, validateOpsReadCommand("journalctl -u kubelet -n 100 --no-pager --since=1h", opsReadOnNode))
	assert.NoError(t, validateOpsReadCommand("dmesg -T --level=err,warn", opsReadOnNode))
	assert.NoError(t, validateOpsReadCommand("crictl logs abc123 --tail 100", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("journalctl -f", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("dmesg -C", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("dmesg --clear", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("dmesg -n 1", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("journalctl --setup-keys", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("journalctl --ro'tate'", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("journalctl '--vacuum-size=1K'", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("journalctl -n1 --cursor-file=/etc/ld.so.preload", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("crictl logs -tf x", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("rm -rf /", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("reboot", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand("uptime; id", opsReadOnNode))

	assert.NoError(t, validateOpsReadCommand("kubectl get nodes -o wide", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl describe node worker-1", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl get pods -n ws-1 -o wide", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl logs -n ws-1 pod-1 --tail=200", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl logs -n ws-1 pod-1 -c worker --since=1h", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl -n autopilot logs deploy/autopilot-provisioner --tail=200", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl -n autopilot logs -l app.kubernetes.io/name=autopilot-gateway --tail=100", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl -n autopilot get pods -o wide", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("autopilot status", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("autopilot apply something", opsReadOnMaster), "autopilot is exact-only")
	assert.Error(t, validateOpsReadCommand("kubectl logs -n ws-1 pod-1 -f", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl -n autopilot delete pod x", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl delete pod x", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl get nodes; rm -rf /", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl --cache-dir get config view --raw", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl --cache-dir get set image deployment/x c=y", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl get secrets -A -o yaml", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl --server=https://x get pods", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl get ns default -o go-template-file=/etc/kubernetes/pki/ca.key", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl cluster-info dump --output-directory=/etc/cron.d", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl explain pod", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl api-versions", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl top nodes", opsReadOnMaster))
	assert.NoError(t, validateOpsReadCommand("kubectl api-resources --api-group=apps", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl explain pod --output=go-template", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("kubectl top nodes --heapster-namespace=x", opsReadOnMaster))
	assert.Error(t, validateOpsReadCommand("uptime", opsReadOnMaster), "host commands stay on the node allowlist")
	for _, command := range []string{
		"kubectl get pods,secrets -A",
		"kubectl get all,secret -n kube-system",
		"kubectl get secrets.v1. -A",
		"kubectl get pod/a secret/b -n x",
		"kubectl get pod/a,secret/b -n x",
		"kubectl get pods secrets/b -n x",
		"kubectl describe pods,sa -n kube-system",
		"kubectl get clusters.amd.com -A",
		"kubectl get configmaps -A",
		"kubectl get nodeclasses -A",
		"kubectl get all -A",
		"kubectl get Pods -A",
		"kubectl get -A",
		"kubectl get pods, -A",
		"kubectl get pods -A -o yaml",
		"kubectl -o json get pods -A",
		"kubectl get deploy web -n x --output=yaml",
		"kubectl get pods -A -v=9",
		"kubectl -v 9 get pods -A",
		"kubectl logs -n x pod-1 --v=9",
		"kubectl top pods -v=9",
	} {
		assert.Error(t, validateOpsReadCommand(command, opsReadOnMaster), command)
	}
	for _, command := range []string{
		"kubectl get pods,events -n x",
		"kubectl get pod/a deploy/b -n x -o wide",
		"kubectl get pods a b -n x",
		"kubectl describe pod secret-reader -n x",
		"kubectl get daemonsets -A -o name",
		"kubectl describe gpupools.autopilot.amd.com pool-1",
	} {
		assert.NoError(t, validateOpsReadCommand(command, opsReadOnMaster), command)
	}
	assert.Error(t, validateOpsReadCommand("", opsReadOnNode))
	assert.Error(t, validateOpsReadCommand(strings.Repeat("a", 513), opsReadOnNode), "over the length cap")
}

func TestOpsReadSecretRef(t *testing.T) {
	nodeSecret := &corev1.ObjectReference{Name: "node-ssh", Namespace: "ns"}
	clusterSecret := &corev1.ObjectReference{Name: "cluster-ssh", Namespace: "ns"}
	node := &v1.Node{Spec: v1.NodeSpec{SSHSecret: nodeSecret}}
	cluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{SSHSecret: clusterSecret}}}
	assert.Equal(t, nodeSecret, opsReadSecretRef(node, cluster), "node secret wins")
	assert.Equal(t, clusterSecret, opsReadSecretRef(&v1.Node{}, cluster), "cluster secret when node has none")
	assert.Nil(t, opsReadSecretRef(&v1.Node{}, &v1.Cluster{}))
	assert.Nil(t, opsReadSecretRef(nil, nil))
}

func TestResolveClusterMaster(t *testing.T) {
	port := int32(22)
	secret := &corev1.ObjectReference{Name: "ssh", Namespace: "default"}
	good := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master-ok"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1", Port: &port, SSHSecret: secret},
	}
	noIP := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master-noip"},
		Spec:       v1.NodeSpec{Port: &port, SSHSecret: secret},
	}
	external := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master-ext"},
		Spec: v1.NodeSpec{
			PrivateIP: "10.0.0.9", Port: &port, SSHSecret: secret,
			LifecycleMode: v1.NodeLifecycleExternal,
			ExternalRef:   &v1.NodeExternalRef{Provider: "spur", AllocationId: "a", Generation: 1},
		},
	}
	h, _ := newAdminHandlerWithObjects(good, noIP, external)

	got, err := h.resolveClusterMaster(t.Context(), &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1"},
		Spec:       v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"missing", "master-noip", "master-ext", "master-ok"}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "master-ok", got.Name)

	_, err = h.resolveClusterMaster(t.Context(), nil)
	assert.Error(t, err)
	_, err = h.resolveClusterMaster(t.Context(), &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: nil}}})
	assert.Error(t, err)
	_, err = h.resolveClusterMaster(t.Context(), &v1.Cluster{
		Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"master-ext", "master-noip"}}},
	})
	assert.Error(t, err)
}

func TestParseOpsReadRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := func(s string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(s))
		c.Request.Header.Set("Content-Type", "application/json")
		return c
	}
	cmd, timeout, err := parseOpsReadRequest(body(`{"command":"uptime","timeoutSeconds":90}`), opsReadOnNode)
	require.NoError(t, err)
	assert.Equal(t, "uptime", cmd)
	assert.Equal(t, opsReadMaxTimeout, timeout, "timeout is capped")
	cmd, timeout, err = parseOpsReadRequest(body(`{"command":"uptime"}`), opsReadOnNode)
	require.NoError(t, err)
	assert.Equal(t, opsReadDefaultTimeout, timeout)
	_, _, err = parseOpsReadRequest(body(`{"command":"reboot"}`), opsReadOnNode)
	assert.Error(t, err)
	_, _, err = parseOpsReadRequest(body(`{`), opsReadOnNode)
	assert.Error(t, err)
}

func TestNodeOpsRead_ForbiddenWithoutClient(t *testing.T) {
	viper.Reset()
	port := int32(22)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1", Port: &port},
	}
	h, user := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsReadRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.NodeOpsRead(c)
	assert.Equal(t, http.StatusForbidden, rsp.Code)
}

func TestNodeOpsRead_RejectsExternal(t *testing.T) {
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
	h, user := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsReadRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "ext-1")
	h.NodeOpsRead(c)
	assert.Equal(t, http.StatusForbidden, rsp.Code)
}

func TestNodeOpsRead_RejectsShellMetacharacters(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	port := int32(22)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1", Port: &port},
	}
	h, user := newAdminHandlerWithObjects(node)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsReadRequest{Command: "uptime; id"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.NodeOpsRead(c)
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
}

func TestNodeOpsRead_RunsAllowlistedCommandViaMaster(t *testing.T) {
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
	h, user := newAdminHandlerWithObjects(master, worker, cluster)
	orig := opsReadRunner
	t.Cleanup(func() { opsReadRunner = orig })
	opsReadRunner = func(_ context.Context, _ client.Client, jump, target *v1.Node, _ *v1.Cluster, command string) (*view.OpsReadResponse, error) {
		require.Equal(t, "master-1", jump.Name)
		require.Equal(t, "node-1", target.Name)
		require.Equal(t, "uptime", command)
		return &view.OpsReadResponse{ExitCode: 0, Stdout: "up 1 day\n", Target: target.Name}, nil
	}

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsReadRequest{Command: "uptime"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.NodeOpsRead(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.OpsReadResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, 0, got.ExitCode)
	assert.Equal(t, "up 1 day\n", got.Stdout)
	assert.Equal(t, "node-1", got.Target)
}

func TestClusterOpsRead_RunsOnMaster(t *testing.T) {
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
	h, user := newAdminHandlerWithObjects(master, cluster)
	orig := opsReadRunner
	t.Cleanup(func() { opsReadRunner = orig })
	opsReadRunner = func(_ context.Context, _ client.Client, jump, target *v1.Node, _ *v1.Cluster, command string) (*view.OpsReadResponse, error) {
		require.Nil(t, jump)
		require.Equal(t, "master-1", target.Name)
		require.Equal(t, "kubectl get nodes -o wide", command)
		return &view.OpsReadResponse{ExitCode: 0, Stdout: "NAME Ready\n", Target: target.Name}, nil
	}

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	body, _ := json.Marshal(view.OpsReadRequest{Command: "kubectl get nodes -o wide"})
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "ccs300")
	h.ClusterOpsRead(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.OpsReadResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "NAME Ready\n", got.Stdout)
	assert.Equal(t, "master-1", got.Target)

	opsReadRunner = func(context.Context, client.Client, *v1.Node, *v1.Node, *v1.Cluster, string) (*view.OpsReadResponse, error) {
		return &view.OpsReadResponse{Stdout: "    Environment:\n      TOKEN:  s3cret\n    Mounts:  <none>\n"}, nil
	}
	rsp = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"command":"kubectl describe pod a -n x"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.VerifiedActorClient, "svc-ops")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "ccs300")
	h.ClusterOpsRead(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	assert.NotContains(t, rsp.Body.String(), "s3cret", "the answer leaves environment variables out")
}

func TestOpsRead_OnlyForSystemAdmins(t *testing.T) {
	viper.Reset()
	viper.Set("ops_agent.client_ids", []string{"svc-ops"})
	account := func(name string, roles ...v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: roles}}
	}
	restricted := account("restricted", v1.SystemAdminRole)
	restricted.Spec.RestrictedType = v1.UserFrozen
	h, admin := newAdminHandlerWithObjects(account("member", v1.DefaultRole),
		account("readonly", v1.SystemAdminReadonlyRole), restricted)
	h.accessController = &authority.AccessController{Client: h.Client}
	orig := opsReadRunner
	t.Cleanup(func() { opsReadRunner = orig })
	opsReadRunner = func(context.Context, client.Client, *v1.Node, *v1.Node, *v1.Cluster, string) (*view.OpsReadResponse, error) {
		t.Error("a command ran")
		return nil, nil
	}
	call := func(run gin.HandlerFunc, userId, body string) int {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.VerifiedActorClient, "svc-ops")
		c.Set(common.UserId, userId)
		c.Set(common.Name, "missing")
		run(c)
		return rsp.Code
	}
	for _, userId := range []string{"", "member", "readonly", "restricted"} {
		assert.Equal(t, http.StatusForbidden, call(h.ClusterOpsRead, userId, `{"command":"kubectl get nodes"}`), "cluster %q", userId)
		assert.Equal(t, http.StatusForbidden, call(h.NodeOpsRead, userId, `{"command":"uptime"}`), "node %q", userId)
	}
	assert.Equal(t, http.StatusUnauthorized, call(h.ClusterOpsRead, "unknown", `{"command":"kubectl get nodes"}`))
	assert.Equal(t, http.StatusNotFound, call(h.ClusterOpsRead, admin.Name, `{"command":"kubectl get nodes"}`), "an administrator passes the check")
	assert.Equal(t, http.StatusNotFound, call(h.NodeOpsRead, admin.Name, `{"command":"uptime"}`), "an administrator passes the check")
}

func TestHideDescribedEnvironment(t *testing.T) {
	described := strings.Join([]string{
		"Name:         pod-1",
		"Containers:",
		"  main:",
		"    Image:      img:1",
		"    Environment Variables from:",
		"      settings  ConfigMap  Optional: false",
		"    Environment:",
		"      TOKEN:   s3cret",
		"      CERT:    -----BEGIN",
		"               ",
		"               s3cret-2",
		"    Mounts:",
		"      /data from data (rw)",
		"  side:",
		"    Environment:  <none>",
		"    Mounts:       <none>",
		"Conditions:",
		"  Type    Status",
		"",
		"Events:  <none>",
	}, "\n")
	got := hideDescribedEnvironment("kubectl describe pod pod-1 -n x", described)
	assert.NotContains(t, got, "s3cret")
	assert.NotContains(t, got, "TOKEN")
	for _, kept := range []string{"    Environment:  <not shown>\n    Mounts:\n", "settings  ConfigMap", "/data from data", "    Environment:  <none>\n", "Conditions:", "\n\nEvents:  <none>"} {
		assert.Contains(t, got, kept)
	}
	assert.NotContains(t, hideDescribedEnvironment("kubectl describe pod a", "    Environment:\n      TOKEN:  s3cret"), "s3cret", "output cut at the limit")
	assert.Equal(t, described, hideDescribedEnvironment("kubectl logs pod-1 -n x", described), "only describe prints it")
}

func TestLimitedWriter(t *testing.T) {
	var buf bytes.Buffer
	w := &limitedWriter{buf: &buf, limit: 4}
	n, err := w.Write([]byte("abcdef"))
	require.NoError(t, err)
	assert.Equal(t, 6, n)
	assert.Equal(t, "abcd", buf.String())
}
