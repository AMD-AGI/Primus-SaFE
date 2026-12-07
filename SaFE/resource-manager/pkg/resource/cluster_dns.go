/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

const (
	// clusterDNSConfigSuffix names the admin-plane ConfigMap <cluster>-dns-config that holds
	// the desired data-plane Corefiles, keyed by clusterDNSTargets.
	clusterDNSConfigSuffix = "-dns-config"
	corefileKey            = "Corefile"
)

// clusterDNSTargets maps a key of the admin-plane DNS config to the kube-system ConfigMap it manages.
var clusterDNSTargets = []struct {
	key  string
	name string
}{
	{key: "coredns", name: "coredns"},
	{key: "nodelocaldns", name: "nodelocaldns"},
}

// clusterDNSConfigName returns the admin-plane DNS config ConfigMap name of a cluster.
func clusterDNSConfigName(clusterName string) string {
	return clusterName + clusterDNSConfigSuffix
}

// isClusterDNSConfig reports whether obj is an admin-plane cluster DNS config ConfigMap.
func isClusterDNSConfig(obj client.Object) bool {
	name := obj.GetName()
	return obj.GetNamespace() == common.PrimusSafeNamespace &&
		len(name) > len(clusterDNSConfigSuffix) && strings.HasSuffix(name, clusterDNSConfigSuffix)
}

// handleDNSConfigEvent enqueues the Cluster that an admin-plane DNS config ConfigMap belongs to.
func (r *ClusterReconciler) handleDNSConfigEvent() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		if !isClusterDNSConfig(obj) {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: strings.TrimSuffix(obj.GetName(), clusterDNSConfigSuffix)},
		}}
	})
}

// guaranteeClusterDNSConfig applies the desired CoreDNS and nodelocaldns Corefiles from the
// admin plane to the data plane. It only runs while the control plane is Ready, so it re-applies
// the desired Corefiles after a KubeSpray create or upgrade has rendered its defaults.
func (r *ClusterReconciler) guaranteeClusterDNSConfig(ctx context.Context, cluster *v1.Cluster) error {
	if !cluster.DeletionTimestamp.IsZero() || cluster.Status.ControlPlaneStatus.Phase != v1.ReadyPhase {
		return nil
	}
	desired := new(corev1.ConfigMap)
	err := r.Get(ctx, types.NamespacedName{
		Namespace: common.PrimusSafeNamespace,
		Name:      clusterDNSConfigName(cluster.Name),
	}, desired)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		return err
	}
	for _, target := range clusterDNSTargets {
		corefile := desired.Data[target.key]
		if strings.TrimSpace(corefile) == "" {
			continue
		}
		if err = syncCorefile(ctx, k8sClients.ClientSet(), cluster.Name, target.name, corefile); err != nil {
			return err
		}
	}
	return nil
}

// syncCorefile sets the Corefile of an existing kube-system ConfigMap when it differs from corefile.
// A missing ConfigMap is skipped because the cluster may not deploy that DNS component.
func syncCorefile(ctx context.Context, clientSet kubernetes.Interface, clusterName, name, corefile string) error {
	cm, err := clientSet.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if cm.Data[corefileKey] == corefile {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[corefileKey] = corefile
	if _, err = clientSet.CoreV1().ConfigMaps(metav1.NamespaceSystem).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return err
	}
	klog.Infof("cluster %s: synced %s/%s Corefile from %s/%s", clusterName, metav1.NamespaceSystem, name,
		common.PrimusSafeNamespace, clusterDNSConfigName(clusterName))
	return nil
}
