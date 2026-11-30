/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// readyNode builds a managed and ready node for cluster validation tests.
func readyNode(name string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1.NodeStatus{
			MachineStatus: v1.MachineStatus{Phase: v1.NodeReady},
		},
	}
}

// validControlPlaneCluster builds a cluster spec that passes control plane validation.
func validControlPlaneCluster() *v1.Cluster {
	return &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1"},
		Spec: v1.ClusterSpec{
			ControlPlane: v1.ControlPlane{
				Nodes:              []string{"node1"},
				KubePodsSubnet:     pointer.String("10.0.0.0/16"),
				KubeServiceAddress: pointer.String("10.1.0.0/16"),
				NodeLocalDNSIP:     pointer.String("169.254.25.10"),
				KubeSprayImage:     pointer.String("kubespray:latest"),
			},
		},
	}
}

// TestClusterMutateOnCreation verifies default network plugin and finalizer.
func TestClusterMutateOnCreation(t *testing.T) {
	m := &ClusterMutator{}
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "MyCluster"}}
	m.mutateOnCreation(context.Background(), cluster)
	assert.Equal(t, cluster.Name, "mycluster")
	assert.Assert(t, cluster.Spec.ControlPlane.KubeNetworkPlugin != nil)
	assert.Equal(t, *cluster.Spec.ControlPlane.KubeNetworkPlugin, v1.FlannelNetworkPlugin)

	adopted := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
	v1.SetAnnotation(adopted, v1.ClusterAdoptAnnotation, v1.TrueStr)
	m.mutateOnCreation(context.Background(), adopted)
	assert.Assert(t, adopted.Spec.ControlPlane.KubeNetworkPlugin == nil)
}

// TestClusterMutatorHandle verifies the cluster mutator admission handler.
func TestClusterMutatorHandle(t *testing.T) {
	m := &ClusterMutator{decoder: newDecoder(t)}
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, cluster, nil))
	assert.Assert(t, resp.Allowed)

	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Delete, cluster, nil))
	assert.Assert(t, resp.Allowed)
}

// TestClusterValidateControlPlane verifies control plane validation logic.
func TestClusterValidateControlPlane(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()

	emptyValidator := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.Assert(t, emptyValidator.validateControlPlane(ctx, &v1.Cluster{}) != nil)

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient}
	assert.NilError(t, v.validateControlPlane(ctx, validControlPlaneCluster()))
}

func TestValidateClusterUpgradeUpdate(t *testing.T) {
	oldCluster := validControlPlaneCluster()
	oldCluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	oldCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	v1.SetAnnotation(oldCluster, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(oldCluster, v1.ClusterAppliedKubeSprayImageAnnotation,
		"primussafe/kubespray:20200530")

	newCluster := oldCluster.DeepCopy()
	newCluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.29.1")
	newCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7")
	assert.NilError(t, validateClusterUpgradeUpdate(newCluster, oldCluster))

	maxPods := uint32(250)
	maxPodsCluster := oldCluster.DeepCopy()
	maxPodsCluster.Spec.ControlPlane.KubeletMaxPods = &maxPods
	assert.NilError(t, validateClusterUpgradeUpdate(maxPodsCluster, oldCluster))

	tooManyPods := uint32(255)
	maxPodsCluster.Spec.ControlPlane.KubeletMaxPods = &tooManyPods
	assert.Assert(t, validateClusterUpgradeUpdate(maxPodsCluster, oldCluster) != nil)

	noBaseline := oldCluster.DeepCopy()
	noBaseline.SetAnnotations(nil)
	noBaselineMaxPods := noBaseline.DeepCopy()
	noBaselineMaxPods.Spec.ControlPlane.KubeletMaxPods = &maxPods
	assert.Assert(t, validateClusterUpgradeUpdate(noBaselineMaxPods, noBaseline) != nil)

	customImage := oldCluster.DeepCopy()
	customImage.Spec.ControlPlane.KubeSprayImage = pointer.String("custom/kubespray:installed")
	customImage.Spec.ControlPlane.KubeVersion = pointer.String("1.31.9")
	customMaxPods := customImage.DeepCopy()
	customMaxPods.Spec.ControlPlane.KubeletMaxPods = &maxPods
	assert.NilError(t, validateClusterUpgradeUpdate(customMaxPods, customImage))

	zero := uint32(0)
	maxPodsCluster.Spec.ControlPlane.KubeletMaxPods = &zero
	assert.Assert(t, validateClusterUpgradeUpdate(maxPodsCluster, oldCluster) != nil)

	newCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.35.4")
	assert.Assert(t, validateClusterUpgradeUpdate(newCluster, oldCluster) != nil)

	newCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7; touch /tmp/unsafe")
	assert.Assert(t, validateClusterUpgradeUpdate(newCluster, oldCluster) != nil)

	oldCluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.29.1")
	oldCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7")
	v1.SetAnnotation(oldCluster, v1.ClusterAppliedKubeSprayImageAnnotation,
		"primussafe/kubespray:20200530")
	v1.SetAnnotation(oldCluster, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	newCluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	newCluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	invalidCurrentMaxPods := uint32(500)
	newCluster.Spec.ControlPlane.KubeletMaxPods = &invalidCurrentMaxPods
	assert.NilError(t, validateClusterUpgradeUpdate(newCluster, oldCluster))

	oldCluster.SetAnnotations(nil)
	newCluster.Spec.ControlPlane.KubeSprayImage = pointer.String("")
	newCluster.Spec.ControlPlane.KubeVersion = pointer.String("")
	assert.Assert(t, validateClusterUpgradeUpdate(newCluster, oldCluster) != nil)
}

// TestClusterValidateNodesInUse verifies node-in-use detection.
func TestClusterValidateNodesInUse(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	existing := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec:       v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	v := &ClusterValidator{Client: k8sClient}

	conflict := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	assert.Assert(t, v.validateNodesInUse(ctx, conflict) != nil)

	ok := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node2"}}}}
	assert.NilError(t, v.validateNodesInUse(ctx, ok))
}

// TestClusterValidateNodesReady verifies node readiness validation.
func TestClusterValidateNodesReady(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	notReady := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(notReady).Build()
	v := &ClusterValidator{Client: k8sClient}
	cluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	assert.Assert(t, v.validateNodesReady(ctx, cluster) != nil)
}

// TestClusterValidateOnCreation verifies create-time validation.
func TestClusterValidateOnCreation(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient}
	assert.NilError(t, v.validateOnCreation(context.Background(), validControlPlaneCluster()))
}

// TestAdoptedClusterSkipsInstallConfig verifies an adopted cluster does not need install settings.
func TestAdoptedClusterSkipsInstallConfig(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient}
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "ccs300"},
		Spec:       v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}},
	}
	v1.SetAnnotation(cluster, v1.ClusterAdoptAnnotation, v1.TrueStr)
	assert.NilError(t, v.validateOnCreation(context.Background(), cluster))

	v1.SetLabel(cluster, v1.ClusterControlPlaneLabel, "")
	assert.Assert(t, v.validateOnCreation(context.Background(), cluster) != nil)
}

// TestAdoptedClusterAcceptsControlPlaneIPs verifies an adopted cluster may be declared by control plane IPs only.
func TestAdoptedClusterAcceptsControlPlaneIPs(t *testing.T) {
	v := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build()}
	newCluster := func(ips string, secret bool) *v1.Cluster {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
		v1.SetAnnotation(cluster, v1.ClusterAdoptAnnotation, v1.TrueStr)
		v1.SetAnnotation(cluster, v1.ClusterAdoptControlPlaneIPsAnnotation, ips)
		if secret {
			cluster.Spec.ControlPlane.SSHSecret = &corev1.ObjectReference{Name: "ccs300", Namespace: "primus-safe"}
		}
		return cluster
	}
	assert.NilError(t, v.validateOnCreation(context.Background(), newCluster("10.235.225.238,10.235.225.239", true)))
	assert.Assert(t, v.validateOnCreation(context.Background(), newCluster("", true)) != nil)
	assert.Assert(t, v.validateOnCreation(context.Background(), newCluster("10.235.225.238,not-an-ip", true)) != nil)
	assert.Assert(t, v.validateOnCreation(context.Background(), newCluster("10.235.225.238", false)) != nil)
}

// adoptedCreateCluster builds an adopted cluster declared by one control plane IP, without install settings.
func adoptedCreateCluster() *v1.Cluster {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
	v1.SetAnnotation(cluster, v1.ClusterAdoptAnnotation, v1.TrueStr)
	v1.SetAnnotation(cluster, v1.ClusterAdoptControlPlaneIPsAnnotation, "10.235.225.238")
	cluster.Spec.ControlPlane.SSHSecret = &corev1.ObjectReference{Name: "ccs300", Namespace: "primus-safe"}
	return cluster
}

// TestAdoptedClusterKubeSprayPairIsAllOrNothing verifies the KubeSpray image and version are set together or not at all.
func TestAdoptedClusterKubeSprayPairIsAllOrNothing(t *testing.T) {
	v := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build()}
	ctx := context.Background()

	assert.NilError(t, v.validateOnCreation(ctx, adoptedCreateCluster()))

	both := adoptedCreateCluster()
	both.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	both.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	assert.NilError(t, v.validateOnCreation(ctx, both))

	imageOnly := both.DeepCopy()
	imageOnly.Spec.ControlPlane.KubeVersion = nil
	assert.Assert(t, v.validateOnCreation(ctx, imageOnly) != nil)

	versionOnly := both.DeepCopy()
	versionOnly.Spec.ControlPlane.KubeSprayImage = nil
	assert.Assert(t, v.validateOnCreation(ctx, versionOnly) != nil)
}

// TestAdoptedClusterRejectsMalformedNetworkSettings verifies network settings of an adopted cluster are well formed when set.
func TestAdoptedClusterRejectsMalformedNetworkSettings(t *testing.T) {
	v := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build()}
	ctx := context.Background()
	newCluster := func(mutate func(cp *v1.ControlPlane)) *v1.Cluster {
		cluster := adoptedCreateCluster()
		cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
		cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
		mutate(&cluster.Spec.ControlPlane)
		return cluster
	}
	assert.NilError(t, v.validateOnCreation(ctx, newCluster(func(cp *v1.ControlPlane) {
		cp.KubePodsSubnet = pointer.String("10.244.0.0/16")
		cp.KubeServiceAddress = pointer.String("10.96.0.0/12")
		cp.NodeLocalDNSIP = pointer.String("169.254.25.10")
		cp.KubeProxyMode = pointer.String("ipvs")
		cp.KubeNetworkPlugin = pointer.String("calico")
	})))

	invalid := map[string]func(cp *v1.ControlPlane){
		"pods subnet without mask":       func(cp *v1.ControlPlane) { cp.KubePodsSubnet = pointer.String("10.244.0.0") },
		"service address with bad mask":  func(cp *v1.ControlPlane) { cp.KubeServiceAddress = pointer.String("10.96.0.0/33") },
		"node local DNS given as a CIDR": func(cp *v1.ControlPlane) { cp.NodeLocalDNSIP = pointer.String("169.254.25.10/24") },
		"proxy mode with metacharacters": func(cp *v1.ControlPlane) { cp.KubeProxyMode = pointer.String("ipvs; touch /tmp/x") },
		"network plugin in upper case":   func(cp *v1.ControlPlane) { cp.KubeNetworkPlugin = pointer.String("Calico") },
	}
	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			assert.Assert(t, v.validateOnCreation(ctx, newCluster(mutate)) != nil)
		})
	}
}

// TestAdoptedClusterNetworkChangeOnUpdate verifies changed network settings of an adopted cluster are validated on update.
func TestAdoptedClusterNetworkChangeOnUpdate(t *testing.T) {
	old := adoptedCreateCluster()
	old.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	old.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	old.Spec.ControlPlane.KubePodsSubnet = pointer.String("10.244.0.0/16")
	v1.SetAnnotation(old, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(old, v1.ClusterAppliedKubeSprayImageAnnotation, "primussafe/kubespray:20200530")

	bad := old.DeepCopy()
	bad.Spec.ControlPlane.KubePodsSubnet = pointer.String("10.244.0.0")
	assert.Assert(t, validateClusterUpgradeUpdate(bad, old) != nil)

	good := old.DeepCopy()
	good.Spec.ControlPlane.KubePodsSubnet = pointer.String("10.250.0.0/16")
	assert.NilError(t, validateClusterUpgradeUpdate(good, old))

	unfilled := adoptedCreateCluster()
	filledBad := unfilled.DeepCopy()
	filledBad.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	filledBad.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	filledBad.Spec.ControlPlane.KubePodsSubnet = pointer.String("10.244.0.0")
	assert.Assert(t, validateClusterUpgradeUpdate(filledBad, unfilled) != nil)
}

// TestClusterValidateImmutableFields verifies control plane node immutability.
func TestClusterValidateImmutableFields(t *testing.T) {
	v := &ClusterValidator{}
	oldCluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	same := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	assert.NilError(t, v.validateImmutableFields(same, oldCluster))

	changed := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node2"}}}}
	assert.Assert(t, v.validateImmutableFields(changed, oldCluster) != nil)

	adopted := oldCluster.DeepCopy()
	v1.SetAnnotation(adopted, v1.ClusterAdoptAnnotation, v1.TrueStr)
	recorded := adopted.DeepCopy()
	recorded.Spec.ControlPlane.Nodes = []string{"gpu4455", "gpu4456"}
	assert.NilError(t, v.validateImmutableFields(recorded, adopted))
}

// TestAdoptedClusterRejectsMalformedKubeVersionOnCreate verifies an adopted cluster cannot be created with an unparsable Kubernetes version.
func TestAdoptedClusterRejectsMalformedKubeVersionOnCreate(t *testing.T) {
	v := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build()}
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
	v1.SetAnnotation(cluster, v1.ClusterAdoptAnnotation, v1.TrueStr)
	v1.SetAnnotation(cluster, v1.ClusterAdoptControlPlaneIPsAnnotation, "10.235.225.238")
	cluster.Spec.ControlPlane.SSHSecret = &corev1.ObjectReference{Name: "ccs300", Namespace: "primus-safe"}
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5; printf injected; #")
	assert.Assert(t, v.validateOnCreation(context.Background(), cluster) != nil)
	cluster.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	cluster.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	assert.NilError(t, v.validateOnCreation(context.Background(), cluster))
}

// TestAdoptedClusterKubeSprayUpdate verifies an adopted cluster may record its KubeSpray settings
// once and is then upgraded under the same rules as an installed cluster.
func TestAdoptedClusterKubeSprayUpdate(t *testing.T) {
	v := &ClusterValidator{}
	old := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{
		Nodes:          []string{"cp"},
		KubeVersion:    pointer.String("1.32.5"),
		KubeSprayImage: pointer.String("primussafe/kubespray:20200530"),
	}}}
	v1.SetAnnotation(old, v1.ClusterAdoptAnnotation, v1.TrueStr)
	v1.SetAnnotation(old, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(old, v1.ClusterAppliedKubeSprayImageAnnotation, "primussafe/kubespray:20200530")
	upgraded := old.DeepCopy()
	upgraded.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7")
	upgraded.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.29.1")
	assert.NilError(t, v.validateOnUpdate(upgraded, old))
	skipped := old.DeepCopy()
	skipped.Spec.ControlPlane.KubeVersion = pointer.String("1.35.4")
	skipped.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.31.0")
	assert.Assert(t, v.validateOnUpdate(skipped, old) != nil)

	empty := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"cp"}}}}
	v1.SetAnnotation(empty, v1.ClusterAdoptAnnotation, v1.TrueStr)
	filled := empty.DeepCopy()
	filled.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5")
	filled.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	v1.SetAnnotation(filled, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(filled, v1.ClusterAppliedKubeSprayImageAnnotation, "primussafe/kubespray:20200530")
	assert.NilError(t, v.validateOnUpdate(filled, empty))
	imageOnly := empty.DeepCopy()
	imageOnly.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:20200530")
	assert.Assert(t, v.validateOnUpdate(imageOnly, empty) != nil)
	badVersion := filled.DeepCopy()
	badVersion.Spec.ControlPlane.KubeVersion = pointer.String("1.32.5; touch /tmp/unsafe")
	assert.Assert(t, v.validateOnUpdate(badVersion, empty) != nil)

	installed := old.DeepCopy()
	installed.Annotations = nil
	v1.SetAnnotation(installed, v1.ClusterAppliedKubeVersionAnnotation, "1.32.5")
	v1.SetAnnotation(installed, v1.ClusterAppliedKubeSprayImageAnnotation, "primussafe/kubespray:20200530")
	installedUpgrade := installed.DeepCopy()
	installedUpgrade.Spec.ControlPlane.KubeVersion = pointer.String("1.33.7")
	installedUpgrade.Spec.ControlPlane.KubeSprayImage = pointer.String("primussafe/kubespray:v2.29.1")
	assert.NilError(t, v.validateOnUpdate(installedUpgrade, installed))
}

// TestAdoptAnnotationIsImmutable verifies the adopt annotation cannot be added or removed on update.
func TestAdoptAnnotationIsImmutable(t *testing.T) {
	v := &ClusterValidator{}
	adopted := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"cp"}}}}
	v1.SetAnnotation(adopted, v1.ClusterAdoptAnnotation, v1.TrueStr)
	removed := adopted.DeepCopy()
	removed.Annotations = nil
	removed.Spec.ControlPlane.Nodes = []string{"cp", "cp2"}
	assert.Assert(t, v.validateImmutableFields(removed, adopted) != nil)

	installed := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"cp"}}}}
	added := installed.DeepCopy()
	v1.SetAnnotation(added, v1.ClusterAdoptAnnotation, v1.TrueStr)
	assert.Assert(t, v.validateImmutableFields(added, installed) != nil)
}

// TestApiserverAccessAnnotations verifies apiserver port and server name validation and immutability.
func TestApiserverAccessAnnotations(t *testing.T) {
	newCluster := func(port, name string) *v1.Cluster {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
		if port != "" {
			v1.SetAnnotation(cluster, v1.ClusterApiserverPortAnnotation, port)
		}
		if name != "" {
			v1.SetAnnotation(cluster, v1.ClusterApiserverServerNameAnnotation, name)
		}
		return cluster
	}
	assert.NilError(t, validateApiserverAccess(newCluster("", "")))
	assert.NilError(t, validateApiserverAccess(newCluster("443", "lb-apiserver.kubernetes.local")))
	assert.Assert(t, validateApiserverAccess(newCluster("0", "")) != nil)
	assert.Assert(t, validateApiserverAccess(newCluster("70000", "")) != nil)
	assert.Assert(t, validateApiserverAccess(newCluster("https", "")) != nil)
	assert.Assert(t, validateApiserverAccess(newCluster("", "Bad_Name")) != nil)

	v := &ClusterValidator{}
	old := newCluster("443", "lb-apiserver.kubernetes.local")
	assert.NilError(t, v.validateImmutableFields(old.DeepCopy(), old))
	assert.Assert(t, v.validateImmutableFields(newCluster("6443", "lb-apiserver.kubernetes.local"), old) != nil)
	assert.Assert(t, v.validateImmutableFields(newCluster("443", ""), old) != nil)
}

func TestValidateAdoptNodeTemplate(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	tpl := &v1.NodeTemplate{ObjectMeta: metav1.ObjectMeta{Name: "node-template"}}
	v := &ClusterValidator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(tpl).Build()}
	newCluster := func(name string) *v1.Cluster {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}
		if name != "" {
			v1.SetAnnotation(cluster, v1.ClusterAdoptNodeTemplateAnnotation, name)
		}
		return cluster
	}
	assert.NilError(t, v.validateAdoptNodeTemplate(ctx, newCluster("")))
	assert.NilError(t, v.validateAdoptNodeTemplate(ctx, newCluster("node-template")))
	assert.Assert(t, v.validateAdoptNodeTemplate(ctx, newCluster("missing")) != nil)
}

// TestClusterValidateOnUpdate verifies update-time validation.
func TestClusterValidateOnUpdate(t *testing.T) {
	v := &ClusterValidator{}
	oldCluster := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	same := &v1.Cluster{Spec: v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{"node1"}}}}
	assert.NilError(t, v.validateOnUpdate(same, oldCluster))
}

// TestGetCluster verifies cluster retrieval helper.
func TestGetCluster(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()

	got, err := getCluster(ctx, k8sClient, "")
	assert.NilError(t, err)
	assert.Assert(t, got == nil)

	got, err = getCluster(ctx, k8sClient, "cluster1")
	assert.NilError(t, err)
	assert.Assert(t, got != nil)
}

// TestClusterValidatorHandle verifies the cluster validator admission handler.
func TestClusterValidatorHandle(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyNode("node1")).Build()
	v := &ClusterValidator{Client: k8sClient, decoder: newDecoder(t)}

	cluster := validControlPlaneCluster()
	v1.SetLabel(cluster, v1.DisplayNameLabel, "my-cluster")
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, cluster, nil))
	assert.Assert(t, resp.Allowed)
}
