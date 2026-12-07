/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// newDNSTestReconciler builds a reconciler whose admin plane holds objs and whose data plane is cs.
func newDNSTestReconciler(t *testing.T, cs *k8sfake.Clientset, objs ...client.Object) *ClusterReconciler {
	t.Helper()
	scheme, err := genMockScheme()
	assert.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	mgr := commonutils.NewObjectManager()
	assert.NoError(t, mgr.Add("c1", commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", cs)))
	return &ClusterReconciler{
		ClusterBaseReconciler: &ClusterBaseReconciler{Client: cl},
		clientManager:         mgr,
	}
}

// dnsConfig returns the admin-plane DNS config of cluster c1.
func dnsConfig(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: clusterDNSConfigName("c1"), Namespace: common.PrimusSafeNamespace},
		Data:       data,
	}
}

// kubeSystemConfigMap returns a data-plane kube-system ConfigMap holding a Corefile.
func kubeSystemConfigMap(name, corefile string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: metav1.NamespaceSystem,
			Labels:    map[string]string{"addonmanager.kubernetes.io/mode": "EnsureExists"},
		},
		Data: map[string]string{corefileKey: corefile, "hosts": "10.0.0.1 a.example"},
	}
}

// corefileOf reads the Corefile of a data-plane kube-system ConfigMap.
func corefileOf(t *testing.T, cs *k8sfake.Clientset, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), name, metav1.GetOptions{})
	assert.NoError(t, err)
	return cm
}

// countWrites counts create and update actions issued against the data plane.
func countWrites(cs *k8sfake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() == "update" || a.GetVerb() == "create" {
			n++
		}
	}
	return n
}

func TestGuaranteeClusterDNSConfigSyncsBothCorefiles(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(
		kubeSystemConfigMap("coredns", "old-coredns"),
		kubeSystemConfigMap("nodelocaldns", "old-nodelocaldns"),
	)
	r := newDNSTestReconciler(t, cs, dnsConfig(map[string]string{
		"coredns":      "new-coredns",
		"nodelocaldns": "new-nodelocaldns",
	}))

	assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), readyCluster("c1")))

	coredns := corefileOf(t, cs, "coredns")
	assert.Equal(t, "new-coredns", coredns.Data[corefileKey])
	assert.Equal(t, "10.0.0.1 a.example", coredns.Data["hosts"], "other keys are kept")
	assert.Equal(t, "EnsureExists", coredns.Labels["addonmanager.kubernetes.io/mode"], "labels are kept")
	assert.Equal(t, "new-nodelocaldns", corefileOf(t, cs, "nodelocaldns").Data[corefileKey])
}

func TestGuaranteeClusterDNSConfigOnlyManagesConfiguredKeys(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(
		kubeSystemConfigMap("coredns", "old-coredns"),
		kubeSystemConfigMap("nodelocaldns", "old-nodelocaldns"),
	)
	r := newDNSTestReconciler(t, cs, dnsConfig(map[string]string{"coredns": "new-coredns", "nodelocaldns": "  "}))

	assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), readyCluster("c1")))

	assert.Equal(t, "new-coredns", corefileOf(t, cs, "coredns").Data[corefileKey])
	assert.Equal(t, "old-nodelocaldns", corefileOf(t, cs, "nodelocaldns").Data[corefileKey])
}

func TestGuaranteeClusterDNSConfigSkipsUnchangedCorefile(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(kubeSystemConfigMap("coredns", "same"))
	r := newDNSTestReconciler(t, cs, dnsConfig(map[string]string{"coredns": "same"}))

	assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), readyCluster("c1")))
	assert.Equal(t, 0, countWrites(cs))
}

func TestGuaranteeClusterDNSConfigSkipsMissingTarget(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(kubeSystemConfigMap("coredns", "old-coredns"))
	r := newDNSTestReconciler(t, cs, dnsConfig(map[string]string{
		"coredns":      "new-coredns",
		"nodelocaldns": "new-nodelocaldns",
	}))

	assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), readyCluster("c1")))

	assert.Equal(t, "new-coredns", corefileOf(t, cs, "coredns").Data[corefileKey])
	_, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), "nodelocaldns", metav1.GetOptions{})
	assert.Error(t, err, "a missing DNS component is not created")
}

func TestGuaranteeClusterDNSConfigWithoutAdminConfigIsNoop(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(kubeSystemConfigMap("coredns", "old-coredns"))
	r := newDNSTestReconciler(t, cs)

	assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), readyCluster("c1")))
	assert.Empty(t, cs.Actions())
}

func TestGuaranteeClusterDNSConfigWaitsForReadyControlPlane(t *testing.T) {
	for _, phase := range []v1.ClusterPhase{v1.UpgradingPhase, v1.UpgradeFailedPhase, v1.CreatingPhase} {
		cs := k8sfake.NewSimpleClientset(kubeSystemConfigMap("coredns", "old-coredns"))
		r := newDNSTestReconciler(t, cs, dnsConfig(map[string]string{"coredns": "new-coredns"}))
		cluster := readyCluster("c1")
		cluster.Status.ControlPlaneStatus.Phase = phase

		assert.NoError(t, r.guaranteeClusterDNSConfig(context.Background(), cluster))
		assert.Equal(t, "old-coredns", corefileOf(t, cs, "coredns").Data[corefileKey], "phase %s", phase)
	}
}

func TestIsClusterDNSConfig(t *testing.T) {
	cases := []struct {
		namespace string
		name      string
		want      bool
	}{
		{common.PrimusSafeNamespace, "global-dns-config", true},
		{common.PrimusSafeNamespace, "-dns-config", false},
		{common.PrimusSafeNamespace, "global-hosts", false},
		{metav1.NamespaceSystem, "global-dns-config", false},
	}
	for _, c := range cases {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: c.namespace, Name: c.name}}
		assert.Equal(t, c.want, isClusterDNSConfig(cm), "%s/%s", c.namespace, c.name)
	}
}

func TestHandleDNSConfigEventEnqueuesOwningCluster(t *testing.T) {
	h := (&ClusterReconciler{}).handleDNSConfigEvent().(interface {
		Create(context.Context, event.CreateEvent, v1.RequestWorkQueue)
	})
	q := resWorkQueue()
	defer q.ShutDown()

	h.Create(context.Background(), event.CreateEvent{Object: dnsConfig(nil)}, q)
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "c1-hosts", Namespace: common.PrimusSafeNamespace}}
	h.Create(context.Background(), event.CreateEvent{Object: other}, q)

	assert.Equal(t, 1, q.Len())
	item, _ := q.Get()
	assert.Equal(t, "c1", item.Name)
}
