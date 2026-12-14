/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commoncluster "github.com/AMD-AIG-AIMA/SAFE/common/pkg/cluster"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

const (
	ClusterRoleBindingLabel = "app.kubernetes.io/role-ref"
	// controlPlaneEndpointsSyncInterval requeues ready clusters to probe apiserver backends
	// and sync admin-plane Endpoints. client-go dial defaults only apply per HTTP connection
	// to the Service VIP; they do not remove dead backends from the Endpoints pool.
	controlPlaneEndpointsSyncInterval = 15 * time.Second
)

// ClusterReconciler reconciles Cluster resources and manages their lifecycle.
type ClusterReconciler struct {
	*ClusterBaseReconciler
	clientManager *commonutils.ObjectManager
	recorder      record.EventRecorder
	// clientCertAttempts holds the time of the last client certificate refresh attempt by cluster name.
	clientCertAttempts sync.Map
	// readKubeConfig reads the provisioned kubeconfig from control planes; nil reads it over SSH.
	readKubeConfig func(ctx context.Context, nodes []*v1.Node) (*rest.Config, error)
	// probeCredentials checks that credentials reach the apiserver of a cluster; nil probes it.
	probeCredentials func(ctx context.Context, cluster *v1.Cluster, certData, keyData, caData string) error
	// connectNotifier returns the store of client certificate notifications, or nil while the
	// database cannot be reached; it is nil when the database is not enabled.
	connectNotifier func() clientCertNotifier
}

// SetupClusterController initializes and registers the ClusterReconciler with the controller manager.
func SetupClusterController(mgr manager.Manager) error {
	baseReconciler, err := newClusterBaseReconciler(mgr)
	if err != nil {
		return err
	}
	r := &ClusterReconciler{
		ClusterBaseReconciler: baseReconciler,
		clientManager:         commonutils.NewObjectManagerSingleton(),
		recorder:              mgr.GetEventRecorderFor("cluster-controller"),
	}
	if commonconfig.IsDBEnable() {
		r.connectNotifier = func() clientCertNotifier {
			if db := dbclient.NewClient(); db != nil {
				return db
			}
			return nil
		}
	}

	if r.clientManager == nil {
		return fmt.Errorf("failed to new clientManager")
	}
	err = ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Cluster{}, builder.WithPredicates(predicate.Or(
			predicate.ResourceVersionChangedPredicate{}, r.relevantChangePredicate()))).
		Watches(&corev1.Pod{}, r.handlePodEvent()).
		Watches(&corev1.Endpoints{}, r.handleEndpointsEvent(), builder.WithPredicates(r.endpointsPredicate())).
		Watches(&corev1.ConfigMap{}, r.handleDNSConfigEvent(),
			builder.WithPredicates(predicate.NewPredicateFuncs(isClusterDNSConfig))).
		Watches(&v1.Node{}, r.handleNodeEvent()).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup Cluster Controller successfully")
	return nil
}

// relevantChangePredicate defines which cluster events should trigger reconciliation.
func (r *ClusterReconciler) relevantChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			cluster, ok := e.Object.(*v1.Cluster)
			if !ok || !cluster.IsReady() {
				return false
			}
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCluster, ok1 := e.ObjectOld.(*v1.Cluster)
			newCluster, ok2 := e.ObjectNew.(*v1.Cluster)
			if !ok1 || !ok2 {
				return false
			}
			if !oldCluster.IsReady() && newCluster.IsReady() {
				return true
			}
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}
}

// handleNodeEvent handles node events that may affect cluster reconciliation.
func (r *ClusterReconciler) handleNodeEvent() handler.EventHandler {
	enqueue := func(node *v1.Node, q v1.RequestWorkQueue) {
		for _, owner := range node.OwnerReferences {
			if owner.APIVersion == v1.SchemeGroupVersion.String() && owner.Kind == v1.ClusterKind {
				q.Add(ctrlruntime.Request{
					NamespacedName: types.NamespacedName{
						Name: owner.Name,
					},
				})
			}
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, event event.CreateEvent, q v1.RequestWorkQueue) {
			if node, ok := event.Object.(*v1.Node); ok {
				enqueue(node, q)
			}
		},
		UpdateFunc: func(ctx context.Context, event event.UpdateEvent, q v1.RequestWorkQueue) {
			if node, ok := event.ObjectNew.(*v1.Node); ok {
				enqueue(node, q)
			}
		},
		DeleteFunc: func(ctx context.Context, event event.DeleteEvent, q v1.RequestWorkQueue) {
			if node, ok := event.Object.(*v1.Node); ok {
				enqueue(node, q)
			}
		},
		GenericFunc: nil,
	}
}

// endpointsPredicate filters Endpoints to only cluster source EPs (not forward EPs),
// and for Update only triggers when Subsets (addresses/ports) actually changed.
func (r *ClusterReconciler) endpointsPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return r.isClusterSourceEndpoints(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !r.isClusterSourceEndpoints(e.ObjectNew) {
				return false
			}
			oldEp, ok1 := e.ObjectOld.(*corev1.Endpoints)
			newEp, ok2 := e.ObjectNew.(*corev1.Endpoints)
			if !ok1 || !ok2 {
				return true
			}
			return endpointsSubsetsChanged(oldEp.Subsets, newEp.Subsets)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return r.isClusterSourceEndpoints(e.Object)
		},
		GenericFunc: nil,
	}
}

func (r *ClusterReconciler) isClusterSourceEndpoints(obj client.Object) bool {
	ep, ok := obj.(*corev1.Endpoints)
	if !ok {
		return false
	}
	if ep.Namespace != common.PrimusSafeNamespace {
		return false
	}
	// Forward EP name is clusterName+"-forward"; only react to source cluster EP changes
	if strings.HasSuffix(ep.Name, "-forward") {
		return false
	}
	return true
}

// endpointsSubsetsChanged returns true if the Endpoints Subsets (addresses/ports) changed.
func endpointsSubsetsChanged(old, new []corev1.EndpointSubset) bool {
	if len(old) != len(new) {
		return true
	}
	for i := range old {
		if !endpointSubsetEqual(old[i], new[i]) {
			return true
		}
	}
	return false
}

func endpointSubsetEqual(a, b corev1.EndpointSubset) bool {
	if len(a.Addresses) != len(b.Addresses) || len(a.Ports) != len(b.Ports) {
		return false
	}
	addrMap := make(map[string]bool)
	for _, addr := range a.Addresses {
		addrMap[addr.IP] = true
	}
	for _, addr := range b.Addresses {
		if !addrMap[addr.IP] {
			return false
		}
	}
	portMap := make(map[int32]bool)
	for _, p := range a.Ports {
		portMap[p.Port] = true
	}
	for _, p := range b.Ports {
		if !portMap[p.Port] {
			return false
		}
	}
	return true
}

// handleEndpointsEvent enqueues the Cluster when its source Endpoints changes.
// Cluster EP name equals cluster.Name, so we enqueue cluster with that name.
func (r *ClusterReconciler) handleEndpointsEvent() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		if !r.isClusterSourceEndpoints(obj) {
			return nil
		}
		ep := obj.(*corev1.Endpoints)
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: ep.Name},
		}}
	})
}

// handlePodEvent handles pod events that may affect cluster reconciliation.
func (r *ClusterReconciler) handlePodEvent() handler.EventHandler {
	enqueue := func(pod *corev1.Pod, q v1.RequestWorkQueue) {
		for _, owner := range pod.OwnerReferences {
			if owner.APIVersion == v1.SchemeGroupVersion.String() && owner.Kind == v1.ClusterKind {
				q.Add(ctrlruntime.Request{
					NamespacedName: types.NamespacedName{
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

// Reconcile processes Cluster resources to ensure they are in the desired state.
func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	startTime := time.Now().UTC()
	defer func() {
		klog.V(4).Infof("Finished reconcile %s cost (%v)", req.Name, time.Since(startTime))
	}()
	cluster := new(v1.Cluster)
	err := r.Get(ctx, req.NamespacedName, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			rmmetrics.DeleteClusterSeries(req.Name)
		}
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	reportClusterClientCert(cluster)
	if !cluster.GetDeletionTimestamp().IsZero() && v1.IsAdoptedCluster(cluster) {
		return r.releaseAdoptedCluster(ctx, cluster)
	}
	if !cluster.GetDeletionTimestamp().IsZero() && !cluster.IsInDeletion() {
		if err = r.cleanupClusterResources(ctx, cluster); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	if cluster.Status.ControlPlaneStatus.Phase == v1.DeletedPhase {
		return ctrlruntime.Result{}, r.delete(ctx, cluster)
	}
	if err = r.guaranteeClusterControlPlane(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee cluster control plane", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("cluster_control_plane").Inc()
		return ctrlruntime.Result{}, err
	}
	if err = r.syncControlPlaneServiceEndpoints(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to sync control plane endpoints", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("control_plane_endpoints").Inc()
		return ctrlruntime.Result{}, err
	}
	err = r.guaranteeClientFactory(ctx, cluster)
	if msgErr := r.setClusterMessage(ctx, cluster, dataPlaneUnreachableMessage, err); msgErr != nil {
		klog.ErrorS(msgErr, "failed to update cluster message", "cluster", cluster.Name)
	}
	if err != nil {
		klog.ErrorS(err, "failed to guarantee client factory", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("client_factory").Inc()
		return ctrlruntime.Result{}, err
	}
	if result, err := r.guaranteeDefaultAddon(ctx, cluster); err != nil || result.RequeueAfter > 0 {
		if err != nil {
			klog.ErrorS(err, "failed to guarantee default addon", "cluster", cluster.Name)
			rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("default_addon").Inc()
		}
		return result, err
	}
	if result, err := r.guaranteePriorityClass(ctx, cluster); err != nil || result.RequeueAfter > 0 {
		if err != nil {
			klog.ErrorS(err, "failed to guarantee priority class", "cluster", cluster.Name)
			rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("priority_class").Inc()
		}
		return result, err
	}
	if err = r.guaranteeAllImageSecrets(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee image secrets", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("image_secrets").Inc()
		return ctrlruntime.Result{}, err
	}
	if err = r.guaranteeClusterDNSConfig(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee cluster dns config", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("cluster_dns_config").Inc()
		return ctrlruntime.Result{}, err
	}
	// Sync CICD ClusterRole from admin plane to data plane (if present)
	if err = r.guaranteeCICDClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee cicd cluster role", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("cicd_cluster_role").Inc()
		return ctrlruntime.Result{}, err
	}
	// Ensure ClusterRoleBinding exists and is labeled to reference this role
	if err = r.guaranteeCICDClusterRoleBinding(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee cicd cluster role binding", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("cicd_cluster_role_binding").Inc()
		return ctrlruntime.Result{}, err
	}
	if err = r.guaranteeGithubRunnerClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee github runner cluster role", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("github_runner_cluster_role").Inc()
		return ctrlruntime.Result{}, err
	}
	// Sync Monarch ClusterRole from admin plane to data plane (if present)
	if err = r.guaranteeMonarchClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee monarch cluster role", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("monarch_cluster_role").Inc()
		return ctrlruntime.Result{}, err
	}
	if err = r.guaranteeForwardIngress(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to guarantee ingress", "cluster", cluster.Name)
		rmmetrics.ClusterReconcileErrorsTotal.WithLabelValues("forward_ingress").Inc()
		return ctrlruntime.Result{}, err
	}
	if shouldPeriodicSyncControlPlaneEndpoints(cluster) {
		return ctrlruntime.Result{RequeueAfter: controlPlaneEndpointsSyncInterval}, nil
	}
	return ctrlruntime.Result{}, nil
}

// shouldPeriodicSyncControlPlaneEndpoints reports whether reconcile should requeue to
// re-probe control-plane apiservers and sync Service Endpoints.
func shouldPeriodicSyncControlPlaneEndpoints(cluster *v1.Cluster) bool {
	return cluster != nil && cluster.GetDeletionTimestamp().IsZero() && cluster.IsReady() &&
		len(cluster.Spec.ControlPlane.Nodes) > 0
}

// cleanupClusterResources removes all associated resources for a cluster including priority classes,
// image secrets, and CICD cluster roles. This function is used during cluster deletion to ensure
// all related resources are properly cleaned up before the cluster is removed.
func (r *ClusterReconciler) cleanupClusterResources(ctx context.Context, cluster *v1.Cluster) error {
	if err := r.deletePriorityClass(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to delete priority class")
		return err
	}
	if err := r.deleteAllImageSecrets(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to delete image secret")
		return err
	}
	if err := r.deleteCICDClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to delete CICD ClusterRole")
		return err
	}
	if err := r.deleteGithubRunnerClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to delete github runner ClusterRole")
		return err
	}
	if err := r.deleteMonarchClusterRole(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to delete CICD ClusterRole")
		return err
	}
	return nil
}

// delete handles cluster deletion by cleaning up associated resources.
// This function:
// 1. Resets all nodes associated with the cluster
// 2. Removes the cluster's client factory
// 3. Removes the cluster finalizer
// Returns an error if any operation fails.
func (r *ClusterReconciler) delete(ctx context.Context, cluster *v1.Cluster) error {
	if err := r.resetNodesOfCluster(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to reset nodes of cluster")
		return err
	}
	if err := r.clientManager.Delete(cluster.Name); err != nil {
		klog.ErrorS(err, "failed to delete cluster clients", "cluster", cluster.Name)
		// During deletion, if the client is not found, the error will be ignored.
	}
	rmmetrics.DeleteClusterSeries(cluster.Name)
	if err := utils.RemoveFinalizer(ctx, r.Client, cluster, v1.ClusterFinalizer); err != nil {
		klog.ErrorS(err, "failed to remove finalizer")
		return err
	}
	return nil
}

// resetNodesOfCluster resets all nodes associated with a cluster after deletion.
func (r *ClusterReconciler) resetNodesOfCluster(ctx context.Context, cluster *v1.Cluster) error {
	req, _ := labels.NewRequirement(v1.ClusterIdLabel, selection.Equals, []string{cluster.Name})
	labelSelector := labels.NewSelector().Add(*req)
	nodeList := &v1.NodeList{}
	if err := r.List(ctx, nodeList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		klog.ErrorS(err, "failed to list nodes")
		return err
	}
	for _, n := range nodeList.Items {
		deleteConcernedMeta(&n)
		n.Spec.Cluster = nil
		n.Spec.Workspace = nil
		n.Spec.Taints = commonfaults.GetCustomerTaints(n.Spec.Taints)
		if err := r.Update(ctx, &n); err != nil {
			klog.ErrorS(err, "failed to update node")
			return err
		}

		n.Status = v1.NodeStatus{}
		if err := r.Status().Update(ctx, &n); err != nil {
			klog.ErrorS(err, "failed to update node status")
			return err
		}
		klog.Infof("reset the node(%s) after the cluster(%s) is deleted.", n.Name, cluster.Name)
	}
	return nil
}

// syncControlPlaneServiceEndpoints probes apiserver backends and syncs admin-plane Service/Endpoints once per reconcile.
func (r *ClusterReconciler) syncControlPlaneServiceEndpoints(ctx context.Context, cluster *v1.Cluster) error {
	if !shouldPeriodicSyncControlPlaneEndpoints(cluster) {
		return nil
	}
	return r.guaranteeService(ctx, cluster)
}

// guaranteeClientFactory ensures a Kubernetes client factory is available for the cluster.
func (r *ClusterReconciler) guaranteeClientFactory(ctx context.Context, cluster *v1.Cluster) error {
	if !cluster.IsReady() {
		return nil
	}
	if obj, ok := r.clientManager.Get(cluster.Name); ok {
		if factory, ok := obj.(*commonclient.ClientFactory); ok &&
			!commoncluster.ClientFactoryNeedsRefresh(ctx, r.Client, cluster, factory) {
			return nil
		}
	}
	endpoint, err := commoncluster.GetEndpoint(ctx, r.Client, cluster)
	if err != nil {
		if obj, ok := r.clientManager.Get(cluster.Name); ok {
			if factory, ok := obj.(*commonclient.ClientFactory); ok && factory.IsValid() {
				return nil
			}
		}
		return err
	}
	k8sClients, err := commoncluster.NewClientFactoryForCluster(ctx, r.Client, cluster, commonclient.EnableInformer)
	if err != nil {
		return err
	}
	recreated := r.clientManager.Has(cluster.Name)
	r.clientManager.AddOrReplace(cluster.Name, k8sClients)
	klog.Infof("add cluster %s informer, endpoint: %s, selected: %s",
		cluster.Name, endpoint, k8sClients.Endpoint())
	if recreated {
		if restartErr := tryRestartNodeInformer(ctx, cluster); restartErr != nil {
			klog.ErrorS(restartErr, "failed to restart node informer after client rebuild", "cluster", cluster.Name)
		}
	}
	return nil
}

const (
	// dataPlaneUnreachableMessage prefixes the status message written when no data plane client can be built.
	dataPlaneUnreachableMessage = "data plane apiserver is unreachable: "
	// adoptFailedMessage prefixes the status message written when adopting cluster contents fails.
	adoptFailedMessage = "adoption failed: "
	// maxClusterMessageLength bounds the status message size.
	maxClusterMessageLength = 1024
)

// setClusterMessage records prefix plus cause in the cluster status message. A nil cause clears
// the message only when it carries the same prefix, so messages owned by other steps are kept.
func (r *ClusterReconciler) setClusterMessage(ctx context.Context, cluster *v1.Cluster, prefix string, cause error) error {
	current := cluster.Status.ControlPlaneStatus.Message
	message := ""
	if cause != nil {
		message = prefix + cause.Error()
		if len(message) > maxClusterMessageLength {
			message = message[:maxClusterMessageLength]
		}
	} else if !strings.HasPrefix(current, prefix) {
		return nil
	}
	if message == current {
		return nil
	}
	patch := client.MergeFrom(cluster.DeepCopy())
	cluster.Status.ControlPlaneStatus.Message = message
	return r.Status().Patch(ctx, cluster, patch)
}

// markClusterClientFactoryStale invalidates the cached data-plane client after backend pool changes.
func (r *ClusterReconciler) markClusterClientFactoryStale(clusterName, reason string) {
	clearNodeInformerForCluster(clusterName)
	if r.clientManager == nil {
		return
	}
	obj, ok := r.clientManager.Get(clusterName)
	if !ok {
		return
	}
	factory, ok := obj.(*commonclient.ClientFactory)
	if !ok || !factory.IsValid() {
		return
	}
	factory.SetValid(false, reason)
}

// guaranteePriorityClass ensures priority classes are created in the cluster.
func (r *ClusterReconciler) guaranteePriorityClass(ctx context.Context, cluster *v1.Cluster) (ctrlruntime.Result, error) {
	if !cluster.IsReady() {
		return ctrlruntime.Result{}, nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}
	clientSet := k8sClients.ClientSet()
	allPriorityClass := genAllPriorityClass(cluster.Name)
	// External Never PriorityClasses are created only when external execution is enabled.
	if commonconfig.IsExternalExecutionEnable() {
		allPriorityClass = append(allPriorityClass, genExternalPriorityClass()...)
	}
	for _, pc := range allPriorityClass {
		existing, getErr := clientSet.SchedulingV1().PriorityClasses().Get(ctx, pc.name, metav1.GetOptions{})
		if getErr == nil {
			// An adopted cluster keeps its existing PriorityClass.
			if v1.IsAdoptedCluster(cluster) {
				continue
			}
			if err = ensurePriorityClassMatches(ctx, clientSet, existing, pc); err != nil {
				return ctrlruntime.Result{}, err
			}
			continue
		} else if !apierrors.IsNotFound(getErr) {
			return ctrlruntime.Result{}, getErr
		}

		priorityClass := &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: pc.name,
				Labels: map[string]string{
					v1.PriorityClassManagedLabel: v1.TrueStr,
				},
			},
			Value:            pc.value,
			Description:      pc.description,
			PreemptionPolicy: pc.preemptionPolicy,
		}
		if _, err = clientSet.SchedulingV1().PriorityClasses().Create(
			ctx, priorityClass, metav1.CreateOptions{}); err != nil {
			return ctrlruntime.Result{}, err
		}
		klog.Infof("create PriorityClass, name: %s, value: %d", pc.name, pc.value)
	}
	return ctrlruntime.Result{}, nil
}

// ensurePriorityClassMatches updates mutable fields on a SaFE-managed PriorityClass.
// PriorityClass.value and preemptionPolicy are immutable after create; drift is logged
// only. Provider-owned external classes (no managed label) are never updated.
func ensurePriorityClassMatches(ctx context.Context, clientSet kubernetes.Interface,
	existing *schedulingv1.PriorityClass, desired PriorityClass) error {
	if existing == nil {
		return nil
	}
	managed := existing.Labels[v1.PriorityClassManagedLabel] == v1.TrueStr
	external := isExternalPriorityClassName(desired.name)
	// Native per-cluster classes and provider-owned external classes are left alone.
	if !managed {
		if external && desired.preemptionPolicy != nil {
			if existing.PreemptionPolicy == nil || *existing.PreemptionPolicy != *desired.preemptionPolicy {
				klog.Infof("PriorityClass %s preemptionPolicy differs from desired; leaving unchanged (immutable)",
					desired.name)
			}
		}
		return nil
	}
	if desired.preemptionPolicy != nil {
		if existing.PreemptionPolicy == nil || *existing.PreemptionPolicy != *desired.preemptionPolicy {
			klog.Infof("PriorityClass %s preemptionPolicy differs from desired; leaving unchanged (immutable)",
				desired.name)
		}
	}
	// PriorityClass.value is immutable; never attempt to change it.
	if existing.Value != desired.value {
		klog.Infof("PriorityClass %s value %d differs from desired %d; leaving value unchanged",
			desired.name, existing.Value, desired.value)
	}
	if existing.Description == desired.description {
		return nil
	}
	updated := existing.DeepCopy()
	updated.Description = desired.description
	if _, err := clientSet.SchedulingV1().PriorityClasses().Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return err
	}
	klog.Infof("update PriorityClass, name: %s (description)", desired.name)
	return nil
}

func isExternalPriorityClassName(name string) bool {
	return name == v1.ExternalPriorityClassHigh ||
		name == v1.ExternalPriorityClassMed ||
		name == v1.ExternalPriorityClassLow
}

// deletePriorityClass deletes SaFE-managed priority classes from the cluster.
// Objects without PriorityClassManagedLabel are skipped so shared names created
// outside SaFE are not removed when a Cluster CR is deleted.
func (r *ClusterReconciler) deletePriorityClass(ctx context.Context, cluster *v1.Cluster) error {
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		// During deletion, if the client is not found, the error will be ignored.
		return nil
	}
	clientSet := k8sClients.ClientSet()
	allPriorityClass := genAllPriorityClass(cluster.Name)
	if commonconfig.IsExternalExecutionEnable() {
		allPriorityClass = append(allPriorityClass, genExternalPriorityClass()...)
	}
	for _, pc := range allPriorityClass {
		got, getErr := clientSet.SchedulingV1().PriorityClasses().Get(ctx, pc.name, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			continue
		}
		if getErr != nil {
			return getErr
		}
		if got.Labels[v1.PriorityClassManagedLabel] != v1.TrueStr {
			klog.Infof("skip delete PriorityClass %s: missing %s", pc.name, v1.PriorityClassManagedLabel)
			continue
		}
		if err = clientSet.SchedulingV1().PriorityClasses().Delete(ctx, pc.name, metav1.DeleteOptions{}); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		klog.Infof("delete PriorityClass, name: %s", pc.name)
	}
	return nil
}

// PriorityClass represents a Kubernetes priority class configuration
type PriorityClass struct {
	name             string
	value            int32
	description      string
	preemptionPolicy *corev1.PreemptionPolicy
}

// genAllPriorityClass generates native per-cluster priority classes.
func genAllPriorityClass(clusterId string) []PriorityClass {
	return []PriorityClass{
		{
			name:        commonutils.GenerateClusterPriorityClass(clusterId, common.HighPriority),
			value:       10000,
			description: "This priority class should be used for primus-safe job only.",
		},
		{
			name:        commonutils.GenerateClusterPriorityClass(clusterId, common.MedPriority),
			value:       0,
			description: "This priority class should be used for primus-safe job only.",
		},
		{
			name:        commonutils.GenerateClusterPriorityClass(clusterId, common.LowPriority),
			value:       -10000,
			description: "This priority class should be used for primus-safe job only.",
		},
	}
}

// genExternalPriorityClass generates Never PriorityClasses for external/VK workloads.
func genExternalPriorityClass() []PriorityClass {
	never := corev1.PreemptNever
	desc := "External execution PriorityClass with preemptionPolicy Never."
	return []PriorityClass{
		{name: v1.ExternalPriorityClassHigh, value: 10000, description: desc, preemptionPolicy: &never},
		{name: v1.ExternalPriorityClassMed, value: 0, description: desc, preemptionPolicy: &never},
		{name: v1.ExternalPriorityClassLow, value: -10000, description: desc, preemptionPolicy: &never},
	}
}

// guaranteeAllImageSecrets ensures image pull secrets are synchronized to the cluster.
func (r *ClusterReconciler) guaranteeAllImageSecrets(ctx context.Context, cluster *v1.Cluster) error {
	if commonconfig.GetImageSecret() == "" || !cluster.IsReady() {
		return nil
	}
	targetNamespace := corev1.NamespaceDefault
	targetName := commonutils.GenerateClusterSecret(cluster.Name, commonconfig.GetImageSecret())
	if err := r.guaranteeImageSecret(ctx, cluster, targetName, targetNamespace); err != nil {
		return err
	}

	targetNamespace = common.PrimusSafeNamespace
	targetName = commonconfig.GetImageSecret()
	if err := r.guaranteeImageSecret(ctx, cluster, targetName, targetNamespace); err != nil {
		return err
	}
	return nil
}

// guaranteeImageSecret ensures a specific image secret is synchronized to the cluster.
func (r *ClusterReconciler) guaranteeImageSecret(ctx context.Context, cluster *v1.Cluster, targetName, targetNamespace string) error {
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		return err
	}
	clientSet := k8sClients.ClientSet()
	adminPlaneSecret, err := r.getAdminImageSecret(ctx)
	if err != nil {
		return err
	}

	dataPlaneSecret, err := clientSet.CoreV1().Secrets(targetNamespace).Get(ctx, targetName, metav1.GetOptions{})
	if err == nil {
		// An adopted cluster keeps its existing secret.
		if dataPlaneSecret.UID == adminPlaneSecret.UID || v1.IsAdoptedCluster(cluster) {
			return nil
		}
		dataPlaneSecret.Type = adminPlaneSecret.Type
		dataPlaneSecret.Data = adminPlaneSecret.Data
		_, err = clientSet.CoreV1().Secrets(targetNamespace).Update(ctx, dataPlaneSecret, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		klog.Infof("update the %s/%s secret", targetNamespace, targetName)
	} else {
		if err = r.guaranteeNamespace(ctx, clientSet, targetNamespace); err != nil {
			return err
		}
		targetSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      targetName,
				Namespace: targetNamespace,
			},
			Type: adminPlaneSecret.Type,
			Data: adminPlaneSecret.Data,
		}
		_, err = clientSet.CoreV1().Secrets(targetNamespace).Create(ctx, targetSecret, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		klog.Infof("copy the cluster secret to %s/%s", targetNamespace, targetName)
	}
	return nil
}

// deleteAllImageSecrets deletes image pull secrets from the cluster during cleanup.
func (r *ClusterReconciler) deleteAllImageSecrets(ctx context.Context, cluster *v1.Cluster) error {
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		// During deletion, if the client is not found, the error will be ignored.
		return nil
	}
	targetName := commonutils.GenerateClusterSecret(cluster.Name, commonconfig.GetImageSecret())
	err = k8sClients.ClientSet().CoreV1().Secrets(corev1.NamespaceDefault).Delete(ctx, targetName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	adminPlaneSecret, _ := r.getAdminImageSecret(ctx)
	targetName = commonconfig.GetImageSecret()
	dataPlaneSecret, err := k8sClients.ClientSet().CoreV1().Secrets(
		common.PrimusSafeNamespace).Get(ctx, targetName, metav1.GetOptions{})
	if err == nil && (adminPlaneSecret == nil || adminPlaneSecret.UID != dataPlaneSecret.UID) {
		err = k8sClients.ClientSet().CoreV1().Secrets(common.PrimusSafeNamespace).Delete(ctx, targetName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	return nil
}

// getAdminImageSecret retrieves the image pull secret from the admin plane.
func (r *ClusterReconciler) getAdminImageSecret(ctx context.Context) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: commonconfig.GetImageSecret(),
		Namespace: common.PrimusSafeNamespace}, secret)
	if err != nil {
		return nil, err
	}
	return secret, nil
}

// guaranteeCICDClusterRole ensures a specific cicd ClusterRole from admin plane is synchronized to the data plane cluster.
func (r *ClusterReconciler) guaranteeCICDClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsCICDEnable() {
		return nil
	}
	targetName := commonconfig.GetCICDRoleName()
	return r.guaranteeDataPlaneClusterRole(ctx, cluster, targetName)
}

// deleteCICDClusterRole deletes the CICD ClusterRole from the data-plane cluster.
func (r *ClusterReconciler) deleteCICDClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsCICDEnable() {
		return nil
	}
	targetName := commonconfig.GetCICDRoleName()
	return r.deleteDataPlaneClusterRole(ctx, cluster, targetName)
}

// guaranteeCICDClusterRoleBinding creates a ClusterRoleBinding for the given role, binds service account of cicd controller namespace.
func (r *ClusterReconciler) guaranteeCICDClusterRoleBinding(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsCICDEnable() {
		return nil
	}
	roleName := commonconfig.GetCICDRoleName()
	if roleName == "" {
		klog.Error("failed to get cicd role name")
		return nil
	}

	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		return err
	}
	clientSet := k8sClients.ClientSet()
	// If exists, nothing to do
	if _, err = clientSet.RbacV1().ClusterRoleBindings().Get(ctx, roleName, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: roleName,
			Labels: map[string]string{
				ClusterRoleBindingLabel: roleName,
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     common.ClusterRoleKind,
			Name:     roleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      common.ServiceAccountKind,
			Name:      commonconfig.GetCICDControllerName(),
			Namespace: common.CICDArcNamespace,
		}},
	}
	if _, err = clientSet.RbacV1().ClusterRoleBindings().Create(ctx, crb, metav1.CreateOptions{}); err != nil {
		return err
	}
	klog.Infof("create ClusterRoleBinding %s for role %s on cluster %s", roleName, roleName, cluster.Name)
	return nil
}

// guaranteeForwardIngress create an Ingress to connect the admin plane and the data plane.
func (r *ClusterReconciler) guaranteeForwardIngress(ctx context.Context, cluster *v1.Cluster) error {
	if commonconfig.GetIngress() != common.HigressClassname {
		return nil
	}

	if err := r.guaranteeForwardService(ctx, cluster); err != nil {
		return err
	}

	name := generateForwardName(cluster.Name)
	_, err := r.clientSet.NetworkingV1().Ingresses(common.PrimusSafeNamespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	pathType := networkingv1.PathTypePrefix
	desiredIng := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
			Annotations: map[string]string{
				"higress.io/rewrite-target": "/$1",
				"higress.io/route-priority": "10",
			},
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: pointer.String(common.HigressClassname),
			Rules: []networkingv1.IngressRule{{
				Host: commonconfig.GetSystemHost(),
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     fmt.Sprintf("/%s/(.*)", cluster.Name),
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: name, Port: networkingv1.ServiceBackendPort{Number: 80},
								},
							},
						}},
					},
				},
			}},
		},
	}
	if err = controllerutil.SetControllerReference(cluster, desiredIng, r.Client.Scheme()); err != nil {
		return err
	}
	if _, err = r.clientSet.NetworkingV1().Ingresses(common.PrimusSafeNamespace).Create(ctx, desiredIng, metav1.CreateOptions{}); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	return nil
}

// guaranteeForwardService creates a Service for forwarding traffic to the data plane cluster.
// It first checks if the service already exists, and if not, creates a new one
// with manual endpoints (no selector) for HTTP traffic on port 80.
func (r *ClusterReconciler) guaranteeForwardService(ctx context.Context, cluster *v1.Cluster) error {
	if err := r.guaranteeForwardEndpoints(ctx, cluster); err != nil {
		return err
	}

	name := generateForwardName(cluster.Name)
	_, err := r.clientSet.CoreV1().Services(common.PrimusSafeNamespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
		},
		Spec: corev1.ServiceSpec{
			// No selector - we will back this with manual Endpoints
			Ports: []corev1.ServicePort{{
				Name:     "http",
				Port:     80,
				Protocol: corev1.ProtocolTCP,
			}},
			Type: corev1.ServiceTypeClusterIP,
		},
	}
	if err = controllerutil.SetControllerReference(cluster, svc, r.Client.Scheme()); err != nil {
		return err
	}
	if _, err = r.clientSet.CoreV1().Services(common.PrimusSafeNamespace).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	return nil
}

// guaranteeForwardEndpoints creates Endpoints for forwarding traffic to the data plane cluster.
// It gets the cluster's endpoint addresses and creates Endpoints resource with
// those addresses pointing to the Higress gateway NodePort.
func (r *ClusterReconciler) guaranteeForwardEndpoints(ctx context.Context, cluster *v1.Cluster) error {
	addresses, err := r.getClusterEndpoint(ctx, cluster)
	if err != nil {
		return err
	}

	name := generateForwardName(cluster.Name)
	existing, err := r.clientSet.CoreV1().Endpoints(common.PrimusSafeNamespace).Get(ctx, name, metav1.GetOptions{})

	desiredPorts := []corev1.EndpointPort{{
		Name:     "http",
		Port:     80,
		Protocol: corev1.ProtocolTCP,
	}}
	if err == nil {
		isChanged := false
		if len(existing.Subsets) != 1 {
			existing.Subsets = []corev1.EndpointSubset{{Addresses: addresses, Ports: desiredPorts}}
			isChanged = true
		} else {
			cur := existing.Subsets[0]
			if len(cur.Ports) != 1 || cur.Ports[0].Port != desiredPorts[0].Port {
				existing.Subsets[0].Ports = desiredPorts
				isChanged = true
			}
			desiredSubset := corev1.EndpointSubset{Addresses: addresses, Ports: desiredPorts}
			if !endpointSubsetEqual(cur, desiredSubset) {
				existing.Subsets[0].Addresses = addresses
				isChanged = true
			}
			klog.Infof("current forward addresses: %v, cluster addresses: %v, changed: %t",
				cur.Addresses, addresses, isChanged)
		}
		if isChanged {
			if _, e := r.clientSet.CoreV1().Endpoints(common.PrimusSafeNamespace).Update(ctx, existing, metav1.UpdateOptions{}); e != nil {
				return e
			}
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	// Create path
	desiredEp := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
		},
		Subsets: []corev1.EndpointSubset{{
			Addresses: addresses,
			Ports:     desiredPorts,
		}},
	}
	if err = controllerutil.SetControllerReference(cluster, desiredEp, r.Client.Scheme()); err != nil {
		return err
	}
	if _, err = r.clientSet.CoreV1().Endpoints(common.PrimusSafeNamespace).Create(ctx, desiredEp, metav1.CreateOptions{}); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	return nil
}

// getClusterEndpoint retrieves the endpoint addresses for a cluster by its name.
// It fetches the Endpoints resource and extracts all available addresses from its subsets
func (r *ClusterReconciler) getClusterEndpoint(ctx context.Context, cluster *v1.Cluster) ([]corev1.EndpointAddress, error) {
	name := cluster.Name
	srcEp, err := r.clientSet.CoreV1().Endpoints(common.PrimusSafeNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var addresses []corev1.EndpointAddress
	for _, ss := range srcEp.Subsets {
		if len(ss.Addresses) > 0 {
			addresses = append(addresses, ss.Addresses...)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no endpoint addresses found for cluster %s", name)
	}
	return addresses, nil
}

// guaranteeGithubRunnerClusterRole copies the hosted-runner ClusterRole to the data plane.
func (r *ClusterReconciler) guaranteeGithubRunnerClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsCICDEnable() {
		return nil
	}
	return r.guaranteeDataPlaneClusterRole(ctx, cluster, common.GithubRunnerServiceAccount)
}

// deleteGithubRunnerClusterRole removes the hosted-runner ClusterRole from the data plane.
func (r *ClusterReconciler) deleteGithubRunnerClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsCICDEnable() {
		return nil
	}
	return r.deleteDataPlaneClusterRole(ctx, cluster, common.GithubRunnerServiceAccount)
}

// guaranteeMonarchClusterRole ensures a specific monarch ClusterRole from admin plane is synchronized to the data plane cluster.
func (r *ClusterReconciler) guaranteeMonarchClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsMonarchEnable() {
		return nil
	}
	targetName := commonconfig.GetMonarchClientRole()
	return r.guaranteeDataPlaneClusterRole(ctx, cluster, targetName)
}

// deleteCICDClusterRole deletes the monarch ClusterRole from the data-plane cluster.
func (r *ClusterReconciler) deleteMonarchClusterRole(ctx context.Context, cluster *v1.Cluster) error {
	if !commonconfig.IsMonarchEnable() {
		return nil
	}
	targetName := commonconfig.GetMonarchClientRole()
	return r.deleteDataPlaneClusterRole(ctx, cluster, targetName)
}

// getAdminClusterRole Fetch ClusterRole from admin plane
func (r *ClusterReconciler) getAdminClusterRole(ctx context.Context, name string) (*rbacv1.ClusterRole, error) {
	adminClusterRole := &rbacv1.ClusterRole{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, adminClusterRole); err != nil {
		// If the admin-plane role does not exist, nothing to sync.
		return nil, client.IgnoreNotFound(err)
	}
	return adminClusterRole, nil
}

// guaranteeMonarchClusterRole ensures a specific monarch ClusterRole from admin plane is synchronized to the data plane cluster.
func (r *ClusterReconciler) guaranteeDataPlaneClusterRole(ctx context.Context,
	cluster *v1.Cluster, adminClusterRoleName string) error {
	if adminClusterRoleName == "" {
		klog.Error("failed to get client role name")
		return nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		return err
	}
	clientSet := k8sClients.ClientSet()

	adminClusterRole, err := r.getAdminClusterRole(ctx, adminClusterRoleName)
	if err != nil || adminClusterRole == nil {
		return err
	}

	// Try to get the role in the target/data-plane cluster
	dataPlaneCR, err := clientSet.RbacV1().ClusterRoles().Get(ctx, adminClusterRoleName, metav1.GetOptions{})
	if err == nil {
		// An adopted cluster keeps its existing ClusterRole.
		if dataPlaneCR.UID == adminClusterRole.UID || v1.IsAdoptedCluster(cluster) {
			return nil
		}
		// Update existing role to match admin-plane definition
		dataPlaneCR.Rules = adminClusterRole.Rules
		dataPlaneCR.AggregationRule = adminClusterRole.AggregationRule
		// Keep metadata aligned (excluding cluster-specific fields like ResourceVersion/UID)
		if dataPlaneCR.Labels == nil && len(adminClusterRole.Labels) > 0 {
			dataPlaneCR.Labels = make(map[string]string)
		}
		for k := range dataPlaneCR.Labels {
			delete(dataPlaneCR.Labels, k)
		}
		for k, v := range adminClusterRole.Labels {
			dataPlaneCR.Labels[k] = v
		}
		if dataPlaneCR.Annotations == nil && len(adminClusterRole.Annotations) > 0 {
			dataPlaneCR.Annotations = make(map[string]string)
		}
		for k := range dataPlaneCR.Annotations {
			delete(dataPlaneCR.Annotations, k)
		}
		for k, v := range adminClusterRole.Annotations {
			dataPlaneCR.Annotations[k] = v
		}

		if _, err = clientSet.RbacV1().ClusterRoles().Update(ctx, dataPlaneCR, metav1.UpdateOptions{}); err != nil {
			return err
		}
		klog.Infof("update ClusterRole %s on cluster %s", adminClusterRoleName, cluster.Name)
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	// Create new role in data-plane cluster based on admin-plane definition
	newCR := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name:        adminClusterRoleName,
			Labels:      adminClusterRole.Labels,
			Annotations: adminClusterRole.Annotations,
		},
		Rules:           adminClusterRole.Rules,
		AggregationRule: adminClusterRole.AggregationRule,
	}
	if _, err = clientSet.RbacV1().ClusterRoles().Create(ctx, newCR, metav1.CreateOptions{}); err != nil {
		return err
	}
	klog.Infof("copy ClusterRole %s to cluster %s", adminClusterRoleName, cluster.Name)
	return nil
}

func (r *ClusterReconciler) deleteDataPlaneClusterRole(ctx context.Context, cluster *v1.Cluster, targetName string) error {
	if targetName == "" {
		return nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil {
		// During deletion, if the client is not found, the error will be ignored.
		return nil
	}

	// First delete ClusterRoleBindings that reference this role by label
	labelSelector := fmt.Sprintf("%s=%s", ClusterRoleBindingLabel, targetName)
	crbList, err := k8sClients.ClientSet().RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	for _, crb := range crbList.Items {
		if err = k8sClients.ClientSet().RbacV1().ClusterRoleBindings().Delete(ctx, crb.Name, metav1.DeleteOptions{}); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		} else {
			klog.Infof("delete ClusterRoleBinding %s (role-ref=%s) from cluster %s", crb.Name, targetName, cluster.Name)
		}
	}
	if err = k8sClients.ClientSet().RbacV1().ClusterRoles().Delete(ctx, targetName, metav1.DeleteOptions{}); err != nil {
		return client.IgnoreNotFound(err)
	}
	klog.Infof("delete ClusterRole %s from cluster %s", targetName, cluster.Name)
	return nil
}

// generateForwardName generates the name for forward resources by appending "-forward" to the cluster name.
func generateForwardName(clusterName string) string {
	return clusterName + "-forward"
}
