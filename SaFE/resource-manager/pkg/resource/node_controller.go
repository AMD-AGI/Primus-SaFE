/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

const (
	harborCACertPathUbuntu = "/usr/local/share/ca-certificates/harbor-ca.crt"
	harborCACertPathCentOS = "/etc/pki/ca-trust/source/anchors/harbor-ca.crt"

	adoptedHarborCACertPathUbuntu = "/usr/local/share/ca-certificates/primus-global-harbor-ca.crt"
	adoptedHarborCACertPathCentOS = "/etc/pki/ca-trust/source/anchors/primus-global-harbor-ca.crt"
	containerdCertsDir            = "/etc/containerd/certs.d"

	machineCheckInterval = time.Minute * 10
	podManagementTimeout = 3600 * 2
)

var harborHostPattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)

type NodeReconciler struct {
	*ClusterBaseReconciler
	clientManager *commonutils.ObjectManager
}

// SetupNodeController initializes and registers the NodeReconciler with the controller manager.
func SetupNodeController(mgr manager.Manager) error {
	baseReconciler, err := newClusterBaseReconciler(mgr)
	if err != nil {
		return err
	}
	r := &NodeReconciler{
		ClusterBaseReconciler: baseReconciler,
		clientManager:         commonutils.NewObjectManagerSingleton(),
	}
	if r.clientManager == nil {
		return fmt.Errorf("failed to new clientManager")
	}
	err = ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Node{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, r.relevantChangePredicate()))).
		Watches(&corev1.Pod{}, r.handlePodEvent()).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup Node Controller successfully")
	return nil
}

// relevantChangePredicate defines which Node changes should trigger reconciliation.
func (r *NodeReconciler) relevantChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, ok1 := e.ObjectOld.(*v1.Node)
			newNode, ok2 := e.ObjectNew.(*v1.Node)
			if !ok1 || !ok2 {
				return false
			}
			return r.isNodeRelevantFieldChanged(oldNode, newNode)
		},
	}
}

// isNodeRelevantFieldChanged checks if any watched fields in the Node have changed.
func (r *NodeReconciler) isNodeRelevantFieldChanged(oldNode, newNode *v1.Node) bool {
	if v1.GetClusterId(oldNode) != v1.GetClusterId(newNode) ||
		v1.GetWorkspaceId(oldNode) != v1.GetWorkspaceId(newNode) ||
		oldNode.GetSpecWorkspace() != newNode.GetSpecWorkspace() ||
		oldNode.Status.MachineStatus.Phase != newNode.Status.MachineStatus.Phase ||
		oldNode.Status.ClusterStatus.Phase != newNode.Status.ClusterStatus.Phase ||
		(v1.GetNodeLabelAction(oldNode) == "" && v1.GetNodeLabelAction(newNode) != "") ||
		(v1.GetNodeAnnotationAction(oldNode) == "" && v1.GetNodeAnnotationAction(newNode) != "") ||
		oldNode.GetDeletionTimestamp().IsZero() && !newNode.GetDeletionTimestamp().IsZero() {
		return true
	}
	return false
}

// handlePodEvent creates an event handler that enqueues Node requests when related Pods change.
func (r *NodeReconciler) handlePodEvent() handler.EventHandler {
	enqueue := func(pod *corev1.Pod, q v1.RequestWorkQueue) {
		for _, owner := range pod.OwnerReferences {
			if owner.APIVersion == v1.SchemeGroupVersion.String() && owner.Kind == v1.NodeKind {
				q.Add(ctrlruntime.Request{
					NamespacedName: apitypes.NamespacedName{
						Name: owner.Name,
					},
				})
			}
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, event event.CreateEvent, q v1.RequestWorkQueue) {
			if pod, ok := event.Object.(*corev1.Pod); ok {
				enqueue(pod, q)
			}
		},
		UpdateFunc: func(ctx context.Context, event event.UpdateEvent, q v1.RequestWorkQueue) {
			if pod, ok := event.ObjectNew.(*corev1.Pod); ok {
				enqueue(pod, q)
			}
		},
		DeleteFunc: func(ctx context.Context, event event.DeleteEvent, q v1.RequestWorkQueue) {
			if pod, ok := event.Object.(*corev1.Pod); ok {
				enqueue(pod, q)
			}
		},
		GenericFunc: nil,
	}
}

// Reconcile is the main control loop for Node resources.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	adminNode := new(v1.Node)
	if err := r.Get(ctx, req.NamespacedName, adminNode); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !adminNode.GetDeletionTimestamp().IsZero() {
		return r.delete(ctx, adminNode)
	}

	k8sNode, result, err := r.getK8sNode(ctx, adminNode)
	if client.IgnoreNotFound(err) != nil || result.RequeueAfter > 0 {
		return result, err
	}
	if quit, err := r.observe(ctx, adminNode, k8sNode); err != nil || quit {
		return ctrlruntime.Result{}, err
	}
	if result, err = r.processNode(ctx, adminNode, k8sNode); err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	// Sync the machine's status every half hour.
	return ctrlruntime.Result{RequeueAfter: machineCheckInterval}, nil
}

// delete handles Node deletion by removing the finalizer.
func (r *NodeReconciler) delete(ctx context.Context, adminNode *v1.Node) (ctrlruntime.Result, error) {
	// The provider owns the virtual node in the execution cluster and deregisters it as
	// part of releasing the allocation. Deleting that node object here would evict pods
	// whose tasks the provider has not finished stopping, and the deletion would race the
	// provider's own cleanup rather than replace it.
	// While an adopted cluster is released, its nodes stay in the data plane.
	cluster, err := getAdminCluster(ctx, r.Client, getClusterId(adminNode))
	if client.IgnoreNotFound(err) != nil {
		return ctrlruntime.Result{}, err
	}
	if !adminNode.DeclaresExternalLifecycle() && !v1.IsReleasingAdoptedCluster(cluster) {
		result, err := r.deleteK8sNode(ctx, adminNode)
		if err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	return ctrlruntime.Result{}, utils.RemoveFinalizer(ctx, r.Client, adminNode, v1.NodeFinalizer)
}

// belongsToAdoptedCluster reports whether the admin node is bound to an adopted cluster.
func (r *NodeReconciler) belongsToAdoptedCluster(ctx context.Context, adminNode *v1.Node) (bool, error) {
	cluster, err := getAdminCluster(ctx, r.Client, getClusterId(adminNode))
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return v1.IsAdoptedCluster(cluster), nil
}

// getK8sNode retrieves the Kubernetes Node object in the data plane associated with the admin Node.
func (r *NodeReconciler) getK8sNode(ctx context.Context, adminNode *v1.Node) (*corev1.Node, ctrlruntime.Result, error) {
	clusterName := getClusterId(adminNode)
	k8sNodeName := adminNode.GetK8sNodeName()
	if clusterName == "" || k8sNodeName == "" {
		return nil, ctrlruntime.Result{}, nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, clusterName)
	if err != nil || !k8sClients.IsValid() {
		return nil, ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}
	k8sNode, err := getNodeByInformer(ctx, k8sClients, k8sNodeName)
	if errors.IsNotFound(err) {
		k8sNode, err = r.matchAdoptedK8sNode(ctx, k8sClients.ClientSet(), adminNode, err)
	}
	return k8sNode, ctrlruntime.Result{}, err
}

// matchAdoptedK8sNode resolves the data plane node of an adopted-cluster admin Node by internal IP
// when the lookup by name fails, because the kubelet registered another name than the recorded hostname.
// The recorded machine hostname is aligned with the kubelet node name. A matching node that is not
// Ready is reported as an error. In every other case the original lookup error is returned.
func (r *NodeReconciler) matchAdoptedK8sNode(ctx context.Context, clientSet kubernetes.Interface,
	adminNode *v1.Node, lookupErr error) (*corev1.Node, error) {
	if adminNode.Spec.PrivateIP == "" {
		return nil, lookupErr
	}
	adopted, err := r.belongsToAdoptedCluster(ctx, adminNode)
	if err != nil {
		return nil, err
	}
	if !adopted {
		return nil, lookupErr
	}
	list, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		k8sNode := &list.Items[i]
		if internalIP(k8sNode) != adminNode.Spec.PrivateIP {
			continue
		}
		if !isK8sNodeReady(k8sNode) {
			return nil, fmt.Errorf("node %s matches the data plane node %s by address %s, but it is not ready",
				adminNode.Name, k8sNode.Name, adminNode.Spec.PrivateIP)
		}
		patch := client.MergeFrom(adminNode.DeepCopy())
		adminNode.Status.MachineStatus.HostName = k8sNode.Name
		if err = r.Status().Patch(ctx, adminNode, patch); err != nil {
			return nil, err
		}
		klog.Infof("node %s is the data plane node %s, recorded its hostname", adminNode.Name, k8sNode.Name)
		return k8sNode.DeepCopy(), nil
	}
	return nil, lookupErr
}

// deleteK8sNode delete the Kubernetes Node in the data plane associated with the admin Node.
func (r *NodeReconciler) deleteK8sNode(ctx context.Context, adminNode *v1.Node) (ctrlruntime.Result, error) {
	clusterName := getClusterId(adminNode)
	k8sNodeName := adminNode.GetK8sNodeName()
	if clusterName == "" || k8sNodeName == "" {
		return ctrlruntime.Result{}, nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, clusterName)
	if err != nil {
		return ctrlruntime.Result{}, commonerrors.IgnoreFound(err)
	}
	if !k8sClients.IsValid() {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}
	err = k8sClients.ClientSet().CoreV1().Nodes().Delete(ctx, k8sNodeName, metav1.DeleteOptions{})
	return ctrlruntime.Result{}, client.IgnoreNotFound(err)
}

// observe checks if any observed fields have changed and need updating Or
// if the specified time interval has been exceeded, a recheck is required.
func (r *NodeReconciler) observe(ctx context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (bool, error) {
	if shouldSyncMachineStatus(adminNode) {
		return false, nil
	}
	if adminNode.Spec.NodeTemplate != nil && !v1.IsNodeTemplateInstalled(adminNode) {
		return false, nil
	}
	// Observe whether the node has changed. If no changes are detected (ultimately returning true), exit NodeReconciler directly.
	functions := []func(context.Context, *v1.Node, *corev1.Node) (bool, error){
		r.observeTaints, r.observeLabelAction, r.observeAnnotationAction, r.observeWorkspace, r.observeCluster,
	}
	for _, f := range functions {
		ok, err := f(ctx, adminNode, k8sNode)
		if !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

// observeTaints checks if taints need to be synchronized.
func (r *NodeReconciler) observeTaints(_ context.Context, adminNode *v1.Node, _ *corev1.Node) (bool, error) {
	var statusTaints []corev1.Taint
	for i, t := range adminNode.Status.Taints {
		if strings.HasPrefix(t.Key, v1.PrimusSafePrefix) {
			statusTaints = append(statusTaints, adminNode.Status.Taints[i])
		}
	}
	return commonfaults.IsTaintsEqualIgnoreOrder(adminNode.Spec.Taints, statusTaints), nil
}

// observeLabelAction checks if label actions need to be processed.
func (r *NodeReconciler) observeLabelAction(_ context.Context, adminNode *v1.Node, _ *corev1.Node) (bool, error) {
	if v1.GetNodeLabelAction(adminNode) == "" {
		return true, nil
	}
	return false, nil
}

// observeAnnotationAction checks if annotation actions need to be processed.
func (r *NodeReconciler) observeAnnotationAction(_ context.Context, adminNode *v1.Node, _ *corev1.Node) (bool, error) {
	if v1.GetNodeAnnotationAction(adminNode) == "" {
		return true, nil
	}
	return false, nil
}

// observeWorkspace checks if workspace information needs to be synchronized.
func (r *NodeReconciler) observeWorkspace(_ context.Context, adminNode *v1.Node, _ *corev1.Node) (bool, error) {
	if adminNode.GetSpecWorkspace() == v1.GetWorkspaceId(adminNode) {
		return true, nil
	}
	return false, nil
}

// observeCluster checks if cluster information needs to be synchronized.
func (r *NodeReconciler) observeCluster(_ context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (bool, error) {
	if adminNode.GetSpecCluster() != v1.GetClusterId(adminNode) {
		return false, nil
	}
	if adminNode.GetSpecCluster() != "" {
		if !adminNode.IsManaged() || k8sNode == nil || v1.GetClusterId(k8sNode) == "" {
			return false, nil
		}
	} else {
		if adminNode.Status.ClusterStatus.Cluster != nil || v1.GetClusterId(adminNode) != "" || k8sNode != nil {
			return false, nil
		}
	}
	return true, nil
}

// processNode handles the main processing logic for a Node.
func (r *NodeReconciler) processNode(ctx context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (ctrlruntime.Result, error) {
	// Branch on the declared mode before any SSH, template, IP or host side effect. A
	// half-built external object must not fall through to manage/unmanage.
	if adminNode.DeclaresExternalLifecycle() {
		return r.processExternalNode(adminNode)
	}
	if result, err := r.updateK8sNode(ctx, adminNode, k8sNode); err != nil || result.RequeueAfter > 0 {
		if err != nil {
			klog.ErrorS(err, "failed to update k8s node", "node", adminNode.Name)
		}
		return result, err
	}
	if shouldSyncMachineStatus(adminNode) {
		if err := r.syncMachineStatus(ctx, adminNode); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	// Only managed nodes will have the addons installed.
	if adminNode.IsManaged() && adminNode.GetSpecCluster() != "" {
		if err := r.installAddons(ctx, adminNode); err != nil {
			klog.ErrorS(err, "failed to install addons", "node", adminNode.Name)
			if !commonerrors.IsNonRetryableError(err) {
				return ctrlruntime.Result{}, err
			}
		}
	}
	if err := r.cleanupTimeoutPods(ctx, adminNode); err != nil {
		return ctrlruntime.Result{}, err
	}
	return r.processNodeManagement(ctx, adminNode, k8sNode)
}

// processExternalNode reconciles a node owned by an external execution provider.
//
// It performs no host operation: no SSH, no hostname or DNS change, no addon install, no
// kubespray, no kubeadm reset and no reboot. There is no machine to manage. SaFE admits the
// matching admin Node when it sees the virtual node in the execution cluster; status and
// capacity are synced from that virtual node's allocatable by node_k8s_controller.
//
// Taints and labels are not pushed outward either. The virtual node belongs to the
// provider, and writing to it from here would contend with the provider's own updates.
//
// This path deliberately does not reuse manage or unmanage. Their early exits do not hold
// for a virtual node -- the execution cluster node carries no SaFE cluster label, so the
// "already managed" check fails -- and control would fall through to syncClusterStatus,
// which opens an SSH connection.
func (r *NodeReconciler) processExternalNode(_ *v1.Node) (ctrlruntime.Result, error) {
	return ctrlruntime.Result{}, nil
}

// syncMachineStatus synchronizes the machine status of a Node via SSH.
func (r *NodeReconciler) syncMachineStatus(ctx context.Context, node *v1.Node) error {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		klog.ErrorS(err, "hostname", node.Name)
		return r.updateMachineStatus(ctx, node, "", v1.NodeSSHFailed)
	}
	defer func() {
		if sshClient != nil {
			sshClient.Close()
		}
	}()

	hostname, err := r.syncHostname(ctx, node, sshClient)
	if err != nil {
		klog.ErrorS(err, "failed to sync hostname", "node", node.Name)
		return r.updateMachineStatus(ctx, node, "", v1.NodeHostnameFailed)
	}
	return r.updateMachineStatus(ctx, node, hostname, v1.NodeReady)
}

// updateMachineStatus updates the machine status of a Node resource.
// It only performs the update if there are actual changes. The function patches the Node status
// with the new phase, hostname, and update time.
func (r *NodeReconciler) updateMachineStatus(ctx context.Context,
	node *v1.Node, hostname string, phase v1.NodePhase) error {
	if node.Status.MachineStatus.Phase == phase && node.Status.MachineStatus.HostName == hostname {
		return nil
	}

	patch := client.MergeFrom(node.DeepCopy())
	node.Status.MachineStatus.Phase = phase
	if hostname != "" {
		node.Status.MachineStatus.HostName = hostname
	}
	node.Status.MachineStatus.UpdateTime = &metav1.Time{Time: time.Now().UTC()}
	if err := r.Status().Patch(ctx, node, patch); err != nil {
		klog.ErrorS(err, "failed to patch status", "node", node.Name)
		return err
	}
	switch phase {
	case v1.NodeReady:
		rmmetrics.NodeMachineProbeTotal.WithLabelValues("ready").Inc()
	case v1.NodeSSHFailed:
		rmmetrics.NodeMachineProbeTotal.WithLabelValues("ssh_failed").Inc()
	case v1.NodeHostnameFailed:
		rmmetrics.NodeMachineProbeTotal.WithLabelValues("hostname_failed").Inc()
	}
	klog.Infof("update machine status, node=%s, phase=%s", node.Name, phase)
	return nil
}

// syncHostname synchronizes the hostname of a Node via SSH.
func (r *NodeReconciler) syncHostname(ctx context.Context, node *v1.Node, sshClient *ssh.Client) (string, error) {
	if node.Status.MachineStatus.HostName != "" && node.Status.MachineStatus.HostName == node.GetSpecHostName() {
		return node.Status.MachineStatus.HostName, nil
	}
	// A node of an adopted cluster keeps the name its kubelet registered; the host is never renamed.
	// A hostname already aligned with the kubelet node name is kept.
	if specHostname := node.GetSpecHostName(); specHostname != "" {
		adopted, err := r.belongsToAdoptedCluster(ctx, node)
		if err != nil {
			return "", err
		}
		if adopted {
			if node.Status.MachineStatus.HostName != "" {
				return node.Status.MachineStatus.HostName, nil
			}
			return specHostname, nil
		}
	}
	hostname, err := getHostname(sshClient)
	if err != nil {
		return "", err
	}
	if node.GetSpecHostName() != "" {
		if node.GetSpecHostName() != hostname {
			hostname = node.GetSpecHostName()
			if err = setHostname(sshClient, hostname); err != nil {
				return "", err
			}
		}
	} else if hostname != "" {
		patch := client.MergeFrom(node.DeepCopy())
		v1.SetLabel(node, v1.NodeHostnameLabel, hostname)
		if err = r.Patch(ctx, node, patch); err != nil {
			klog.ErrorS(err, "failed to patch node", "node", node.Name)
		}
	}
	if hostname == "" {
		return "", fmt.Errorf("hostname not found for node %s", node.Name)
	}
	return hostname, nil
}

// updateK8sNode updates the Kubernetes Node object in the data plane with changes from the admin Node.
func (r *NodeReconciler) updateK8sNode(ctx context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (ctrlruntime.Result, error) {
	clusterName := getClusterId(adminNode)
	if k8sNode == nil || clusterName == "" {
		return ctrlruntime.Result{}, nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, clusterName)
	if err != nil || !k8sClients.IsValid() {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}

	functions := []func(adminNode *v1.Node, k8sNode *corev1.Node) bool{
		r.updateK8sNodeTaints, r.updateK8sNodeLabels,
		r.updateK8sNodeAnnotations, r.updateK8sNodeWorkspace,
	}
	shouldUpdate := false
	for _, f := range functions {
		if f(adminNode, k8sNode) {
			shouldUpdate = true
		}
	}
	if shouldUpdate {
		if k8sNode, err = k8sClients.ClientSet().CoreV1().Nodes().Update(ctx, k8sNode, metav1.UpdateOptions{}); err != nil {
			klog.ErrorS(err, "failed to update k8s node")
			return ctrlruntime.Result{}, err
		}
	}
	if err = r.clearConditions(ctx, adminNode, k8sClients.ClientSet(), k8sNode); err != nil {
		klog.ErrorS(err, "failed to remove taint conditions")
		return ctrlruntime.Result{}, err
	}

	patch := client.MergeFrom(adminNode.DeepCopy())
	v1.RemoveAnnotation(adminNode, v1.NodeLabelAction)
	v1.RemoveAnnotation(adminNode, v1.NodeAnnotationAction)
	if err = r.Patch(ctx, adminNode, patch); err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// updateK8sNodeTaints updates taints on the Kubernetes Node in the data plane.
func (r *NodeReconciler) updateK8sNodeTaints(adminNode *v1.Node, k8sNode *corev1.Node) bool {
	var reservedTaints []corev1.Taint
	for i, t := range k8sNode.Spec.Taints {
		if !strings.HasPrefix(t.Key, v1.PrimusSafePrefix) {
			reservedTaints = append(reservedTaints, k8sNode.Spec.Taints[i])
		}
	}
	reservedTaints = append(reservedTaints, adminNode.Spec.Taints...)

	if commonfaults.IsTaintsEqualIgnoreOrder(reservedTaints, k8sNode.Spec.Taints) {
		return false
	}
	k8sNode.Spec.Taints = reservedTaints
	klog.Infof("update node taint, name: %s, taints: %v", adminNode.Name, reservedTaints)
	return true
}

// clearConditions removes node conditions that correspond to removed faults. Those a FaultRule judges stay: the
// node-agent takes them back itself, and the rule would never see one that is removed before its fault is made.
func (r *NodeReconciler) clearConditions(ctx context.Context,
	adminNode *v1.Node, k8sClient kubernetes.Interface, k8sNode *corev1.Node) error {
	labelSelector := labels.SelectorFromSet(map[string]string{v1.NodeIdLabel: adminNode.Name})
	faultList, _ := listFaults(ctx, r.Client, labelSelector)

	specMonitorId := sets.NewSet()
	for _, f := range faultList {
		specMonitorId.Insert(f.Spec.MonitorId)
	}
	claimed, err := claimedIds(ctx, r.Client, adminNode.GetSpecCluster())
	if err != nil {
		return err
	}
	shouldUpdate := false
	var reservedConditions []corev1.NodeCondition
	for i, cond := range k8sNode.Status.Conditions {
		if !isPrimusCondition(cond.Type) {
			reservedConditions = append(reservedConditions, k8sNode.Status.Conditions[i])
			continue
		}
		monitorId := v1.GetIdByTaintKey(string(cond.Type))
		if specMonitorId.Has(monitorId) || claimed[strings.ToLower(monitorId)] {
			reservedConditions = append(reservedConditions, k8sNode.Status.Conditions[i])
			continue
		}
		shouldUpdate = true
		klog.Infof("remove node condition, name: %s, type: %s", k8sNode.Name, cond.Type)
	}
	if !shouldUpdate {
		return nil
	}

	k8sNode.Status.Conditions = reservedConditions
	k8sNode, err = k8sClient.CoreV1().Nodes().UpdateStatus(ctx, k8sNode, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	return nil
}

// updateK8sNodeLabels updates labels on the Kubernetes Node based on label actions of admin node.
func (r *NodeReconciler) updateK8sNodeLabels(adminNode *v1.Node, k8sNode *corev1.Node) bool {
	actionData := v1.GetNodeLabelAction(adminNode)
	getLabels := func(obj metav1.Object) map[string]string {
		return obj.GetLabels()
	}
	if len(k8sNode.Labels) == 0 {
		k8sNode.SetLabels(make(map[string]string))
	}
	return r.updateK8sNodeByAction(adminNode, k8sNode, actionData, getLabels)
}

// updateK8sNodeAnnotations updates annotations on the Kubernetes Node based on annotation actions of admin node.
func (r *NodeReconciler) updateK8sNodeAnnotations(adminNode *v1.Node, k8sNode *corev1.Node) bool {
	actionData := v1.GetNodeAnnotationAction(adminNode)
	getAnnotations := func(obj metav1.Object) map[string]string {
		return obj.GetAnnotations()
	}
	if len(k8sNode.Annotations) == 0 {
		k8sNode.SetAnnotations(make(map[string]string))
	}
	return r.updateK8sNodeByAction(adminNode, k8sNode, actionData, getAnnotations)
}

// updateK8sNodeByAction updates Node labels or annotations based on action specifications.
func (r *NodeReconciler) updateK8sNodeByAction(adminNode *v1.Node, k8sNode *corev1.Node,
	actionData string, getLabels func(obj metav1.Object) map[string]string) bool {
	actionMap := make(map[string]string)
	if err := json.Unmarshal([]byte(actionData), &actionMap); err != nil {
		return false
	}
	k8sNodeLabels := getLabels(k8sNode)
	adminNodeLabels := getLabels(adminNode)
	shouldUpdate := false
	for key, action := range actionMap {
		val, ok := k8sNodeLabels[key]
		if action == v1.NodeActionRemove {
			if ok {
				delete(k8sNodeLabels, key)
				shouldUpdate = true
			}
			delete(adminNodeLabels, key)
		} else if !ok || val != adminNodeLabels[key] {
			k8sNodeLabels[key] = adminNodeLabels[key]
			shouldUpdate = true
		}
	}
	return shouldUpdate
}

// updateK8sNodeWorkspace updates the workspace label on the Kubernetes Node in the data plane.
func (r *NodeReconciler) updateK8sNodeWorkspace(adminNode *v1.Node, k8sNode *corev1.Node) bool {
	workspace := adminNode.GetSpecWorkspace()
	if workspace == v1.GetLabel(k8sNode, v1.WorkspaceIdLabel) {
		return false
	}

	if workspace == "" {
		v1.RemoveLabel(k8sNode, v1.WorkspaceIdLabel)
	} else {
		v1.SetLabel(k8sNode, v1.WorkspaceIdLabel, workspace)
	}
	klog.Infof("update node workspace, node-name: %s, workspace-name: %s", k8sNode.Name, workspace)
	return true
}

// cleanupTimeoutPods cleans up pods that have exceeded the specified timeout period for node management operations.
func (r *NodeReconciler) cleanupTimeoutPods(ctx context.Context, node *v1.Node) error {
	if node.Status.ClusterStatus.Phase != v1.NodeUnmanaging && node.Status.ClusterStatus.Phase != v1.NodeManaging {
		return nil
	}
	allPods, err := r.listPod(ctx, getClusterId(node), node.Name, "")
	if err != nil {
		return err
	}
	nowTime := time.Now().Unix()
	for _, pod := range allPods {
		if nowTime-pod.CreationTimestamp.Unix() >= podManagementTimeout {
			err = r.Delete(ctx, &pod)
			if err == nil {
				klog.Infof("delete timeout pod(%s) on node(%s)", pod.Name, node.Name)
			} else if client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// processNodeManagement handles the management or unmanagement of a Node resource.
// It determines whether a node should be managed (added to a cluster) or unmanaged (removed from a cluster)
// based on the node's cluster specification and current status. The function orchestrates the appropriate
// management operation and updates the node's status accordingly.
func (r *NodeReconciler) processNodeManagement(ctx context.Context,
	adminNode *v1.Node, k8sNode *corev1.Node) (ctrlruntime.Result, error) {
	var err error
	var result ctrlruntime.Result
	if adminNode.GetSpecCluster() != "" {
		result, err = r.manage(ctx, adminNode, k8sNode)
	} else {
		if adminNode.Status.ClusterStatus.Cluster != nil || k8sNode != nil {
			result, err = r.unmanage(ctx, adminNode, k8sNode)
		} else {
			if !adminNode.IsMachineReady() {
				return ctrlruntime.Result{RequeueAfter: time.Second * 30}, nil
			}
			// Clean up any potentially leftover thing.
			if err = r.cleanupNodeAfterUnmanage(ctx, adminNode); err != nil {
				return ctrlruntime.Result{}, err
			}
			return ctrlruntime.Result{}, nil
		}
	}
	if err != nil {
		klog.ErrorS(err, "failed to handle node", "node", adminNode.Name)
		return ctrlruntime.Result{}, err
	}
	if err = r.Status().Update(ctx, adminNode); err != nil {
		klog.ErrorS(err, "failed to update node status", "node", adminNode.Name)
		return ctrlruntime.Result{}, err
	}
	return result, nil
}

// cleanupNodeAfterUnmanage performs cleanup operations on a node.
// This includes removing cluster, workspace and addon labels
//
// The release of spec.workspace here is the one exception to the rule enforced in
// WorkspaceReconciler.updateSingleNodeBinding that only a node's owner may release it, and it
// is deliberate: a node that has left the fleet is gone whether or not the workspace holding
// it agrees, and there is nobody else to do the release. Nor does it touch the owner's
// Spec.Replica -- the workspace still wants that many machines, so leaving the count alone is
// what makes it scale a replacement in. The owner learns of the loss through the same write:
// WorkspaceReconciler.handleNodeEvent settles and re-queues on the label being dropped, or,
// inside the window below where there is no label yet, on the claim being dropped.
func (r *NodeReconciler) cleanupNodeAfterUnmanage(ctx context.Context, adminNode *v1.Node) error {
	isChanged := false
	if v1.GetClusterId(adminNode) != "" {
		v1.RemoveLabel(adminNode, v1.ClusterIdLabel)
		isChanged = true
	}
	if v1.GetWorkspaceId(adminNode) != "" {
		v1.RemoveLabel(adminNode, v1.WorkspaceIdLabel)
		isChanged = true
	}
	// Separate from the label: a bind writes spec first and waits for the label to make the
	// round trip, so a node unmanaged inside that window has the claim and not the label.
	// Tying the two together would leave that claim behind for good, and no later bind could
	// clear it -- only the owner may release, and the owner has been told the node is gone.
	if adminNode.Spec.Workspace != nil {
		adminNode.Spec.Workspace = nil
		isChanged = true
	}
	// A node leaving the cluster is not on its way to any workspace, and the reservation
	// would otherwise come back with it: kept, it says the node is spoken for by a migration
	// that ended when the node left, and keeps every other workspace off it.
	if v1.RemoveAnnotation(adminNode, v1.NodeMigrateAnnotation) {
		isChanged = true
	}
	if v1.IsNodeTemplateInstalled(adminNode) {
		v1.RemoveAnnotation(adminNode, v1.NodeTemplateInstalledAnnotation)
		isChanged = true
	}
	if v1.RemoveAnnotation(adminNode, v1.NodeScaledUpAnnotation) {
		isChanged = true
	}
	if !isChanged {
		return nil
	}
	return r.Update(ctx, adminNode)
}

// syncClusterStatus synchronizes the cluster status of a Node by handling authorization and certificate installation.
func (r *NodeReconciler) syncClusterStatus(ctx context.Context, node *v1.Node) error {
	if node.IsManaged() {
		return nil
	}

	// Handle cluster authorization
	if err := r.handleClusterAuthorization(ctx, node); err != nil {
		return err
	}

	// Handle Harbor certificate installation
	if err := r.handleHarborCertificate(ctx, node); err != nil {
		return err
	}

	node.Status.ClusterStatus.Cluster = node.Spec.Cluster
	node.Status.ClusterStatus.Phase = v1.NodeReady
	return nil
}

// handleClusterAuthorization handles SSH authorization for cluster access.
func (r *NodeReconciler) handleClusterAuthorization(ctx context.Context, node *v1.Node) error {
	if isCommandSuccessful(node.Status.ClusterStatus.CommandStatus, utils.Authorize) {
		return nil
	}

	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		klog.ErrorS(err, "hostname", node.Name)
		r.updateMachineStatus(ctx, node, "", v1.NodeSSHFailed)
		return err
	}
	defer sshClient.Close()

	if err = r.authorizeClusterAccess(ctx, node, sshClient); err != nil {
		klog.ErrorS(err, "failed to authorize node", "node", node.Name)
		node.Status.ClusterStatus.CommandStatus =
			setCommandStatus(node.Status.ClusterStatus.CommandStatus, utils.Authorize, v1.CommandFailed)
		rmmetrics.NodeBootstrapCommandTotal.WithLabelValues("authorize", "failed").Inc()
		return err
	}

	klog.Infof("node %s is Authorized", node.Name)
	node.Status.ClusterStatus.CommandStatus =
		setCommandStatus(node.Status.ClusterStatus.CommandStatus, utils.Authorize, v1.CommandSucceeded)
	rmmetrics.NodeBootstrapCommandTotal.WithLabelValues("authorize", "succeeded").Inc()
	return nil
}

// handleHarborCertificate handles Harbor CA certificate installation on the node.
func (r *NodeReconciler) handleHarborCertificate(ctx context.Context, node *v1.Node) error {
	if isCommandSuccessful(node.Status.ClusterStatus.CommandStatus, HarborCA) {
		return nil
	}

	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		klog.ErrorS(err, "hostname", node.Name)
		r.updateMachineStatus(ctx, node, "", v1.NodeSSHFailed)
		return err
	}
	defer sshClient.Close()

	adopted, err := r.belongsToAdoptedCluster(ctx, node)
	if err != nil {
		return err
	}
	ok, err := r.installHarborCert(ctx, sshClient, adopted)
	if err != nil {
		klog.ErrorS(err, "failed to install harbor cert", "node", node.Name)
		node.Status.ClusterStatus.CommandStatus =
			setCommandStatus(node.Status.ClusterStatus.CommandStatus, HarborCA, v1.CommandFailed)
		rmmetrics.NodeBootstrapCommandTotal.WithLabelValues("harbor_ca", "failed").Inc()
		return err
	}
	if ok {
		node.Status.ClusterStatus.CommandStatus =
			setCommandStatus(node.Status.ClusterStatus.CommandStatus, HarborCA, v1.CommandSucceeded)
		rmmetrics.NodeBootstrapCommandTotal.WithLabelValues("harbor_ca", "succeeded").Inc()
		return nil
	}
	return nil
}

// authorizeClusterAccess sets up SSH authorization for cluster access.
func (r *NodeReconciler) authorizeClusterAccess(ctx context.Context, node *v1.Node, sshClient *ssh.Client) error {
	if node.GetSpecCluster() == "" {
		return nil
	}
	cluster, err := getAdminCluster(ctx, r.Client, node.GetSpecCluster())
	if err != nil {
		return err
	}

	shouldAuthorize, secret, err := isNeedAuthorization(ctx, r.Client, node, cluster)
	if err != nil || !shouldAuthorize {
		return err
	}

	username, err := r.getUsername(ctx, node, cluster)
	if err != nil {
		username = string(secret.Data[utils.Username])
	}
	hasAuthorized, err := isAlreadyAuthorized(username, secret, sshClient)
	if err != nil || hasAuthorized {
		return err
	}

	pub := string(secret.Data[utils.AuthorizePub])
	var cmd string
	if username == "" || username == "root" {
		cmd = fmt.Sprintf("echo '\n %s' >> /root/.ssh/authorized_keys", pub)
	} else {
		cmd = fmt.Sprintf("mkdir -p /home/%s/.ssh && chmod -R 700 /home/%s/.ssh && echo '\n %s' >> /home/%s/.ssh/authorized_keys && chmod -R 600 /home/%s/.ssh/authorized_keys",
			username, username, pub, username, username)
	}
	if err = r.executeSSHCommand(sshClient, cmd); err != nil {
		return err
	}
	return nil
}

// manage handles the process of managing a Node in a Kubernetes cluster.
func (r *NodeReconciler) manage(ctx context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (ctrlruntime.Result, error) {
	if !adminNode.IsMachineReady() {
		return ctrlruntime.Result{RequeueAfter: time.Second * 30}, nil
	}
	// The goal has been achieved.
	if adminNode.IsManaged() && (k8sNode != nil && v1.GetClusterId(k8sNode) != "") {
		return ctrlruntime.Result{}, nil
	}
	if r.syncClusterStatus(ctx, adminNode) != nil {
		return ctrlruntime.Result{RequeueAfter: time.Second * 30}, nil
	}
	// A node that was already part of an adopted data plane keeps its host: the resolv.conf is not
	// modified and the host is not rebooted. A node that joined it through a scale-up is set up
	// as in an installed cluster. Node template addons are installed in both cases.
	adopted, err := r.belongsToAdoptedCluster(ctx, adminNode)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	setUpHost := !adopted || v1.GetAnnotation(adminNode, v1.NodeScaledUpAnnotation) == v1.TrueStr

	// if the Kubernetes node is already present, it means the node has been successfully managed.
	if k8sNode != nil {
		k8sClients, err := utils.GetK8sClientFactory(r.clientManager, adminNode.GetSpecCluster())
		if err != nil || !k8sClients.IsValid() {
			return ctrlruntime.Result{RequeueAfter: time.Second}, nil
		}
		if err = r.syncLabelsToK8sNode(ctx, k8sClients.ClientSet(), adminNode, k8sNode); err != nil {
			return ctrlruntime.Result{}, err
		}
		if setUpHost {
			if err = r.modifyResolvConf(ctx, adminNode); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		if err = r.installAddons(ctx, adminNode); err != nil {
			return ctrlruntime.Result{}, err
		}
		if err = r.deletePods(ctx, adminNode.GetSpecCluster(), adminNode.Name, string(v1.ClusterScaleUpAction)); err != nil {
			return ctrlruntime.Result{}, err
		}
		if v1.GetClusterId(adminNode) != adminNode.GetSpecCluster() {
			patch := client.MergeFrom(adminNode.DeepCopy())
			v1.SetLabel(adminNode, v1.ClusterIdLabel, adminNode.GetSpecCluster())
			if err = r.Patch(ctx, adminNode, patch); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		if adminNode.Status.ClusterStatus.Phase != v1.NodeManaged {
			rmmetrics.NodeManageTotal.WithLabelValues("managed").Inc()
		}
		adminNode.Status.ClusterStatus.Cluster = adminNode.Spec.Cluster
		adminNode.Status.ClusterStatus.Phase = v1.NodeManaged
		klog.Infof("managed node %s", k8sNode.Name)
		if setUpHost && stringutil.StrCaseEqual(v1.GetLabel(adminNode, v1.NodeManageRebootLabel), v1.TrueStr) {
			r.rebootNode(ctx, adminNode)
			return ctrlruntime.Result{RequeueAfter: time.Second * 20}, nil
		}
		return ctrlruntime.Result{}, nil
	}
	if isControlPlaneNode(adminNode) {
		return ctrlruntime.Result{}, r.syncControlPlaneNodeStatus(ctx, adminNode)
	}
	if adopted {
		cluster, err := getAdminCluster(ctx, r.Client, adminNode.GetSpecCluster())
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if lacksAdoptedKubeSpray(cluster) {
			klog.Infof("node %s waits for the KubeSpray image and version of adopted cluster %s",
				adminNode.Name, cluster.Name)
			return ctrlruntime.Result{RequeueAfter: time.Second * 30}, nil
		}
	}
	return r.syncOrCreateScaleUpPod(ctx, adminNode)
}

// syncControlPlaneNodeStatus synchronizes the status of control plane nodes.
func (r *NodeReconciler) syncControlPlaneNodeStatus(ctx context.Context, adminNode *v1.Node) error {
	pods, err := r.listPod(ctx, adminNode.GetSpecCluster(), "", string(v1.ClusterCreateAction))
	if err != nil {
		return err
	}
	if len(pods) > 0 && pods[0].Status.Phase == corev1.PodFailed {
		if adminNode.Status.ClusterStatus.Phase != v1.NodeManagedFailed {
			rmmetrics.NodeManageTotal.WithLabelValues("failed").Inc()
		}
		adminNode.Status.ClusterStatus.Phase = v1.NodeManagedFailed
	} else {
		adminNode.Status.ClusterStatus.Phase = v1.NodeManaging
	}
	return nil
}

// syncLabelsToK8sNode synchronizes labels from the admin Node to the Kubernetes Node.
// Disk and subnet annotations are written only when the admin Node has a value, and no patch
// is sent when nothing differs.
func (r *NodeReconciler) syncLabelsToK8sNode(ctx context.Context,
	clientSet kubernetes.Interface, adminNode *v1.Node, k8sNode *corev1.Node) error {
	labels := map[string]string{}
	for k, v := range adminNode.Labels {
		if k == v1.DisplayNameLabel {
			continue
		}
		if v != k8sNode.Labels[k] {
			labels[k] = v
		}
	}
	v, _ := k8sNode.Labels[v1.ClusterIdLabel]
	if v != adminNode.GetSpecCluster() {
		labels[v1.ClusterIdLabel] = adminNode.GetSpecCluster()
	}
	v, _ = k8sNode.Labels[v1.NodeIdLabel]
	if v != adminNode.Name {
		labels[v1.NodeIdLabel] = adminNode.Name
	}
	annotations := map[string]string{}
	for _, key := range []string{v1.NodeDiskAnnotation, v1.NodeSubnetAnnotation} {
		if val := v1.GetAnnotation(adminNode, key); val != "" && val != k8sNode.Annotations[key] {
			annotations[key] = val
		}
	}
	if len(labels) == 0 && len(annotations) == 0 {
		return nil
	}

	metadata := map[string]interface{}{
		"resourceVersion": k8sNode.ResourceVersion,
	}
	if len(annotations) > 0 {
		metadata["annotations"] = annotations
	}
	if len(labels) > 0 {
		metadata["labels"] = labels
	}
	data, err := json.Marshal(map[string]interface{}{
		"metadata": metadata,
	})
	if err != nil {
		return err
	}
	_, err = clientSet.CoreV1().Nodes().Patch(ctx,
		k8sNode.Name, apitypes.StrategicMergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		return err
	}
	return nil
}

// clusterAllowsNodeManagement reports whether scale operations may run.
func clusterAllowsNodeManagement(cluster *v1.Cluster) bool {
	if cluster == nil {
		return false
	}
	phase := cluster.Status.ControlPlaneStatus.Phase
	return phase == v1.ReadyPhase || phase == v1.UpgradeFailedPhase
}

// canStartNodeManagement prevents node operations from overlapping cluster-level KubeSpray runs.
func (r *NodeReconciler) canStartNodeManagement(ctx context.Context, cluster *v1.Cluster) (bool, error) {
	if !clusterAllowsNodeManagement(cluster) {
		return false, nil
	}
	pods, err := r.listPod(ctx, cluster.Name, "", "")
	if err != nil {
		return false, err
	}
	for i := range pods {
		pod := &pods[i]
		action := v1.ClusterManageAction(pod.Labels[v1.ClusterManageActionLabel])
		if action != v1.ClusterCreateAction && action != v1.ClusterResetAction &&
			action != v1.ClusterUpgradeAction {
			continue
		}
		if !pod.GetDeletionTimestamp().IsZero() ||
			(pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed) {
			return false, nil
		}
	}
	return true, nil
}

// syncOrCreateScaleUpPod synchronizes or creates a scale-up Pod for the Node when managing.
func (r *NodeReconciler) syncOrCreateScaleUpPod(ctx context.Context, adminNode *v1.Node) (ctrlruntime.Result, error) {
	pods, err := r.listPod(ctx, adminNode.GetSpecCluster(), adminNode.Name, string(v1.ClusterScaleUpAction))
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if len(pods) == 0 {
		cluster, err := getAdminCluster(ctx, r.Client, adminNode.GetSpecCluster())
		if err != nil || cluster == nil {
			return ctrlruntime.Result{RequeueAfter: time.Second}, err
		}
		allowed, err := r.canStartNodeManagement(ctx, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !allowed {
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		}
		if v1.IsAdoptedCluster(cluster) && v1.GetAnnotation(adminNode, v1.NodeScaledUpAnnotation) != v1.TrueStr {
			patch := client.MergeFrom(adminNode.DeepCopy())
			v1.SetAnnotation(adminNode, v1.NodeScaledUpAnnotation, v1.TrueStr)
			if err = r.Patch(ctx, adminNode, patch); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		if err = r.resetNode(ctx, adminNode); err != nil {
			klog.ErrorS(err, "failed to reset node", "node", adminNode.Name)
			return ctrlruntime.Result{}, err
		}
		if err = r.prepareSystemDisk(ctx, adminNode); err != nil {
			klog.ErrorS(err, "failed to prepare system disk", "node", adminNode.Name)
			return ctrlruntime.Result{}, err
		}
		username, err := r.getUsername(ctx, adminNode, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		hostsContent, err := r.generateHosts(ctx, cluster, adminNode)
		if err != nil || hostsContent == nil {
			return ctrlruntime.Result{}, err
		}
		if _, err = r.guaranteeHostsConfigMapCreated(ctx, adminNode.Name,
			genNodeOwnerReference(adminNode), hostsContent); err != nil {
			return ctrlruntime.Result{}, err
		}
		cluster, err = getAdminCluster(ctx, r.Client, adminNode.GetSpecCluster())
		if err != nil || cluster == nil {
			return ctrlruntime.Result{RequeueAfter: time.Second}, err
		}
		allowed, err = r.canStartNodeManagement(ctx, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !allowed {
			klog.InfoS("node scale-up is paused after reset", "node", adminNode.Name,
				"cluster", cluster.Name, "phase", cluster.Status.ControlPlaneStatus.Phase)
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		}
		cmd := getKubeSprayScaleUpCMD(username, adminNode.Name, getKubeSprayEnv(cluster))
		pod := generateScaleWorkerPod(v1.ClusterScaleUpAction, cluster, adminNode, username,
			cmd, getKubesprayImage(cluster), adminNode.Name, hostsContent)

		if err = r.Create(ctx, pod); err != nil {
			return ctrlruntime.Result{}, err
		}
		klog.Infof("kubernetes cluster %s begins to manage %s, pod: %s",
			cluster.Name, adminNode.Name, pod.Name)
		adminNode.Status.ClusterStatus.Phase = v1.NodeManaging
	} else {
		pod := pods[0]
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			klog.Infof("pod(%s) is succeeded", pod.Name)
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		case corev1.PodFailed:
			if adminNode.Status.ClusterStatus.Phase != v1.NodeManagedFailed {
				rmmetrics.NodeManageTotal.WithLabelValues("failed").Inc()
			}
			adminNode.Status.ClusterStatus.Phase = v1.NodeManagedFailed
		default:
			adminNode.Status.ClusterStatus.Phase = v1.NodeManaging
		}
	}
	return ctrlruntime.Result{}, nil
}

// unmanage handles the process of unmanaging a Node from a Kubernetes cluster.
func (r *NodeReconciler) unmanage(ctx context.Context, adminNode *v1.Node, k8sNode *corev1.Node) (ctrlruntime.Result, error) {
	if isControlPlaneNode(adminNode) {
		return ctrlruntime.Result{}, nil
	}
	// Waiting for workspace to be successfully unbound
	if v1.GetWorkspaceId(adminNode) != "" {
		return ctrlruntime.Result{}, nil
	}

	clusterId := ""
	if adminNode.Status.ClusterStatus.Cluster != nil {
		clusterId = *adminNode.Status.ClusterStatus.Cluster
	} else {
		clusterId = v1.GetClusterId(k8sNode)
	}

	if k8sNode == nil {
		if err := r.deletePods(ctx, clusterId, adminNode.Name, string(v1.ClusterScaleDownAction)); err != nil {
			return ctrlruntime.Result{}, err
		}
		if adminNode.Status.ClusterStatus.Phase != v1.NodeUnmanaged {
			rmmetrics.NodeUnmanageTotal.WithLabelValues("unmanaged").Inc()
		}
		adminNode.Status = v1.NodeStatus{
			ClusterStatus: v1.NodeClusterStatus{
				Phase: v1.NodeUnmanaged,
			},
		}
		klog.Infof("node %s is unmanaged", adminNode.Name)
		if err := r.resetNode(ctx, adminNode); err != nil {
			klog.ErrorS(err, "failed to reset node", "node", adminNode.Name)
		}

		if stringutil.StrCaseEqual(v1.GetLabel(adminNode, v1.NodeUnmanageNoRebootLabel), v1.TrueStr) {
			return ctrlruntime.Result{}, nil
		}
		r.rebootNode(ctx, adminNode)
		// The node will be rebooted. Need to retry getting the node status later
		return ctrlruntime.Result{RequeueAfter: time.Second * 20}, nil
	}
	// the node is deleting. try later
	if !k8sNode.GetDeletionTimestamp().IsZero() {
		return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
	}

	// An empty clusterId is an internal error and cannot be resolved by retrying, so return directly.
	if clusterId == "" {
		return ctrlruntime.Result{}, nil
	}
	cluster, err := getAdminCluster(ctx, r.Client, clusterId)
	if err != nil || cluster == nil {
		return ctrlruntime.Result{RequeueAfter: time.Second}, err
	}
	allowed, err := r.canStartNodeManagement(ctx, cluster)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if !allowed {
		return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
	}
	// delete all scaleup pod when doing scaledown
	if err := r.deletePods(ctx, clusterId, adminNode.Name, string(v1.ClusterScaleUpAction)); err != nil {
		return ctrlruntime.Result{}, err
	}

	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, clusterId)
	if err != nil || !k8sClients.IsValid() {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}
	return r.syncOrCreateScaleDownPod(ctx, k8sClients.ClientSet(), adminNode, k8sNode, clusterId)
}

// rebootNode reboots the Node via SSH.
func (r *NodeReconciler) rebootNode(ctx context.Context, node *v1.Node) {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		klog.ErrorS(err, "hostname", node.Name)
		return
	}
	defer sshClient.Close()

	cmd := "reboot"
	if err = r.executeSSHCommand(sshClient, cmd); err != nil {
		return
	}
	klog.Infof("machine node %s rebooted", node.Name)
}

// resetNode resets the node via SSH by stopping kubelet, cleaning up CNI interfaces and network state,
// restarting containerd, running kubeadm reset, and removing Kubernetes configuration files.
func (r *NodeReconciler) resetNode(ctx context.Context, node *v1.Node) error {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()

	// Clean up CNI interfaces and state
	// set +e: ignore failures from any step; each command also uses || true where needed.
	cleanCNICmd := `set +e; \
systemctl stop kubelet 2>/dev/null || true; \
for nic in flannel.1 cni0 cilium_vxlan cilium_host cilium_net; do ip link delete $nic 2>/dev/null || true; done; \
rm -rf /var/lib/cni/networks/* /var/lib/cni/flannel/* /run/flannel/subnet.env /etc/cni/ 2>/dev/null || true; \
systemctl restart containerd 2>/dev/null || true; \
systemctl restart dbus 2>/dev/null || true; \
fuser -k /var/lib/apt/lists/lock 2>/dev/null || true; \
rm -f /var/lib/apt/lists/lock 2>/dev/null || true; \
systemctl start kubelet 2>/dev/null || true`
	if err = r.executeSSHCommand(sshClient, cleanCNICmd); err != nil {
		klog.Warningf("failed to clean CNI interfaces on node %s: %v", node.Name, err)
	}

	// cleanup kubernetes files.
	// Also remove stale kubelet client certs: kubeadm reset does NOT touch /var/lib/kubelet/pki/,
	// so when a node was previously joined under a different hostname, the old client cert
	// (CN=system:node:<old-name>) survives. The NodeRestriction admission then rejects the
	// new kubelet with "can only create a node CSR with CN=system:node:<old-name>",
	// trapping kubelet in an unrecoverable bootstrap loop.
	resetNodeCmd := "chattr -i /etc/resolv.conf; kubeadm reset -f || true; " +
		"rm -rf /etc/kubernetes/ ~/.kube " +
		"/var/lib/kubelet/pki/kubelet-client-*.pem " +
		"/var/lib/kubelet/pki/kubelet.crt /var/lib/kubelet/pki/kubelet.key 2>/dev/null || true"
	if err = r.executeSSHCommand(sshClient, resetNodeCmd); err != nil {
		return fmt.Errorf("failed to kubeadm reset node: %w", err)
	}
	klog.Infof("node %s is reset. clean up CNI, Kubernetes, and run kubeadm reset.", node.Name)
	return nil
}

func (r *NodeReconciler) modifyResolvConf(ctx context.Context, node *v1.Node) error {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()

	// Add nameserver 127.0.0.53 to resolv.conf and set immutable (chattr +i).
	// Run the script via base64 | bash so we never pass a multiline script through fmt.Sprintf("%q", ...), which can
	// produce quoting that the remote shell parses incorrectly (bash syntax error -> exit 2).
	// Match logic uses bash [[ ]] / read loops only (no grep), avoiding grep exit 2 on "binary" stdin.
	script := `RESOLV_CONF="/etc/resolv.conf"
TARGET_FILE="$RESOLV_CONF"
test -e "$RESOLV_CONF" || exit 0
if test -L "$RESOLV_CONF"; then
  TARGET_FILE=$(readlink -f "$RESOLV_CONF" 2>/dev/null) || TARGET_FILE="$RESOLV_CONF"
fi
test -n "$TARGET_FILE" || exit 0
content=$(cat "$TARGET_FILE" 2>/dev/null) || exit 0
if [[ "$content" == *"nameserver 127.0.0.53"* ]]; then
  attr_line=$(lsattr "$TARGET_FILE" 2>/dev/null | head -n1)
  read -r attr_flags _ <<<"$attr_line"
  case "$attr_flags" in *i*) exit 0;; esac
  chattr +i "$TARGET_FILE" 2>/dev/null || true
else
  chattr -i "$TARGET_FILE" 2>/dev/null || true
  line_match_ns=false
  while IFS= read -r line || [ -n "$line" ]; do
    [[ "$line" == nameserver* ]] && line_match_ns=true && break
  done < <(printf '%s\n' "$content")
  if [[ "$line_match_ns" == true ]]; then
    sed -i '0,/^nameserver/{s/^nameserver/nameserver 127.0.0.53\nnameserver/}' "$TARGET_FILE" 2>/dev/null || exit 1
  else
    { printf '%s\n' "nameserver 127.0.0.53"; cat "$TARGET_FILE"; } >"${TARGET_FILE}.new" 2>/dev/null && mv -f "${TARGET_FILE}.new" "$TARGET_FILE" || exit 1
  fi
  chattr +i "$TARGET_FILE" 2>/dev/null || true
fi`
	executeCmd := bashRemoteScript(script)
	if err = r.executeSSHCommand(sshClient, executeCmd); err != nil {
		klog.Warningf("failed to add resolv.conf lock on node %s: %v", node.Name, err)
		return err
	}
	klog.Infof("node %s: added nameserver 127.0.0.53 and set resolv.conf immutable", node.Name)
	return nil
}

func (r *NodeReconciler) removeResolvConfLock(ctx context.Context, node *v1.Node) error {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()

	// Remove immutable flag from resolv.conf (chattr -i)
	script := `RESOLV_CONF="/etc/resolv.conf"
TARGET_FILE="$RESOLV_CONF"
test -e "$RESOLV_CONF" || exit 0
test -L "$RESOLV_CONF" && TARGET_FILE=$(readlink -f "$RESOLV_CONF") || true
test -z "$TARGET_FILE" && exit 0
chattr -i "$TARGET_FILE" 2>/dev/null || true`
	executeCmd := bashRemoteScript(script)
	if err = r.executeSSHCommand(sshClient, executeCmd); err != nil {
		klog.Warningf("failed to remove resolv.conf lock on node %s: %v", node.Name, err)
		return err
	}
	klog.Infof("node %s: removed resolv.conf immutable lock", node.Name)
	return nil
}

// syncOrCreateScaleDownPod synchronizes or creates a scale-down Pod for the Node when unmanaging.
func (r *NodeReconciler) syncOrCreateScaleDownPod(ctx context.Context,
	clientSet kubernetes.Interface, adminNode *v1.Node, k8sNode *corev1.Node, clusterId string) (ctrlruntime.Result, error) {
	cluster, err := getAdminCluster(ctx, r.Client, clusterId)
	if err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	hostname := adminNode.Status.MachineStatus.HostName
	pods, err := r.listPod(ctx, cluster.Name, hostname, string(v1.ClusterScaleDownAction))
	if err != nil {
		return ctrlruntime.Result{}, err
	}

	adminNode.Status.ClusterStatus.Phase = v1.NodeUnmanaging
	if len(pods) == 0 {
		if lacksAdoptedKubeSpray(cluster) {
			klog.Infof("node %s waits for the KubeSpray image and version of adopted cluster %s",
				adminNode.Name, cluster.Name)
			return ctrlruntime.Result{RequeueAfter: time.Second * 30}, nil
		}
		allowed, err := r.canStartNodeManagement(ctx, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !allowed {
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		}
		username, err := r.getUsername(ctx, adminNode, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if err = r.removeResolvConfLock(ctx, adminNode); err != nil {
			return ctrlruntime.Result{}, err
		}
		hostsContent, err := r.generateHosts(ctx, cluster, adminNode)
		if err != nil || hostsContent == nil {
			return ctrlruntime.Result{}, err
		}
		if _, err = r.guaranteeHostsConfigMapCreated(ctx, adminNode.Name,
			genNodeOwnerReference(adminNode), hostsContent); err != nil {
			return ctrlruntime.Result{}, err
		}
		cluster, err = getAdminCluster(ctx, r.Client, clusterId)
		if err != nil {
			return ctrlruntime.Result{}, client.IgnoreNotFound(err)
		}
		allowed, err = r.canStartNodeManagement(ctx, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !allowed {
			klog.InfoS("node scale-down is paused after preparation", "node", adminNode.Name,
				"cluster", cluster.Name, "phase", cluster.Status.ControlPlaneStatus.Phase)
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		}
		pod := generateScaleWorkerPod(v1.ClusterScaleDownAction, cluster, adminNode, username,
			getKubeSprayScaleDownCMD(username, hostname, getKubeSprayEnv(cluster)),
			getKubesprayImage(cluster), adminNode.Name, hostsContent)
		if err = r.Create(ctx, pod); err != nil {
			return ctrlruntime.Result{}, err
		}
		klog.Infof("kubernetes cluster %s begins to unmanage %s, pod: %s",
			cluster.Name, adminNode.Name, pod.Name)
	} else {
		pod := pods[0]
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			klog.Infof("the pod(%s) is succeeded", pod.Name)
			return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
		case corev1.PodFailed:
			if !isK8sNodeReady(k8sNode) {
				if err = forceDeleteK8sNode(ctx, clientSet, k8sNode.Name); err != nil {
					return ctrlruntime.Result{}, err
				}
				return ctrlruntime.Result{RequeueAfter: time.Second * 3}, nil
			}
			if adminNode.Status.ClusterStatus.Phase != v1.NodeUnmanagedFailed {
				rmmetrics.NodeUnmanageTotal.WithLabelValues("failed").Inc()
			}
			adminNode.Status.ClusterStatus.Phase = v1.NodeUnmanagedFailed
		default:
		}
	}
	return ctrlruntime.Result{}, nil
}

// forceDeleteK8sNode forcefully deletes a Kubernetes Node resource with immediate deletion (grace period of 0).
// This function is used when a node needs to be removed immediately from the Kubernetes cluster,
// typically during unmanagement operations when the node is in an unhealthy state.
func forceDeleteK8sNode(ctx context.Context,
	clientSet kubernetes.Interface, nodeName string) error {
	gracePeriodSeconds := int64(0)
	deleteOptions := metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriodSeconds,
	}
	if err := clientSet.CoreV1().Nodes().Delete(ctx, nodeName, deleteOptions); err != nil {
		klog.ErrorS(err, "failed to delete k8s node", "node", nodeName)
		return err
	}
	return nil
}

// getClusterId retrieves the cluster ID for a Node.
func getClusterId(adminNode *v1.Node) string {
	clusterId := adminNode.GetSpecCluster()
	if clusterId == "" {
		clusterId = v1.GetClusterId(adminNode)
	}
	return clusterId
}

// installHarborCert installs the Harbor CA certificate on the Node.
// On a node of an adopted cluster the CA goes to its own file, so the CA of the cluster's
// Harbor is kept, and containerd is pointed at it for the Harbor hosts without a restart.
func (r *NodeReconciler) installHarborCert(ctx context.Context, sshClient *ssh.Client, adopted bool) (bool, error) {
	secret := new(corev1.Secret)
	err := r.Get(ctx, types.NamespacedName{
		Namespace: "harbor",
		Name:      "harbor-tls",
	}, secret)
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	ca, ok := secret.Data["ca.crt"]
	if !ok {
		return false, nil
	}
	cmd := harborCertCommand(ca, harborHosts(secret.Data["tls.crt"]), adopted)
	if err = r.executeSSHCommand(sshClient, cmd); err != nil {
		return false, err
	}
	return true, nil
}

// harborCertCommand builds the remote script that trusts the Harbor CA. For an adopted node the
// CA is written to a separate file and a containerd hosts.toml is written for each Harbor host.
func harborCertCommand(ca []byte, hosts []string, adopted bool) string {
	ubuntuPath, centosPath := harborCACertPathUbuntu, harborCACertPathCentOS
	if adopted {
		ubuntuPath, centosPath = adoptedHarborCACertPathUbuntu, adoptedHarborCACertPathCentOS
	}
	ubuntu := fmt.Sprintf("touch %s && chmod -R 666 %s && echo \"%s\" > %s && update-ca-certificates",
		ubuntuPath, ubuntuPath, string(ca), ubuntuPath)
	centos := fmt.Sprintf("touch %s && chmod -R 666 %s && echo \"%s\" > %s && update-ca-trust",
		centosPath, centosPath, string(ca), centosPath)
	cmd := fmt.Sprintf("command -v update-ca-certificates >/dev/null 2>&1 && (%s) || (%s)", ubuntu, centos)
	if !adopted {
		return cmd
	}
	var b strings.Builder
	fmt.Fprintf(&b, "(%s) && if [ -f %s ]; then ca=%s; else ca=%s; fi", cmd, ubuntuPath, ubuntuPath, centosPath)
	for _, host := range hosts {
		if !harborHostPattern.MatchString(host) {
			continue
		}
		dir := containerdCertsDir + "/" + host
		fmt.Fprintf(&b, " && mkdir -p %s && printf 'server = \"https://%s\"\\n\\n[host.\"https://%s\"]\\n"+
			"  capabilities = [\"pull\", \"resolve\"]\\n  ca = \"%%s\"\\n' \"$ca\" > %s/hosts.toml", dir, host, host, dir)
	}
	return b.String()
}

// harborHosts returns the DNS names of the Harbor serving certificate.
func harborHosts(tlsCrt []byte) []string {
	block, _ := pem.Decode(tlsCrt)
	if block == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return cert.DNSNames
}

// installAddons installs addons on the Node by creating an OpsJob.
func (r *NodeReconciler) installAddons(ctx context.Context, adminNode *v1.Node) error {
	if adminNode.Spec.NodeTemplate == nil || v1.IsNodeTemplateInstalled(adminNode) {
		return nil
	}
	name := string(v1.OpsJobAddonType) + "-" + adminNode.Name
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				v1.ClusterManageActionLabel: string(v1.ClusterScaleUpAction),
				v1.ClusterIdLabel:           adminNode.GetSpecCluster(),
				v1.NodeFlavorIdLabel:        adminNode.GetSpecNodeFlavor(),
				v1.DisplayNameLabel:         name,
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation: common.UserSystem,
			},
			Name: v1.OpsJobKind + "-" + name,
		},
		Spec: v1.OpsJobSpec{
			Type:          v1.OpsJobAddonType,
			IsTolerateAll: true,
			Inputs: []v1.Parameter{{
				Name:  v1.ParameterNode,
				Value: adminNode.Name,
			}, {
				Name:  v1.ParameterNodeTemplate,
				Value: adminNode.Spec.NodeTemplate.Name,
			}},
		},
	}
	if err := r.Create(ctx, job); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	klog.Infof("create addon job(%s), node.name: %s", job.Name, adminNode.Name)
	return nil
}

// listPod lists Pods matching the specified criteria.
func (r *NodeReconciler) listPod(ctx context.Context, clusterName, nodeName, action string) ([]corev1.Pod, error) {
	labelSelector := client.MatchingLabels{}
	if clusterName != "" {
		labelSelector[v1.ClusterManageClusterLabel] = clusterName
	}
	if action != "" {
		labelSelector[v1.ClusterManageActionLabel] = action
	}
	if nodeName != "" {
		labelSelector[v1.ClusterManageNodeLabel] = nodeName
	}
	list := new(corev1.PodList)
	err := r.List(ctx, list, client.InNamespace(common.PrimusSafeNamespace), labelSelector)
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// deletePods deletes all Pods for the specified node and action.
func (r *NodeReconciler) deletePods(ctx context.Context, clusterId, nodeId, action string) error {
	pods, err := r.listPod(ctx, clusterId, nodeId, action)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if err = r.Delete(ctx, &pod); client.IgnoreNotFound(err) != nil {
			return err
		}
		klog.Infof("delete pod(%s)", pod.Name)
	}
	return nil
}

// bashRemoteScript builds `bash -c 'printf '%s' '<base64>' | base64 -d | bash'`.
// Base64 uses [A-Za-z0-9+/=] only — safe inside single quotes. Avoids multiline fmt.Sprintf("%q", script) SSH quoting bugs (exit 2).
func bashRemoteScript(script string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(script))
	inner := fmt.Sprintf("printf '%%s' '%s' | base64 -d | bash", b64)
	return "bash -c " + fmt.Sprintf("%q", inner)
}

// executeSSHCommand executes a command via SSH on the specified node.
//
// All recipes here assume root privileges (systemctl, kubeadm reset, rm under
// /etc/kubernetes, writing CA bundles, etc.). The SSH user provisioned for the
// data plane is typically unprivileged but granted passwordless sudo by the
// node-bootstrap step. Without the explicit sudo wrap below, every privileged
// step in cleanCNICmd / resetNodeCmd / harbor CA install was silently swallowed
// by the trailing `|| true`, leaving stale kubelet certs and /etc/kubernetes
// content behind on rejoin and breaking kubeadm join preflight.
//
// We pipe the command through `base64 -d | bash` to avoid shell-quoting hazards
// (commands may contain single quotes, heredocs, $vars, embedded newlines).
func (r *ClusterBaseReconciler) executeSSHCommand(sshClient *ssh.Client, command string) error {
	session, err := sshClient.NewSession()
	if err != nil {
		klog.ErrorS(err, "failed to new session")
		return err
	}
	var b bytes.Buffer
	session.Stdout = &b
	defer session.Close()

	b64 := base64.StdEncoding.EncodeToString([]byte(command))
	wrapped := fmt.Sprintf(`sudo -n bash -c "printf '%%s' '%s' | base64 -d | bash"`, b64)

	if err = session.Run(wrapped); err != nil {
		klog.ErrorS(err, "failed to execute command", "command", command, "output", b.String())
		return err
	}
	klog.Infof("execute command, result %s", b.String())
	return nil
}

// shouldSyncMachineStatus determines whether the machine status of a node needs to be synchronized.
// Return true if needed, otherwise false.
func shouldSyncMachineStatus(adminNode *v1.Node) bool {
	// An external node has no machine to probe. Its MachineStatus is never written, so the
	// update time below is always zero and every caller would read this as overdue.
	if adminNode.DeclaresExternalLifecycle() {
		return false
	}
	if !adminNode.IsMachineReady() {
		return true
	}
	if adminNode.Status.MachineStatus.UpdateTime == nil ||
		time.Since(adminNode.Status.MachineStatus.UpdateTime.Time) >= machineCheckInterval {
		return true
	}
	return false
}
