/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commoncluster "github.com/AMD-AIG-AIMA/SAFE/common/pkg/cluster"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/controller"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

const (
	ResourceAdd      = "add"
	ResourceDel      = "delete"
	ResourceUpdate   = "update"
	ResourceDeleting = "deleting"
)

type ResourceHandler controller.QueueHandler[*resourceMessage]

// ClusterClientSets manages informers and clients for Kubernetes resources in a specific cluster
// It handles resource events and synchronizes them between admin plane and data plane
type ClusterClientSets struct {
	ctx context.Context
	// cluster name
	name string
	// The k8s client used in admin plane
	adminClient client.Client
	// sets of k8s clients used in the data plane
	dataClientFactory *commonclient.ClientFactory
	// used to process Kubernetes resource events
	handler ResourceHandler
	// Informer cache for cluster resources e.g. Pod, Job, and Event.
	// Key is the GVK, value is the informer instance.
	// it is controlled by resource template
	resourceInformers *commonutils.ObjectManager
	// guards addResourceTemplate / delResourceTemplate against concurrent setup.
	templateMu sync.Mutex
}

// resourceInformer wraps a GenericInformer with context management for lifecycle control
type resourceInformer struct {
	informers.GenericInformer
	context  context.Context
	cancel   context.CancelFunc
	isExited bool
	// resource is the plural resource name the informer watches.
	resource string
}

// resourceMessage represents a resource event message containing details about the event
type resourceMessage struct {
	cluster    string
	name       string
	namespace  string
	uid        apitypes.UID
	gvk        schema.GroupVersionKind
	action     string
	workloadId string
	groupId    string
	// meshName is the Monarch mesh a pod belongs to. Mesh pods are not stamped
	// with a workload id; delete events still need this to find the workload.
	meshName string
	// dispatch count for this message — note that messages can be redelivered due to failover
	dispatchCount int
	workloadUid   string
	// phase is a pod's phase as read from the event's object: a pod deleted
	// after it ended is recorded as it ended (see markPodEnded).
	phase corev1.PodPhase
	// disruption is a pod's DisruptionTarget condition as read from the event's
	// object (see formatDisruptionTarget). A delete event is the last chance to
	// read it: once the pod is gone the informer cache no longer has it.
	disruption string
	// startTime is a pod's start time as a pod record holds it (see
	// podStartTime), "" when unset: a delete tells by it whether the pod is
	// later than the one a record of its name describes.
	startTime string
	// podReason is a pod's status.reason as read from the event's object.
	podReason string
	// deleteRequestedAt is when the deletion of a pod was requested, as read
	// from the event's object (see podDeleteRequestedAt); zero when it was not.
	deleteRequestedAt time.Time
	// goneAt is when the delete event of a pod arrived.
	goneAt time.Time
}

// newClusterClientSets creates and initializes a new ClusterClientSets instance.
func newClusterClientSets(ctx context.Context, cluster *v1.Cluster,
	adminClient client.Client, handler ResourceHandler) (*ClusterClientSets, error) {
	controlPlane := &cluster.Status.ControlPlaneStatus
	if controlPlane == nil {
		return nil, fmt.Errorf("controlPlane is empty")
	}
	endpoint, err := commoncluster.GetEndpoint(ctx, adminClient, cluster)
	if err != nil {
		return nil, err
	}
	clientFactory, err := commoncluster.NewClientFactoryForCluster(ctx, adminClient, cluster,
		commonclient.EnableDynamicInformer)
	if err != nil {
		return nil, err
	}
	klog.Infof("create cluster client sets, cluster: %s, endpoint: %s, selected: %s",
		cluster.Name, endpoint, clientFactory.Endpoint())
	jmmetrics.SetClusterClient(cluster.Name, clientFactory.Endpoint(), clientFactory.IsValid())
	return &ClusterClientSets{
		ctx:               ctx,
		name:              cluster.Name,
		adminClient:       adminClient,
		dataClientFactory: clientFactory,
		handler:           handler,
		resourceInformers: commonutils.NewObjectManager(),
	}, nil
}

func (r *ClusterClientSets) SetName(name string) {
	r.name = name
}

func (r *ClusterClientSets) SetClientFactory(factory *commonclient.ClientFactory) {
	r.dataClientFactory = factory
}

// ClientFactory returns the data plane client factory.
func (r *ClusterClientSets) ClientFactory() *commonclient.ClientFactory {
	return r.dataClientFactory
}

// GetResourceInformer retrieves the resource informer for a given GVK.
func (r *ClusterClientSets) GetResourceInformer(_ context.Context, gvk schema.GroupVersionKind) (informers.GenericInformer, error) {
	informer := r.getResourceInformer(gvk)
	if informer != nil {
		return informer.GenericInformer, nil
	}
	return nil, fmt.Errorf("failed to find informer, gvk: %v", gvk)
}

// getResourceInformer retrieves the internal resource informer for a given GVK.
func (r *ClusterClientSets) getResourceInformer(gvk schema.GroupVersionKind) *resourceInformer {
	obj, ok := r.resourceInformers.Get(gvk.String())
	if !ok {
		return nil
	}
	informer, ok := obj.(*resourceInformer)
	if !ok {
		return nil
	}
	return informer
}

// informerCount returns the number of running resource informers.
func (r *ClusterClientSets) informerCount() int {
	return r.resourceInformers.Len()
}

// needsInformerRetry reports whether any required resource template informer is still missing.
// Missing informers are retried periodically so CRDs installed after startup (e.g. Sandbox) can
// be picked up without restarting job-manager.
func (r *ClusterClientSets) needsInformerRetry(rtList *v1.ResourceTemplateList) bool {
	if rtList == nil || len(rtList.Items) == 0 {
		return false
	}
	for i := range rtList.Items {
		gvk := rtList.Items[i].ToSchemaGVK()
		if !r.resourceInformers.Has(gvk.String()) {
			return true
		}
	}
	return false
}

// addResourceTemplate adds a resource template and creates corresponding informer.
func (r *ClusterClientSets) addResourceTemplate(gvk schema.GroupVersionKind) error {
	r.templateMu.Lock()
	defer r.templateMu.Unlock()
	if r.resourceInformers.Has(gvk.String()) {
		return nil
	}
	// Resolve GVR against the data-plane cluster: the informer targets the data plane,
	// and the CRD may not be installed on the admin (management) cluster.
	mapper, err := r.dataClientFactory.Mapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		if apimeta.IsNoMatchError(err) {
			// CRD is not installed yet; retry on the next maintain cycle in case it is added later.
			klog.V(2).InfoS("resource template pending: CRD not installed on cluster",
				"cluster", r.name, "gvk", gvk)
			return nil
		}
		klog.ErrorS(err, "failed to do mapping", "cluster", r.name, "gvk", gvk)
		return err
	}
	ctx, cancel := context.WithCancel(r.ctx)

	resource := mapper.Resource.Resource
	informer := &resourceInformer{
		GenericInformer: r.dataClientFactory.DynamicSharedInformerFactory().ForResource(mapper.Resource),
		context:         ctx,
		cancel:          cancel,
		resource:        resource,
	}
	_, err = informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			r.noteInformerEvent(ctx, resource)
			r.handleResource(ctx, nil, obj, ResourceAdd)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			if !isResync(oldObj, newObj) {
				r.noteInformerEvent(ctx, resource)
			}
			r.handleResource(ctx, oldObj, newObj, ResourceUpdate)
		},
		DeleteFunc: func(obj interface{}) {
			r.noteInformerEvent(ctx, resource)
			r.handleResource(ctx, obj, obj, ResourceDel)
		},
	})
	if err != nil {
		klog.ErrorS(err, "failed to add event handler for resource informer",
			"cluster", r.name, "gvk", gvk)
		return err
	}
	if err = informer.Informer().SetWatchErrorHandler(r.watchErrorHandler(ctx, resource)); err != nil {
		klog.ErrorS(err, "failed to set watch error handler", "cluster", r.name, "gvk", gvk)
		return err
	}

	if r.resourceInformers.Add(gvk.String(), informer) == nil {
		informer.start()
		klog.Infof("start resource syncer, cluster: %s, gvr: %s, kind: %s",
			r.name, mapper.Resource.String(), gvk.Kind)
	}
	return nil
}

// watchErrorHandler counts the watch errors of the informer of resource, then
// lets commonclient.WatchErrorHandler decide whether the client is invalid.
// Once the informer is stopped (ctx is done) it records nothing, so a late
// error does not bring back the series of a removed informer or cluster.
func (r *ClusterClientSets) watchErrorHandler(ctx context.Context, resource string) cache.WatchErrorHandler {
	factory := r.dataClientFactory
	handle := commonclient.WatchErrorHandler(r.ctx, factory)
	return func(reflector *cache.Reflector, err error) {
		live := ctx.Err() == nil
		if live {
			jmmetrics.IncClusterWatchError(r.name, resource)
		}
		handle(reflector, err)
		if live && factory != nil {
			jmmetrics.SetClusterClientValid(r.name, factory.IsValid())
		}
	}
}

// noteInformerEvent records that the informer of resource delivered an event,
// unless the informer is stopped (ctx is done) and the event is a late one.
func (r *ClusterClientSets) noteInformerEvent(ctx context.Context, resource string) {
	if ctx.Err() != nil {
		return
	}
	jmmetrics.SetClusterInformerLastEvent(r.name, resource, time.Now())
}

// isResync reports whether an update event is a resync of the cache rather
// than a change the watch delivered: the object's resourceVersion is unchanged.
func isResync(oldObj, newObj interface{}) bool {
	oldU, ok := toUnstructured(oldObj)
	if !ok {
		return false
	}
	newU, ok := toUnstructured(newObj)
	return ok && oldU.GetResourceVersion() != "" && oldU.GetResourceVersion() == newU.GetResourceVersion()
}

// toUnstructured extracts an unstructured object from an informer event payload.
// Relist-driven delete events arrive as cache.DeletedFinalStateUnknown tombstones.
func toUnstructured(obj interface{}) (*unstructured.Unstructured, bool) {
	if obj == nil {
		return nil, false
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	return u, ok
}

// handleResource processes resource events (add, update, delete).
func (r *ClusterClientSets) handleResource(_ context.Context, oldObj, newObj interface{}, action string) {
	newUnstructured, ok := toUnstructured(newObj)
	if !ok {
		if action == ResourceDel {
			klog.InfoS("ignored delete event with unsupported object type",
				"cluster", r.name, "type", fmt.Sprintf("%T", newObj))
		}
		return
	}
	if newUnstructured.GroupVersionKind().Kind == eventKind && action != ResourceDel {
		r.resyncPodOfScaleUpEvent(newUnstructured)
	}
	msg := &resourceMessage{
		cluster:       r.name,
		name:          newUnstructured.GetName(),
		namespace:     newUnstructured.GetNamespace(),
		uid:           newUnstructured.GetUID(),
		gvk:           newUnstructured.GroupVersionKind(),
		action:        action,
		dispatchCount: 0,
		workloadUid:   v1.GetLabel(newUnstructured, v1.WorkloadUidLabel),
	}
	if msg.action != ResourceDel && !newUnstructured.GetDeletionTimestamp().IsZero() {
		msg.action = ResourceDeleting
	}

	msg.workloadId = v1.GetWorkloadId(newUnstructured)
	msg.meshName = newUnstructured.GetLabels()[monarchMeshLabel]
	if msg.workloadId == "" && msg.meshName == "" {
		if oldUnstructured, ok := toUnstructured(oldObj); ok {
			msg.workloadId = v1.GetWorkloadId(oldUnstructured)
			msg.meshName = oldUnstructured.GetLabels()[monarchMeshLabel]
			if msg.workloadUid == "" {
				msg.workloadUid = v1.GetLabel(oldUnstructured, v1.WorkloadUidLabel)
			}
		}
	}
	// Only resources dispatched by this system are currently synchronized; others are ignored.
	// Mesh pods carry no workload id; the mesh name is enough to accept the event.
	if msg.workloadId == "" && msg.meshName == "" {
		return
	}
	if strCount := newUnstructured.GetLabels()[v1.WorkloadDispatchCntLabel]; strCount != "" {
		if n, err := strconv.Atoi(strCount); err == nil {
			msg.dispatchCount = n
		}
	}
	msg.groupId = v1.GetGroupId(newUnstructured)
	if msg.gvk.Kind == common.PodKind {
		msg.phase = podPhaseOf(newUnstructured)
		msg.disruption = disruptionTargetOf(newUnstructured)
		msg.startTime = podStartTimeOf(newUnstructured)
		msg.podReason = podReasonOf(newUnstructured)
		msg.deleteRequestedAt = podDeleteRequestedAt(newUnstructured)
		if msg.action == ResourceDel {
			msg.goneAt = time.Now()
		}
	}

	switch msg.action {
	case ResourceAdd:
		klog.Infof("object: %s/%s is created, uid: %s, kind: %s, generation: %d, workload: %s, dispatch.cnt: %d",
			newUnstructured.GetNamespace(), newUnstructured.GetName(), newUnstructured.GetUID(),
			msg.gvk.Kind, newUnstructured.GetGeneration(), msg.workloadId, msg.dispatchCount)
	case ResourceDel:
		if oldUnstructured, ok := toUnstructured(oldObj); ok {
			klog.Infof("object: %s/%s is deleted, uid: %s, kind: %s, generation: %d, workload: %s, dispatch.cnt: %d",
				oldUnstructured.GetNamespace(), oldUnstructured.GetName(), oldUnstructured.GetUID(),
				msg.gvk.Kind, oldUnstructured.GetGeneration(), msg.workloadId, msg.dispatchCount)
		}
	}
	r.syncGithubAnnotations(newUnstructured)

	r.handler(msg)
}

// eventKind is the core Event kind; the "event" resource template watches it.
const eventKind = "Event"

// resyncPodOfScaleUpEvent re-delivers the Pod an autoscaler's scale-up decision
// is about, so the wait reason on its workload (externalWaitingMessage) is
// rebuilt as soon as the decision is made. The decision is an Event and nothing
// else: the Pod itself does not change when a node is bought for it (or refused),
// and a gated Pod is never touched by kube-scheduler again, so without this the
// workload keeps whatever was true when the Pod last changed.
func (r *ClusterClientSets) resyncPodOfScaleUpEvent(event *unstructured.Unstructured) {
	reason, _, _ := unstructured.NestedString(event.Object, "reason")
	if !isScaleUpDecisionReason(reason) {
		return
	}
	kind, _, _ := unstructured.NestedString(event.Object, "involvedObject", "kind")
	name, _, _ := unstructured.NestedString(event.Object, "involvedObject", "name")
	namespace, _, _ := unstructured.NestedString(event.Object, "involvedObject", "namespace")
	uid, _, _ := unstructured.NestedString(event.Object, "involvedObject", "uid")
	if kind != common.PodKind || name == "" || namespace == "" {
		return
	}
	informer := r.getResourceInformer(podResourceGVK)
	if informer == nil {
		return
	}
	pod, err := jobutils.GetObjectByInformer(informer.GenericInformer, name, namespace)
	if err != nil || pod == nil {
		return
	}
	// An Event outlives its Pod: one about an earlier Pod of the same name says
	// nothing about this one.
	if uid != "" && string(pod.GetUID()) != uid {
		return
	}
	r.handleResource(r.ctx, nil, pod, ResourceUpdate)
}

// syncGithubAnnotations copies GitHub workflow metadata from the remote
// EphemeralRunner's status fields to the admin-plane Workload CRD annotations.
//
// EphemeralRunner status fields (set by ARC when job is assigned):
//   - status.workflowRunId
//   - status.jobId
//   - status.jobDisplayName
//   - status.jobRepositoryName
//   - status.jobWorkflowRef
//
// These are written as annotations on the Workload CRD so that
// resource-manager can read them without accessing remote clusters.
func (r *ClusterClientSets) syncGithubAnnotations(newObj *unstructured.Unstructured) {
	if newObj.GroupVersionKind().Kind != common.CICDEphemeralRunnerKind {
		return
	}

	workloadID := v1.GetWorkloadId(newObj)
	if workloadID == "" {
		return
	}

	toSync := make(map[string]string)

	if v, ok, _ := unstructured.NestedInt64(newObj.Object, "status", "workflowRunId"); ok && v > 0 {
		toSync["actions.github.com/run-id"] = fmt.Sprint(v)
	}
	if v, ok, _ := unstructured.NestedInt64(newObj.Object, "status", "jobId"); ok && v > 0 {
		toSync["actions.github.com/job-id"] = fmt.Sprint(v)
	}
	if v, ok, _ := unstructured.NestedString(newObj.Object, "status", "jobDisplayName"); ok && v != "" {
		toSync["actions.github.com/workflow"] = v
	}
	if v, ok, _ := unstructured.NestedString(newObj.Object, "status", "jobRepositoryName"); ok && v != "" {
		toSync["actions.github.com/repository"] = v
	}
	if v, ok, _ := unstructured.NestedString(newObj.Object, "status", "jobWorkflowRef"); ok && v != "" {
		toSync["actions.github.com/workflow-ref"] = v
	}

	if len(toSync) == 0 {
		return
	}

	ctx := context.Background()
	wl := &v1.Workload{}
	if err := r.adminClient.Get(ctx, client.ObjectKey{
		Namespace: common.PrimusSafeNamespace,
		Name:      workloadID,
	}, wl); err != nil {
		klog.V(2).Infof("[github-sync] cannot get workload %s: %v", workloadID, err)
		return
	}

	existing := wl.GetAnnotations()
	if len(existing) == 0 {
		existing = make(map[string]string)
	}

	// Collect only the annotations that actually change.
	delta := map[string]any{}
	for k, v := range toSync {
		if existing[k] != v {
			delta[k] = v
		}
	}
	if len(delta) == 0 {
		return
	}

	// Patch only the changed annotation keys with a resourceVersion-guarded JSON
	// merge patch (same pattern as scheduler.updateStatus): a stale copy conflicts
	// instead of clobbering a concurrent spec/status write via a full-object Update.
	patchObj := map[string]any{
		"metadata": map[string]any{
			"resourceVersion": wl.ResourceVersion,
			"annotations":     delta,
		},
	}
	p := jsonutils.MarshalSilently(patchObj)
	if err := r.adminClient.Patch(ctx, wl, client.RawPatch(apitypes.MergePatchType, p)); err != nil {
		klog.V(1).Infof("[github-sync] patch workload %s annotations: %v", workloadID, err)
		return
	}

	klog.Infof("[github-sync] synced github metadata to workload %s: run-id=%s repo=%s",
		workloadID, toSync["actions.github.com/run-id"], toSync["actions.github.com/repository"])
}

// delResourceTemplate removes a resource template and its corresponding informer.
func (r *ClusterClientSets) delResourceTemplate(gvk schema.GroupVersionKind) {
	r.templateMu.Lock()
	defer r.templateMu.Unlock()
	informer := r.getResourceInformer(gvk)
	if err := r.resourceInformers.Delete(gvk.String()); err != nil {
		klog.ErrorS(err, "failed to delete resource informer", "gvk", gvk)
	}
	// After the informer is stopped, so a late event cannot record again.
	if informer != nil {
		jmmetrics.DeleteClusterResourceSeries(r.name, informer.resource)
	}
	klog.Infof("delete resource informer, cluster: %s, gvk: %s", r.name, gvk.String())
}

// Release cleans up all resources associated with the ClusterClientSets.
// it implements the interface of commonutils.Object.
func (r *ClusterClientSets) Release() error {
	r.resourceInformers.Clear()
	return nil
}

// start begins running the informer in a separate goroutine.
func (r *resourceInformer) start() {
	go r.Informer().Run(r.context.Done())
}

// Release cleans up resources associated with the resourceInformer.
func (r *resourceInformer) Release() error {
	if r.isExited {
		return nil
	}
	r.cancel()
	r.isExited = true
	return nil
}

// needsClientFactoryRefresh reports whether the data-plane client factory should be rebuilt.
func (r *ClusterClientSets) needsClientFactoryRefresh(ctx context.Context, cluster *v1.Cluster,
	adminClient client.Client) bool {
	if r.dataClientFactory == nil || !r.dataClientFactory.IsValid() {
		return true
	}
	return commoncluster.ClientFactoryNeedsRefresh(ctx, adminClient, cluster, r.dataClientFactory)
}

// recreateClientFactory rebuilds the data-plane client and clears informers.
func (r *ClusterClientSets) recreateClientFactory(ctx context.Context, cluster *v1.Cluster,
	adminClient client.Client) error {
	if r.dataClientFactory != nil {
		_ = r.dataClientFactory.Release()
	}
	factory, err := commoncluster.NewClientFactoryForCluster(ctx, adminClient, cluster,
		commonclient.EnableDynamicInformer)
	if err != nil {
		return err
	}
	r.dataClientFactory = factory
	r.resourceInformers.Clear()
	jmmetrics.SetClusterClient(r.name, factory.Endpoint(), factory.IsValid())
	klog.Infof("recreated cluster client factory, cluster: %s, endpoint: %s", r.name, factory.Endpoint())
	return nil
}

// GetClusterClientSets retrieves a ClusterClientSets by name from the ObjectManager.
func GetClusterClientSets(managers *commonutils.ObjectManager, name string) (*ClusterClientSets, error) {
	obj, ok := managers.Get(name)
	if !ok {
		return nil, fmt.Errorf("failed to get cluster clientSet, name: %s", name)
	}
	clientSets, ok := obj.(*ClusterClientSets)
	if !ok {
		return nil, fmt.Errorf("failed to get cluster clientSet, name: %s", name)
	}
	return clientSets, nil
}
