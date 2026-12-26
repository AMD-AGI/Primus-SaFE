/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/maps"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	UnifiedJobInput  = "unified-job-input"
	UnifiedJobOutput = "unified-job-output"
	LightHousePort   = 29510
)

// DispatcherReconciler reconciles Workload objects and handles their dispatching to target clusters.
type DispatcherReconciler struct {
	client.Client
	clusterClientSets *commonutils.ObjectManager
	// apiReader reads workloads from the API server. Quota decisions must see a scale
	// that another webhook replica has already stored.
	apiReader client.Reader
	// portMu serializes host-port allocation. With MaxConcurrentReconciles > 1,
	// two workloads could otherwise read the same "used ports" snapshot and pick
	// the same host port before either is persisted.
	portMu sync.Mutex
	// scaleMu guards scaleHeld.
	scaleMu sync.Mutex
	// scaleHeld is a scale this process has decided to apply, before the running-size
	// annotation is cleared. Keyed by user id, cluster id and workload name.
	scaleHeld map[string][]v1.WorkloadResource
}

// SetupDispatcherController initializes and registers the dispatcher controller with the manager.
func SetupDispatcherController(mgr manager.Manager) error {
	r := &DispatcherReconciler{
		Client:            mgr.GetClient(),
		apiReader:         mgr.GetAPIReader(),
		clusterClientSets: commonutils.NewObjectManagerSingleton(),
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1.Workload{}, cicdProxyOwnerIndex, cicdProxyOwnerUID); err != nil {
		return err
	}
	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Workload{}, builder.WithPredicates(relevantChangePredicate{})).
		Watches(&v1.Workload{}, handler.EnqueueRequestsFromMapFunc(r.enqueueCICDProxyChildren), builder.WithPredicates(cicdProxyParentPredicate())).
		// Different workloads dispatch in parallel; controller-runtime still
		// serializes reconciles of the same object by key.
		WithOptions(controller.Options{MaxConcurrentReconciles: 5}).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup Dispatcher Controller successfully")
	return nil
}

type relevantChangePredicate struct {
	predicate.Funcs
}

// Create determines if a Create event should be processed for a Workload.
func (relevantChangePredicate) Create(e event.CreateEvent) bool {
	w, ok := e.Object.(*v1.Workload)
	if !ok {
		return false
	}
	if shouldDispatch(w) || (commonworkload.IsCICDEphemeralRunner(w) && v1.IsWorkloadDispatched(w) && !w.IsEnd() && w.DeletionTimestamp.IsZero()) {
		return true
	}
	return false
}

// Update determines if an Update event should be processed for a Workload.
func (relevantChangePredicate) Update(e event.UpdateEvent) bool {
	oldWorkload, ok1 := e.ObjectOld.(*v1.Workload)
	newWorkload, ok2 := e.ObjectNew.(*v1.Workload)
	if !ok1 || !ok2 {
		return false
	}
	if !shouldDispatch(oldWorkload) && shouldDispatch(newWorkload) {
		return true
	}
	if v1.IsWorkloadDispatched(newWorkload) {
		if v1.GetAnnotation(oldWorkload, v1.CICDProxyManagedAnnotation) != v1.GetAnnotation(newWorkload, v1.CICDProxyManagedAnnotation) {
			return true
		}
		oldGroup, _ := commonworkload.GetReplicaCount(oldWorkload, common.ReplicaCount)
		newGroup, _ := commonworkload.GetReplicaCount(newWorkload, common.ReplicaCount)
		if oldGroup != newGroup {
			return true
		}

		if v1.GetGithubSecretId(oldWorkload) != v1.GetGithubSecretId(newWorkload) {
			return true
		}
		if !commonworkload.IsResourceEqual(oldWorkload, newWorkload) {
			return true
		}
		for i := range oldWorkload.Spec.Resources {
			if oldWorkload.Spec.Resources[i].SharedMemory != newWorkload.Spec.Resources[i].SharedMemory {
				return true
			}
		}
		if !reflect.DeepEqual(oldWorkload.Spec.Images, newWorkload.Spec.Images) {
			return true
		}
		if !reflect.DeepEqual(oldWorkload.Spec.EntryPoints, newWorkload.Spec.EntryPoints) {
			return true
		}
		if !maps.EqualIgnoreOrder(oldWorkload.Spec.Env, newWorkload.Spec.Env) || len(v1.GetEnvToBeRemoved(newWorkload)) > 0 {
			return true
		}
		if syncsPriority(newWorkload) && oldWorkload.Spec.Priority != newWorkload.Spec.Priority {
			return true
		}
		if !reflect.DeepEqual(oldWorkload.Spec.Service, newWorkload.Spec.Service) {
			return true
		}
	}
	return false
}

// Reconcile is the main control loop for Workload resources that triggers dispatching.
func (r *DispatcherReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	workload := new(v1.Workload)
	var err error
	if err = r.Get(ctx, req.NamespacedName, workload); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !workload.GetDeletionTimestamp().IsZero() || workload.IsEnd() {
		return ctrlruntime.Result{}, nil
	}
	// To prevent port conflicts when retrying, the port must be regenerated each time
	if err = r.generateJobPort(ctx, workload); err != nil {
		return ctrlruntime.Result{}, err
	}

	// A scale that does not fit is restored to the running size before any object is synced.
	var result ctrlruntime.Result
	clearRunning, err := r.prepareScaleQuota(ctx, workload)
	if err == nil {
		switch {
		case commonworkload.IsTorchFT(workload):
			result, err = r.processTorchFTWorkload(ctx, workload)
		case commonworkload.IsMonarchJob(workload):
			result, err = r.processMonarchWorkload(ctx, workload)
		case commonworkload.IsAtom(workload), commonworkload.IsSGLangRouter(workload):
			result, err = r.processAtomWorkload(ctx, workload)
		default:
			result, err = r.processWorkload(ctx, workload)
		}
	}
	if err == nil && clearRunning && result.RequeueAfter == 0 {
		err = r.clearRunningResources(ctx, workload)
	}

	if err != nil {
		klog.ErrorS(err, "failed to dispatch workload", "name", workload.Name)
		if jobutils.IsUnrecoverableError(err) {
			err = jobutils.SetWorkloadFailed(ctx, r.Client, workload, err.Error())
		}
	}
	return result, err
}

// processTorchFTWorkload processes a TorchFT workload resource, handling both scale-up and scale-down.
func (r *DispatcherReconciler) processTorchFTWorkload(ctx context.Context, rootWorkload *v1.Workload) (ctrlruntime.Result, error) {
	if commonconfig.GetTorchFTLightHouse() == "" {
		return ctrlruntime.Result{}, commonerrors.NewInternalError("TorchFT LightHouse is not configured")
	}
	group, err := commonworkload.GetReplicaCount(rootWorkload, common.ReplicaCount)
	if err != nil {
		return ctrlruntime.Result{}, commonerrors.NewBadRequest("invalid replica process group")
	}

	// Handle scale-down: delete jobs that exceed the current group count
	if err = r.scaleDownTorchFTWorkers(ctx, rootWorkload, group); err != nil {
		return ctrlruntime.Result{}, err
	}

	lightHouseWorkload := r.generateLighthouse(ctx, rootWorkload)
	if result, err := r.processWorkload(ctx, lightHouseWorkload); err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	lightHouseAddr := "http://" + commonworkload.GetK8sServiceName(lightHouseWorkload) + "." + rootWorkload.Spec.Workspace +
		".svc.cluster.local:" + strconv.Itoa(LightHousePort)

	for i := 0; i < group; i++ {
		torchFTWorkload := r.generateTorchFTWorker(ctx, rootWorkload, i, group, lightHouseAddr)
		if result, err := r.processWorkload(ctx, torchFTWorkload); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	if err = r.markAsDispatched(ctx, rootWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// scaleDownTorchFTWorkers handles scale-down by deleting TorchFT jobs that exceed the target group count.
// It parses the index from each object's name and deletes those with index > targetGroup.
func (r *DispatcherReconciler) scaleDownTorchFTWorkers(ctx context.Context, rootWorkload *v1.Workload, targetGroup int) error {
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(rootWorkload))
	if err != nil {
		return err
	}

	// List all TorchFT jobs owned by this root workload
	workloadGVKs := commonworkload.GetWorkloadGVK(rootWorkload)
	var gvk schema.GroupVersionKind
	for _, gvk = range workloadGVKs {
		if gvk.Kind == common.PytorchJobKind {
			break
		}
	}
	labelSelector := v1.WorkloadIdLabel + "=" + rootWorkload.Name
	unstructuredObjs, err := jobutils.ListObject(ctx,
		clientSets.ClientFactory(), labelSelector, rootWorkload.Spec.Workspace, gvk)
	if err != nil {
		return err
	}
	if len(unstructuredObjs) <= targetGroup {
		return nil
	}

	// GroupId 0 = lighthouse (ignore), Index 1 to totalGroups = TorchFT workers
	for _, obj := range unstructuredObjs {
		groupIdStr, ok := obj.GetLabels()[v1.GroupIdLabel]
		if !ok {
			continue
		}
		groupId, err := strconv.Atoi(groupIdStr)
		if err != nil {
			continue
		}
		if groupId > targetGroup {
			klog.Infof("scaling down TorchFT worker: deleting worker %s (group-id %d)", obj.GetName(), groupId-1)
			if err = jobutils.DeleteObject(ctx, clientSets.ClientFactory(), &obj); err != nil {
				klog.ErrorS(err, "failed to delete object", "name", obj.GetName())
				return err
			}
		}
	}
	return nil
}

// processMonarchWorkload processes a Monarch workload resource, handling both scale-up and scale-down.
func (r *DispatcherReconciler) processMonarchWorkload(ctx context.Context, rootWorkload *v1.Workload) (ctrlruntime.Result, error) {
	count, err := commonworkload.GetReplicaCount(rootWorkload, common.ReplicaCount)
	if err != nil || count <= 0 {
		return ctrlruntime.Result{}, commonerrors.NewBadRequest("invalid mesh group count")
	}

	for i := 0; i < count; i++ {
		meshWorkload := r.generateMonarchMesh(ctx, rootWorkload, count, i+1)
		if result, err := r.processWorkload(ctx, meshWorkload); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	cliWorkload := r.generateMonarchClient(ctx, rootWorkload, count)
	if result, err := r.processWorkload(ctx, cliWorkload); err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	if err = r.markAsDispatched(ctx, rootWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// processAtomWorkload creates prefill, decode and router Deployments.
func (r *DispatcherReconciler) processAtomWorkload(ctx context.Context, rootWorkload *v1.Workload) (ctrlruntime.Result, error) {
	for _, role := range []string{common.AtomRolePrefill, common.AtomRoleDecode, common.AtomRoleRouter} {
		roleWorkload := r.generateAtomRoleWorkload(ctx, rootWorkload, role)
		if roleWorkload == nil {
			kind := common.AtomKind
			if rootWorkload != nil && rootWorkload.SpecKind() != "" {
				kind = rootWorkload.SpecKind()
			}
			return ctrlruntime.Result{}, commonerrors.NewBadRequest(
				fmt.Sprintf("invalid %s workload shape", kind))
		}
		if result, err := r.processWorkload(ctx, roleWorkload); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	if err := r.markAsDispatched(ctx, rootWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// processWorkload processes a workload resource and updates its state.
func (r *DispatcherReconciler) processWorkload(ctx context.Context, adminWorkload *v1.Workload) (ctrlruntime.Result, error) {
	if adminWorkload.IsEnd() || !adminWorkload.DeletionTimestamp.IsZero() {
		return ctrlruntime.Result{}, nil
	}
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(adminWorkload))
	if err != nil {
		return ctrlruntime.Result{RequeueAfter: time.Second}, nil
	}
	rt, err := commonworkload.GetResourceTemplate(ctx, r.Client, adminWorkload)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	obj, err := jobutils.GetObject(ctx,
		clientSets.ClientFactory(), adminWorkload.Name, adminWorkload.Spec.Workspace, rt.ToSchemaGVK())

	if err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrlruntime.Result{}, err
		}
		if err = r.markGithubRunnerOwner(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		if result, err := r.dispatch(ctx, adminWorkload, clientSets); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
		if err = r.markAsDispatched(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		klog.Infof("the workload is dispatched, name: %s, dispatch count: %d, max retry: %d",
			adminWorkload.Name, v1.GetWorkloadDispatchCnt(adminWorkload), adminWorkload.Spec.MaxRetry)
	} else {
		if err = checkObjectOwner(obj, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		if err = r.markAsDispatched(ctx, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		if commonworkload.IsCICDEphemeralRunner(adminWorkload) {
			source, err := commonworkload.ResolveCICDProxySource(ctx, r.Client, adminWorkload)
			if err != nil {
				return ctrlruntime.Result{}, err
			}
			if err = r.syncCICDEphemeralRunnerProxy(ctx, adminWorkload, source, clientSets, obj, rt); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		if commonworkload.IsApplication(adminWorkload) || commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
			// update the workload which is already dispatched
			if err = r.syncWorkloadToObject(ctx, adminWorkload, clientSets, obj); err != nil {
				return ctrlruntime.Result{}, err
			}
			// sync service according to latest spec
			if result, err := r.updateService(ctx, adminWorkload, clientSets, obj); err != nil || result.RequeueAfter > 0 {
				return result, err
			}
			// Sync corresponding ingress
			if result, err := r.updateIngress(ctx, adminWorkload, clientSets, obj); err != nil || result.RequeueAfter > 0 {
				return result, err
			}
			klog.Infof("the workload is updated, name: %s, dispatch count: %d, max retry: %d",
				adminWorkload.Name, v1.GetWorkloadDispatchCnt(adminWorkload), adminWorkload.Spec.MaxRetry)
		}
	}
	if commonworkload.IsCICDEphemeralRunner(adminWorkload) {
		source, err := commonworkload.ResolveCICDProxySource(ctx, r.Client, adminWorkload)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if commonworkload.IsCICDProxyManaged(source) {
			return ctrlruntime.Result{RequeueAfter: 30 * time.Second}, nil
		}
	}
	return ctrlruntime.Result{}, nil
}

// dispatch creates and deploys the Kubernetes object in the data plane for the workload.
func (r *DispatcherReconciler) dispatch(ctx context.Context,
	adminWorkload *v1.Workload, clientSets *syncer.ClusterClientSets) (result ctrlruntime.Result, err error) {
	start := time.Now()
	defer func() {
		jmmetrics.DispatchDuration.Observe(time.Since(start).Seconds())
		cluster := v1.GetClusterId(adminWorkload)
		if err != nil {
			jmmetrics.DispatchTotal.WithLabelValues(cluster, "error").Inc()
		} else {
			jmmetrics.DispatchTotal.WithLabelValues(cluster, "success").Inc()
		}
	}()
	k8sObject, err := r.generateK8sObject(ctx, adminWorkload, clientSets)
	if err != nil {
		klog.ErrorS(err, "failed to create k8s unstructured object. ",
			"name", adminWorkload.Name, "gvk", adminWorkload.Spec.GroupVersionKind)
		return ctrlruntime.Result{}, err
	}
	if err = jobutils.CreateObject(ctx, clientSets.ClientFactory(), k8sObject); apierrors.IsAlreadyExists(err) {
		// The object was created after processWorkload looked for it.
		k8sObject, err = jobutils.GetObject(ctx, clientSets.ClientFactory(),
			k8sObject.GetName(), k8sObject.GetNamespace(), k8sObject.GroupVersionKind())
		if apierrors.IsNotFound(err) {
			return ctrlruntime.Result{RequeueAfter: time.Second}, nil
		}
		if err == nil {
			err = checkObjectOwner(k8sObject, adminWorkload)
		}
	}
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if result, err := r.createService(ctx, adminWorkload, clientSets, k8sObject); err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	// Ensure an ingress that points to the same-named Service
	return r.createIngress(ctx, adminWorkload, clientSets, k8sObject)
}

// generateJobPort generates job port for the workload to avoid conflicts.
func (r *DispatcherReconciler) generateJobPort(ctx context.Context, workload *v1.Workload) error {
	if v1.IsWorkloadDispatched(workload) {
		return nil
	}
	// An external gang's units reserved this port at demand time.
	if isExternalGang(workload) && workload.Spec.JobPort > 0 {
		return nil
	}
	kind := workload.SpecKind()
	// only for workload which use pytorch job
	if kind != common.PytorchJobKind && kind != common.AuthoringKind &&
		kind != common.UnifiedJobKind && kind != common.TorchFTKind && kind != common.MonarchMesh {
		return nil
	}

	patch := client.MergeFrom(workload.DeepCopy())
	if workload.Spec.Service != nil {
		workload.Spec.JobPort = workload.Spec.Service.TargetPort
	} else {
		var ports map[int]struct{}
		if !workload.HasHostNetwork() {
			ports = make(map[int]struct{})
		} else {
			// In hostNetwork mode, ensure port uniqueness to avoid conflicts with previous tasks that may not have successfully released the port.
			// Serialize the read-select-persist so concurrent reconciles cannot
			// pick the same host port from the same "used ports" snapshot.
			r.portMu.Lock()
			defer r.portMu.Unlock()
			ports = commonworkload.GetUsedHostPorts(ctx, r.Client, v1.GetClusterId(workload))
		}
		workload.Spec.JobPort = generateRandomPort(ports)
	}
	if workload.Spec.JobPort == 0 {
		return commonerrors.NewInternalError(fmt.Sprintf("failed to generate %s", common.PytorchJobPortName))
	}
	if err := r.Patch(ctx, workload, patch); err != nil {
		return err
	}
	return nil
}

// generateK8sObject creates the unstructured Kubernetes object from the workload specification.
func (r *DispatcherReconciler) generateK8sObject(ctx context.Context,
	adminWorkload *v1.Workload, clientSets *syncer.ClusterClientSets) (*unstructured.Unstructured, error) {
	workspace, err := r.getWorkspace(ctx, adminWorkload)
	if err != nil {
		return nil, err
	}
	if err = r.checkSandboxReadWriteVolumes(ctx, adminWorkload, workspace); err != nil {
		return nil, err
	}

	rt, err := commonworkload.GetResourceTemplate(ctx, r.Client, adminWorkload)
	if err != nil {
		klog.Error(err.Error())
		return nil, err
	}

	result, err := r.getWorkloadTemplate(ctx, adminWorkload)
	if err != nil {
		klog.Error(err.Error())
		return nil, commonerrors.NewInternalError(err.Error())
	}
	source, err := commonworkload.ResolveCICDProxySource(ctx, r.Client, adminWorkload)
	if err != nil {
		return nil, err
	}
	derived := cicdWorkloadWithParentAPIKey(cicdProxyWorkload(adminWorkload, source, result), source)
	scaleSet, err := unifiedJobScaleSet(ctx, r.Client, adminWorkload)
	if err != nil {
		return nil, err
	}
	derived = cicdWorkloadWithParentAPIKey(derived, scaleSet)
	if err = r.applyWorkloadSpecToObject(ctx, clientSets, result, derived, workspace, rt, source); err != nil {
		return nil, commonerrors.NewInternalError(err.Error())
	}
	for i, t := range rt.Spec.ResourceSpecs {
		if i >= len(adminWorkload.Spec.Resources) {
			break
		}
		if err = initializeObject(result, derived, workspace, &t, i); err != nil {
			return nil, commonerrors.NewInternalError(err.Error())
		}
		if err = checkDockerDaemonSidecar(clientSets, result, derived, &t, i); err != nil {
			return nil, err
		}
	}
	// Kind-specific post-processing AFTER all generic dispatcher operations
	// finished (applyWorkloadSpecToObject + initializeObject). Doing it
	// earlier would, for DGD, convert containers[main] -> extraPodSpec.
	// mainContainer before initializeObject's modifyContainers can read it,
	// causing "failed to find container" errors.
	if commonworkload.IsDynamoDeployment(adminWorkload) {
		if err = normalizeDynamoDGD(result, adminWorkload); err != nil {
			return nil, commonerrors.NewInternalError(
				fmt.Sprintf("failed to normalize dynamo DGD: %v", err.Error()))
		}
	}
	if commonworkload.IsInferaDeployment(adminWorkload) {
		if err = normalizeInferaIDEP(result, adminWorkload); err != nil {
			return nil, commonerrors.NewInternalError(
				fmt.Sprintf("failed to normalize infera IDEP: %v", err.Error()))
		}
	}
	if err = addPodIdentityLabels(result, adminWorkload, rt); err != nil {
		return nil, commonerrors.NewInternalError(err.Error())
	}
	setK8sObjectMeta(result, adminWorkload)
	return result, nil
}

// checkSandboxReadWriteVolumes refuses to render a sandbox with a hostpath entry it mounts
// read-write (sandboxHostPathReadOnly) whose volume lies inside a directory that a hostpath volume
// of a workspace of the same cluster mounts (commonworkload.HostPathVolumeAbove), or that contains
// such a directory or overlaps the user directories of such a volume
// (commonworkload.HostPathVolumeInside). The webhook refuses such an entry when the sandbox is
// created, and a workspace can add the volume afterwards.
// The refusal is an internal error, which is not retried; a failure to list the workspaces is
// returned as it is.
func (r *DispatcherReconciler) checkSandboxReadWriteVolumes(ctx context.Context,
	workload *v1.Workload, workspace *v1.Workspace) error {
	if !commonworkload.IsSandBox(workload) {
		return nil
	}
	var workspaces *v1.WorkspaceList
	for _, hostpath := range workload.Spec.Hostpath {
		if sandboxHostPathReadOnly(workload, workspace, hostpath) {
			continue
		}
		if workspaces == nil {
			workspaces = &v1.WorkspaceList{}
			if err := r.List(ctx, workspaces); err != nil {
				return err
			}
		}
		root := commonworkload.DeclaredHostPathRoot(workspace, v1.SandboxScope, hostpath).Root
		if name, above := commonworkload.HostPathVolumeAbove(workspaces.Items, workspace.Spec.Cluster, root); above != "" {
			return commonerrors.NewInternalError(fmt.Sprintf(
				"workspace %s mounts %s, which contains the volume %s of %s, a read-write hostpath of the sandbox",
				name, above, root, hostpath))
		}
		if name, inside := commonworkload.HostPathVolumeInside(workspaces.Items, workspace.Spec.Cluster,
			filepath.Clean(hostpath)); inside != "" {
			return commonerrors.NewInternalError(fmt.Sprintf(
				"the read-write hostpath %s of the sandbox reaches %s, which workspace %s mounts",
				hostpath, inside, name))
		}
	}
	return nil
}

func setK8sObjectMeta(result *unstructured.Unstructured, adminWorkload *v1.Workload) {
	result.SetName(adminWorkload.Name)
	result.SetNamespace(adminWorkload.Spec.Workspace)

	var tmpLabels, tmpAnnotations map[string]interface{}
	if commonworkload.IsMonarchMesh(adminWorkload) {
		tmpLabels = buildPodLabels(adminWorkload)
		resourceId, _ := v1.GetResourceId(adminWorkload)
		tmpAnnotations = buildPodAnnotations(adminWorkload, resourceId)
	} else {
		tmpLabels = buildObjectLabels(adminWorkload)
		tmpAnnotations = buildObjectAnnotations(adminWorkload)
	}

	targetLabels := result.GetLabels()
	if len(targetLabels) == 0 {
		targetLabels = make(map[string]string)
	}
	for key, val := range tmpLabels {
		if strValue, ok := val.(string); ok {
			targetLabels[key] = strValue
		}
	}
	result.SetLabels(targetLabels)

	targetAnnotations := result.GetAnnotations()
	if len(targetAnnotations) == 0 {
		targetAnnotations = make(map[string]string)
	}
	for key, val := range tmpAnnotations {
		if key == v1.CICDProxyManagedAnnotation {
			continue
		}
		if strValue, ok := val.(string); ok {
			targetAnnotations[key] = strValue
		}
	}
	result.SetAnnotations(targetAnnotations)
}

// getWorkloadTemplate retrieves the workload template configuration based on its version and kind.
func (r *DispatcherReconciler) getWorkloadTemplate(ctx context.Context,
	adminWorkload *v1.Workload) (*unstructured.Unstructured, error) {
	templateConfig, err := commonworkload.GetWorkloadTemplate(ctx, r.Client, adminWorkload.ToSchemaGVK(), v1.GetClusterId(adminWorkload))
	if err != nil {
		return nil, err
	}
	templateStr, ok := templateConfig.Data["template"]
	if !ok || templateStr == "" {
		return nil, fmt.Errorf("failed to find the template. name: %s", templateConfig.Name)
	}
	template, err := jsonutils.ParseYamlToJson(templateStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template: %v", err.Error())
	}
	return template, nil
}

// markGithubRunnerOwner records before the first dispatch of a GithubRunner that its registrations
// carry its owner label. One dispatched without the record keeps its registrations and their directory.
func (r *DispatcherReconciler) markGithubRunnerOwner(ctx context.Context, workload *v1.Workload) error {
	if !commonworkload.IsCICDGithubRunner(workload) || workload.UID == "" || v1.GetWorkloadDispatchCnt(workload) > 0 ||
		v1.HasAnnotation(workload, v1.GithubRunnerOwnerAnnotation) {
		return nil
	}
	patch := client.MergeFrom(workload.DeepCopy())
	v1.SetAnnotation(workload, v1.GithubRunnerOwnerAnnotation, commonworkload.GithubRunnerOwnerPrefix+string(workload.UID))
	return r.Patch(ctx, workload, patch)
}

// markAsDispatched updates a workload's status to indicate it has been dispatched.
func (r *DispatcherReconciler) markAsDispatched(ctx context.Context, workload *v1.Workload) error {
	if v1.GetRootWorkloadId(workload) != "" {
		return nil
	}
	reason := commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(workload) + 1)
	cond := jobutils.NewCondition(string(v1.AdminDispatched), "the workload is dispatched", reason)
	if jobutils.FindCondition(workload, cond) == nil {
		statusPatch := map[string]any{}
		if workload.Status.Phase == "" {
			statusPatch["phase"] = v1.WorkloadPending
		}
		statusPatch["conditions"] = append(workload.Status.Conditions, *cond)
		if err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, workload, statusPatch); err != nil {
			return err
		}
	}

	if !v1.IsWorkloadDispatched(workload) {
		patch := client.MergeFrom(workload.DeepCopy())
		v1.RemoveAnnotation(workload, v1.WorkloadPreemptedAnnotation)
		v1.RemoveAnnotation(workload, v1.EnvToBeRemovedAnnotation)
		v1.SetAnnotation(workload, v1.WorkloadDispatchedAnnotation, timeutil.FormatRFC3339(time.Now().UTC()))
		v1.SetLabel(workload, v1.WorkloadDispatchCntLabel, buildDispatchCount(workload))
		if err := r.Patch(ctx, workload, patch); err != nil {
			return err
		}
	}
	return nil
}

// syncWorkloadToObject synchronizes workload spec changes to the corresponding Kubernetes object.
// It checks for significant changes and updates the object in the data plane cluster if needed.
func (r *DispatcherReconciler) syncWorkloadToObject(ctx context.Context, adminWorkload *v1.Workload,
	clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured) error {
	rt, err := commonworkload.GetResourceTemplate(ctx, r.Client, adminWorkload)
	if err != nil {
		klog.ErrorS(err, "", "gvk", adminWorkload.Spec.GroupVersionKind)
		return err
	}
	if len(rt.Spec.ResourceSpecs) == 0 {
		return nil
	}

	// DynamoDeployment lifecycle is handed off to the Dynamo Operator after
	// the initial create; SaFE does not patch user spec changes back into the
	// running DGD. The generic sync flow (isXxxChanged + applyWorkloadSpecToObject)
	// assumes containers[] is still in place, but normalizeDynamoDGD already
	// rewrote it into extraPodSpec.mainContainer when the object was created.
	// Skipping the sync path here is the simplest correct behavior for the
	// Phase 2 MVP — to change image/env/resources users delete and recreate
	// the Workload.
	if commonworkload.IsDynamoDeployment(adminWorkload) {
		return nil
	}
	// An external object runs the image and vector its claim approved, which differ from
	// the spec by design. A spec change needs a new claim, so it is not synced in place.
	if isExternalWorkload(adminWorkload) {
		return nil
	}

	// InferaDeployment syncs image, env, resources, shared memory, replicas and
	// the launcher command through the generic flow below. The command is
	// rebuilt with the role's injected sglang flags re-grafted, in
	// isEntrypointChanged and updateContainers.

	functions := []func(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool{
		isResourceChanged, isImagesChanged, isEntrypointChanged, isSharedMemoryChanged,
		isEnvChanged, isPriorityClassChanged, isGithubSecretChanged,
	}
	source, err := commonworkload.ResolveCICDProxySource(ctx, r.Client, adminWorkload)
	if err != nil {
		return err
	}
	isChanged, err := isCICDProxyChanged(source, obj)
	if err != nil {
		return err
	}
	derived := cicdProxyWorkload(adminWorkload, source, obj)
	for _, f := range functions {
		if f(derived, obj, rt) {
			isChanged = true
			break
		}
	}
	if !isChanged {
		return r.pruneGithubRunnerSecrets(ctx, adminWorkload,
			githubRunnerDataPlaneSecretID(adminWorkload, obj, rt), clientSets)
	}

	previousGithubSecret := githubRunnerDataPlaneSecretID(adminWorkload, obj, rt)
	workspace, err := r.getWorkspace(ctx, adminWorkload)
	if err != nil {
		return err
	}
	if err = r.applyWorkloadSpecToObject(ctx, clientSets, obj, derived, workspace, rt, source); err != nil {
		if errors.Is(err, errGithubRunnerRBACNotReady) {
			return err
		}
		return commonerrors.NewBadRequest(err.Error())
	}
	if err = jobutils.UpdateObject(ctx, clientSets.ClientFactory(), obj); err != nil {
		klog.ErrorS(err, "failed to update k8s unstructured object")
		return err
	}
	if err = r.clearCICDEnvRemoval(ctx, adminWorkload); err != nil {
		return err
	}
	return r.pruneGithubRunnerSecrets(ctx, adminWorkload, previousGithubSecret, clientSets)
}

// isResourceChanged checks if the resource requirements of the workload have changed.
func isResourceChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	gpuName := ""
	for _, res := range adminWorkload.Spec.Resources {
		if res.HasGpu() {
			gpuName = res.GPUName
			break
		}
	}

	replicaList, resourceList, err := jobutils.GetResources(obj, rt, gpuName, len(adminWorkload.Spec.Resources))
	if err != nil {
		klog.ErrorS(err, "failed to get resource", "rt", rt.Name, "obj", obj.GetName())
		return false
	}
	if len(replicaList) == len(adminWorkload.Spec.Resources) {
		for i := range replicaList {
			// expectedReplica yields the value updateReplica writes for this
			// resource, which for an Infera multi-node role is 1 rather than
			// Resources[i].Replica.
			if replicaList[i] != expectedReplica(adminWorkload, i) {
				return true
			}
		}
	}

	if len(resourceList) == len(adminWorkload.Spec.Resources) {
		for i := range resourceList {
			// GetResources reads the main container's limits, so compare against the limits.
			// A Sandbox's main container holds them less its egress sidecar's share.
			podResource, err := commonworkload.GetPodLimitList(&adminWorkload.Spec.Resources[i])
			if err != nil {
				klog.ErrorS(err, "failed to get pod resource", "resource", adminWorkload.Spec.Resources[i])
				return false
			}
			whole := withEgressSidecarShare(obj, adminWorkload, &rt.Spec.ResourceSpecs[i], resourceList[i])
			if !quantity.Equal(podResource, whole) {
				return true
			}
		}
	}
	return false
}

// isImagesChanged checks if the container image of the workload has changed.
func isImagesChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	images, err := jobutils.GetImages(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		klog.ErrorS(err, "failed to get image", "obj", obj.GetName())
		return false
	}
	return !reflect.DeepEqual(adminWorkload.Spec.Images, images)
}

// isEntrypointChanged checks if the entry point/command of the workload has changed.
func isEntrypointChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	commands, err := jobutils.GetCommands(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		klog.ErrorS(err, "failed to get command", "obj", obj.GetName())
		return false
	}
	if len(commands) != len(adminWorkload.Spec.EntryPoints) {
		return true
	}
	for i := range commands {
		if commonworkload.IsRayJob(adminWorkload) && i == 0 {
			continue
		}
		// expectedEntryPoint, not buildEntryPoint: an InferaDeployment's
		// rendered command is buildEntryPoint's output plus the sglang flags
		// normalizeInferaIDEP grafts on for that role. Comparing against the
		// bare entrypoint would report drift on every reconcile for a
		// prefill/decode or multi-node role; comparing against buildEntryPoint
		// for every role would miss a real edit on the roles that get no flags.
		newEntrypoint := expectedEntryPoint(adminWorkload, i)
		oldCommand := commands[i]
		if len(oldCommand) == 0 {
			if newEntrypoint != "" {
				return true
			}
			continue
		}
		if !entrypointsEqual(newEntrypoint, oldCommand[len(oldCommand)-1]) {
			return true
		}
	}
	return false
}

// isEnvChanged checks if the environment variables of the workload have changed.
func isEnvChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	if len(v1.GetEnvToBeRemoved(adminWorkload)) > 0 {
		return true
	}
	currentEnvs, err := jobutils.GetEnv(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		klog.ErrorS(err, "failed to get env", "obj", obj.GetName())
		return false
	}
	currentEnvsMap := convertEnvsToStringMap(currentEnvs)
	return !maps.Contain(currentEnvsMap, adminWorkload.Spec.Env)
}

// isSharedMemoryChanged checks if the shared memory configuration of the workload has changed.
func isSharedMemoryChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	memoryStorageSizes, err := jobutils.GetMemoryStorageSize(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		return true
	}
	if len(memoryStorageSizes) != len(adminWorkload.Spec.Resources) {
		return true
	}
	for i := range memoryStorageSizes {
		if memoryStorageSizes[i] != adminWorkload.Spec.Resources[i].SharedMemory {
			return true
		}
	}
	return false
}

// syncsPriority reports whether a priority change of a dispatched workload is synced to its object.
// It is synced when preemption is enabled for the workload. A CICD scale set always syncs it,
// since its priority is passed to the jobs its runners submit.
func syncsPriority(w *v1.Workload) bool {
	return v1.IsWorkloadEnablePreempt(w) || commonworkload.IsCICDScalingRunnerSet(w)
}

// isPriorityClassChanged checks if the priority of the workload has changed.
// The priority class is only synced when syncsPriority holds for the workload.
func isPriorityClassChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	if !syncsPriority(adminWorkload) {
		return false
	}
	priorityClassName, err := jobutils.GetPriorityClassName(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		return true
	}
	return commonworkload.GeneratePriorityClass(adminWorkload) != priorityClassName
}

// isGithubSecretChanged checks if the GitHub secret of the workload has changed.
func isGithubSecretChanged(adminWorkload *v1.Workload, obj *unstructured.Unstructured, rt *v1.ResourceTemplate) bool {
	if commonworkload.IsCICDGithubRunner(adminWorkload) {
		envs, err := jobutils.GetEnv(obj, rt, len(adminWorkload.Spec.Resources))
		if err != nil {
			klog.ErrorS(err, "failed to get env", "obj", obj.GetName())
			return false
		}
		return convertEnvsToStringMap(envs)[jobutils.GithubSecretEnv] !=
			v1.GetGithubSecretId(adminWorkload)
	}
	if !commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
		return false
	}
	secretId, err := jobutils.GetGithubConfigSecret(obj)
	if err != nil {
		return true
	}
	return v1.GetGithubSecretId(adminWorkload) != secretId
}

// githubRunnerDataPlaneSecretID returns the Secret referenced by the current
// StatefulSet pod template. It is retained while a replacement is persisted.
func githubRunnerDataPlaneSecretID(adminWorkload *v1.Workload, obj *unstructured.Unstructured,
	rt *v1.ResourceTemplate) string {
	if !commonworkload.IsCICDGithubRunner(adminWorkload) || rt == nil {
		return ""
	}
	envs, err := jobutils.GetEnv(obj, rt, len(adminWorkload.Spec.Resources))
	if err != nil {
		return ""
	}
	return convertEnvsToStringMap(envs)[jobutils.GithubSecretEnv]
}

// pruneGithubRunnerSecrets removes historical generated credentials after the
// StatefulSet update succeeds. The desired and previously mounted Secrets are
// retained so an in-flight rollout cannot lose either generation.
func (r *DispatcherReconciler) pruneGithubRunnerSecrets(ctx context.Context,
	workload *v1.Workload, previousSecret string, clientSets *syncer.ClusterClientSets) error {
	if !commonworkload.IsCICDGithubRunner(workload) {
		return nil
	}
	secrets := &corev1.SecretList{}
	if err := r.List(ctx, secrets,
		client.InNamespace(common.PrimusSafeNamespace),
		client.MatchingLabels{v1.OwnerLabel: workload.Name}); err != nil {
		return err
	}
	keep := map[string]struct{}{
		v1.GetGithubSecretId(workload):                                  {},
		v1.GetAnnotation(workload, v1.GithubPreviousSecretIdAnnotation): {},
		previousSecret: {},
	}
	delete(keep, "")
	if clientSets != nil && clientSets.ClientFactory() != nil {
		pods, err := clientSets.ClientFactory().ClientSet().CoreV1().Pods(workload.Spec.Workspace).
			List(ctx, metav1.ListOptions{LabelSelector: fmt.Sprintf(
				"%s=%s", v1.WorkloadIdLabel, workload.Name)})
		if err != nil {
			return err
		}
		for i := range pods.Items {
			for _, volume := range pods.Items[i].Spec.Volumes {
				if volume.Secret != nil {
					keep[volume.Secret.SecretName] = struct{}{}
				}
			}
		}
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if secret.Labels["secret.usage"] != "github-runner" {
			continue
		}
		if _, ok := keep[secret.Name]; ok {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		klog.Infof("deleted superseded GithubRunner secret %s for workload %s",
			secret.Name, workload.Name)
	}
	return nil
}

// applyWorkloadSpecToObject applies the workload specifications to the unstructured Kubernetes object.
// It handles different workload types and updates various object properties including replicas,
// network settings, containers, and volumes based on the workload specification.
func (r *DispatcherReconciler) applyWorkloadSpecToObject(ctx context.Context, clientSets *syncer.ClusterClientSets,
	obj *unstructured.Unstructured, adminWorkload *v1.Workload, workspace *v1.Workspace, rt *v1.ResourceTemplate, source *v1.Workload) error {
	var err error
	switch {
	case commonworkload.IsCICDScalingRunnerSet(adminWorkload):
		err = updateCICDScaleSet(obj, adminWorkload, workspace, rt)
	case commonworkload.IsCICDEphemeralRunner(adminWorkload):
		err = updateCICDEphemeralRunner(ctx, clientSets, obj, adminWorkload, source, rt)
	case commonworkload.IsRayJob(adminWorkload):
		err = updateRayJob(obj, adminWorkload)
	case commonworkload.IsMonarchMesh(adminWorkload):
		err = updateMonarchMesh(obj, adminWorkload)
	case commonworkload.IsSandBox(adminWorkload):
		err = r.updateSandbox(ctx, clientSets, obj, adminWorkload, workspace, rt)
	case agentSandboxPyTorch(adminWorkload):
		err = r.applyAgentSandboxPyTorch(ctx, clientSets, obj, adminWorkload, workspace, rt)
	}
	if err != nil {
		return err
	}
	for i, t := range rt.Spec.ResourceSpecs {
		if i >= len(adminWorkload.Spec.Resources) {
			break
		}
		if err = updateHostNetwork(adminWorkload, obj, t, i); err != nil {
			return fmt.Errorf("failed to update host network: %v", err.Error())
		}
		if err = updateReplica(adminWorkload, obj, t, i); err != nil {
			return fmt.Errorf("failed to update replica: %v", err.Error())
		}
		if err = updateMetadata(adminWorkload, obj, t, i); err != nil {
			return fmt.Errorf("failed to update metadata: %v", err.Error())
		}
		if err = updateContainers(adminWorkload, obj, t, i); err != nil {
			return fmt.Errorf("failed to update main container: %v", err.Error())
		}
		if err = restoreDockerHost(obj, adminWorkload, &t, i); err != nil {
			return fmt.Errorf("failed to update docker host: %v", err.Error())
		}
		if err = alignDockerDaemonLimits(obj, adminWorkload, &t, i); err != nil {
			return fmt.Errorf("failed to update docker daemon limits: %v", err.Error())
		}
		if err = alignDockerDaemonProxy(obj, adminWorkload, &t, i); err != nil {
			return fmt.Errorf("failed to update docker daemon proxy: %v", err.Error())
		}
		if err = updateSharedMemory(adminWorkload, obj, t, i); err != nil {
			return fmt.Errorf("failed to update shared memory: %v", err.Error())
		}
		if err = updatePriorityClass(adminWorkload, obj, t); err != nil {
			return fmt.Errorf("failed to update priority: %v", err.Error())
		}
	}
	for i := len(rt.Spec.ResourceSpecs) - 1; i >= len(adminWorkload.Spec.Resources); i-- {
		t := rt.Spec.ResourceSpecs[i]
		if err = jobutils.RemoveNestedField(obj.Object, t.PrePaths); err != nil {
			return err
		}
	}
	// Apply after updateContainers so a caller-supplied path cannot replace the copied key.
	if commonworkload.IsSandBox(adminWorkload) || agentSandboxPyTorch(adminWorkload) {
		if err = pointSigningKeyFile(obj, adminWorkload, rt); err != nil {
			return err
		}
	}
	// Apply after updateContainers so GetEnvToBeRemoved cannot drop injected keys.
	if commonworkload.IsCICDGithubRunner(adminWorkload) {
		if clientSets != nil && clientSets.ClientFactory() != nil {
			if err = validateGithubRunnerRBAC(
				ctx, clientSets.ClientFactory().ClientSet(), adminWorkload.Spec.Workspace); err != nil {
				return err
			}
		}
		if err = updateGithubRunner(obj, adminWorkload, workspace, rt); err != nil {
			return err
		}
	}
	// Last on the sync path, so updateHostNetwork (forceHostNetwork, RDMA) and
	// updateContainers cannot give a live Sandbox back what create took away.
	if commonworkload.IsSandBox(adminWorkload) {
		if err = enforceSandboxPodSecurity(obj, adminWorkload, rt); err != nil {
			return fmt.Errorf("failed to apply sandbox pod security: %v", err.Error())
		}
	}
	// NB: kind-specific normalization (e.g. normalizeDynamoDGD which converts
	// containers[main] -> extraPodSpec.mainContainer) runs in
	// generateK8sObject after the per-ResourceSpec initializeObject loop,
	// NOT here. Running it inside applyWorkloadSpecToObject would delete the
	// containers[] field before initializeObject's modifyContainers sees it.
	return nil
}

// errGithubRunnerRBACNotReady is returned while workspace RBAC is still
// converging. It must not be wrapped as BadRequest or the workload is failed.
var errGithubRunnerRBACNotReady = errors.New("github runner RBAC is not ready")

func githubRunnerRBACGetError(kind, name string, err error) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %s %s", errGithubRunnerRBACNotReady, kind, name)
	}
	return fmt.Errorf("GithubRunner %s %s is not ready: %w", kind, name, err)
}

// validateGithubRunnerRBAC verifies the data plane can run the preStop lookup.
func validateGithubRunnerRBAC(ctx context.Context, clientSet kubernetes.Interface, namespace string) error {
	name := common.GithubRunnerServiceAccount
	if _, err := clientSet.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
		return githubRunnerRBACGetError("ServiceAccount", namespace+"/"+name, err)
	}
	binding, err := clientSet.RbacV1().RoleBindings(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return githubRunnerRBACGetError("RoleBinding", namespace+"/"+name, err)
	}
	if binding.RoleRef.APIGroup != rbacv1.GroupName ||
		binding.RoleRef.Kind != common.ClusterRoleKind || binding.RoleRef.Name != name {
		return fmt.Errorf("GithubRunner RoleBinding %s/%s does not reference ClusterRole %s",
			namespace, name, name)
	}
	subjectFound := false
	for _, subject := range binding.Subjects {
		if subject.Kind == "ServiceAccount" && subject.Name == name && subject.Namespace == namespace {
			subjectFound = true
			break
		}
	}
	if !subjectFound {
		return fmt.Errorf("GithubRunner RoleBinding %s/%s does not reference ServiceAccount %s/%s",
			namespace, name, namespace, name)
	}
	role, err := clientSet.RbacV1().ClusterRoles().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return githubRunnerRBACGetError("ClusterRole", name, err)
	}
	allowed := false
	for _, rule := range role.Rules {
		if containsString(rule.APIGroups, "apps") &&
			containsString(rule.Resources, "statefulsets") &&
			containsString(rule.Verbs, "get") {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("GithubRunner ClusterRole %s cannot get apps/statefulsets", name)
	}
	return nil
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted || value == "*" {
			return true
		}
	}
	return false
}

// createService creates a Kubernetes Service for the workload if specified.
func (r *DispatcherReconciler) createService(ctx context.Context, adminWorkload *v1.Workload,
	clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured) (ctrlruntime.Result, error) {
	if adminWorkload.Spec.Service == nil {
		return ctrlruntime.Result{}, nil
	}
	k8sClientSet := clientSets.ClientFactory().ClientSet()
	namespace := adminWorkload.Spec.Workspace
	svcName := commonworkload.GetK8sServiceName(adminWorkload)
	existing, err := k8sClientSet.CoreV1().Services(namespace).Get(ctx, svcName, metav1.GetOptions{})
	if err == nil {
		return ctrlruntime.Result{}, checkK8sServiceOwner(existing, adminWorkload)
	}
	if !apierrors.IsNotFound(err) {
		return ctrlruntime.Result{}, err
	}
	specService := adminWorkload.Spec.Service
	service := &corev1.Service{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: namespace,
			Annotations: map[string]string{
				v1.UserNameAnnotation: v1.GetUserName(adminWorkload),
			},
			Labels: map[string]string{
				v1.WorkloadIdLabel:  adminWorkload.Name,
				v1.ServiceNameLabel: svcName,
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: buildServiceSelector(adminWorkload, specService),
			Ports:    servicePortsForWorkload(adminWorkload, specService),
			Type:     specService.ServiceType,
		},
	}

	// Only set owner reference when the owner object has a valid UID.
	owner := obj
	if len(owner.GetUID()) == 0 {
		if fetched, getErr := jobutils.GetObject(ctx, clientSets.ClientFactory(),
			obj.GetName(), obj.GetNamespace(), obj.GroupVersionKind()); getErr != nil {
			return ctrlruntime.Result{}, getErr
		} else {
			if len(fetched.GetUID()) == 0 {
				return ctrlruntime.Result{RequeueAfter: time.Second}, nil
			}
			owner = fetched
		}
	}

	if err = controllerutil.SetControllerReference(owner, service, r.Client.Scheme()); err != nil {
		klog.ErrorS(err, "failed to SetControllerReference")
		return ctrlruntime.Result{}, err
	}
	if specService.ServiceType == corev1.ServiceTypeNodePort && specService.NodePort > 0 {
		service.Spec.Ports[0].NodePort = int32(specService.NodePort)
	}

	if _, err = k8sClientSet.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		existing, getErr := k8sClientSet.CoreV1().Services(namespace).Get(ctx, svcName, metav1.GetOptions{})
		if getErr != nil {
			return ctrlruntime.Result{}, getErr
		}
		return ctrlruntime.Result{}, checkK8sServiceOwner(existing, adminWorkload)
	}
	if err != nil {
		klog.ErrorS(err, "failed to create service", "name", svcName)
		if specService.NodePort > 0 {
			// NodePort error occurred; cannot retry.
			return ctrlruntime.Result{}, commonerrors.NewInternalError(err.Error())
		}
		return ctrlruntime.Result{}, err
	}
	klog.Infof("service %s/%s created", namespace, svcName)
	return ctrlruntime.Result{}, nil
}

// updateService ensures the Service matches the latest workload spec.f
// - If workload.Spec.Service == nil, the Service will be deleted if it exists.
// - If Service does not exist and spec is set, it will be created.
// - Otherwise, it will be updated in-place to match protocol/ports/type/selector.
func (r *DispatcherReconciler) updateService(ctx context.Context, adminWorkload *v1.Workload,
	clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured) (ctrlruntime.Result, error) {
	k8sClientSet := clientSets.ClientFactory().ClientSet()
	namespace := adminWorkload.Spec.Workspace
	svcName := commonworkload.GetK8sServiceName(adminWorkload)

	// Delete when no service desired
	if adminWorkload.Spec.Service == nil {
		services := k8sClientSet.CoreV1().Services(namespace)
		if err := deleteServiceIfOwned(ctx, services, svcName, adminWorkload); err != nil {
			return ctrlruntime.Result{}, err
		}
		if adminWorkload.Name != "" && adminWorkload.Name != svcName {
			if err := deleteServiceIfOwned(ctx, services, adminWorkload.Name, adminWorkload); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		if v1.GetLabel(adminWorkload, v1.ServiceNameLabel) != "" {
			patch := client.MergeFrom(adminWorkload.DeepCopy())
			v1.RemoveLabel(adminWorkload, v1.ServiceNameLabel)
			if err := r.Patch(ctx, adminWorkload, patch); err != nil {
				return ctrlruntime.Result{}, err
			}
		}
		return ctrlruntime.Result{}, nil
	}

	// Get or create
	existing, err := k8sClientSet.CoreV1().Services(namespace).Get(ctx, svcName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return r.createService(ctx, adminWorkload, clientSets, obj)
	}
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if err = checkK8sServiceOwner(existing, adminWorkload); err != nil {
		return ctrlruntime.Result{}, err
	}

	specService := adminWorkload.Spec.Service
	isChanged := false
	if existing.Spec.Type != specService.ServiceType {
		existing.Spec.Type = specService.ServiceType
		isChanged = true
	}
	newSelector := buildServiceSelector(adminWorkload, specService)
	if !reflect.DeepEqual(existing.Spec.Selector, newSelector) {
		existing.Spec.Selector = newSelector
		isChanged = true
	}
	newPorts := servicePortsForWorkload(adminWorkload, specService)
	if !reflect.DeepEqual(existing.Spec.Ports, newPorts) {
		existing.Spec.Ports = newPorts
		isChanged = true
	}
	if specService.ServiceType == corev1.ServiceTypeNodePort {
		if existing.Spec.Ports[0].NodePort != int32(specService.NodePort) {
			existing.Spec.Ports[0].NodePort = int32(specService.NodePort)
			isChanged = true
		}
	} else {
		// reset NodePort when not required
		if existing.Spec.Ports[0].NodePort != 0 {
			existing.Spec.Ports[0].NodePort = 0
			isChanged = true
		}
	}
	if !isChanged {
		return ctrlruntime.Result{}, nil
	}
	if _, err = k8sClientSet.CoreV1().Services(namespace).Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		klog.ErrorS(err, "failed to update service", "name", svcName)
		if specService.NodePort > 0 {
			// NodePort related update errors are not retryable via generic update
			err = commonerrors.NewInternalError(err.Error())
		}
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// createIngress creates an Ingress in the same namespace that points to the same-named Service.
func (r *DispatcherReconciler) createIngress(ctx context.Context, adminWorkload *v1.Workload,
	clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured) (ctrlruntime.Result, error) {
	if adminWorkload.Spec.Service == nil || commonconfig.GetIngress() != common.HigressClassname ||
		!publishesRoleIngress(adminWorkload) {
		return ctrlruntime.Result{}, nil
	}
	k8sClientSet := clientSets.ClientFactory().ClientSet()
	namespace := adminWorkload.Spec.Workspace
	name := adminWorkload.Name
	if _, err := k8sClientSet.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
		return ctrlruntime.Result{}, nil
	}
	ing := buildIngress(adminWorkload)
	// Only set owner reference when the owner object has a valid UID.
	owner := obj
	if len(owner.GetUID()) == 0 {
		if fetched, getErr := jobutils.GetObject(ctx, clientSets.ClientFactory(),
			obj.GetName(), obj.GetNamespace(), obj.GroupVersionKind()); getErr != nil {
			return ctrlruntime.Result{}, getErr
		} else {
			if len(fetched.GetUID()) == 0 {
				return ctrlruntime.Result{RequeueAfter: time.Second}, nil
			}
			owner = fetched
		}
	}
	if err := controllerutil.SetControllerReference(owner, ing, r.Client.Scheme()); err != nil {
		klog.ErrorS(err, "failed to SetControllerReference for ingress", "ingress", name)
		return ctrlruntime.Result{}, err
	}
	if _, err := k8sClientSet.NetworkingV1().Ingresses(namespace).Create(ctx, ing, metav1.CreateOptions{}); err != nil {
		return ctrlruntime.Result{}, client.IgnoreAlreadyExists(err)
	}
	klog.Infof("ingress %s/%s created", namespace, name)
	return ctrlruntime.Result{}, nil
}

// buildIngress creates the desired Ingress definition for a workload.
func buildIngress(workload *v1.Workload) *networkingv1.Ingress {
	pathType := networkingv1.PathTypePrefix
	path := "/" + workload.Spec.Workspace + "/" + workload.Name + "/(.*)"
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workload.Name,
			Namespace: workload.Spec.Workspace,
			Annotations: map[string]string{
				v1.UserNameAnnotation:       v1.GetUserName(workload),
				"higress.io/rewrite-target": "/$1",
			},
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: pointer.String(common.HigressClassname),
			Rules: []networkingv1.IngressRule{{
				Host: commonconfig.GetSystemHost(),
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     path,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: commonworkload.GetK8sServiceName(workload),
									Port: networkingv1.ServiceBackendPort{
										Number: int32(workload.Spec.Service.Port),
									},
								},
							},
						}},
					},
				},
			}},
		},
	}
}

// updateIngress makes sure the Ingress exists (or is removed) and points to the same-named Service and port.
func (r *DispatcherReconciler) updateIngress(ctx context.Context, adminWorkload *v1.Workload,
	clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured) (ctrlruntime.Result, error) {
	if commonconfig.GetIngress() != common.HigressClassname {
		return ctrlruntime.Result{}, nil
	}

	k8sClientSet := clientSets.ClientFactory().ClientSet()
	namespace := adminWorkload.Spec.Workspace
	name := adminWorkload.Name
	// Delete when service is not desired. Atom and SGLangRouter engines stay off the public Ingress.
	if adminWorkload.Spec.Service == nil || !publishesRoleIngress(adminWorkload) {
		err := k8sClientSet.NetworkingV1().Ingresses(namespace).Delete(ctx, name, metav1.DeleteOptions{})
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}

	existing, err := k8sClientSet.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return r.createIngress(ctx, adminWorkload, clientSets, obj)
	}
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	specService := adminWorkload.Spec.Service
	svcName := commonworkload.GetK8sServiceName(adminWorkload)
	if len(existing.Spec.Rules) > 0 && existing.Spec.Rules[0].HTTP != nil && len(existing.Spec.Rules[0].HTTP.Paths) > 0 {
		backend := existing.Spec.Rules[0].HTTP.Paths[0].Backend.Service
		if backend.Name == svcName && backend.Port.Number == int32(specService.Port) {
			return ctrlruntime.Result{}, nil
		}
		backend.Name = svcName
		backend.Port.Number = int32(specService.Port)
	} else {
		return ctrlruntime.Result{}, commonerrors.NewInternalError("no rules found in ingress")
	}
	if _, err = k8sClientSet.NetworkingV1().Ingresses(namespace).Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	return ctrlruntime.Result{}, nil
}

func (r *DispatcherReconciler) getWorkspace(ctx context.Context, adminWorkload *v1.Workload) (*v1.Workspace, error) {
	workspace := &v1.Workspace{}
	if adminWorkload.Spec.Workspace != corev1.NamespaceDefault {
		err := r.Get(ctx, client.ObjectKey{Name: adminWorkload.Spec.Workspace}, workspace)
		if err != nil {
			return nil, err
		}
	}
	return workspace, nil
}

// generateRandomPort generates a random port number within the specified range.
// with a maximum of 200 retry attempts to avoid infinite loops.
func generateRandomPort(ports map[int]struct{}) int {
	maxRetries := 200
	rand.Seed(time.Now().UnixNano())
	for i := 0; i < maxRetries; i++ {
		port := rand.Intn(10000) + 20000
		_, ok := ports[port]
		if !ok {
			ports[port] = struct{}{}
			return port
		}
	}
	klog.Errorf("Unable to generate unique port after %d attempts", maxRetries)
	return 0
}

// generateLighthouse generates a lighthouse workload for TorchFT, which is used for coordination and management of the worker process group
func (r *DispatcherReconciler) generateLighthouse(ctx context.Context, rootWorkload *v1.Workload) *v1.Workload {
	workload := rootWorkload.DeepCopy()
	groupId := "0"
	displayName := v1.GetDisplayName(rootWorkload) + "-" + groupId
	workload.Name = rootWorkload.Name + "-" + groupId
	v1.SetLabel(workload, v1.DisplayNameLabel, displayName)
	v1.SetLabel(workload, v1.RootWorkloadIdLabel, rootWorkload.Name)
	v1.SetLabel(workload, v1.GroupIdLabel, groupId)
	v1.SetAnnotation(workload, v1.ResourceIdAnnotation, "0")

	minGroup, _ := commonworkload.GetReplicaCount(workload, common.MinReplicaCount)
	entryPoint := stringutil.Base64Decode(commonconfig.GetTorchFTLightHouse())
	entryPoint = strings.TrimRight(entryPoint, "\n")
	entryPoint += fmt.Sprintf(" --min_replicas %d", minGroup)
	workload.Spec.EntryPoints = []string{stringutil.Base64Encode(entryPoint)}
	workload.Spec.Kind = common.DeploymentKind
	workload.Spec.Resources = []v1.WorkloadResource{rootWorkload.Spec.Resources[0]}
	workload.Spec.Service = &v1.Service{
		Name:        workload.Name,
		Protocol:    corev1.ProtocolTCP,
		Port:        LightHousePort,
		TargetPort:  LightHousePort,
		ServiceType: corev1.ServiceTypeClusterIP,
	}
	v1.SetLabel(workload, v1.ServiceNameLabel, workload.Name)
	workload.Spec.Service.Extends = make(map[string]string)
	workload.Spec.Service.Extends["maxUnavailable"] = common.DefaultMaxUnavailable
	workload.Spec.Service.Extends["maxSurge"] = common.DefaultMaxMaxSurge

	commonworkload.SetMainContainerViaTemplate(ctx, r.Client, workload)
	return workload
}

// generateTorchFTWorker generates a TorchFT worker. It uses PyTorchJob as the main entity and integrates with Lighthouse via environment variables.
func (r *DispatcherReconciler) generateTorchFTWorker(ctx context.Context,
	rootWorkload *v1.Workload, groupId, totalGroup int, lightHouseAddr string) *v1.Workload {
	workload := rootWorkload.DeepCopy()
	// The webhook has already validated the resources, ensuring at least 2 elements exist.
	groupIdStr := strconv.Itoa(groupId + 1)
	nodePerGroup := rootWorkload.Spec.Resources[1].Replica / totalGroup
	displayName := v1.GetDisplayName(rootWorkload) + "-" + groupIdStr
	workload.Name = rootWorkload.Name + "-" + groupIdStr
	rebindGeneratedServiceName(workload)
	workload.Spec.Resources = []v1.WorkloadResource{rootWorkload.Spec.Resources[1]}
	workload.Spec.Resources[0].Replica = 1 // pytorch master
	if nodePerGroup > 1 {
		// pytorch worker
		workload.Spec.Resources = append(workload.Spec.Resources, rootWorkload.Spec.Resources[1])
		workload.Spec.Resources[1].Replica = nodePerGroup - 1
	}

	if workload.Spec.Env == nil {
		workload.Spec.Env = make(map[string]string)
	}
	workload.Spec.Env[common.TorchFTLightHouse] = lightHouseAddr

	entryPoint := stringutil.Base64Decode(workload.Spec.EntryPoints[1])
	entryPoint = strings.TrimRight(entryPoint, "\n")
	workload.Spec.EntryPoints = []string{stringutil.Base64Encode(entryPoint + " --fault_tolerance.enable --fault_tolerance.replica_id=" +
		strconv.Itoa(groupId) + " --fault_tolerance.group_size=" + strconv.Itoa(totalGroup))}
	workload.Spec.GroupVersionKind.Kind = common.PytorchJobKind
	v1.SetLabel(workload, v1.DisplayNameLabel, displayName)
	v1.SetLabel(workload, v1.RootWorkloadIdLabel, rootWorkload.Name)
	v1.SetLabel(workload, v1.GroupIdLabel, groupIdStr)
	v1.SetAnnotation(workload, v1.ResourceIdAnnotation, "1")
	commonworkload.SetMainContainerViaTemplate(ctx, r.Client, workload)
	return workload
}

// generateMonarchClient generates a client workload for MonarchJob
func (r *DispatcherReconciler) generateMonarchClient(ctx context.Context, rootWorkload *v1.Workload, meshGroupCount int) *v1.Workload {
	workload := rootWorkload.DeepCopy()
	displayName := v1.GetDisplayName(rootWorkload) + "-client"
	workload.Name = rootWorkload.Name
	// Validation via webhook confirms the existence of at least 2 resource configs.
	nodePerGroup := rootWorkload.Spec.Resources[1].Replica / meshGroupCount
	v1.SetLabel(workload, v1.DisplayNameLabel, displayName)
	v1.SetLabel(workload, v1.RootWorkloadIdLabel, rootWorkload.Name)
	v1.SetAnnotation(workload, v1.ResourceIdAnnotation, "0")
	v1.SetAnnotation(workload, v1.ForceHostNetworkAnnotation, v1.TrueStr)
	if len(rootWorkload.Spec.EntryPoints) > 0 {
		workload.Spec.EntryPoints = []string{rootWorkload.Spec.EntryPoints[0]}
	}
	workload.Spec.Kind = common.MonarchClient
	workload.Spec.Version = common.DefaultVersion
	workload.Spec.Resources = []v1.WorkloadResource{rootWorkload.Spec.Resources[0]}

	if workload.Spec.Env == nil {
		workload.Spec.Env = make(map[string]string)
	}
	workload.Spec.Env[common.MonarchMeshPrefix] = generateMeshNamePrefix(rootWorkload.Name)
	workload.Spec.Env[common.MonarchPort] = strconv.Itoa(common.MonarchMeshPortNum)
	workload.Spec.Env[common.HostPerReplica] = strconv.Itoa(nodePerGroup)

	if len(rootWorkload.Spec.Resources) >= 2 && rootWorkload.Spec.Resources[1].HasGpu() {
		workload.Spec.Env["GPUS_PER_NODE"] = rootWorkload.Spec.Resources[1].GPU
	}

	commonworkload.SetMainContainerViaTemplate(ctx, r.Client, workload)
	return workload
}

// generateMonarchMesh generates a mesh workload for MonarchJob
func (r *DispatcherReconciler) generateMonarchMesh(ctx context.Context, rootWorkload *v1.Workload, totalGroup, groupId int) *v1.Workload {
	workload := rootWorkload.DeepCopy()
	groupIdStr := strconv.Itoa(groupId)
	displayName := generateMeshNamePrefix(rootWorkload.Name) + groupIdStr
	nodePerGroup := rootWorkload.Spec.Resources[1].Replica / totalGroup
	workload.Name = displayName
	rebindGeneratedServiceName(workload)
	v1.SetLabel(workload, v1.DisplayNameLabel, displayName)
	v1.SetLabel(workload, v1.RootWorkloadIdLabel, rootWorkload.Name)
	v1.SetLabel(workload, v1.GroupIdLabel, groupIdStr)
	v1.SetAnnotation(workload, v1.ResourceIdAnnotation, "1")
	if len(rootWorkload.Spec.EntryPoints) > 1 {
		workload.Spec.EntryPoints = []string{rootWorkload.Spec.EntryPoints[1]}
	}
	if workload.Spec.Env == nil {
		workload.Spec.Env = make(map[string]string)
	}
	workload.Spec.Env[common.MonarchPort] = strconv.Itoa(common.MonarchMeshPortNum)
	workload.Spec.Kind = common.MonarchMesh
	workload.Spec.Version = common.DefaultVersion
	workload.Spec.Resources = []v1.WorkloadResource{rootWorkload.Spec.Resources[1]}
	workload.Spec.Resources[0].Replica = nodePerGroup
	commonworkload.SetMainContainerViaTemplate(ctx, r.Client, workload)
	return workload
}

// generateAtomRoleWorkload builds one Deployment workload for an Atom role.
func (r *DispatcherReconciler) generateAtomRoleWorkload(ctx context.Context, rootWorkload *v1.Workload, role string) *v1.Workload {
	index := commonworkload.AtomRoleIndex(role)
	if rootWorkload == nil || index < 0 ||
		index >= len(rootWorkload.Spec.Resources) ||
		index >= len(rootWorkload.Spec.Images) ||
		index >= len(rootWorkload.Spec.EntryPoints) {
		return nil
	}
	serviceTarget := 0
	if rootWorkload.Spec.Service != nil {
		serviceTarget = rootWorkload.Spec.Service.TargetPort
	}
	port := commonworkload.AtomListenPort(serviceTarget, commonworkload.AtomCommand(rootWorkload, role), role)
	prefillPort := commonworkload.AtomListenPort(0, commonworkload.AtomCommand(rootWorkload, common.AtomRolePrefill), common.AtomRolePrefill)
	decodePort := commonworkload.AtomListenPort(0, commonworkload.AtomCommand(rootWorkload, common.AtomRoleDecode), common.AtomRoleDecode)
	workload := rootWorkload.DeepCopy()
	workload.Name = commonworkload.AtomRoleObjectName(rootWorkload.Name, role)
	workload.Spec.Kind = common.DeploymentKind
	workload.Spec.Group = "apps"
	workload.Spec.Version = common.DefaultVersion
	workload.Spec.Resources = []v1.WorkloadResource{rootWorkload.Spec.Resources[index]}
	workload.Spec.Images = []string{rootWorkload.Spec.Images[index]}
	workload.Spec.EntryPoints = []string{rootWorkload.Spec.EntryPoints[index]}
	if commonworkload.IsSGLangRouter(rootWorkload) && role == common.AtomRoleRouter {
		workload.Spec.EntryPoints = []string{sglangRouterEntryPoint(rootWorkload, prefillPort, decodePort)}
	}
	workload.Spec.Liveness = nil
	workload.Spec.Readiness = &v1.HealthCheck{
		Path:                atomReadinessPath(role),
		Port:                port,
		InitialDelaySeconds: common.AtomProbeInitialDelaySeconds,
		PeriodSeconds:       common.AtomProbePeriodSeconds,
		FailureThreshold:    common.AtomProbeFailureThreshold,
		TimeoutSeconds:      common.AtomProbeTimeoutSeconds,
	}
	v1.SetLabel(workload, v1.RootWorkloadIdLabel, rootWorkload.Name)
	v1.SetAnnotation(workload, v1.ResourceIdAnnotation, strconv.Itoa(index))
	if workload.Spec.Env == nil {
		workload.Spec.Env = map[string]string{}
	}
	workload.Spec.Env[common.InferRoleEnv] = role
	workload.Spec.Env[common.AtomServerPortEnv] = strconv.Itoa(port)
	workload.Spec.Env[common.AtomPrefillEndpointEnv] = commonworkload.AtomServiceEndpoint(
		commonworkload.AtomRoleObjectName(rootWorkload.Name, common.AtomRolePrefill),
		rootWorkload.Spec.Workspace, prefillPort)
	workload.Spec.Env[common.AtomDecodeEndpointEnv] = commonworkload.AtomServiceEndpoint(
		commonworkload.AtomRoleObjectName(rootWorkload.Name, common.AtomRoleDecode),
		rootWorkload.Spec.Workspace, decodePort)
	if role == common.AtomRoleRouter {
		if workload.Spec.Service == nil {
			workload.Spec.Service = atomClusterService(workload.Name, port)
		}
		workload.Spec.Service.TargetPort = port
	} else {
		workload.Spec.Service = atomClusterService(workload.Name, port)
		v1.SetLabel(workload, v1.ServiceNameLabel, workload.Name)
	}
	commonworkload.SetMainContainerViaTemplate(ctx, r.Client, workload)
	return workload
}

// atomReadinessPath returns the HTTP probe path of an Atom role.
func atomReadinessPath(role string) string {
	if role == common.AtomRoleRouter {
		return common.AtomReadinessPath
	}
	return common.AtomHealthPath
}

// publishesRoleIngress keeps Atom and SGLangRouter prefill and decode off the public Ingress.
// Role objects are Deployments and keep the root kind label. Other kinds are unchanged.
func publishesRoleIngress(workload *v1.Workload) bool {
	if !disaggregatedInferKind(workload) {
		return true
	}
	role := ""
	if workload.Spec.Env != nil {
		role = workload.Spec.Env[common.InferRoleEnv]
	}
	return role != common.AtomRolePrefill && role != common.AtomRoleDecode
}

// disaggregatedInferKind reports an Atom or SGLangRouter workload, including a rendered role Deployment.
func disaggregatedInferKind(workload *v1.Workload) bool {
	if workload == nil {
		return false
	}
	kind := workload.SpecKind()
	if kind == common.AtomKind || kind == common.SGLangRouterKind {
		return true
	}
	kind = v1.GetLabel(workload, v1.WorkloadKindLabel)
	return kind == common.AtomKind || kind == common.SGLangRouterKind
}

// sglangRouterEntryPoint substitutes the model-gateway prefill and decode URLs.
func sglangRouterEntryPoint(root *v1.Workload, prefillPort, decodePort int) string {
	index := commonworkload.AtomRoleIndex(common.AtomRoleRouter)
	command := commonworkload.DecodeEntryPoint(root.Spec.EntryPoints[index])
	prefill := commonworkload.AtomServiceEndpoint(
		commonworkload.AtomRoleObjectName(root.Name, common.AtomRolePrefill),
		root.Spec.Workspace, prefillPort)
	decode := commonworkload.AtomServiceEndpoint(
		commonworkload.AtomRoleObjectName(root.Name, common.AtomRoleDecode),
		root.Spec.Workspace, decodePort)
	command = strings.ReplaceAll(command, common.SGLangRouterPrefillToken, prefill)
	command = strings.ReplaceAll(command, common.SGLangRouterDecodeToken, decode)
	return stringutil.Base64Encode(command)
}

// atomClusterService returns a ClusterIP Service for one Atom role.
func atomClusterService(name string, port int) *v1.Service {
	return &v1.Service{
		Name:        name,
		Protocol:    corev1.ProtocolTCP,
		Port:        port,
		TargetPort:  port,
		ServiceType: corev1.ServiceTypeClusterIP,
		Extends: map[string]string{
			"maxUnavailable": common.DefaultMaxUnavailable,
			"maxSurge":       common.DefaultMaxMaxSurge,
		},
	}
}

// generateMeshNamePrefix strips '-' and '_' from displayName to produce a valid
// Monarch mesh name prefix (lowercase alphanumeric only).
func generateMeshNamePrefix(displayName string) string {
	r := strings.NewReplacer("-", "", "_", "")
	return r.Replace(displayName) + "mesh"
}

func generateServicePorts(specService *v1.Service) []corev1.ServicePort {
	return []corev1.ServicePort{{
		Protocol:   specService.Protocol,
		Port:       int32(specService.Port),
		TargetPort: intstr.IntOrString{IntVal: int32(specService.TargetPort)},
	}}
}

// servicePortsForWorkload publishes the role port and, for Atom prefill and
// decode, the Mooncake bootstrap port decode uses to reach prefill.
func servicePortsForWorkload(workload *v1.Workload, specService *v1.Service) []corev1.ServicePort {
	ports := generateServicePorts(specService)
	bootstrap, ok := atomBootstrapPort(workload)
	if !ok {
		return ports
	}
	ports[0].Name = "http"
	ports = append(ports, corev1.ServicePort{
		Name:       "bootstrap",
		Protocol:   corev1.ProtocolTCP,
		Port:       int32(bootstrap),
		TargetPort: intstr.FromInt(bootstrap),
	})
	return ports
}

// atomBootstrapPort returns the Mooncake bootstrap port of an Atom engine role.
func atomBootstrapPort(workload *v1.Workload) (int, bool) {
	if workload == nil || workload.Spec.Env == nil {
		return 0, false
	}
	role := workload.Spec.Env[common.InferRoleEnv]
	command := ""
	if len(workload.Spec.EntryPoints) > 0 {
		command = commonworkload.DecodeEntryPoint(workload.Spec.EntryPoints[0])
	}
	port := commonworkload.AtomBootstrapPort(command, role)
	if port == 0 {
		return 0, false
	}
	return port, true
}

// runnerScaleSetLabel names the scale set of an ephemeral runner. The runner controller writes it.
const runnerScaleSetLabel = "actions.github.com/scale-set-name"

// checkObjectOwner refuses the object found under the name of the workload unless its label names the workload, or the
// root workload of a component. An ephemeral runner that the runner controller created belongs to the workload when it is
// of the same scale set.
func checkObjectOwner(obj *unstructured.Unstructured, workload *v1.Workload) error {
	if v1.GetWorkloadId(obj) == getRootWorkloadId(workload) {
		return nil
	}
	if scaleSet := obj.GetLabels()[runnerScaleSetLabel]; commonworkload.IsCICDEphemeralRunner(workload) &&
		scaleSet != "" && scaleSet == workload.GetEnv(common.ScaleRunnerSetID) {
		return nil
	}
	return commonerrors.NewInternalError(fmt.Sprintf("the name %s is taken by a %s that is not of this workload",
		obj.GetName(), obj.GetKind()))
}

// checkK8sServiceOwner verifies that the workload owns the data-plane Service.
// Missing WorkloadIdLabel uses the legacy Service-name ownership convention.
func checkK8sServiceOwner(svc *corev1.Service, workload *v1.Workload) error {
	owner := commonworkload.GetK8sServiceOwner(svc)
	if owner != workload.Name {
		return fmt.Errorf("service name %s is already used by workload %s", svc.Name, owner)
	}
	return nil
}

// deleteServiceIfOwned deletes a Service only when the workload owns it.
func deleteServiceIfOwned(ctx context.Context, services corev1client.ServiceInterface,
	name string, workload *v1.Workload) error {
	if name == "" {
		return nil
	}
	service, err := services.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = checkK8sServiceOwner(service, workload); err != nil {
		return err
	}
	return client.IgnoreNotFound(services.Delete(ctx, name, metav1.DeleteOptions{}))
}

// rebindGeneratedServiceName scopes an inherited Service to a generated workload.
func rebindGeneratedServiceName(workload *v1.Workload) {
	if workload.Spec.Service == nil {
		v1.RemoveLabel(workload, v1.ServiceNameLabel)
		return
	}
	workload.Spec.Service.Name = workload.Name
	v1.SetLabel(workload, v1.ServiceNameLabel, workload.Name)
}

// buildServiceSelector composes the K8s Service selector for a workload.
// The default selector matches every pod owned by this workload via the
// SaFE-managed K8sObjectIdLabel. ExtraSelectors are user-supplied AND
// constraints layered on top — the typical use case is restricting the
// Service to one pod role inside a multi-pod workload (RayJob head only,
// PyTorchJob master only, etc.) so traffic isn't load-balanced to pods
// that don't actually listen on the target port.
//
// User-supplied keys MUST NOT override the workload-scoping label; if they
// collide, the SaFE-managed key wins.
//
// Special case for DynamoDeployment: the pods are produced by the upstream
// Dynamo Operator (DGD -> DCD -> Deployment -> Pod) and never carry SaFE's
// primus-safe.k8s.object.id label — the Operator stamps its own
// nvidia.com/dynamo-* labels instead. Use those for the selector and add
// component-type=Frontend so the Service only targets the HTTP-serving
// component (Worker / Planner / etc. listen on internal endpoints, not on
// the user-facing port the SaFE Service exposes).
func buildServiceSelector(workload *v1.Workload, specService *v1.Service) map[string]string {
	// DGD pods are owned by the Dynamo Operator; SaFE's k8s.object.id label
	// is on the DGD CR, not the pods, so use the operator's own labels.
	if commonworkload.IsDynamoDeployment(workload) {
		selector := make(map[string]string, 2+len(specService.ExtraSelectors))
		for k, v := range specService.ExtraSelectors {
			if k == common.DynamoOperatorGraphDeploymentNameLabel ||
				k == common.DynamoOperatorComponentTypeLabel {
				continue
			}
			selector[k] = v
		}
		selector[common.DynamoOperatorGraphDeploymentNameLabel] = workload.Name
		// Frontend is the only DGD service that listens on a user-facing
		// HTTP port; Worker / Prefill / Decode / Planner expose only
		// internal endpoints registered via the discovery backend.
		selector[common.DynamoOperatorComponentTypeLabel] = "Frontend"
		return selector
	}

	// InferaDeployment: pods are produced by the standalone Infera operator
	// (IDEP -> Deployment/LeaderWorkerSet -> Pod) and carry infera.amd.com/*
	// labels, NOT SaFE's primus-safe.k8s.object.id — same situation as Dynamo.
	// Select the pods running the server (the only process on the user-facing
	// HTTP port; workers/prefill/decode listen on internal endpoints registered
	// via the discovery backend). The operator marks them with the router
	// label, whether the server has its own pod or shares the worker pod.
	if commonworkload.IsInferaDeployment(workload) {
		selector := make(map[string]string, 2+len(specService.ExtraSelectors))
		for k, v := range specService.ExtraSelectors {
			if k == common.InferaOperatorDeploymentLabel ||
				k == common.InferaOperatorServiceLabel ||
				k == common.InferaOperatorRouterLabel {
				continue
			}
			selector[k] = v
		}
		selector[common.InferaOperatorDeploymentLabel] = workload.Name
		selector[common.InferaOperatorRouterLabel] = "true"
		return selector
	}

	selector := make(map[string]string, 1+len(specService.ExtraSelectors))
	for k, v := range specService.ExtraSelectors {
		if k == v1.K8sObjectIdLabel {
			continue
		}
		selector[k] = v
	}
	selector[v1.K8sObjectIdLabel] = workload.Name
	return selector
}

// shouldDispatch checks if a workload is ready to be dispatched.
func shouldDispatch(workload *v1.Workload) bool {
	if workload.IsEnd() {
		return false
	}
	if v1.IsWorkloadScheduled(workload) && !v1.IsWorkloadDispatched(workload) {
		return true
	}
	return false
}
