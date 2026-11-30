/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	testifyassert "github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/pointer"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func testHostsContent() *HostTemplateContent {
	return &HostTemplateContent{
		ClusterName:   "c1",
		PodHostsAlias: map[string]string{"host1": "1.2.3.4"},
	}
}

func testCluster(name string) *v1.Cluster {
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c.APIVersion = "amd.com/v1"
	c.Kind = "Cluster"
	return c
}

func TestKubesprayPatchConntrackModprobeWhen(t *testing.T) {
	out := kubesprayPatchConntrackModprobeWhen()
	assert.Contains(t, out, "cd /kubespray")
	assert.Contains(t, out, "modprobe_conntrack_module")
}

func TestGenerateWorkerPod(t *testing.T) {
	cluster := testCluster("c1")
	pod := generateWorkerPod(v1.ClusterCreateAction, cluster, "root", "echo hi", "img:1", "cm1", testHostsContent())
	assert.Equal(t, "c1-"+string(v1.ClusterCreateAction), pod.Name)
	assert.Equal(t, common.PrimusSafeNamespace, pod.Namespace)
	assert.Len(t, pod.Spec.Containers, 1)
	assert.Equal(t, "img:1", pod.Spec.Containers[0].Image)
	assert.Len(t, pod.Spec.HostAliases, 1)
}

// TestGenerateWorkerPodQuotesExtraArgs verifies control plane and kubelet extra args reach their
// config files as literal text, and a shell metacharacter in a value runs no command.
func TestGenerateWorkerPodQuotesExtraArgs(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "injected")
	payload := "$(touch " + marker + ") `touch " + marker + "` \"; touch " + marker + "; \" it's"
	cluster := testCluster("c1")
	cluster.Spec.ControlPlane.KubeApiServerArgs = map[string]string{"foo": payload}
	cluster.Spec.ControlPlane.KubeletConfigArgs = map[string]string{"bar": payload}
	pod := generateWorkerPod(v1.ClusterCreateAction, cluster, "root", "true", "img:1", "cm1", testHostsContent())

	apiServerFile := "roles/kubernetes/control-plane/defaults/main/main.yml"
	kubeletFile := "roles/kubernetes/node/defaults/main.yml"
	for _, rel := range []string{apiServerFile, kubeletFile} {
		assert.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o755))
		assert.NoError(t, os.WriteFile(filepath.Join(dir, rel), nil, 0o644))
	}
	script := strings.TrimPrefix(pod.Spec.Containers[0].Args[0], kubesprayPatchConntrackModprobeWhen()+" && ")
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, string(out))

	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "a shell command in an extra arg value was executed")
	apiServerYAML, err := os.ReadFile(filepath.Join(dir, apiServerFile))
	assert.NoError(t, err)
	assert.Contains(t, string(apiServerYAML), "  foo: "+payload)
	kubeletYAML, err := os.ReadFile(filepath.Join(dir, kubeletFile))
	assert.NoError(t, err)
	assert.Contains(t, string(kubeletYAML), "  bar: "+payload)
}

func TestGenerateUpgradeHostsIncludesManagedWorkers(t *testing.T) {
	cluster, r := planeClusterWithNode(t)
	worker := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker1",
			Labels: map[string]string{v1.ClusterIdLabel: cluster.Name},
		},
		Spec: v1.NodeSpec{
			Cluster:   pointer.String(cluster.Name),
			PrivateIP: "10.0.0.2",
		},
		Status: v1.NodeStatus{
			MachineStatus: v1.MachineStatus{Phase: v1.NodeReady, HostName: "worker1"},
			ClusterStatus: v1.NodeClusterStatus{Phase: v1.NodeManaged},
		},
	}
	testifyassert.NoError(t, r.Create(context.Background(), worker))

	hosts, err := r.generateUpgradeHosts(context.Background(), cluster, true)
	testifyassert.NoError(t, err)
	assert.Contains(t, hosts.NodeName, "worker1")
	testifyassert.Contains(t, strings.Join(hosts.NodeAndIP, "\n"), "worker1")
}

func TestGenerateUpgradeHostsAllowsUnavailableWorkerDuringUpgrade(t *testing.T) {
	cluster, r := planeClusterWithNode(t)
	worker := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker1",
			Labels: map[string]string{v1.ClusterIdLabel: cluster.Name},
		},
		Spec: v1.NodeSpec{
			Cluster:   pointer.String(cluster.Name),
			PrivateIP: "10.0.0.2",
		},
		Status: v1.NodeStatus{
			MachineStatus: v1.MachineStatus{HostName: "worker1"},
			ClusterStatus: v1.NodeClusterStatus{Phase: v1.NodeManaged},
		},
	}
	testifyassert.NoError(t, r.Create(context.Background(), worker))

	_, err := r.generateUpgradeHosts(context.Background(), cluster, true)
	testifyassert.Error(t, err)

	hosts, err := r.generateUpgradeHosts(context.Background(), cluster, false)
	testifyassert.NoError(t, err)
	assert.Contains(t, hosts.NodeName, "worker1")
}

func TestGenerateScaleWorkerPod(t *testing.T) {
	cluster := testCluster("c1")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	pod := generateScaleWorkerPod(v1.ClusterScaleUpAction, cluster, node, "root", "cmd", "img:1", "cm1", testHostsContent())
	assert.Equal(t, "n1", pod.Labels[v1.ClusterManageNodeLabel])
	assert.True(t, len(pod.OwnerReferences) >= 1)
}

func TestGetAdminCluster(t *testing.T) {
	scheme, _ := genMockScheme()
	cluster := testCluster("c1")
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	got, err := getAdminCluster(context.Background(), cl, "c1")
	assert.NoError(t, err)
	assert.Equal(t, "c1", got.Name)

	// Empty id -> nil, nil.
	got, err = getAdminCluster(context.Background(), cl, "")
	assert.NoError(t, err)
	assert.Nil(t, got)

	// Missing -> error.
	_, err = getAdminCluster(context.Background(), cl, "missing")
	assert.Error(t, err)
}

func TestGenerateHosts(t *testing.T) {
	scheme, _ := genMockScheme()
	cluster := testCluster("c1")
	cluster.Spec.ControlPlane.Nodes = []string{"node1"}

	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	node.Spec.PrivateIP = "10.0.0.1"
	node.Spec.PublicIP = "1.2.3.4"
	node.Status.MachineStatus.Phase = v1.NodeReady
	node.Status.MachineStatus.HostName = "host1"

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: common.PrimusSafeNamespace},
		Data:       map[string][]byte{"username": []byte("root")},
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(node, secret).Build()
	r := &ClusterBaseReconciler{Client: cl}

	hosts, err := r.generateHosts(context.Background(), cluster, nil)
	assert.NoError(t, err)
	assert.Equal(t, "c1", hosts.ClusterName)
	assert.Len(t, hosts.MasterName, 1)
}

func TestGuaranteeHostsConfigMapCreated(t *testing.T) {
	scheme, _ := genMockScheme()
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
	r := &ClusterBaseReconciler{Client: cl}
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: "p1"}
	hosts := &HostTemplateContent{ClusterName: "c1"}
	cm, err := r.guaranteeHostsConfigMapCreated(context.Background(), "c1", owner, hosts)
	assert.NoError(t, err)
	assert.Equal(t, "c1", cm.Name)
	// Second call updates the existing configmap.
	cm, err = r.guaranteeHostsConfigMapCreated(context.Background(), "c1", owner, hosts)
	assert.NoError(t, err)
	assert.NotNil(t, cm)
}

func TestClusterGetUsernameFromNodeSecret(t *testing.T) {
	scheme, _ := genMockScheme()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "node-ssh", Namespace: "ns"},
		Data:       map[string][]byte{"username": []byte("nodeuser")},
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := &ClusterBaseReconciler{Client: cl}
	node := &v1.Node{}
	node.Spec.SSHSecret = &corev1.ObjectReference{Name: "node-ssh", Namespace: "ns"}
	cluster := testCluster("c1")
	username, err := r.getUsername(context.Background(), node, cluster)
	assert.NoError(t, err)
	assert.Equal(t, "nodeuser", username)
}

func TestGenerateHostsNodeNotReady(t *testing.T) {
	scheme, _ := genMockScheme()
	cluster := testCluster("c1")
	cluster.Spec.ControlPlane.Nodes = []string{"node1"}
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	r := &ClusterBaseReconciler{Client: cl}
	// Node not ready -> error.
	_, err := r.generateHosts(context.Background(), cluster, nil)
	assert.Error(t, err)
}

// --- merged from cluster_helper_extra_test.go ---

func TestGetKubeSprayCreateCMD(t *testing.T) {
	cmd := getKubeSprayCreateCMD("root", "-e x=y")
	testifyassert.Contains(t, cmd, "cluster.yml")
	testifyassert.Contains(t, cmd, "-e x=y")
}

func TestGetKubeSprayHostsCMD(t *testing.T) {
	testifyassert.Contains(t, getKubeSprayHostsCMD("root"), "ansible all")
	nonRoot := getKubeSprayHostsCMD("user1")
	testifyassert.Contains(t, nonRoot, "useradd")
	testifyassert.Contains(t, nonRoot, "user1")
}

func TestGetKubeSprayEnv(t *testing.T) {
	cluster := &v1.Cluster{}
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.28")
	cluster.Spec.ControlPlane.KubeProxyMode = pointer.String("ipvs")
	maxPods := uint32(250)
	cluster.Spec.ControlPlane.KubeletMaxPods = &maxPods
	env := getKubeSprayEnv(cluster)
	testifyassert.Contains(t, env, "kube_version=1.28")
	testifyassert.Contains(t, env, "conntrack_modules")
	testifyassert.Contains(t, env, "kubelet_max_pods=250")
	testifyassert.Contains(t, env, "auto_renew_certificates=true")
}

func TestGetKubeSprayResetCMD(t *testing.T) {
	testifyassert.Contains(t, getKubeSprayResetCMD("root", ""), "reset.yml")
}

func TestGetKubeSprayUpgradeCMD(t *testing.T) {
	cmd := getKubeSprayUpgradeCMD("root", "-e kube_version=1.33.0")
	testifyassert.Contains(t, cmd, "upgrade-cluster.yml")
	testifyassert.Contains(t, cmd, "-e kube_version=1.33.0")
	testifyassert.Contains(t, cmd,
		`"drain_pod_selector":"primus-safe.cluster.manage.action!=upgrade"`)

	selector, err := labels.Parse(
		v1.ClusterManageActionLabel + "!=" + string(v1.ClusterUpgradeAction))
	testifyassert.NoError(t, err)
	testifyassert.True(t, selector.Matches(labels.Set{"app": "workload"}))
	testifyassert.False(t, selector.Matches(labels.Set{
		v1.ClusterManageActionLabel: string(v1.ClusterUpgradeAction),
	}))
}

func TestNeedsClusterUpgrade(t *testing.T) {
	cluster := &v1.Cluster{}
	testifyassert.False(t, needsClusterUpgrade(cluster))

	v1.SetAnnotation(cluster, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(cluster, v1.ClusterAppliedKubeSprayImageAnnotation, "img:old")
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("img:old")
	testifyassert.False(t, needsClusterUpgrade(cluster))

	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.33.0")
	testifyassert.True(t, needsClusterUpgrade(cluster))

	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	maxPods := uint32(250)
	cluster.Spec.ControlPlane.KubeletMaxPods = &maxPods
	testifyassert.True(t, needsClusterUpgrade(cluster))
}

// shellWords expands args with bash and returns the resulting words.
func shellWords(t *testing.T, args string) []string {
	t.Helper()
	out, err := exec.Command("bash", "-c", "set -- "+args+"; printf '%s\\0' \"$@\"").Output()
	assert.NoError(t, err)
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// TestGetKubeSprayEnvQuotesValues verifies each KubeSpray value reaches ansible as one literal word,
// and a shell metacharacter in a value runs no command.
func TestGetKubeSprayEnvQuotesValues(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "injected")
	payload := func(value string) string { return value + "; touch " + marker + " #" }
	cluster := testCluster("ccs300")
	cluster.Spec.ControlPlane.KubeVersion = pointer.String(payload("1.32.5"))
	cluster.Spec.ControlPlane.KubePodsSubnet = pointer.String(payload("172.16.0.0/12"))
	cluster.Spec.ControlPlane.KubeServiceAddress = pointer.String("'" + payload("192.168.0.0/16"))
	cluster.Spec.ControlPlane.KubeNetworkPlugin = pointer.String(payload("flannel"))
	cluster.Spec.ControlPlane.KubeProxyMode = pointer.String("ipvs")
	cluster.Spec.ControlPlane.NodeLocalDNSIP = pointer.String(payload("169.254.25.10"))

	words := shellWords(t, getKubeSprayEnv(cluster))
	for _, want := range []string{
		"kube_version=" + payload("1.32.5"),
		"kube_pods_subnet=" + payload("172.16.0.0/12"),
		"kube_service_addresses=" + "'" + payload("192.168.0.0/16"),
		"kube_network_plugin=" + payload("flannel"),
		"nodelocaldns_ip=" + payload("169.254.25.10"),
		"kube_proxy_mode=ipvs",
	} {
		assert.Contains(t, words, want)
	}
	_, err := os.Stat(marker)
	assert.True(t, os.IsNotExist(err), "a shell command in a KubeSpray value was executed")
}

// TestHasKubeSprayConfigRequiresStrictVersion verifies a malformed Kubernetes version does not enable KubeSpray operations.
func TestHasKubeSprayConfigRequiresStrictVersion(t *testing.T) {
	cluster := testCluster("ccs300")
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5; printf injected; #")
	assert.False(t, hasKubeSprayConfig(cluster))
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	assert.True(t, hasKubeSprayConfig(cluster))
}

func TestIsAllowedKubeVersionUpgrade(t *testing.T) {
	testifyassert.True(t, isAllowedKubeVersionUpgrade("1.32.5", "1.32.5"))
	testifyassert.True(t, isAllowedKubeVersionUpgrade("v1.32.5", "1.32.9"))
	testifyassert.True(t, isAllowedKubeVersionUpgrade("1.32.5", "1.33.0"))
	testifyassert.False(t, isAllowedKubeVersionUpgrade("1.32.5", "1.34.0"))
	testifyassert.False(t, isAllowedKubeVersionUpgrade("1.32.5", "1.32.4"))
	testifyassert.False(t, isAllowedKubeVersionUpgrade("1.32.5", ""))
	testifyassert.False(t, isAllowedKubeVersionUpgrade("", "1.33.0"))
	testifyassert.False(t, isAllowedKubeVersionUpgrade("1.32.5", "1.33.0; touch /tmp/unsafe"))
}

func TestGetKubesprayImage(t *testing.T) {
	assert.Equal(t, DefaultKubeSprayImage, getKubesprayImage(&v1.Cluster{}))
	cluster := &v1.Cluster{}
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("custom:1")
	assert.Equal(t, "custom:1", getKubesprayImage(cluster))
}

func TestGetNodeLabelsString(t *testing.T) {
	_, ok := getNodeLabelsString(&v1.Node{})
	testifyassert.False(t, ok)

	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"k": "v"}}}
	s, ok := getNodeLabelsString(node)
	testifyassert.True(t, ok)
	testifyassert.Contains(t, s, "\"k\":\"v\"")
}

func TestCreateKubernetesClusterOwnerReference(t *testing.T) {
	cluster := &v1.Cluster{}
	cluster.APIVersion = "amd.com/v1"
	cluster.Kind = "Cluster"
	cluster.Name = "c1"
	ref := createKubernetesClusterOwnerReference(cluster)
	assert.Equal(t, "c1", ref.Name)
	testifyassert.True(t, *ref.Controller)
}

func TestGuaranteeControllerPlane(t *testing.T) {
	// Pending phase -> true.
	c := &v1.Cluster{}
	c.Status.ControlPlaneStatus.Phase = v1.PendingPhase
	testifyassert.True(t, guaranteeControllerPlane(c))

	// Ready phase -> false.
	c2 := &v1.Cluster{}
	c2.Status.ControlPlaneStatus.Phase = v1.ReadyPhase
	testifyassert.False(t, guaranteeControllerPlane(c2))
}

func TestClusterGetNode(t *testing.T) {
	scheme, _ := genMockScheme()
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	r := &ClusterBaseReconciler{Client: cl}
	got, err := r.getNode(context.Background(), "n1")
	testifyassert.NoError(t, err)
	assert.Equal(t, "n1", got.Name)

	_, err = r.getNode(context.Background(), "missing")
	testifyassert.Error(t, err)
}

func TestClusterGetUsername(t *testing.T) {
	scheme, _ := genMockScheme()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: common.PrimusSafeNamespace},
		Data:       map[string][]byte{"username": []byte("admin")},
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := &ClusterBaseReconciler{Client: cl}
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	node := &v1.Node{}
	username, err := r.getUsername(context.Background(), node, cluster)
	testifyassert.NoError(t, err)
	assert.Equal(t, "admin", username)
}
