/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"k8s.io/utils/ptr"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonquantity "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonquota "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/floatutil"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	DefaultEphemeralStorage    = "50Gi"
	DefaultInitialDelaySeconds = 600
	DefaultPeriodSeconds       = 3
	DefaultFailureThreshold    = 3
	DefaultMaxFailover         = 50

	ResourcesEnv  = "RESOURCES"
	ImageEnv      = "IMAGE"
	EntrypointEnv = "ENTRYPOINT"
)

// AddWorkloadWebhook registers the workload validation and mutation webhooks.
func AddWorkloadWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateMutatePath(v1.WorkloadKind), &webhook.Admission{Handler: &WorkloadMutator{
		Client:       mgr.GetClient(),
		secretReader: mgr.GetAPIReader(),
		decoder:      decoder,
	}})
	(*server).Register(generateValidatePath(v1.WorkloadKind), &webhook.Admission{Handler: &WorkloadValidator{
		Client:       mgr.GetClient(),
		secretReader: mgr.GetAPIReader(),
		decoder:      decoder,
	}})
}

// WorkloadMutator handles mutation logic for Workload resources on create and update.
type WorkloadMutator struct {
	client.Client
	secretReader client.Reader
	decoder      admission.Decoder
}

// Handle processes workload admission requests and applies mutations on create and update.
func (m *WorkloadMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation == admissionv1.Delete {
		return admission.Allowed("")
	}
	workload := &v1.Workload{}
	var err error
	if err = m.decoder.Decode(req, workload); err != nil {
		return handleError(v1.WorkloadKind, err)
	}
	if !workload.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}

	switch req.Operation {
	case admissionv1.Create:
		err = m.mutateOnCreation(ctx, workload)
		if err == nil && isSandboxCreator(req) {
			mutateSandboxStop(nil, workload)
		}
	case admissionv1.Update:
		oldObj := &v1.Workload{}
		if m.decoder.DecodeRaw(req.OldObject, oldObj) == nil {
			err = m.mutateOnUpdate(ctx, oldObj, workload)
			if err == nil && isSandboxCreator(req) {
				mutateSandboxStop(oldObj, workload)
			}
		}
	}
	if err != nil {
		return handleError(v1.WorkloadKind, err)
	}
	data, err := json.Marshal(workload)
	if err != nil {
		return handleError(v1.WorkloadKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, data)
}

// mutateOnCreation applies default values and normalizations during creation.
func (m *WorkloadMutator) mutateOnCreation(ctx context.Context, workload *v1.Workload) error {
	workspace, _ := getWorkspace(ctx, m.Client, workload.Spec.Workspace)
	m.mutateGvk(workload)
	m.mutateMeta(ctx, workload, workspace)
	if err := m.mutateNodeVolumes(ctx, workload); err != nil {
		return err
	}
	if err := m.mutateCICDChildDockerInPod(ctx, workload); err != nil {
		return err
	}
	m.mutateTTLSeconds(workload)
	if err := m.mutateCommon(ctx, nil, workload, workspace); err != nil {
		return err
	}
	if err := m.mutateTimeout(ctx, workload, workspace); err != nil {
		return err
	}
	m.mutateModelPrewarmDir(ctx, workload)
	mutateStatusOffload(workload)
	return nil
}

// sandboxIDLabel names the Agent Sandbox that created a Workload.
const sandboxIDLabel = "agent-sandbox.io/sandbox-id"

// mutateStatusOffload stamps the status-offload marker so only workloads created by this version
// store large status fields in DB; pre-existing workloads stay on etcd. An Agent Sandbox Workload
// keeps its pods in status, where the sandbox control plane reads them.
func mutateStatusOffload(workload *v1.Workload) {
	if _, ok := workload.Labels[sandboxIDLabel]; ok {
		return
	}
	v1.SetAnnotation(workload, v1.WorkloadStatusOffloadAnnotation, v1.TrueStr)
}

// mutateOnUpdate applies mutations during updates.
func (m *WorkloadMutator) mutateOnUpdate(ctx context.Context, oldWorkload, newWorkload *v1.Workload) error {
	if commonworkload.IsCICD(newWorkload) && reflect.DeepEqual(oldWorkload.Spec, newWorkload.Spec) {
		return m.mutateCICDProxyOptIn(ctx, oldWorkload, newWorkload)
	}
	workspace, _ := getWorkspace(ctx, m.Client, newWorkload.Spec.Workspace)
	if err := m.mutateCommon(ctx, oldWorkload, newWorkload, workspace); err != nil {
		return err
	}
	keepModelPrewarmDir(oldWorkload, newWorkload)
	rememberRunningResources(oldWorkload, newWorkload)
	return nil
}

// rememberRunningResources keeps the resource list that is still running when a
// scheduled workload changes size. A later change keeps the original list until
// the dispatcher admits the new size.
func rememberRunningResources(oldWorkload, newWorkload *v1.Workload) {
	if oldWorkload == nil || newWorkload == nil || !v1.IsWorkloadScheduled(oldWorkload) {
		return
	}
	if reflect.DeepEqual(oldWorkload.Spec.Resources, newWorkload.Spec.Resources) {
		return
	}
	if previous := v1.GetAnnotation(oldWorkload, v1.QosRunningResourcesAnnotation); previous != "" {
		v1.SetAnnotation(newWorkload, v1.QosRunningResourcesAnnotation, previous)
		return
	}
	encoded, err := json.Marshal(oldWorkload.Spec.Resources)
	if err != nil {
		return
	}
	v1.SetAnnotation(newWorkload, v1.QosRunningResourcesAnnotation, string(encoded))
}

// mutateCommon normalizes resources, hostpath, priority, image, entry point, host network and so on
func (m *WorkloadMutator) mutateCommon(ctx context.Context, oldWorkload, newWorkload *v1.Workload, workspace *v1.Workspace) error {
	m.mutateResources(ctx, newWorkload, workspace)

	switch newWorkload.SpecKind() {
	case common.DeploymentKind, common.StatefulSetKind:
		m.mutateDeployment(newWorkload)
	case common.AuthoringKind:
		m.mutateAuthoring(newWorkload)
	case common.CICDScaleRunnerSetKind:
		m.mutateCICDScaleSet(newWorkload)
	case common.CICDGithubRunnerKind:
		m.mutateGithubRunner(newWorkload)
	case common.MonarchJob:
		m.mutateMonarchJob(newWorkload)
	case common.RayJobKind:
		m.mutateRayJob(newWorkload)
	case common.TorchFTKind:
		m.mutateTorchFT(newWorkload)
	case common.SandboxKind:
		m.mutateSandbox(newWorkload)
	case common.DynamoDeploymentKind:
		m.mutateDynamoDeployment(newWorkload)
	case common.InferaDeploymentKind:
		m.mutateInferaDeployment(newWorkload)
	case common.AtomKind, common.SGLangRouterKind:
		m.mutateAtom(newWorkload)
	}
	m.mutateHostPath(newWorkload, workspace)
	m.mutatePriority(newWorkload)
	m.mutateImages(newWorkload)
	m.mutateEntryPoints(newWorkload)
	if err := m.mutateEnv(oldWorkload, newWorkload); err != nil {
		return err
	}
	if err := m.mutateCICDProxyOptIn(ctx, oldWorkload, newWorkload); err != nil {
		return err
	}
	m.mutateMaxRetry(newWorkload)
	m.mutateRdmaResource(ctx, newWorkload)
	m.mutateCustomerLabels(newWorkload)
	m.mutateCronJobs(newWorkload)
	m.mutateHealthCheck(newWorkload)
	m.mutateService(oldWorkload, newWorkload)
	m.mutateSecrets(ctx, newWorkload, workspace)
	m.mutateStickNodes(ctx, newWorkload, workspace)
	m.mutateExternalTolerateAll(newWorkload, workspace)
	return nil
}

// mutateExternalTolerateAll clears isTolerateAll on external workspaces. A Exists-without-key
// toleration would admit unhealthy / booking / out-of-service nodes on the provider's VK path;
// the request is accepted and forced false rather than rejected (R4).
func (m *WorkloadMutator) mutateExternalTolerateAll(workload *v1.Workload, workspace *v1.Workspace) {
	if workspace == nil || !v1.IsExternalWorkspace(workspace) {
		return
	}
	if workload.Spec.IsTolerateAll {
		workload.Spec.IsTolerateAll = false
	}
}

// mutateMeta sets normalized name, ownership, labels, main container and finalizer.
func (m *WorkloadMutator) mutateMeta(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) {
	if workload.Name != "" {
		workload.Name = stringutil.NormalizeName(workload.Name)
	}

	m.mutateOwnerReference(ctx, workload, workspace)
	if workspace != nil {
		v1.SetLabel(workload, v1.ClusterIdLabel, workspace.Spec.Cluster)
		v1.SetLabel(workload, v1.NodeFlavorIdLabel, workspace.Spec.NodeFlavor)
		// Preemption stays off on the external path regardless of the workspace setting.
		// Marking a victim preempted only records an intent here; the devices come back
		// when the provider has stopped the task and verified its cleanup, so the freed
		// capacity the preemptor was admitted against would not exist yet. It can be
		// enabled once stop and cleanup are closed end to end with the provider.
		if workspace.Spec.EnablePreempt && !v1.IsExternalWorkspace(workspace) {
			v1.SetAnnotation(workload, v1.WorkloadEnablePreemptAnnotation, v1.TrueStr)
		}
	}

	if val := workload.GetEnv(common.ScaleRunnerID); val != "" {
		v1.SetLabel(workload, v1.CICDScaleRunnerIdLabel, val)
	}
	v1.SetLabel(workload, v1.WorkspaceIdLabel, workload.Spec.Workspace)
	v1.SetLabel(workload, v1.WorkloadKindLabel, workload.Spec.Kind)
	v1.SetLabel(workload, v1.WorkloadIdLabel, workload.Name)
	if v1.GetUserName(workload) == "" {
		v1.SetAnnotation(workload, v1.UserNameAnnotation, v1.GetUserId(workload))
	}
	m.mutateUserAccount(ctx, workload)
	m.mutateEphemeralRunnerWorkspaceStorage(ctx, workload)
	if !v1.HasAnnotation(workload, v1.UseWorkspaceStorageAnnotation) {
		v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	}
	v1.SetLabel(workload, v1.UserNameMd5Label, stringutil.MD5(v1.GetUserName(workload)))
	commonworkload.SetMainContainerViaTemplate(ctx, m.Client, workload)
	controllerutil.AddFinalizer(workload, v1.WorkloadFinalizer)
}

// mutateEphemeralRunnerWorkspaceStorage makes an EphemeralRunner use the workspace
// storage setting of the AutoscalingRunnerSet that owns it. The runner-proxy creates
// these children through the apiserver without the field, so the request default
// (true) would otherwise mount the workspace volume into every CI job even when the
// scale set was created with useWorkspaceStorage=false. The parent is resolved through
// the controller reference set by mutateOwnerReference and checked for kind, UID,
// workspace and cluster, the same way the dispatcher resolves it. When the parent
// cannot be resolved or carries no setting, the child keeps what it already has.
func (m *WorkloadMutator) mutateEphemeralRunnerWorkspaceStorage(ctx context.Context, workload *v1.Workload) {
	if !commonworkload.IsCICDEphemeralRunner(workload) {
		return
	}
	parent, err := commonworkload.ResolveCICDProxySource(ctx, m.Client, workload)
	if err != nil || parent == nil {
		if err != nil {
			klog.ErrorS(err, "failed to resolve the scale set of the ephemeral runner",
				"workload", workload.Name)
		}
		return
	}
	if !v1.HasAnnotation(parent, v1.UseWorkspaceStorageAnnotation) {
		return
	}
	v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation,
		strconv.FormatBool(v1.IsEnableWorkspaceStorage(parent)))
}

// mutateNodeVolumes keeps the node paths of the template, /var/log among them, out of the workloads of an isolated
// user: they hold the logs of the other workloads on the node.
func (m *WorkloadMutator) mutateNodeVolumes(ctx context.Context, workload *v1.Workload) error {
	userId := v1.GetUserId(workload)
	if userId == "" {
		return nil
	}
	user := &v1.User{}
	if err := client.IgnoreNotFound(m.Get(ctx, types.NamespacedName{Name: userId}, user)); err != nil {
		return fmt.Errorf("failed to read the user %s of the workload: %w", userId, err)
	}
	if commonuser.ReplacesBaseRoles(user.Spec.Roles) {
		v1.SetAnnotation(workload, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	}
	return nil
}

// mutateUserAccount stamps the submitter account from the User CR preferred name.
// Client-supplied values are overwritten or cleared so the annotation always
// reflects the authenticated user, never user input.
func (m *WorkloadMutator) mutateUserAccount(ctx context.Context, workload *v1.Workload) {
	userId := v1.GetUserId(workload)
	if userId == "" {
		v1.RemoveAnnotation(workload, v1.UserAccountAnnotation)
		return
	}
	user := &v1.User{}
	if err := m.Get(ctx, types.NamespacedName{Name: userId}, user); err != nil {
		v1.RemoveAnnotation(workload, v1.UserAccountAnnotation)
		return
	}
	ntid := v1.NtidFromPreferredName(v1.GetAnnotation(user, v1.UserPreferredNameAnnotation))
	if ntid == "" {
		v1.RemoveAnnotation(workload, v1.UserAccountAnnotation)
		return
	}
	v1.SetAnnotation(workload, v1.UserAccountAnnotation, ntid)
}

func (m *WorkloadMutator) mutateOwnerReference(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) {
	if v1.HasLabel(workload, v1.OwnerLabel) {
		return
	}
	var err error
	switch workload.SpecKind() {
	case common.CICDEphemeralRunnerKind:
		scaleRunnerSetId := workload.GetEnv(common.ScaleRunnerSetID)
		if scaleRunnerSetId == "" {
			break
		}
		scaleRunnerSetWorkload := &v1.Workload{}
		if err = m.Get(ctx, client.ObjectKey{Name: scaleRunnerSetId}, scaleRunnerSetWorkload); err == nil {
			if !commonutils.HasOwnerReferences(workload, scaleRunnerSetId) {
				err = controllerutil.SetControllerReference(scaleRunnerSetWorkload, workload, m.Client.Scheme())
			}
			v1.SetAnnotation(workload, v1.CICDScaleSetIdAnnotation, scaleRunnerSetWorkload.Status.RunnerScaleSetId)
		}
	case common.UnifiedJobKind:
		scaleRunnerId := workload.GetEnv(common.ScaleRunnerID)
		if scaleRunnerId == "" {
			break
		}
		labelSelector := labels.SelectorFromSet(map[string]string{
			v1.WorkloadKindLabel: common.CICDEphemeralRunnerKind, v1.CICDScaleRunnerIdLabel: scaleRunnerId})
		scaleRunnerWorkloads := &v1.WorkloadList{}
		if err = m.List(ctx, scaleRunnerWorkloads, &client.ListOptions{LabelSelector: labelSelector}); err == nil {
			if len(scaleRunnerWorkloads.Items) > 0 && !commonutils.HasOwnerReferences(workload, scaleRunnerWorkloads.Items[0].Name) {
				err = controllerutil.SetControllerReference(&scaleRunnerWorkloads.Items[0], workload, m.Client.Scheme())
			}
		}
	default:
		if len(workload.GetFinalizers()) == 0 && workspace != nil {
			err = controllerutil.SetControllerReference(workspace, workload, m.Client.Scheme())
		}
	}
	if err != nil {
		klog.ErrorS(err, "failed to SetControllerReference")
	}
}

// mutateGvk defaults kind/version and clears group.
func (m *WorkloadMutator) mutateGvk(workload *v1.Workload) {
	if workload.Spec.Kind == "" {
		workload.Spec.Kind = common.PytorchJobKind
	}
	if workload.Spec.Version == "" {
		workload.Spec.Version = common.DefaultVersion
	}
	// the group is not currently in use
	workload.Spec.Group = ""
}

// mutatePriority clamps priority within allowed bounds.
func (m *WorkloadMutator) mutatePriority(workload *v1.Workload) {
	if workload.Spec.Priority > common.HighPriorityInt {
		workload.Spec.Priority = common.HighPriorityInt
	} else if workload.Spec.Priority < common.LowPriorityInt {
		workload.Spec.Priority = common.LowPriorityInt
	}
}

// mutateResources sets GPU name, shared memory and default ephemeral storage.
func (m *WorkloadMutator) mutateResources(_ context.Context, workload *v1.Workload, workspace *v1.Workspace) error {
	newResources := make([]v1.WorkloadResource, 0, len(workload.Spec.Resources))
	for _, res := range workload.Spec.Resources {
		if res.Replica <= 0 {
			continue
		}
		if res.GPU == "0" {
			res.GPU = ""
		} else if res.GPU != "" && workspace != nil {
			res.GPUName = v1.GetGpuResourceName(workspace)
		}
		if res.SharedMemory == "" && res.Memory != "" {
			memQuantity, err := resource.ParseQuantity(res.Memory)
			if err == nil && memQuantity.Value() > 0 {
				shareMemQuantity := resource.NewQuantity(memQuantity.Value()/2, memQuantity.Format)
				if shareMemQuantity != nil {
					res.SharedMemory = shareMemQuantity.String()
				}
			}
		}
		if res.EphemeralStorage == "" {
			res.EphemeralStorage = DefaultEphemeralStorage
		}

		newResources = append(newResources, res)
	}
	workload.Spec.Resources = newResources
	return nil
}

// mutateHostPath removes hostPath duplicated by the workspace; workloads inherit workspace hostPath.
// Only the workspace volumes mounted into the workload are inherited, so a hostPath that duplicates
// a volume restricted to other scopes, or one that requires the workload/privileged grant the
// workload was not marked with, is kept (and judged as any other entry). A workload that turns workspace
// storage off mounts no workspace volume, so it inherits no hostPath.
func (m *WorkloadMutator) mutateHostPath(workload *v1.Workload, workspace *v1.Workspace) {
	if len(workload.Spec.Hostpath) == 0 {
		return
	}
	hostPathSet := sets.NewSet()
	storageOff := v1.GetAnnotation(workload, v1.UseWorkspaceStorageAnnotation) == "false"
	if workspace != nil && !storageOff {
		for i := range workspace.Spec.Volumes {
			vol := &workspace.Spec.Volumes[i]
			if vol.Type == v1.HOSTPATH && commonworkload.WorkspaceVolumeMountedInto(vol, workload) {
				hostPathSet.Insert(vol.HostPath)
			}
		}
	}
	hostPath := make([]string, 0, len(workload.Spec.Hostpath))
	for _, path := range workload.Spec.Hostpath {
		if !hostPathSet.Has(path) {
			hostPath = append(hostPath, path)
			hostPathSet.Insert(path)
		}
	}
	workload.Spec.Hostpath = hostPath
}

// mutateHealthCheck fills default probe timings for liveness/readiness.
func (m *WorkloadMutator) mutateHealthCheck(workload *v1.Workload) {
	if !commonworkload.IsApplication(workload) {
		workload.Spec.Readiness = nil
		workload.Spec.Liveness = nil
		return
	}
	if workload.Spec.Readiness != nil {
		mutateHealthCheck(workload.Spec.Readiness)
	}
	if workload.Spec.Liveness != nil {
		mutateHealthCheck(workload.Spec.Liveness)
	}
}

// mutateHealthCheck sets default initial delay, period and failures.
func mutateHealthCheck(field *v1.HealthCheck) {
	if field.InitialDelaySeconds == 0 {
		field.InitialDelaySeconds = DefaultInitialDelaySeconds
	}
	if field.PeriodSeconds == 0 {
		field.PeriodSeconds = DefaultPeriodSeconds
	}
	if field.FailureThreshold == 0 {
		field.FailureThreshold = DefaultFailureThreshold
	}
}

// mutateService normalizes Service settings and maintains its resolved name.
func (m *WorkloadMutator) mutateService(oldWorkload, workload *v1.Workload) {
	if workload.Spec.Service == nil {
		if oldWorkload == nil || oldWorkload.Spec.Service == nil || !v1.IsWorkloadDispatched(oldWorkload) {
			v1.RemoveLabel(workload, v1.ServiceNameLabel)
		}
		return
	}
	if workload.Spec.Service.Protocol != "" {
		workload.Spec.Service.Protocol = corev1.Protocol(strings.ToUpper(string(workload.Spec.Service.Protocol)))
	} else {
		workload.Spec.Service.Protocol = corev1.ProtocolTCP
	}
	if workload.Spec.Service.Port == 0 {
		workload.Spec.Service.Port = workload.Spec.Service.TargetPort
	}
	if workload.Spec.Service.Name != "" {
		workload.Spec.Service.Name = stringutil.NormalizeName(workload.Spec.Service.Name)
	} else if existing := v1.GetLabel(workload, v1.ServiceNameLabel); existing != "" {
		workload.Spec.Service.Name = existing
	} else {
		workload.Spec.Service.Name = workload.Name
	}
	if workload.Spec.Service.Name != "" {
		v1.SetLabel(workload, v1.ServiceNameLabel, workload.Spec.Service.Name)
	}
	if workload.Spec.Service.Extends == nil {
		workload.Spec.Service.Extends = make(map[string]string)
	}
	if _, ok := workload.Spec.Service.Extends["maxUnavailable"]; !ok {
		workload.Spec.Service.Extends["maxUnavailable"] = common.DefaultMaxUnavailable
	}
	if _, ok := workload.Spec.Service.Extends["maxSurge"]; !ok {
		workload.Spec.Service.Extends["maxSurge"] = common.DefaultMaxMaxSurge
	}
}

// mutateAtom disables retry and defaults the router Service to the router listen port.
func (m *WorkloadMutator) mutateAtom(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	workload.Spec.MaxRetry = 0
	workload.Spec.Dependencies = nil
	routerPort := commonworkload.AtomListenPort(0, commonworkload.AtomCommand(workload, common.AtomRoleRouter), common.AtomRoleRouter)
	if workload.Spec.Service == nil {
		workload.Spec.Service = &v1.Service{
			Protocol:    corev1.ProtocolTCP,
			Port:        routerPort,
			TargetPort:  routerPort,
			ServiceType: corev1.ServiceTypeClusterIP,
		}
		return
	}
	if workload.Spec.Service.TargetPort == 0 {
		workload.Spec.Service.TargetPort = routerPort
	}
}

// mutateDeployment resets supervision and rollout defaults for Deployments.
func (m *WorkloadMutator) mutateDeployment(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	workload.Spec.MaxRetry = 0
	workload.Spec.Dependencies = nil
}

// mutateAuthoring sets one-replica, entrypoint for Authoring.
func (m *WorkloadMutator) mutateAuthoring(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	workload.Spec.MaxRetry = 0
	if len(workload.Spec.Resources) > 0 {
		workload.Spec.Resources = workload.Spec.Resources[0:1]
		workload.Spec.Resources[0].Replica = 1
	}
	v1.SetAnnotation(workload, v1.WorkloadDisableFailoverAnnotation, v1.TrueStr)
	workload.Spec.EntryPoints = []string{stringutil.Base64Encode("tail -f /dev/null")}
	workload.Spec.Dependencies = nil
}

// mutateCICDScaleSet sets one-replica, disable Supervised for cicd.
func (m *WorkloadMutator) mutateCICDScaleSet(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	if len(workload.Spec.Resources) > 0 {
		workload.Spec.Resources = workload.Spec.Resources[0:1]
		workload.Spec.Resources[0].Replica = 1
	}
	workload.Spec.Dependencies = nil
}

// mutateGithubRunner disables supervision and keeps replica count for a runner pool.
func (m *WorkloadMutator) mutateGithubRunner(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	workload.Spec.MaxRetry = 0
	workload.Spec.Dependencies = nil
	v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	if len(workload.Spec.Resources) > 1 {
		workload.Spec.Resources = workload.Spec.Resources[0:1]
	}
	if len(workload.Spec.EntryPoints) == 0 {
		workload.Spec.EntryPoints = []string{commonworkload.GithubRunnerStartScript()}
	}
}

// mutateMonarchJob sets no-retry, disable Supervised
func (m *WorkloadMutator) mutateMonarchJob(workload *v1.Workload) {
	if len(workload.Spec.Resources) > 0 {
		workload.Spec.Resources[0].Replica = 1
	}
	m.mutateTorchFT(workload)
}

func (m *WorkloadMutator) mutateTorchFT(workload *v1.Workload) {
	group, _ := commonworkload.GetReplicaCount(workload, common.ReplicaCount)
	_, err := commonworkload.GetReplicaCount(workload, common.MaxReplicaCount)
	if err != nil {
		workload.Spec.Env[common.MaxReplicaCount] = strconv.Itoa(group)
	}
	_, err = commonworkload.GetReplicaCount(workload, common.MinReplicaCount)
	if err != nil {
		workload.Spec.Env[common.MinReplicaCount] = "1"
	}
	v1.SetAnnotation(workload, v1.WorkloadDisableFailoverAnnotation, v1.TrueStr)
}

func (m *WorkloadMutator) mutateSandbox(workload *v1.Workload) {
	workload.Spec.IsSupervised = false
	if len(workload.Spec.Resources) > 0 {
		workload.Spec.Resources = workload.Spec.Resources[0:1]
		workload.Spec.Resources[0].Replica = 1
	}
	v1.SetAnnotation(workload, v1.WorkloadDisableFailoverAnnotation, v1.TrueStr)
	workload.Spec.Dependencies = nil
}

// mutateDynamoDeployment normalizes DynamoDeployment workloads.
// It sets default dynamo annotations (backend-framework, kv-transfer-backend,
// service-roles inference) and injects the shared NATS / discovery / namespace
// envs that every dynamo pod consumes. Role-specific envs (e.g. SGLANG
// disaggregation flags, frontend HTTP port) and entrypoint command lines are
// injected later by the dispatcher's normalizeDynamoDGD step, because the
// SaFE WorkloadSpec only carries a single global Env map and the
// per-Resources Envs field does not exist.
func (m *WorkloadMutator) mutateDynamoDeployment(workload *v1.Workload) {
	if v1.GetAnnotation(workload, v1.DynamoBackendFrameworkAnnotation) == "" {
		v1.SetAnnotation(workload, v1.DynamoBackendFrameworkAnnotation,
			common.DynamoDefaultBackendFramework)
	}
	if v1.GetAnnotation(workload, v1.DynamoKVTransferBackendAnnotation) == "" {
		v1.SetAnnotation(workload, v1.DynamoKVTransferBackendAnnotation,
			common.DynamoDefaultKVBackend)
	}
	// Inference covers the two most common shapes (2/3 resources). Other
	// counts require an explicit annotation; the validator enforces this.
	if v1.GetAnnotation(workload, v1.DynamoServiceRolesAnnotation) == "" {
		if roles := commonworkload.GetDynamoServiceRoles(workload); len(roles) > 0 {
			v1.SetAnnotation(workload, v1.DynamoServiceRolesAnnotation,
				strings.Join(roles, ","))
		}
	}
	if workload.Spec.Env == nil {
		workload.Spec.Env = map[string]string{}
	}
	if _, ok := workload.Spec.Env["NATS_SERVER"]; !ok {
		workload.Spec.Env["NATS_SERVER"] = common.DynamoDefaultNatsURL
	}
	if _, ok := workload.Spec.Env["DYN_DISCOVERY_BACKEND"]; !ok {
		workload.Spec.Env["DYN_DISCOVERY_BACKEND"] = common.DynamoDefaultDiscoveryBackend
	}
	if _, ok := workload.Spec.Env["DYN_NAMESPACE"]; !ok {
		workload.Spec.Env["DYN_NAMESPACE"] = workload.Name
	}
}

// mutateInferaDeployment normalizes InferaDeployment workloads, the Infera
// analogue of mutateDynamoDeployment: it defaults the primus-safe.infera.*
// annotations (backend-framework, kv-transfer-backend, service-roles inference)
// and seeds NATS_SERVER for the KV-event plane. Role-specific entrypoint flags
// (sglang disaggregation / multi-node) are injected later by the dispatcher's
// normalizeInferaIDEP step.
func (m *WorkloadMutator) mutateInferaDeployment(workload *v1.Workload) {
	if v1.GetAnnotation(workload, v1.InferaBackendFrameworkAnnotation) == "" {
		v1.SetAnnotation(workload, v1.InferaBackendFrameworkAnnotation,
			common.InferaDefaultBackendFramework)
	}
	if v1.GetAnnotation(workload, v1.InferaKVTransferBackendAnnotation) == "" {
		v1.SetAnnotation(workload, v1.InferaKVTransferBackendAnnotation,
			common.InferaDefaultKVBackend)
	}
	if v1.GetAnnotation(workload, v1.InferaServiceRolesAnnotation) == "" {
		if roles := commonworkload.GetInferaServiceRoles(workload); len(roles) > 0 {
			v1.SetAnnotation(workload, v1.InferaServiceRolesAnnotation,
				strings.Join(roles, ","))
		}
	}
	if workload.Spec.Env == nil {
		workload.Spec.Env = map[string]string{}
	}
	if _, ok := workload.Spec.Env["NATS_SERVER"]; !ok {
		workload.Spec.Env["NATS_SERVER"] = common.DynamoDefaultNatsURL
	}
}

// validateAtom requires three roles in router, prefill, decode order.
func (v *WorkloadValidator) validateAtom(workload *v1.Workload) error {
	return validateDisaggregatedShape(workload, workloadKindLabel(workload))
}

// validateSGLangRouter requires the same three roles as Atom.
func (v *WorkloadValidator) validateSGLangRouter(workload *v1.Workload) error {
	return validateDisaggregatedShape(workload, workloadKindLabel(workload))
}

// workloadKindLabel returns the spec kind written into admission errors.
func workloadKindLabel(workload *v1.Workload) string {
	if workload != nil {
		if kind := strings.TrimSpace(workload.SpecKind()); kind != "" {
			return kind
		}
	}
	return common.AtomKind
}

// validateDisaggregatedShape checks the shared router, prefill, decode contract.
func validateDisaggregatedShape(workload *v1.Workload, kind string) error {
	const roleCount = 3
	if len(workload.Spec.Resources) != roleCount ||
		len(workload.Spec.Images) != roleCount ||
		len(workload.Spec.EntryPoints) != roleCount {
		return fmt.Errorf("%s requires 3 resources, images and entryPoints in order router, prefill, decode", kind)
	}
	for i := 0; i < roleCount; i++ {
		if strings.TrimSpace(workload.Spec.Images[i]) == "" {
			return fmt.Errorf("%s image at index %d is empty", kind, i)
		}
		if strings.TrimSpace(workload.Spec.EntryPoints[i]) == "" {
			return fmt.Errorf("%s entryPoint at index %d is empty", kind, i)
		}
	}
	if err := validateAtomPorts(workload, kind); err != nil {
		return err
	}
	if len(commonworkload.AtomRoleObjectName(workload.Name, common.AtomRolePrefill)) > commonutils.MaxAtomRoleNameLen {
		return fmt.Errorf("%s workload name is too long", kind)
	}
	return nil
}

// validateAtomPorts checks listen and bootstrap ports supplied at create time.
// Router stays on the pod network, so its port may match an engine port.
// An engine cannot reuse one port for listen and bootstrap. Prefill and decode
// share a host port space only when both request RDMA.
func validateAtomPorts(workload *v1.Workload, kind string) error {
	serviceTarget := 0
	if workload.Spec.Service != nil {
		serviceTarget = workload.Spec.Service.TargetPort
	}
	routerCommand := commonworkload.AtomCommand(workload, common.AtomRoleRouter)
	if serviceTarget > 0 {
		if flagged, ok := commonworkload.AtomEntrypointPort(routerCommand); ok && flagged != serviceTarget {
			return fmt.Errorf("%s router targetPort %d does not match entrypoint --port %d", kind, serviceTarget, flagged)
		}
	}
	routerPort := commonworkload.AtomListenPort(serviceTarget, routerCommand, common.AtomRoleRouter)
	if err := claimAtomPort(map[int]string{}, routerPort, "router port", kind); err != nil {
		return err
	}

	type atomEnginePorts struct {
		listen    int
		bootstrap int
		hostNet   bool
	}
	engines := map[string]atomEnginePorts{}
	for _, role := range []string{common.AtomRolePrefill, common.AtomRoleDecode} {
		command := commonworkload.AtomCommand(workload, role)
		listen := commonworkload.AtomListenPort(0, command, role)
		bootstrap := commonworkload.AtomBootstrapPort(command, role)
		if err := claimAtomPort(map[int]string{}, listen, role+" port", kind); err != nil {
			return err
		}
		if err := claimAtomPort(map[int]string{listen: role + " port"}, bootstrap, role+" bootstrap port", kind); err != nil {
			return err
		}
		hostNet := false
		index := commonworkload.AtomRoleIndex(role)
		if index >= 0 && index < len(workload.Spec.Resources) {
			res := workload.Spec.Resources[index]
			hostNet = commonworkload.HasRDMAResource(&res)
			if hostNet && res.Replica > 1 {
				return fmt.Errorf("%s %s replica must be 1 when rdmaResource is set", kind, role)
			}
		}
		engines[role] = atomEnginePorts{listen: listen, bootstrap: bootstrap, hostNet: hostNet}
	}
	prefill := engines[common.AtomRolePrefill]
	decode := engines[common.AtomRoleDecode]
	if prefill.hostNet && decode.hostNet {
		seen := map[int]string{}
		if err := claimAtomPort(seen, prefill.listen, "prefill port", kind); err != nil {
			return err
		}
		if err := claimAtomPort(seen, prefill.bootstrap, "prefill bootstrap port", kind); err != nil {
			return err
		}
		if err := claimAtomPort(seen, decode.listen, "decode port", kind); err != nil {
			return err
		}
		if err := claimAtomPort(seen, decode.bootstrap, "decode bootstrap port", kind); err != nil {
			return err
		}
	}
	return nil
}

// claimAtomPort records one Atom port and rejects values outside 1-65535 or duplicates.
func claimAtomPort(seen map[int]string, port int, name, kind string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("%s %s %d is outside 1-65535", kind, name, port)
	}
	if owner, ok := seen[port]; ok {
		return fmt.Errorf("%s %s %d duplicates %s", kind, name, port, owner)
	}
	seen[port] = name
	return nil
}

// validateInferaDeployment enforces InferaDeployment invariants: legal role
// names (frontend|worker|prefill|decode — Infera componentType is server or
// worker, so no planner/epp), exactly one frontend, role/Resources length
// match, mutually exclusive worker vs prefill/decode, matched prefill/decode
// pairs, well-formed enums, and multinode-roles referencing declared roles.
func (v *WorkloadValidator) validateInferaDeployment(workload *v1.Workload) error {
	if len(workload.Spec.Resources) == 0 {
		return commonerrors.NewBadRequest(
			"InferaDeployment requires at least one resource (frontend)")
	}
	// The infera template exposes five role slots (role0..role4); the
	// dispatcher's normalizeInferaIDEP drops slots beyond len(Resources).
	const maxInferaResources = 5
	if len(workload.Spec.Resources) > maxInferaResources {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"InferaDeployment resources length %d exceeds maximum %d (role0..role4 slots)",
			len(workload.Spec.Resources), maxInferaResources))
	}

	var errs []error

	switch val := commonworkload.GetInferaBackendFramework(workload); val {
	case "sglang", "vllm":
	default:
		errs = append(errs, fmt.Errorf(
			"unknown backend-framework %q (allowed: sglang|vllm)", val))
	}

	switch val := commonworkload.GetInferaKVTransferBackend(workload); val {
	case common.DynamoKVBackendNixl, common.DynamoKVBackendMori,
		common.DynamoKVBackendMooncake:
	default:
		errs = append(errs, fmt.Errorf(
			"unknown kv-transfer-backend %q (allowed: nixl|mori|mooncake)", val))
	}

	roles := commonworkload.GetInferaServiceRoles(workload)
	if len(roles) == 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"InferaDeployment with %d resources requires explicit %s annotation",
			len(workload.Spec.Resources), v1.InferaServiceRolesAnnotation))
	}
	if len(roles) != len(workload.Spec.Resources) {
		errs = append(errs, fmt.Errorf(
			"service-roles length (%d) must equal Resources length (%d)",
			len(roles), len(workload.Spec.Resources)))
	}

	roleCounts := map[string]int{}
	for _, r := range roles {
		switch r {
		case common.DynamoRoleFrontend, common.DynamoRoleWorker,
			common.DynamoRolePrefill, common.DynamoRoleDecode:
			roleCounts[r]++
		default:
			errs = append(errs, fmt.Errorf(
				"unknown service-role %q (allowed: frontend|worker|prefill|decode)", r))
		}
	}

	if roleCounts[common.DynamoRoleFrontend] != 1 {
		errs = append(errs, fmt.Errorf(
			"service-roles must contain exactly one 'frontend' (got %d)",
			roleCounts[common.DynamoRoleFrontend]))
	}
	if roleCounts[common.DynamoRoleWorker] > 0 &&
		(roleCounts[common.DynamoRolePrefill] > 0 || roleCounts[common.DynamoRoleDecode] > 0) {
		errs = append(errs, fmt.Errorf(
			"service-roles cannot mix 'worker' (aggregated) with 'prefill'/'decode' (disaggregated)"))
	}
	if roleCounts[common.DynamoRolePrefill] != roleCounts[common.DynamoRoleDecode] {
		errs = append(errs, fmt.Errorf(
			"service-roles must declare matching 'prefill' and 'decode' counts (got prefill=%d decode=%d)",
			roleCounts[common.DynamoRolePrefill], roleCounts[common.DynamoRoleDecode]))
	}

	for _, role := range commonworkload.GetInferaMultinodeRoles(workload) {
		if roleCounts[role] == 0 {
			errs = append(errs, fmt.Errorf(
				"multinode-roles references undeclared role %q (not in service-roles)", role))
		}
	}

	for _, role := range commonworkload.GetInferaIdleRoles(workload) {
		if roleCounts[role] == 0 {
			errs = append(errs, fmt.Errorf(
				"idle-roles references undeclared role %q (not in service-roles)", role))
		}
		// The frontend gets no readiness probe injected in the first place,
		// so naming it would suggest the setting does something there.
		if role == common.DynamoRoleFrontend {
			errs = append(errs, fmt.Errorf(
				"idle-roles cannot name %q: it applies to workers only", role))
		}
	}

	return utilerrors.NewAggregate(errs)
}

// validateInferaSharedReadinessPort rejects an INFERA_READINESS_PORT set in the
// shared env when several worker slots would bind it in one node's port space.
// A readiness port in the shared env reaches every worker slot; without it the
// dispatcher gives each slot its own port. Only hostNetwork workloads share the
// node's ports, and an update that keeps the value unchanged is allowed so an
// existing workload stays updatable.
func validateInferaSharedReadinessPort(newWorkload, oldWorkload *v1.Workload) error {
	port, ok := newWorkload.Spec.Env[common.InferaReadinessPortEnv]
	if !ok || !newWorkload.HasHostNetwork() {
		return nil
	}
	if oldWorkload != nil {
		if oldPort, had := oldWorkload.Spec.Env[common.InferaReadinessPortEnv]; had && oldPort == port {
			return nil
		}
	}
	workers := 0
	for _, role := range commonworkload.GetInferaServiceRoles(newWorkload) {
		if role != common.DynamoRoleFrontend {
			workers++
		}
	}
	if workers > 1 {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"env %s would be shared by %d hostNetwork worker slots; leave it unset so each slot gets its own port",
			common.InferaReadinessPortEnv, workers))
	}
	return nil
}

// mutateImages handles image assignment for workload resources.
// If no images are specified, it populates the Images slice with the default image from workload.Spec.Image
// for each resource in the workload. Then it trims whitespace from each image name.
func (m *WorkloadMutator) mutateImages(workload *v1.Workload) {
	for i := 0; i < len(workload.Spec.Images); i++ {
		workload.Spec.Images[i] = strings.TrimSpace(workload.Spec.Images[i])
	}
}

// mutateRayJob automatically add image, entrypoint and resource for submitter pod.
// This is an internal behavior and is not exposed externally.
func (m *WorkloadMutator) mutateRayJob(workload *v1.Workload) {
	if len(workload.Spec.Resources) > 0 {
		r := workload.Spec.Resources[0]
		if r.Replica == 1 && r.CPU == common.RayJobSubmitterCpu &&
			r.Memory == common.RayJobSubmitterMemory && r.EphemeralStorage == common.RayJobSubmitterStorage {
			return
		}
	}

	if len(workload.Spec.Images) > 0 {
		images := make([]string, 0, len(workload.Spec.Images)+1)
		images = append(images, workload.Spec.Images[0])
		images = append(images, workload.Spec.Images...)
		workload.Spec.Images = images
	}

	entryPoints := make([]string, 0, len(workload.Spec.EntryPoints)+1)
	entryPoints = append(entryPoints, "")
	entryPoints = append(entryPoints, workload.Spec.EntryPoints...)
	workload.Spec.EntryPoints = entryPoints

	resources := make([]v1.WorkloadResource, 0, len(workload.Spec.Resources)+1)
	resources = append(resources, v1.WorkloadResource{
		Replica:          1,
		CPU:              common.RayJobSubmitterCpu,
		Memory:           common.RayJobSubmitterMemory,
		EphemeralStorage: common.RayJobSubmitterStorage,
	})
	resources = append(resources, workload.Spec.Resources...)
	workload.Spec.Resources = resources
}

// mutateMaxRetry bounds MaxRetry to [0, DefaultMaxFailover].
func (m *WorkloadMutator) mutateMaxRetry(workload *v1.Workload) {
	if workload.Spec.MaxRetry > DefaultMaxFailover {
		workload.Spec.MaxRetry = DefaultMaxFailover
	}
	if workload.Spec.MaxRetry < 0 {
		workload.Spec.MaxRetry = 0
	}
}

func (m *WorkloadMutator) mutateEnv(oldWorkload, newWorkload *v1.Workload) error {
	if commonworkload.IsCICD(newWorkload) {
		if oldWorkload != nil && reflect.DeepEqual(oldWorkload.Spec, newWorkload.Spec) {
			return nil
		}
		if _, err := commonworkload.CICDProxyEnv(newWorkload.Spec.Env); err != nil {
			return err
		}
	}
	newEnv := make(map[string]string)
	for key, val := range newWorkload.Spec.Env {
		newEnv[strings.TrimSpace(key)] = val
	}
	newWorkload.Spec.Env = newEnv

	val, ok := newWorkload.Spec.Env["GITHUB_SECRET_ID"]
	if ok && val != "" {
		v1.SetAnnotation(newWorkload, v1.GithubSecretIdAnnotation, val)
	}

	if oldWorkload != nil {
		var envToBeRemoved []string
		for key := range oldWorkload.Spec.Env {
			if _, ok := newEnv[key]; !ok {
				envToBeRemoved = append(envToBeRemoved, key)
			}
		}
		if len(envToBeRemoved) > 0 {
			v1.SetAnnotation(newWorkload, v1.EnvToBeRemovedAnnotation, string(jsonutils.MarshalSilently(envToBeRemoved)))
		}
	}
	return nil
}

// mutateTTLSeconds sets a default TTL if not provided.
func (m *WorkloadMutator) mutateTTLSeconds(workload *v1.Workload) {
	if workload.Spec.TTLSecondsAfterFinished == nil {
		workload.Spec.TTLSecondsAfterFinished = ptr.To(commonconfig.GetWorkloadTTLSecond())
	}
}

// mutateEntryPoints base64-encodes entry point for the required jobs.
func (m *WorkloadMutator) mutateEntryPoints(workload *v1.Workload) {
	for i := 0; i < len(workload.Spec.EntryPoints); i++ {
		workload.Spec.EntryPoints[i] = strings.TrimSpace(workload.Spec.EntryPoints[i])
		if commonworkload.IsAuthoring(workload) || commonworkload.IsOpsJob(workload) ||
			commonworkload.IsCICDGithubRunner(workload) {
			continue
		}
		if !stringutil.IsBase64(workload.Spec.EntryPoints[i]) {
			workload.Spec.EntryPoints[i] = stringutil.Base64Encode(workload.Spec.EntryPoints[i])
		}
	}
}

// mutateRdmaResource ensures multi-node GPU roles request an RDMA device so
// cross-node collective communication (NCCL/RCCL) runs over RoCE/IB instead of
// falling back to TCP sockets. RDMA is added only for multi-node topologies
// (GPU roles spanning more than one pod); the previous full-node-GPU gate is
// dropped so partial-GPU multi-node tasks (e.g. 2 of 8 GPUs per node) still get
// an RDMA device. A caller-provided RdmaResource is preserved; only an unset
// one is filled from the NodeFlavor's RDMA capacity (falling back to "1").
func (m *WorkloadMutator) mutateRdmaResource(ctx context.Context, workload *v1.Workload) {
	flavorId := v1.GetNodeFlavorId(workload)
	if flavorId == "" {
		return
	}
	nf, _ := getNodeFlavor(ctx, m.Client, flavorId)
	if nf == nil {
		return
	}
	rdmaName := commonconfig.GetRdmaName()
	if rdmaName == "" {
		return
	}

	// A workload is multi-node when its GPU roles span more than one pod.
	// Multi-node and multi-replica DynamoDeployment roles both expand to
	// res.Replica pods: a multinode role's Replica is its LWS node count, a
	// plain role's Replica is its Deployment replica count. Either way
	// res.Replica is the per-resource pod count, so no extra multinode factor
	// is needed.
	if commonworkload.GetTotalGpuReplica(workload) <= 1 {
		return
	}

	for i, res := range workload.Spec.Resources {
		// Only GPU roles need an RDMA device; honor a caller-provided value.
		if !res.HasGpu() || workload.Spec.Resources[i].RdmaResource != "" {
			continue
		}
		rdmaQuantity, ok := nf.Spec.ExtendResources[corev1.ResourceName(rdmaName)]
		if ok {
			workload.Spec.Resources[i].RdmaResource = rdmaQuantity.String()
		} else {
			workload.Spec.Resources[i].RdmaResource = "1"
		}
	}
}

// mutateCustomerLabels applies mutations to the resource.
func (m *WorkloadMutator) mutateCustomerLabels(workload *v1.Workload) {
	if len(workload.Spec.CustomerLabels) == 0 {
		return
	}
	var toRemoveKeys []string
	for key, val := range workload.Spec.CustomerLabels {
		if key == "" || val == "" {
			toRemoveKeys = append(toRemoveKeys, key)
		}
	}
	for _, key := range toRemoveKeys {
		delete(workload.Spec.CustomerLabels, key)
	}
}

// mutateCronJobs applies mutations to the resource.
func (m *WorkloadMutator) mutateCronJobs(workload *v1.Workload) {
	for i := range workload.Spec.CronJobs {
		if workload.Spec.CronJobs[i].Action == "" {
			workload.Spec.CronJobs[i].Action = v1.CronStart
		}
	}
}

// mutateSecrets handles workload Secrets configuration by:
// 1. Filtering out invalid/duplicate secrets from the workload spec
// 2. Inheriting ImageSecrets from workspace when available
// 3. Adding default cluster image secret when no workspace exists but global config is present
func (m *WorkloadMutator) mutateSecrets(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) {
	reader := client.Reader(m.Client)
	if commonworkload.IsCICDGithubRunner(workload) && m.secretReader != nil {
		reader = m.secretReader
	}
	secretsSet := sets.NewSet()
	newSecrets := make([]v1.SecretEntity, 0, len(workload.Spec.Secrets))
	for i, s := range workload.Spec.Secrets {
		if secretsSet.Has(s.Id) {
			continue
		}
		secret := &corev1.Secret{}
		key := types.NamespacedName{Name: s.Id, Namespace: common.PrimusSafeNamespace}
		if reader == nil {
			continue
		}
		// A secret created just before the workload may not be in the cache yet.
		if err := reader.Get(ctx, key, secret); err != nil &&
			(m.secretReader == nil || m.secretReader.Get(ctx, key, secret) != nil) {
			continue
		}
		secretsSet.Insert(s.Id)
		newSecrets = append(newSecrets, workload.Spec.Secrets[i])
	}
	if workspace != nil {
		for _, s := range workspace.Spec.ImageSecrets {
			if secretsSet.Has(s.Name) {
				continue
			}
			secretsSet.Insert(s.Name)
			newSecrets = append(newSecrets, v1.SecretEntity{Id: s.Name, Type: v1.SecretImage})
		}
	} else if commonconfig.GetImageSecret() != "" {
		clusterSecretId := commonutils.GenerateClusterSecret(v1.GetClusterId(workload), commonconfig.GetImageSecret())
		if !secretsSet.Has(clusterSecretId) {
			newSecrets = append(newSecrets, v1.SecretEntity{Id: clusterSecretId, Type: v1.SecretImage})
		}
	}
	workload.Spec.Secrets = newSecrets
}

func (m *WorkloadMutator) mutateStickNodes(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) {
	isDisableStickyNodes := func(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) bool {
		if workspace == nil || workspace.Spec.EnablePreempt {
			return true
		}
		if workload.Spec.MaxRetry <= 0 {
			return true
		}
		supportsKinds := []string{common.PytorchJobKind, common.TorchFTKind, common.RayJobKind}
		if !slice.Contains(supportsKinds, workload.SpecKind()) {
			return true
		}
		nf, _ := getNodeFlavor(ctx, m.Client, v1.GetNodeFlavorId(workload))
		if nf == nil {
			return true
		}
		gpuCountStr := strconv.Itoa(nf.GetGpuCount())
		for _, res := range workload.Spec.Resources {
			if res.GPU != gpuCountStr || !res.HasGpu() {
				return true
			}
		}
		return false
	}
	if !isDisableStickyNodes(ctx, workload, workspace) {
		v1.SetAnnotation(workload, v1.RetryOnOriginalNodesAnnotation, v1.TrueStr)
	} else {
		v1.RemoveAnnotation(workload, v1.RetryOnOriginalNodesAnnotation)
	}
}

// mutateTimeout fills an empty timeout from the maxRuntime ceiling the policies give this user.
// The workload kind is mapped to a scope first. A shorter explicit timeout is kept.
// A longer one is left for the validator to reject. A workload the apiserver marked with
// WorkloadRuntimeExtendedByAnnotation keeps its timeout, no timeout included.
func (m *WorkloadMutator) mutateTimeout(ctx context.Context, workload *v1.Workload, workspace *v1.Workspace) error {
	if v1.GetAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation) != "" {
		return nil
	}
	ceiling, _, err := runtimeCeiling(ctx, m.Client, workload, workspace)
	if err != nil || ceiling <= 0 {
		return err
	}
	if workload.Spec.Timeout == nil || *workload.Spec.Timeout <= 0 {
		workload.Spec.Timeout = pointer.Int(ceiling)
	}
	return nil
}

// runtimeCeiling is the timeout ceiling, in seconds, of the workload and the Policy it comes
// from. Zero means no timeout.
func runtimeCeiling(ctx context.Context, c client.Reader, workload *v1.Workload,
	workspace *v1.Workspace) (int, *commonpolicy.Bound, error) {
	workspaceID := commonquota.WorkspaceID(workload)
	if workspaceID == "" && workspace != nil {
		workspaceID = workspace.Name
	}
	return commonpolicy.RuntimeCeiling(ctx, c, v1.GetUserId(workload), workspaceID, workload.SpecKind())
}

// validateScaleQuota rejects an update that grows CPU, memory or GPU past the user's ceiling.
// A queued workload is checked on its own request. A scheduled workload also counts other
// usage. A shrink or an unchanged dimension is left alone.
func (v *WorkloadValidator) validateScaleQuota(ctx context.Context, newWorkload, oldWorkload *v1.Workload, dryRun bool) error {
	if newWorkload == nil || oldWorkload == nil ||
		reflect.DeepEqual(newWorkload.Spec.Resources, oldWorkload.Spec.Resources) {
		return nil
	}
	if !v1.IsWorkloadScheduled(oldWorkload) {
		return v.checkOwnRequest(ctx, newWorkload, commonpolicy.RejectScale)
	}
	oldTotal, err := commonworkload.GetTotalResourceList(oldWorkload)
	if err != nil {
		return err
	}
	newTotal, err := commonworkload.GetTotalResourceList(newWorkload)
	if err != nil {
		return err
	}
	cpu, memory, gpu := commonquota.ResourceGrew(oldTotal, newTotal)
	if !cpu && !memory && !gpu {
		return nil
	}
	v.scaleMu.Lock()
	defer v.scaleMu.Unlock()
	userID := v1.GetUserId(newWorkload)
	workspaceID := commonquota.WorkspaceID(newWorkload)
	limits, teams, err := commonpolicy.Ceilings(ctx, v.Client, userID, workspaceID, string(commonworkload.GetScope(newWorkload)))
	if err != nil {
		return err
	}
	if limits.CPU == "" && limits.Memory == "" && limits.GPU == "" && len(teams) == 0 {
		return nil
	}
	usage := func(users []string) (corev1.ResourceList, error) {
		return v.scaleUsage(ctx, users, workspaceID, newWorkload.Name, oldWorkload)
	}
	reason, err := commonquota.CheckQuota(userID, workspaceID, newTotal, limits, teams, usage, cpu, memory, gpu)
	if err != nil {
		return err
	}
	if reason != "" {
		commonpolicy.RejectionsTotal.WithLabelValues(workspaceID, commonpolicy.RejectScale).Inc()
		return commonerrors.NewBadRequest(reason)
	}
	// A dry-run must not keep the allowed size. The apiserver sends dry-run requests
	// because this webhook's sideEffects is NoneOnDryRun.
	if !dryRun {
		v.rememberScale(newWorkload)
	}
	return nil
}

// scaleReservationTTL keeps a scale that this process allowed until the cache shows it,
// or until the write is known not to have landed.
const scaleReservationTTL = 30 * time.Second

// scaleReservation is the new size of a scale this process has allowed.
type scaleReservation struct {
	at        time.Time
	resources []v1.WorkloadResource
}

// scaleUsage sums the work of the users in the workspace, plus queued work admitted
// ahead of candidate and work holding a ProvisioningRequest booking. When candidate is waiting
// with a booking too, queued booked work counts only when it is admitted ahead. A reserved new size
// stands in until the cache shows it.
// skip is compared separately. Caller holds scaleMu.
func (v *WorkloadValidator) scaleUsage(ctx context.Context, users []string, workspaceID, skip string, candidate *v1.Workload) (corev1.ResourceList, error) {
	used := corev1.ResourceList{}
	if workspaceID == "" {
		return used, nil
	}
	members := make(map[string]bool, len(users))
	for _, user := range users {
		if user != "" {
			members[user] = true
		}
	}
	if len(members) == 0 {
		return used, nil
	}
	held := &v1.WorkloadList{}
	if err := v.List(ctx, held, client.MatchingLabels{v1.WorkspaceIdLabel: workspaceID}); err != nil {
		return nil, err
	}
	covered := map[string]bool{}
	for user := range members {
		v.dropScaleReservations(user, workspaceID, held.Items)
		prefix := scaleReservationPrefix(user, workspaceID)
		for key, reserved := range v.scaleReserved {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			name := strings.TrimPrefix(key, prefix)
			if name == skip {
				continue
			}
			part, err := commonworkload.GetTotalResourceList(&v1.Workload{Spec: v1.WorkloadSpec{Resources: reserved.resources}})
			if err != nil {
				return nil, err
			}
			used = quantity.AddResource(used, part)
			covered[name] = true
		}
	}
	// An admitted gang keeps its request name until it ends, so only a waiting one goes by order.
	candidateBooked := commonworkload.HoldsExternalBooking(candidate) && !v1.IsWorkloadScheduled(candidate)
	for i := range held.Items {
		item := &held.Items[i]
		booked := commonworkload.HoldsExternalBooking(item)
		if item.Name == skip || covered[item.Name] || (item.IsEnd() && !booked) || !members[v1.GetUserId(item)] {
			continue
		}
		if !item.IsEnd() && !v1.IsWorkloadScheduled(item) && (candidateBooked || !booked) &&
			!commonquota.AdmissionBefore(item, candidate) {
			continue
		}
		part, err := commonworkload.GetTotalResourceList(item)
		if err != nil {
			return nil, err
		}
		used = quantity.AddResource(used, part)
	}
	return used, nil
}

// dropScaleReservations removes reservations the cache already shows, and ones older than the TTL.
// Caller holds scaleMu.
func (v *WorkloadValidator) dropScaleReservations(userID, workspaceID string, items []v1.Workload) {
	byName := make(map[string]*v1.Workload, len(items))
	for i := range items {
		byName[items[i].Name] = &items[i]
	}
	prefix := scaleReservationPrefix(userID, workspaceID)
	for key, reserved := range v.scaleReserved {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if time.Since(reserved.at) > scaleReservationTTL {
			delete(v.scaleReserved, key)
			continue
		}
		item := byName[strings.TrimPrefix(key, prefix)]
		if item != nil && reflect.DeepEqual(item.Spec.Resources, reserved.resources) {
			delete(v.scaleReserved, key)
		}
	}
}

// rememberScale records the size just allowed. Caller holds scaleMu.
func (v *WorkloadValidator) rememberScale(workload *v1.Workload) {
	if v.scaleReserved == nil {
		v.scaleReserved = map[string]scaleReservation{}
	}
	v.scaleReserved[scaleReservationKey(v1.GetUserId(workload), commonquota.WorkspaceID(workload), workload.Name)] = scaleReservation{
		at:        time.Now(),
		resources: workload.DeepCopy().Spec.Resources,
	}
}

func scaleReservationPrefix(userID, workspaceID string) string {
	return userID + "|" + workspaceID + "|"
}

func scaleReservationKey(userID, workspaceID, name string) string {
	return scaleReservationPrefix(userID, workspaceID) + name
}

// validateTimeout rejects a timeout above the maxRuntime ceiling of the policies for the
// workload's kind.
// It runs on create. A timeout change on update is authorized by the apiserver. A workload the
// apiserver marked with WorkloadRuntimeExtendedByAnnotation, which no request can set, was
// authorized for workload/long-runtime and may have any timeout. The timeout of a workload from
// the sandbox control plane is checked by checkRuntimeExtension, on create and on update.
func (v *WorkloadValidator) validateTimeout(ctx context.Context, workload *v1.Workload) error {
	if v1.GetAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation) != "" ||
		ctx.Value(sandboxRuntimeCheckedKey{}) != nil {
		return nil
	}
	workspace, _ := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	ceiling, bound, err := runtimeCeiling(ctx, v.Client, workload, workspace)
	if err != nil {
		return err
	}
	if ceiling <= 0 || workload.Spec.Timeout == nil {
		return nil
	}
	if *workload.Spec.Timeout <= 0 || *workload.Spec.Timeout > ceiling {
		commonpolicy.RejectionsTotal.WithLabelValues(commonquota.WorkspaceID(workload), commonpolicy.RejectTimeout).Inc()
		return commonerrors.NewBadRequest(fmt.Sprintf("timeout %d exceeds the limit of %d seconds of Policy %s",
			*workload.Spec.Timeout, ceiling, bound.Name()))
	}
	return nil
}

// validatePendingTimeout rejects a negative pending timeout.
func validatePendingTimeout(workload *v1.Workload) error {
	if workload.GetPendingTimeout() < 0 {
		return commonerrors.NewBadRequest("pendingTimeout must not be negative")
	}
	return nil
}

// WorkloadValidator validates Workload resources on create and update operations.
type WorkloadValidator struct {
	client.Client
	secretReader client.Reader
	decoder      admission.Decoder
	// scaleMu guards scaleReserved. A scale is checked and recorded together, so two
	// updates for one user in one workspace cannot both pass on the old usage.
	scaleMu       sync.Mutex
	scaleReserved map[string]scaleReservation
}

// Handle validates workload resources on create, update, and delete operations.
func (v *WorkloadValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	workload := &v1.Workload{}
	var err error
	switch req.Operation {
	case admissionv1.Create:
		if err = v.decoder.Decode(req, workload); err != nil {
			break
		}
		if !workload.GetDeletionTimestamp().IsZero() {
			break
		}
		if err = v.validateSandboxIdentity(ctx, req, workload, nil); err != nil {
			break
		}
		if isSandboxCreator(req) {
			ctx = context.WithValue(ctx, sandboxRuntimeCheckedKey{}, true)
		}
		err = v.validateOnCreation(ctx, workload)
	case admissionv1.Update:
		if err = v.decoder.Decode(req, workload); err != nil {
			break
		}
		if !workload.GetDeletionTimestamp().IsZero() {
			break
		}
		oldWorkload := &v1.Workload{}
		if err = v.decoder.DecodeRaw(req.OldObject, oldWorkload); err == nil {
			if err = v.validateSandboxIdentity(ctx, req, workload, oldWorkload); err == nil {
				err = v.validateOnUpdate(ctx, workload, oldWorkload, req.DryRun != nil && *req.DryRun)
			}
		}
	default:
	}
	if err != nil {
		return handleError(v1.WorkloadKind, err)
	}
	return admission.Allowed("")
}

// validateOnCreation validates workload spec, resources, scope and cron jobs on creation.
func (v *WorkloadValidator) validateOnCreation(ctx context.Context, workload *v1.Workload) error {
	if err := v.validateIsolation(ctx, workload); err != nil {
		return err
	}
	if err := v.validateCommon(ctx, workload, nil); err != nil {
		return err
	}
	if err := v.validateTimeout(ctx, workload); err != nil {
		return err
	}
	if err := v.validateScope(ctx, workload); err != nil {
		return err
	}
	if err := v.validateCronJobs(workload); err != nil {
		return err
	}
	if err := v.validateDockerInPod(ctx, workload); err != nil {
		return err
	}
	if err := v.checkOwnRequest(ctx, workload, commonpolicy.RejectCreate); err != nil {
		return err
	}
	if err := v.validateWorkloadNodes(ctx, workload); err != nil {
		return err
	}
	return nil
}

// validateIsolation refuses a workload of an isolated user, which has the node volumes off, that reaches the containers of
// others: of a kind whose Pods read the Pods of the workspace, or with privileged containers.
func (v *WorkloadValidator) validateIsolation(ctx context.Context, workload *v1.Workload) error {
	if !v1.IsNodeVolumesOff(workload) {
		return nil
	}
	refused := commonworkload.HasPodReaderTemplate(workload) || commonworkload.RunsPrivileged(workload)
	if !refused && commonworkload.DockerInPodNeedsGrant(workload, nil) {
		workspace, err := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
		if err != nil {
			return err
		}
		refused = commonworkload.DockerInPodNeedsGrant(workload, workspace)
	}
	if refused {
		return commonerrors.NewForbidden(fmt.Sprintf("an isolated user cannot have this %s workload: it reaches the containers of other users",
			workload.SpecKind()))
	}
	return nil
}

// validateWorkloadNodes rejects a workload whose pods, packed onto nodes of its node flavor,
// take more nodes than the workloadMaxNodes rule of its workspace allows.
func (v *WorkloadValidator) validateWorkloadNodes(ctx context.Context, workload *v1.Workload) error {
	e, err := commonpolicy.Load(ctx, v.Client, commonquota.WorkspaceID(workload))
	if err != nil {
		return err
	}
	limit, bound := e.WorkloadMaxNodes(v1.GetUserId(workload), nil, workload.SpecKind())
	if bound == nil {
		return nil
	}
	flavorID := v1.GetNodeFlavorId(workload)
	nf, err := getNodeFlavor(ctx, v.Client, flavorID)
	if nf == nil {
		return err
	}
	node := v.nodeCapacity(ctx, workload, nf)
	count, err := commonworkload.NodeCount(workload, node, limit)
	if err != nil {
		return err
	}
	if count > limit {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"the workload needs more than %d nodes of node flavor %s; Policy %s allows at most %d nodes per workload",
			limit, flavorID, bound.Name(), limit))
	}
	return nil
}

// checkOwnRequest rejects a create, or a resize of a workload not scheduled yet, whose own request
// is already larger than the user ceiling or a team total; check labels the rejection.
// Other workloads' usage is left to the scheduler. A cron workload that fits is accepted and
// counts toward the ceiling while it waits.
func (v *WorkloadValidator) checkOwnRequest(ctx context.Context, workload *v1.Workload, check string) error {
	if workload == nil {
		return nil
	}
	workspace, _ := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	userID := v1.GetUserId(workload)
	workspaceID := commonquota.WorkspaceID(workload)
	if workspaceID == "" && workspace != nil {
		workspaceID = workspace.Name
	}
	if userID == "" || workspaceID == "" {
		return nil
	}
	limits, teams, err := commonpolicy.OwnCeilings(ctx, v.Client, userID, workspaceID, string(commonworkload.GetScope(workload)))
	if err != nil {
		return err
	}
	if limits.CPU == "" && limits.Memory == "" && limits.GPU == "" && len(teams) == 0 {
		return nil
	}
	request, err := commonworkload.GetTotalResourceList(workload)
	if err != nil {
		return err
	}
	reason, err := commonquota.CheckQuota(userID, workspaceID, request, limits, teams, commonquota.NoUsage, true, true, true)
	if err != nil {
		return err
	}
	if reason != "" {
		commonpolicy.RejectionsTotal.WithLabelValues(workspaceID, check).Inc()
		return commonerrors.NewBadRequest(reason)
	}
	return nil
}

// validateOnUpdate validates immutable fields, spec changes and cron jobs on update.
func (v *WorkloadValidator) validateOnUpdate(ctx context.Context, newWorkload, oldWorkload *v1.Workload, dryRun bool) error {
	if err := v.validateImmutableFields(newWorkload, oldWorkload); err != nil {
		return err
	}
	if err := v.validateCommon(ctx, newWorkload, oldWorkload); err != nil {
		return err
	}
	// Before the scale quota check, which keeps the size it allows.
	if !reflect.DeepEqual(newWorkload.Spec.Resources, oldWorkload.Spec.Resources) ||
		v1.IsRequireNodeSpread(newWorkload) != v1.IsRequireNodeSpread(oldWorkload) {
		if err := v.validateWorkloadNodes(ctx, newWorkload); err != nil {
			return err
		}
	}
	if err := v.validateScaleQuota(ctx, newWorkload, oldWorkload, dryRun); err != nil {
		return err
	}
	if !reflect.DeepEqual(oldWorkload.Spec.CronJobs, newWorkload.Spec.CronJobs) {
		if err := v.validateCronJobs(newWorkload); err != nil {
			return err
		}
	}
	if err := v.validateSpecChanged(newWorkload, oldWorkload); err != nil {
		return err
	}
	return nil
}

// validateCommon validates required params, workspace, service, health check, resources, template and display name.
func (v *WorkloadValidator) validateCommon(ctx context.Context, newWorkload, oldWorkload *v1.Workload) error {
	var err error
	if err = validatePendingTimeout(newWorkload); err != nil {
		return err
	}
	switch newWorkload.SpecKind() {
	case common.AuthoringKind:
		err = v.validateAuthoring(newWorkload)
	case common.CICDScaleRunnerSetKind:
		err = v.validateCICDScalingRunnerSet(ctx, newWorkload, oldWorkload)
	case common.CICDGithubRunnerKind:
		err = v.validateGithubRunner(ctx, newWorkload, oldWorkload)
	case common.CICDEphemeralRunnerKind:
		err = validateCICDProxyAdmission(ctx, v.Client, v.secretReader, newWorkload, oldWorkload)
	case common.TorchFTKind:
		err = v.validateTorchFT(newWorkload, oldWorkload)
	case common.RayJobKind:
		err = v.validateRayJob(newWorkload, oldWorkload)
	case common.MonarchJob:
		err = v.validateMonarchJob(newWorkload, oldWorkload)
	case common.SandboxKind:
		err = v.validateSandbox(ctx, newWorkload, oldWorkload)
	case common.DynamoDeploymentKind:
		err = v.validateDynamoDeployment(newWorkload)
	case common.InferaDeploymentKind:
		err = v.validateInferaDeployment(newWorkload)
		if err == nil {
			err = validateInferaSharedReadinessPort(newWorkload, oldWorkload)
		}
	case common.AtomKind:
		err = v.validateAtom(newWorkload)
	case common.SGLangRouterKind:
		err = v.validateSGLangRouter(newWorkload)
	}
	if err != nil {
		return err
	}
	if !commonworkload.IsSandBox(newWorkload) {
		if err = v.validateHostPath(ctx, newWorkload, oldWorkload); err != nil {
			return err
		}
	}
	if err = validateWorkspaceStorageReadOnly(newWorkload); err != nil {
		return err
	}
	if err = v.validateRequiredParams(newWorkload); err != nil {
		return err
	}
	if err = v.validateSecretsAsEnv(ctx, newWorkload); err != nil {
		return err
	}
	if err = v.validateWorkspace(ctx, newWorkload); err != nil {
		return err
	}
	if err = v.validateService(ctx, newWorkload); err != nil {
		return err
	}
	if err = validateServiceTargetPort(newWorkload, oldWorkload); err != nil {
		return err
	}
	if oldWorkload != nil && v1.IsWorkloadDispatched(newWorkload) &&
		oldWorkload.Spec.Service != nil && newWorkload.Spec.Service != nil &&
		commonworkload.GetK8sServiceName(oldWorkload) != commonworkload.GetK8sServiceName(newWorkload) {
		return fmt.Errorf("service name is immutable after the workload is dispatched")
	}
	if err = v.validateHealthCheck(newWorkload); err != nil {
		return err
	}
	if err = v.validateResourceEnough(ctx, newWorkload); err != nil {
		return err
	}
	if err = v.validateTemplate(ctx, newWorkload); err != nil {
		return err
	}
	if err = validateLabels(newWorkload.Spec.CustomerLabels); err != nil {
		return err
	}
	if err = v.validateOwnerWorkload(ctx, newWorkload); err != nil {
		return err
	}
	return nil
}

// validateWorkspaceStorageReadOnly accepts v1.WorkspaceStorageReadOnlyAnnotation only as "true" or
// "false", and refuses it on a github runner, which keeps its state in a writable workspace volume.
func validateWorkspaceStorageReadOnly(workload *v1.Workload) error {
	if !v1.HasAnnotation(workload, v1.WorkspaceStorageReadOnlyAnnotation) {
		return nil
	}
	switch val := v1.GetAnnotation(workload, v1.WorkspaceStorageReadOnlyAnnotation); val {
	case v1.TrueStr, "false":
	default:
		return field.Invalid(field.NewPath("annotations").Key(v1.WorkspaceStorageReadOnlyAnnotation),
			val, "must be \"true\" or \"false\"")
	}
	if v1.IsWorkspaceStorageReadOnly(workload) && commonworkload.IsCICDGithubRunner(workload) {
		return fmt.Errorf("github runner must use writable workspace storage")
	}
	return nil
}

// validateSecretsAsEnv allows asEnv only on secrets that the entry declares general and that are labeled general.
func (v *WorkloadValidator) validateSecretsAsEnv(ctx context.Context, workload *v1.Workload) error {
	for _, s := range workload.Spec.Secrets {
		if !s.AsEnv {
			continue
		}
		if s.Type != v1.SecretGeneral {
			return commonerrors.NewBadRequest(fmt.Sprintf("secret %s: asEnv is only allowed for general secrets", s.Id))
		}
		secret := &corev1.Secret{}
		key := types.NamespacedName{Name: s.Id, Namespace: common.PrimusSafeNamespace}
		err := v.Get(ctx, key, secret)
		if err != nil && v.secretReader != nil {
			err = v.secretReader.Get(ctx, key, secret)
		}
		if err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("secret %s: %v", s.Id, err))
		}
		if v1.GetSecretType(secret) != string(v1.SecretGeneral) {
			return commonerrors.NewBadRequest(fmt.Sprintf("secret %s: asEnv is only allowed for general secrets", s.Id))
		}
	}
	return nil
}

// validateOwnerWorkload checks Spec.OwnerWorkloadId is not self-referential and,
// when the owner exists, that it lives in the same workspace and does not form a
// cycle. The owner link is a best-effort runtime cleanup binding (see
// workload_types.go); it is not a correctness requirement.
//
// A NotFound owner must not block admission: the apiserver may create an
// owner-labeled child (e.g. a preheat workload) before its owner workload is
// persisted, so the owner can legitimately not exist yet at admission time and
// becomes valid moments later (see issue #588). That case is tolerated.
//
// Any other lookup error (RBAC, connection, timeout) means we cannot verify the
// owner; we fail closed with an InternalError rather than silently bypassing the
// workspace/cycle checks.
func (v *WorkloadValidator) validateOwnerWorkload(ctx context.Context, workload *v1.Workload) error {
	ownerId := workload.GetOwnerWorkloadId()
	if ownerId == "" {
		return nil
	}
	if ownerId == workload.Name {
		return commonerrors.NewBadRequest("ownerWorkloadId must not reference the workload itself")
	}
	owner := &v1.Workload{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: ownerId}, owner); err != nil {
		if apierrors.IsNotFound(err) {
			klog.Warningf("skipping owner validation for workload %q: ownerWorkloadId %q not found yet",
				workload.Name, ownerId)
			return nil
		}
		return commonerrors.NewInternalError(
			fmt.Sprintf("failed to verify ownerWorkloadId %q: %v", ownerId, err))
	}
	if owner.Spec.Workspace != workload.Spec.Workspace {
		return commonerrors.NewBadRequest(
			fmt.Sprintf("ownerWorkloadId %q lives in workspace %q but this workload is in %q",
				ownerId, owner.Spec.Workspace, workload.Spec.Workspace))
	}
	if owner.GetOwnerWorkloadId() == workload.Name {
		return commonerrors.NewBadRequest(
			fmt.Sprintf("ownerWorkloadId %q creates a cycle with this workload", ownerId))
	}
	return nil
}

// validateRequiredParams ensures display name, cluster, workspace, image, entry point, GVK and resources are set.
func (v *WorkloadValidator) validateRequiredParams(workload *v1.Workload) error {
	var errs []error
	if v1.GetDisplayName(workload) == "" {
		errs = append(errs, fmt.Errorf("the displayName is empty"))
	}
	if err := validateDNSName(v1.GetDisplayName(workload), workload.SpecKind()); err != nil {
		errs = append(errs, err)
	}
	if v1.GetClusterId(workload) == "" && workload.Spec.Workspace != corev1.NamespaceDefault {
		errs = append(errs, fmt.Errorf("the cluster is empty"))
	}
	if workload.Spec.Workspace == "" {
		errs = append(errs, fmt.Errorf("the workspace is empty"))
	}
	if workload.Spec.GroupVersionKind.Kind == "" || workload.Spec.GroupVersionKind.Version == "" {
		errs = append(errs, fmt.Errorf("the gvk is empty"))
	}
	if len(workload.Spec.Resources) == 0 {
		errs = append(errs, fmt.Errorf("the resources are empty"))
	}
	for _, res := range workload.Spec.Resources {
		if err := validateResource(&res, workload.Spec.Workspace); err != nil {
			errs = append(errs, err)
		}
	}
	if err := utilerrors.NewAggregate(errs); err != nil {
		return err
	}
	return nil
}

func (v *WorkloadValidator) validateAuthoring(workload *v1.Workload) error {
	if v1.GetNodesAffinity(workload) == common.NodesAffinityRequired {
		if len(commonworkload.GetSpecifiedNodes(workload)) > 1 {
			return fmt.Errorf("the authoring can only be created with one node")
		}
	}
	return nil
}

// validateCICDScalingRunnerSet validates cicd runnerSet workload configuration including environment variables and resource requirements.
func (v *WorkloadValidator) validateCICDScalingRunnerSet(ctx context.Context, workload, oldWorkload *v1.Workload) error {
	if err := validateCICDProxyAdmission(ctx, v.Client, v.secretReader, workload, oldWorkload); err != nil {
		return err
	}
	if err := v.validateCICDRunnerLabelsUnique(ctx, workload); err != nil {
		return err
	}
	if len(workload.Spec.Env) == 0 {
		return fmt.Errorf("the environment variables of workload is empty")
	}
	keys := []string{ResourcesEnv, EntrypointEnv, ImageEnv, common.GithubConfigUrl}
	for _, key := range keys {
		if val, ok := workload.Spec.Env[key]; !ok || val == "" {
			return fmt.Errorf("the %s of workload environment variables is empty", key)
		}
	}
	workloadResource := &v1.WorkloadResource{}
	err := json.Unmarshal([]byte(workload.Spec.Env[ResourcesEnv]), workloadResource)
	if err != nil {
		return err
	}
	if err = validateResource(workloadResource, workload.Spec.Workspace); err != nil {
		return err
	}
	if !v1.IsEnableWorkspaceStorage(workload) && workload.GetEnv(common.UnifiedJobEnable) == v1.TrueStr {
		return fmt.Errorf("unified job must use workspace storage")
	}
	return nil
}

// validateGithubRunner validates persistent self-hosted runner configuration.
func (v *WorkloadValidator) validateGithubRunner(ctx context.Context, workload, oldWorkload *v1.Workload) error {
	existingRunner := oldWorkload != nil && commonworkload.IsCICDGithubRunner(oldWorkload)
	if entries := workload.Spec.EntryPoints; len(entries) > 0 {
		script := strings.TrimSpace(entries[0])
		unchanged := existingRunner && len(oldWorkload.Spec.EntryPoints) == 1 &&
			script == strings.TrimSpace(oldWorkload.Spec.EntryPoints[0])
		if len(entries) != 1 || (!unchanged && script != strings.TrimSpace(commonworkload.GithubRunnerStartScript())) {
			return fmt.Errorf("github runner entrypoint is managed by the platform")
		}
	}
	configURL := workload.GetEnv(common.GithubConfigUrl)
	if configURL == "" {
		return fmt.Errorf("the %s of workload environment variables is empty", common.GithubConfigUrl)
	}
	// The runners keep the registration of the first dispatch, and the cleanup looks for it there.
	if existingRunner && (v1.IsWorkloadDispatched(oldWorkload) || v1.GetWorkloadDispatchCnt(oldWorkload) > 0) &&
		configURL != oldWorkload.GetEnv(common.GithubConfigUrl) {
		return fmt.Errorf("%s is immutable after github runner dispatch", common.GithubConfigUrl)
	}
	if !v1.IsEnableWorkspaceStorage(workload) {
		return fmt.Errorf("github runner must use workspace storage")
	}
	secretId := v1.GetGithubSecretId(workload)
	if secretId == "" {
		return fmt.Errorf("the github registration token secret is empty")
	}
	attached := false
	for _, secret := range workload.Spec.Secrets {
		if secret.Id == secretId && secret.Type == v1.SecretGeneral {
			attached = true
			break
		}
	}
	if !attached {
		return fmt.Errorf("the github registration token secret is not attached to the workload")
	}
	if err := v.validateCICDRunnerLabelsUnique(ctx, workload); err != nil {
		return err
	}
	return validateCICDProxyAdmission(ctx, v.Client, v.secretReader, workload, oldWorkload)
}

// githubRunnerPoolLabels returns the custom runner labels this pool advertises.
// An empty RUNNER_LABELS falls back to the workload display name, matching dispatcher.
func githubRunnerPoolLabels(workload *v1.Workload) []string {
	raw := strings.TrimSpace(workload.GetEnv(common.RunnerLabels))
	if raw == "" {
		raw = strings.TrimSpace(v1.GetDisplayName(workload))
	}
	return parseRunnerLabels(raw)
}

// parseRunnerLabels splits a comma-separated label list and de-duplicates case-insensitively.
func parseRunnerLabels(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		label := strings.TrimSpace(part)
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, label)
	}
	return out
}

// scaleSetPoolLabels returns the GitHub labels that identify an ARC runner pool.
func scaleSetPoolLabels(workload *v1.Workload) []string {
	return parseRunnerLabels(strings.Join([]string{workload.Name, v1.GetDisplayName(workload)}, ","))
}

// githubRunnerCapabilityLabels are GitHub OS/arch labels shared across pools
// and must not be used as the unique pool identity.
var githubRunnerCapabilityLabels = map[string]struct{}{
	"self-hosted": {},
	"linux":       {},
	"windows":     {},
	"macos":       {},
	"x64":         {},
	"arm":         {},
	"arm64":       {},
}

func isGithubRunnerCapabilityLabel(label string) bool {
	_, ok := githubRunnerCapabilityLabels[strings.ToLower(label)]
	return ok
}

// githubRunnerPoolIdentity is the last non-capability label in RUNNER_LABELS.
func githubRunnerPoolIdentity(labels []string) string {
	for i := len(labels) - 1; i >= 0; i-- {
		if !isGithubRunnerCapabilityLabel(labels[i]) {
			return labels[i]
		}
	}
	return ""
}

// cicdRunnerPoolIdentities returns labels reserved as pool identities.
// GithubRunner uniqueness uses the last non-capability label so shared
// labels such as linux or x64 can appear in any position.
func cicdRunnerPoolIdentities(workload *v1.Workload) []string {
	if commonworkload.IsCICDScalingRunnerSet(workload) {
		return scaleSetPoolLabels(workload)
	}
	identity := githubRunnerPoolIdentity(githubRunnerPoolLabels(workload))
	if identity == "" {
		return nil
	}
	return []string{identity}
}

// cicdRunnerPoolConflict compares pool identities without reserving capability labels.
func cicdRunnerPoolConflict(left, right *v1.Workload) (string, bool) {
	leftLabels := cicdRunnerPoolIdentities(left)
	rightLabels := cicdRunnerPoolIdentities(right)
	leftKeys := make(map[string]string, len(leftLabels))
	for _, label := range leftLabels {
		leftKeys[strings.ToLower(label)] = label
	}
	for _, label := range rightLabels {
		if wanted, ok := leftKeys[strings.ToLower(label)]; ok {
			return wanted, true
		}
	}
	return "", false
}

// validateCICDRunnerLabelsUnique rejects conflicting persistent and ARC runner labels.
func (v *WorkloadValidator) validateCICDRunnerLabelsUnique(ctx context.Context, workload *v1.Workload) error {
	var reader client.Reader = v.Client
	if v.secretReader != nil {
		reader = v.secretReader
	}
	if reader == nil {
		return nil
	}
	wanted := cicdRunnerPoolIdentities(workload)
	if len(wanted) == 0 {
		if commonworkload.IsCICDGithubRunner(workload) && len(githubRunnerPoolLabels(workload)) > 0 {
			return fmt.Errorf("github runner pool label must include a non-capability identity")
		}
		return fmt.Errorf("the %s of workload environment variables is empty", common.RunnerLabels)
	}
	list := &v1.WorkloadList{}
	if err := reader.List(ctx, list); err != nil {
		return err
	}
	configURL := strings.TrimSpace(workload.GetEnv(common.GithubConfigUrl))
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == workload.Name || other.IsEnd() {
			continue
		}
		if !commonworkload.IsCICDGithubRunner(other) &&
			!commonworkload.IsCICDScalingRunnerSet(other) {
			continue
		}
		if strings.TrimSpace(other.GetEnv(common.GithubConfigUrl)) != configURL {
			continue
		}
		if label, conflict := cicdRunnerPoolConflict(workload, other); conflict {
			return commonerrors.NewAlreadyExist(
				fmt.Sprintf("the github runner pool label %q is already in use", label))
		}
	}
	return nil
}

// validateTorchFT validates TorchFT workload configuration including environment variables and resource requirements.
func (v *WorkloadValidator) validateTorchFT(newWorkload, oldWorkload *v1.Workload) error {
	// TorchFT workloads require at least 2 resource configurations - one for lighthouse (index=0) and one for the worker groups
	if len(newWorkload.Spec.Resources) < 2 {
		return fmt.Errorf("insufficient resources for TorchFT: expected at least 2 resource configurations (lighthouse and worker groups), "+
			"got %d, resources: %v", len(newWorkload.Spec.Resources), newWorkload.Spec.Resources)
	}
	for i, img := range newWorkload.Spec.Images {
		if img == "" {
			return fmt.Errorf("images[%d] must not be empty", i)
		}
	}
	return v.validateReplicaCount(newWorkload, oldWorkload)
}

func (v *WorkloadValidator) validateReplicaCount(newWorkload, oldWorkload *v1.Workload) error {
	group, err := commonworkload.GetReplicaCount(newWorkload, common.ReplicaCount)
	if err != nil {
		return err
	}
	if group <= 0 || group > newWorkload.Spec.Resources[1].Replica ||
		(newWorkload.Spec.Resources[1].Replica%group) != 0 {
		return fmt.Errorf("the %s of workload environment is invalid: worker node count (%d) must be divisible by group count (%d)",
			common.ReplicaCount, newWorkload.Spec.Resources[1].Replica, group)
	}

	maxGroup, err := commonworkload.GetReplicaCount(newWorkload, common.MaxReplicaCount)
	if err != nil {
		return err
	}
	minGroup, err := commonworkload.GetReplicaCount(newWorkload, common.MinReplicaCount)
	if err != nil {
		return err
	}
	if group < minGroup || group > maxGroup {
		return fmt.Errorf("the %s of workload environment is invalid: group count (%d) must be between min group (%d) and max group (%d)",
			common.ReplicaCount, group, minGroup, maxGroup)
	}
	if oldWorkload != nil {
		oldMaxGroup, _ := commonworkload.GetReplicaCount(oldWorkload, common.MaxReplicaCount)
		oldMinGroup, _ := commonworkload.GetReplicaCount(oldWorkload, common.MinReplicaCount)
		oldGroup, _ := commonworkload.GetReplicaCount(oldWorkload, common.ReplicaCount)
		if maxGroup != oldMaxGroup {
			return fmt.Errorf("the %s of workload environment can not be changed", common.MaxReplicaCount)
		}
		if minGroup != oldMinGroup {
			return fmt.Errorf("the %s of workload environment can not be changed", common.MinReplicaCount)
		}

		if (oldWorkload.Spec.Resources[1].Replica / oldGroup) != (newWorkload.Spec.Resources[1].Replica / group) {
			return fmt.Errorf("the count of group nodes can not be changed")
		}
	}
	return nil
}

// validateRayJob validates RayJob workload configuration.
func (v *WorkloadValidator) validateRayJob(newWorkload, _ *v1.Workload) error {
	// RayJob workloads require at most 3 resource configurations - one for header group and two for the worker groups
	// The submitter is automatically added and occupies the resources[0] slot; therefore, it is excluded from the calculation.
	if len(newWorkload.Spec.Resources) > 4 {
		return fmt.Errorf("Expected at most 3 resource configurations (header and two worker groups), "+
			"resources: %v", newWorkload.Spec.Resources)
	}
	if len(newWorkload.Spec.Resources) < 2 || len(newWorkload.Spec.Images) < 2 {
		return fmt.Errorf("Expected at least 1 resource configurations (header), "+
			"resources: %v", newWorkload.Spec.Resources)
	}
	for i, img := range newWorkload.Spec.Images {
		if img == "" {
			return fmt.Errorf("images[%d] must not be empty", i)
		}
	}
	if val, ok := newWorkload.Spec.Env[common.RayJobEntrypoint]; !ok || val == "" {
		return fmt.Errorf("RayJob entrypoint is missing(use 'RAY_JOB_ENTRYPOINT' environment variable)")
	}
	return nil
}

// validateMonarchJob validates Monarch workload configuration including environment variables and resource requirements.
func (v *WorkloadValidator) validateMonarchJob(newWorkload, oldWorkload *v1.Workload) error {
	// Monarch workloads require 2 resource configurations - one for client (index=0) and one for the MonarchMesh(worker)
	if len(newWorkload.Spec.Resources) < 2 {
		return fmt.Errorf("insufficient resources for Monarch: required 2 resource configurations (client and mesh worker), "+
			"got %d, resources: %v", len(newWorkload.Spec.Resources), newWorkload.Spec.Resources)
	}
	if len(newWorkload.Spec.EntryPoints) == 0 || newWorkload.Spec.EntryPoints[0] == "" {
		return fmt.Errorf("the entryPoint of client is empty")
	}
	return v.validateReplicaCount(newWorkload, oldWorkload)
}

// validateDynamoDeployment enforces dynamo-specific invariants on the
// workload spec: legal role names, role/Resources length match (1:1 by index),
// mandatory frontend, mutually exclusive worker vs prefill/decode, matched
// prefill/decode pairs, and well-formed annotation enums (backend-framework,
// kv-transfer-backend, multinode.<role>).
func (v *WorkloadValidator) validateDynamoDeployment(workload *v1.Workload) error {
	if len(workload.Spec.Resources) == 0 {
		return commonerrors.NewBadRequest(
			"DynamoDeployment requires at least one resource (frontend)")
	}
	// The "dynamo-deployment" ResourceTemplate exposes five service-role slots
	// (role0..role4); the dispatcher's normalizeDynamoDGD step drops any slot
	// beyond len(Resources). Reject inputs that exceed this hard limit at
	// admission time so the API contract is explicit and errors surface here
	// rather than as silent truncation in the data plane.
	const maxDynamoResources = 5
	if len(workload.Spec.Resources) > maxDynamoResources {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"DynamoDeployment resources length %d exceeds maximum %d (role0..role4 slots)",
			len(workload.Spec.Resources), maxDynamoResources))
	}

	var errs []error

	switch val := commonworkload.GetDynamoBackendFramework(workload); val {
	case "sglang", "vllm", "trtllm":
	default:
		errs = append(errs, fmt.Errorf(
			"unknown backend-framework %q (allowed: sglang|vllm|trtllm)", val))
	}

	switch val := commonworkload.GetDynamoKVTransferBackend(workload); val {
	case common.DynamoKVBackendNixl, common.DynamoKVBackendMori,
		common.DynamoKVBackendMooncake:
	default:
		errs = append(errs, fmt.Errorf(
			"unknown kv-transfer-backend %q (allowed: nixl|mori|mooncake)", val))
	}

	roles := commonworkload.GetDynamoServiceRoles(workload)
	if len(roles) == 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"DynamoDeployment with %d resources requires explicit %s annotation",
			len(workload.Spec.Resources), v1.DynamoServiceRolesAnnotation))
	}
	if len(roles) != len(workload.Spec.Resources) {
		errs = append(errs, fmt.Errorf(
			"service-roles length (%d) must equal Resources length (%d)",
			len(roles), len(workload.Spec.Resources)))
	}

	roleCounts := map[string]int{}
	for _, r := range roles {
		switch r {
		case common.DynamoRoleFrontend, common.DynamoRoleWorker,
			common.DynamoRolePrefill, common.DynamoRoleDecode,
			common.DynamoRolePlanner, common.DynamoRoleEpp:
			roleCounts[r]++
		default:
			errs = append(errs, fmt.Errorf(
				"unknown service-role %q (allowed: frontend|worker|prefill|decode|planner|epp)", r))
		}
	}

	if roleCounts[common.DynamoRoleFrontend] != 1 {
		errs = append(errs, fmt.Errorf(
			"service-roles must contain exactly one 'frontend' (got %d)",
			roleCounts[common.DynamoRoleFrontend]))
	}
	if roleCounts[common.DynamoRolePlanner] > 1 {
		errs = append(errs, fmt.Errorf(
			"service-roles must contain at most one 'planner' (got %d)",
			roleCounts[common.DynamoRolePlanner]))
	}
	if roleCounts[common.DynamoRoleWorker] > 0 &&
		(roleCounts[common.DynamoRolePrefill] > 0 || roleCounts[common.DynamoRoleDecode] > 0) {
		errs = append(errs, fmt.Errorf(
			"service-roles cannot mix 'worker' (aggregated) with 'prefill'/'decode' (disaggregated)"))
	}
	// Disagg requires both prefill and decode; the operator routes KV
	// transfers between paired workers and a missing side hangs requests.
	if roleCounts[common.DynamoRolePrefill] != roleCounts[common.DynamoRoleDecode] {
		errs = append(errs, fmt.Errorf(
			"service-roles must declare matching 'prefill' and 'decode' counts (got prefill=%d decode=%d)",
			roleCounts[common.DynamoRolePrefill], roleCounts[common.DynamoRoleDecode]))
	}

	// multinode-roles: every listed role must be declared in service-roles.
	// The per-role node count comes from Resources[i].Replica (validated >0 by
	// validateResource), so no separate integer check is needed here.
	for _, role := range commonworkload.GetDynamoMultinodeRoles(workload) {
		if roleCounts[role] == 0 {
			errs = append(errs, fmt.Errorf(
				"multinode-roles references undeclared role %q (not in service-roles)", role))
		}
	}

	return utilerrors.NewAggregate(errs)
}

// validateSandbox validates sandbox workload configuration.
func (v *WorkloadValidator) validateSandbox(ctx context.Context, newWorkload, oldWorkload *v1.Workload) error {
	if len(v1.GetDisplayName(newWorkload)) > commonutils.MaxGeneratedNameLength {
		return fmt.Errorf("the displayName is too long, maximum length is %d", commonutils.MaxGeneratedNameLength)
	}
	if oldWorkload != nil && reflect.DeepEqual(oldWorkload.Spec.Hostpath, newWorkload.Spec.Hostpath) {
		return nil
	}
	if len(newWorkload.Spec.Hostpath) == 0 && !v1.HasAnnotation(newWorkload, v1.WorkloadHostPathReadWriteAnnotation) {
		return nil
	}
	workspace, err := getWorkspace(ctx, v.Client, newWorkload.Spec.Workspace)
	if err != nil {
		return err
	}
	if err = validateSandboxHostPath(newWorkload, workspace); err != nil {
		return err
	}
	if err = validateSandboxReadWriteHostPath(newWorkload, workspace); err != nil {
		return err
	}
	return v.validateSandboxReadWriteVolumes(ctx, newWorkload, workspace)
}

// validateSandboxReadWriteVolumes refuses a read-write hostpath entry of a sandbox whose volume
// lies inside a directory that a hostpath volume of a workspace of the same cluster mounts
// (commonworkload.HostPathVolumeAbove), and one that contains such a directory or overlaps the
// user directories of such a volume (commonworkload.HostPathVolumeInside).
func (v *WorkloadValidator) validateSandboxReadWriteVolumes(ctx context.Context,
	workload *v1.Workload, workspace *v1.Workspace) error {
	readWrite, _ := v1.ReadWriteHostPaths(workload)
	if len(readWrite) == 0 || workspace == nil {
		return nil
	}
	workspaces := &v1.WorkspaceList{}
	if err := v.List(ctx, workspaces); err != nil {
		return err
	}
	for _, path := range readWrite {
		root := commonworkload.DeclaredHostPathRoot(workspace, v1.SandboxScope, path).Root
		if name, above := commonworkload.HostPathVolumeAbove(workspaces.Items, workspace.Spec.Cluster, root); above != "" {
			return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadHostPathReadWriteAnnotation),
				fmt.Sprintf("workspace %s mounts %s, which contains the volume %s of %s", name, above, root, path))
		}
		if name, inside := commonworkload.HostPathVolumeInside(workspaces.Items, workspace.Spec.Cluster,
			filepath.Clean(path)); inside != "" {
			return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadHostPathReadWriteAnnotation),
				fmt.Sprintf("%s reaches %s, which workspace %s mounts", path, inside, name))
		}
	}
	return nil
}

// validateSandboxReadWriteHostPath holds the hostpath entries a sandbox asks to mount read-write
// (v1.WorkloadHostPathReadWriteAnnotation) to these rules: the sandbox mounts no workspace storage
// and does not ask for it read-only, each listed path is a hostpath entry that a sandbox may mount
// read-write (commonworkload.SandboxReadWriteHostPath), and no hostpath entry of the sandbox
// contains another, so that no read-only entry lies inside a read-write one. Paths are compared as
// written: a symbolic link inside the volume is followed when the entry is mounted on the
// cluster's own nodes.
func validateSandboxReadWriteHostPath(workload *v1.Workload, workspace *v1.Workspace) error {
	annotation := field.NewPath("annotations").Key(v1.WorkloadHostPathReadWriteAnnotation)
	readWrite, err := v1.ReadWriteHostPaths(workload)
	if err != nil {
		return field.Invalid(annotation, v1.GetAnnotation(workload, v1.WorkloadHostPathReadWriteAnnotation), err.Error())
	}
	if len(readWrite) == 0 {
		return nil
	}
	if v1.IsEnableWorkspaceStorage(workload) {
		return field.Forbidden(annotation, "a sandbox mounts a hostpath read-write only with workspace storage off")
	}
	if v1.IsWorkspaceStorageReadOnly(workload) {
		return field.Forbidden(annotation, "a sandbox with read-only workspace storage mounts hostpaths read-only")
	}
	entries := make([]string, 0, len(workload.Spec.Hostpath))
	for _, hostpath := range workload.Spec.Hostpath {
		entries = append(entries, filepath.Clean(hostpath))
	}
	for _, path := range readWrite {
		if !slice.Contains(entries, path) {
			return field.Invalid(annotation, path, "is not a hostpath entry of the sandbox")
		}
		if commonworkload.DeclaredHostPathRoot(workspace, v1.SandboxScope, path).ReadOnly {
			return field.Forbidden(annotation, fmt.Sprintf("workspace %s declares %s read-only",
				workload.Spec.Workspace, path))
		}
		if shared := commonworkload.ReadOnlySharedPathOverlapping(workspace, path); shared != "" {
			return field.Forbidden(annotation, fmt.Sprintf("workspace %s shares %s read-only, which %s overlaps",
				workload.Spec.Workspace, shared, path))
		}
		if !commonworkload.SandboxReadWriteHostPath(workspace, path) {
			return field.Forbidden(annotation, fmt.Sprintf(
				"%s does not lie under a single writable hostpath volume without user directories of workspace %s, "+
					"or contains the directory or the user directories of a hostpath volume",
				path, workload.Spec.Workspace))
		}
	}
	if a, b, overlap := commonworkload.OverlappingHostPaths(entries); overlap {
		return field.Forbidden(field.NewPath("spec").Key("hostpath"), fmt.Sprintf(
			"%s and %s overlap; a sandbox with a read-write hostpath mounts no hostpath inside another", a, b))
	}
	return nil
}

// validateSandboxHostPath restricts a sandbox's hostpath entries to the host paths the workspace
// declares for sandboxes: each entry must be a hostpath volume of the workspace mounted into the
// Sandbox scope, or a directory under one. A sandbox cannot bind an arbitrary node path.
func validateSandboxHostPath(workload *v1.Workload, workspace *v1.Workspace) error {
	undeclared := commonworkload.UndeclaredHostPaths(workspace, v1.SandboxScope, workload.Spec.Hostpath)
	if reason := commonworkload.PrivilegedVolumeRefusal(workspace, undeclared, workloadPrivilegedKind); reason != "" {
		return commonerrors.NewForbidden("a sandbox cannot mount it: " + reason)
	}
	if len(undeclared) > 0 {
		return commonerrors.NewForbidden(fmt.Sprintf("the hostpath %q of the sandbox is not declared "+
			"by workspace %s, only paths under %v are allowed", undeclared[0], workload.Spec.Workspace,
			declaredHostPaths(workspace, v1.SandboxScope)))
	}
	return nil
}

// validateHostPath restricts the hostpath entries of a workload that is not a sandbox (sandboxes
// follow validateSandbox) to the host paths its workspace declares for the workload's scope, or
// directories under them. Mounting any other node path needs the workload/privileged grant in the
// workspace, which only the apiserver can check; it records the grant on the workload with
// WorkloadHostPathAuthzAnnotation, which no request can set. A privileged workload took that grant
// to be created and reaches the node's file system anyway, so it is not restricted either.
// An update is judged only on the entries it adds, so a workload admitted earlier can still be
// updated after its workspace changed.
func (v *WorkloadValidator) validateHostPath(ctx context.Context, newWorkload, oldWorkload *v1.Workload) error {
	if v1.IsPrivileged(newWorkload) || v1.GetAnnotation(newWorkload, v1.WorkloadHostPathAuthzAnnotation) == v1.TrueStr {
		return nil
	}
	var added []string
	for _, hostPath := range newWorkload.Spec.Hostpath {
		if oldWorkload == nil || !slice.Contains(oldWorkload.Spec.Hostpath, hostPath) {
			added = append(added, hostPath)
		}
	}
	if len(added) == 0 {
		return nil
	}
	workspace, err := getWorkspace(ctx, v.Client, newWorkload.Spec.Workspace)
	if err != nil {
		return err
	}
	scope := commonworkload.GetScope(newWorkload)
	undeclared := commonworkload.UndeclaredHostPaths(workspace, scope, added)
	if reason := commonworkload.PrivilegedVolumeRefusal(workspace, undeclared, workloadPrivilegedKind); reason != "" {
		return commonerrors.NewForbidden(reason)
	}
	if len(undeclared) > 0 {
		return commonerrors.NewForbidden(fmt.Sprintf("the hostpath %q is not declared by workspace %s "+
			"for %s workloads, only paths under %v are allowed; mounting another host path requires "+
			"the %s grant in the workspace", undeclared[0], newWorkload.Spec.Workspace,
			newWorkload.SpecKind(), declaredHostPaths(workspace, scope), workloadPrivilegedKind))
	}
	return nil
}

// workloadPrivilegedKind is the resource a role grants to allow privileged workloads and host paths
// the workspace does not declare (authority.WorkloadPrivilegedKind in the apiserver).
const workloadPrivilegedKind = "workload/privileged"

// declaredHostPaths names what the workspace declares for the given scope
// (commonworkload.DeclaredHostPathRoots), the paths under which hostpath entries are admitted.
func declaredHostPaths(workspace *v1.Workspace, scope v1.WorkspaceScope) []string {
	var declared []string
	for _, root := range commonworkload.DeclaredHostPathRoots(workspace, scope) {
		declared = append(declared, root.String())
	}
	return declared
}

// validateResource validates the basic fields of a WorkloadResource to ensure they are properly set
// Checks that replica count, CPU, memory, and ephemeral storage are all specified and valid
// Returns an error if any required field is missing or invalid
func validateResource(resource *v1.WorkloadResource, workspaceName string) error {
	if resource == nil || workspaceName == corev1.NamespaceDefault {
		return nil
	}
	var errs []error
	if resource.Replica <= 0 {
		errs = append(errs, fmt.Errorf("the replica is empty"))
	}
	if resource.CPU == "" {
		errs = append(errs, fmt.Errorf("the cpu is empty"))
	}
	if resource.Memory == "" {
		errs = append(errs, fmt.Errorf("the memory is empty"))
	}
	if resource.EphemeralStorage == "" {
		errs = append(errs, fmt.Errorf("the ephemeralStorage is empty"))
	}
	if err := validateEphemeralStorageLimit(resource); err != nil {
		errs = append(errs, err)
	}
	if err := utilerrors.NewAggregate(errs); err != nil {
		return err
	}
	return nil
}

// validateEphemeralStorageLimit checks that an ephemeralStorageLimit, when set, is a
// positive quantity no smaller than ephemeralStorage: the pod requests ephemeralStorage
// and Kubernetes rejects a container whose limit is below its request.
func validateEphemeralStorageLimit(res *v1.WorkloadResource) error {
	if res.EphemeralStorageLimit == "" {
		return nil
	}
	limit, err := resource.ParseQuantity(res.EphemeralStorageLimit)
	if err != nil {
		return fmt.Errorf("invalid ephemeralStorageLimit %q: %v", res.EphemeralStorageLimit, err)
	}
	if limit.Sign() <= 0 {
		return fmt.Errorf("the ephemeralStorageLimit %q must be positive", res.EphemeralStorageLimit)
	}
	if res.EphemeralStorage == "" {
		return nil
	}
	request, err := resource.ParseQuantity(res.EphemeralStorage)
	if err != nil {
		return nil // reported by the ephemeralStorage checks
	}
	if limit.Cmp(request) < 0 {
		return fmt.Errorf("the ephemeralStorageLimit %s is smaller than the ephemeralStorage %s",
			res.EphemeralStorageLimit, res.EphemeralStorage)
	}
	return nil
}

// validateService validates service ports, protocol and type configuration.
func (v *WorkloadValidator) validateService(ctx context.Context, workload *v1.Workload) error {
	if workload.Spec.Service == nil {
		return nil
	}
	if err := validatePort("service", workload.Spec.Service.Port); err != nil {
		return err
	}
	if err := validatePort("service/target", workload.Spec.Service.TargetPort); err != nil {
		return err
	}
	if workload.Spec.Service.NodePort > 0 {
		if err := validatePort("service/node", workload.Spec.Service.NodePort); err != nil {
			return err
		}
		currentPorts := commonworkload.GetUsedHostPorts(ctx, v.Client, v1.GetClusterId(workload))
		_, existed := currentPorts[workload.Spec.Service.NodePort]
		if existed {
			return fmt.Errorf("the nodePort %d is already used", workload.Spec.Service.NodePort)
		}
	}
	if workload.Spec.Service.Protocol != corev1.ProtocolTCP && workload.Spec.Service.Protocol != corev1.ProtocolUDP {
		return fmt.Errorf("the service protocol only supports %s and %s",
			corev1.ProtocolTCP, corev1.ProtocolUDP)
	}
	if workload.Spec.Service.ServiceType != corev1.ServiceTypeClusterIP &&
		workload.Spec.Service.ServiceType != corev1.ServiceTypeNodePort {
		return fmt.Errorf("the service type only supports %s and %s",
			corev1.ServiceTypeClusterIP, corev1.ServiceTypeNodePort)
	}
	if workload.Spec.Service.ServiceType == corev1.ServiceTypeNodePort {
		if workload.Spec.Service.NodePort <= 0 {
			return fmt.Errorf("the nodePort is empty")
		}
	}
	svcName := commonworkload.GetK8sServiceName(workload)
	if svcName != "" {
		if errs := validation.IsDNS1035Label(svcName); len(errs) > 0 {
			return fmt.Errorf("invalid service name %s: %s", svcName, strings.Join(errs, ", "))
		}
		if err := v.validateServiceNameUnique(ctx, workload, svcName); err != nil {
			return err
		}
	}
	return nil
}

// validateServiceNameUnique rejects a Service name already used by another
// workload in the same workspace.
// validateServiceTargetPort refuses a hostNetwork workload whose Service targetPort is a host port that SaFE's
// own hostNetwork workloads always bind on their nodes: a RayJob's GCS, dashboard and metrics ports and a Monarch
// job's mesh port. The dispatcher binds the target port on the node as the job port, so such a workload cannot
// share a node with them, and one that does not declare the port fails to bind it. A workload of a kind that
// binds the port itself may use it. The Dynamo, Infera and Atom frontend port is left out, as it is also the
// default port of common serving engines. On an update the check runs only when the target port or the host
// network changes, so a workload created before it stays editable.
func validateServiceTargetPort(newWorkload, oldWorkload *v1.Workload) error {
	if newWorkload.Spec.Service == nil || !newWorkload.HasHostNetwork() {
		return nil
	}
	port := newWorkload.Spec.Service.TargetPort
	if oldWorkload != nil && oldWorkload.Spec.Service != nil && oldWorkload.HasHostNetwork() &&
		oldWorkload.Spec.Service.TargetPort == port {
		return nil
	}
	if port == common.DynamoFrontendPort {
		return nil
	}
	kinds := commonworkload.FixedHostPortKinds(port)
	if len(kinds) == 0 || slices.Contains(kinds, newWorkload.SpecKind()) {
		return nil
	}
	return fmt.Errorf("the service targetPort %d is a host port that %s workloads bind on their nodes, "+
		"which a hostNetwork workload cannot share; choose another targetPort", port, strings.Join(kinds, " and "))
}

func (v *WorkloadValidator) validateServiceNameUnique(ctx context.Context, workload *v1.Workload, svcName string) error {
	if v.Client == nil || workload.Spec.Workspace == "" {
		return nil
	}
	list := &v1.WorkloadList{}
	selector := labels.SelectorFromSet(map[string]string{v1.WorkspaceIdLabel: workload.Spec.Workspace})
	if err := v.Client.List(ctx, list, &client.ListOptions{LabelSelector: selector}); err != nil {
		return err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == workload.Name {
			continue
		}
		if other.Spec.Service == nil || !other.GetDeletionTimestamp().IsZero() {
			continue
		}
		if commonworkload.GetK8sServiceName(other) == svcName {
			return commonerrors.NewAlreadyExist(
				fmt.Sprintf("the service name %s is already used by workload %s", svcName, other.Name))
		}
	}
	return nil
}

// validateHealthCheck validates liveness and readiness probe configuration.
func (v *WorkloadValidator) validateHealthCheck(workload *v1.Workload) error {
	if workload.Spec.Liveness != nil {
		if workload.Spec.Liveness.Path == "" {
			return fmt.Errorf("the path for liveness is not found")
		}
		if err := validatePort("liveness", workload.Spec.Liveness.Port); err != nil {
			return err
		}
	}
	if workload.Spec.Readiness != nil {
		if workload.Spec.Readiness.Path == "" {
			return fmt.Errorf("the path for readiness is not found")
		}
		if err := validatePort("readiness", workload.Spec.Readiness.Port); err != nil {
			return err
		}
	}
	return nil
}

// validateWorkspace ensures the workspace exists.
func (v *WorkloadValidator) validateWorkspace(ctx context.Context, workload *v1.Workload) error {
	workspace, _ := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	if workspace == nil {
		if v1.GetOpsJobId(workload) == "" {
			return commonerrors.NewNotFound(v1.WorkspaceKind, workload.Spec.Workspace)
		}
		return nil
	}
	if v1.IsExternalWorkspace(workspace) {
		if !commonconfig.IsExternalExecutionEnable() {
			return commonerrors.NewForbidden(
				"external execution is not enabled in this deployment")
		}
		// Privileged / host-network pods ask for node privileges the provider refuses.
		// Reject at submission so the user sees a clear reason instead of a bind-time
		// refusal after capacity has already been claimed.
		if v1.IsPrivileged(workload) {
			return commonerrors.NewBadRequest(
				"external workloads cannot run as privileged")
		}
		if v1.IsForceHostNetwork(workload) {
			return commonerrors.NewBadRequest(
				"external workloads cannot force host network")
		}
		// The provider resolves run-as identity from primus-safe.user.account.
		// Without an SSO preferred name there is no account to stamp.
		if v1.GetUserAccount(workload) == "" {
			return commonerrors.NewBadRequest(
				"external workloads require a user account; log in via SSO once")
		}
		if err := validateExternalIntegerResources(workload); err != nil {
			return commonerrors.NewBadRequest(err.Error())
		}
		// An external workspace has no local capacity to measure a request against. Its
		// status.totalResources is empty until the provider publishes a node, and the
		// budget is arbitrated by the provider when the claim is made, so applying the
		// quota check here would reject every submission while the workspace is idle --
		// exactly the scale-from-zero case it exists to serve. Request shape is still
		// bounded by validateResourceEnough against the node flavor.
		return nil
	}
	if commonworkload.GetTotalReplica(workload) > workspace.Spec.Replica {
		requestResources, err := commonworkload.GetTotalResourceList(workload)
		if err != nil {
			return err
		}
		ok, _ := commonquantity.IsSubResource(requestResources, workspace.Status.TotalResources)
		if !ok {
			return commonerrors.NewQuotaInsufficient(
				fmt.Sprintf("Insufficient resource: request: %v, total: %v",
					requestResources, workspace.Status.TotalResources))
		}
	}
	return nil
}

// validateExternalIntegerResources requires whole-core CPU and whole-MiB memory so the
// provider's ResourceQuota accounting matches the Pod requests (R5).
func validateExternalIntegerResources(workload *v1.Workload) error {
	const mib int64 = 1024 * 1024
	for i, res := range workload.Spec.Resources {
		if res.CPU != "" {
			q, err := resource.ParseQuantity(res.CPU)
			if err != nil {
				return fmt.Errorf("resources[%d].cpu: %w", i, err)
			}
			if q.MilliValue()%1000 != 0 {
				return fmt.Errorf("external workloads require whole-core CPU, got %q", res.CPU)
			}
		}
		if res.Memory != "" {
			q, err := resource.ParseQuantity(res.Memory)
			if err != nil {
				return fmt.Errorf("resources[%d].memory: %w", i, err)
			}
			if q.Value()%mib != 0 {
				return fmt.Errorf("external workloads require whole-MiB memory, got %q", res.Memory)
			}
		}
	}
	return nil
}

// validateResourceEnough checks if the workload resources do not exceed node flavor limits.
func (v *WorkloadValidator) validateResourceEnough(ctx context.Context, workload *v1.Workload) error {
	if commonworkload.GetTotalReplica(workload) <= 0 {
		return nil
	}
	nf, err := getNodeFlavor(ctx, v.Client, v1.GetNodeFlavorId(workload))
	if nf == nil {
		return err
	}
	external := v.externalWorkspace(ctx, workload)
	for _, res := range workload.Spec.Resources {
		if err = validateFlavorResource(nf, &res, external); err != nil {
			return err
		}
	}
	return nil
}

// externalWorkspace reports whether the workload's workspace draws capacity from an external pool.
func (v *WorkloadValidator) externalWorkspace(ctx context.Context, workload *v1.Workload) bool {
	ws, err := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	if err != nil || ws == nil {
		return false
	}
	return v1.IsExternalWorkspace(ws)
}

// nodeCapacity returns the resources one node of the flavor can give this workload.
func (v *WorkloadValidator) nodeCapacity(ctx context.Context, workload *v1.Workload, nf *v1.NodeFlavor) corev1.ResourceList {
	return quantity.GetFlavorCapacity(nf.ToResourceList(commonconfig.GetRdmaName()), v.externalWorkspace(ctx, workload))
}

// validateResourceEnough checks if requested resources exceed per-node limits and configured thresholds.
func validateResourceEnough(nf *v1.NodeFlavor, res *v1.WorkloadResource) error {
	return validateFlavorResource(nf, res, false)
}

// validateFlavorResource checks one pod request against the node flavor.
// external leaves the CPU and memory reserve in the flavor capacity.
func validateFlavorResource(nf *v1.NodeFlavor, res *v1.WorkloadResource, external bool) error {
	nodeResources := nf.ToResourceList(commonconfig.GetRdmaName())
	availNodeResourceList := quantity.GetFlavorCapacity(nodeResources, external)

	// Validate if the request resource requests exceed the per-node resource limits
	podResourceList, err := commonworkload.GetPodResourceList(res)
	if err != nil {
		klog.ErrorS(err, "failed to get pod resource", "input", *res)
		return err
	}
	if ok, key := quantity.IsSubResource(podResourceList, availNodeResourceList); !ok {
		return commonerrors.NewForbidden(
			fmt.Sprintf("Resource request exceeds maximum available: %s, requested: %v, max.available: %v",
				key, podResourceList, availNodeResourceList))
	}

	// Validate if the share memory requests exceed the memory
	if res.SharedMemory != "" {
		shareMemQuantity, err := resource.ParseQuantity(res.SharedMemory)
		if err != nil {
			return err
		}
		maxMemoryQuantity := availNodeResourceList[corev1.ResourceMemory]
		if shareMemQuantity.Value() <= 0 || shareMemQuantity.Value() > maxMemoryQuantity.Value() {
			return fmt.Errorf("invalid share memory")
		}
	}

	// Validate if ephemeral storage requests exceed the limit
	if !floatutil.FloatEqual(commonconfig.GetMaxEphemeralStorePercent(), 0) {
		maxEphemeralStoreQuantity, _ := quantity.GetMaxEphemeralStoreQuantity(nodeResources)
		requestQuantity, ok := podResourceList[corev1.ResourceEphemeralStorage]
		if ok && maxEphemeralStoreQuantity.Cmp(requestQuantity) < 0 {
			return commonerrors.NewForbidden(
				fmt.Sprintf("Resource request exceeds maximum available: %s, requested: %v, max.available: %v",
					corev1.ResourceEphemeralStorage, requestQuantity, *maxEphemeralStoreQuantity))
		}
		if res.EphemeralStorageLimit != "" {
			limitQuantity, err := resource.ParseQuantity(res.EphemeralStorageLimit)
			if err != nil {
				return err
			}
			if maxEphemeralStoreQuantity.Cmp(limitQuantity) < 0 {
				return commonerrors.NewForbidden(
					fmt.Sprintf("Resource limit exceeds maximum available: %s, limit: %v, max.available: %v",
						corev1.ResourceEphemeralStorage, limitQuantity, *maxEphemeralStoreQuantity))
			}
		}
	}
	return nil
}

// validateTemplate ensures the resource template and task template for the workload kind exist.
func (v *WorkloadValidator) validateTemplate(ctx context.Context, workload *v1.Workload) error {
	workloadGVKs := commonworkload.GetWorkloadGVK(workload)
	for _, gvk := range workloadGVKs {
		if _, err := commonworkload.GetResourceTemplateByGVK(ctx, v.Client, gvk); err != nil {
			return err
		}
		if _, err := commonworkload.GetWorkloadTemplate(ctx, v.Client, gvk, v1.GetClusterId(workload)); err != nil {
			return err
		}
	}
	return nil
}

// validateImmutableFields ensures cluster, workspace, display name and GVK cannot be modified.
func (v *WorkloadValidator) validateImmutableFields(newWorkload, oldWorkload *v1.Workload) error {
	if newWorkload.Spec.Workspace != oldWorkload.Spec.Workspace {
		return field.Forbidden(field.NewPath("spec").Key("workspace"), "immutable")
	}
	if newWorkload.Spec.GroupVersionKind != oldWorkload.Spec.GroupVersionKind {
		return field.Forbidden(field.NewPath("spec").Key("gvk"), "immutable")
	}
	if newWorkload.GetOwnerWorkloadId() != oldWorkload.GetOwnerWorkloadId() {
		return field.Forbidden(field.NewPath("labels").Key(v1.OwnerLabel), "immutable")
	}
	if v1.GetAnnotation(newWorkload, v1.InferaIdleRolesAnnotation) !=
		v1.GetAnnotation(oldWorkload, v1.InferaIdleRolesAnnotation) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.InferaIdleRolesAnnotation), "immutable")
	}
	if v1.GetUserAccount(newWorkload) != v1.GetUserAccount(oldWorkload) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.UserAccountAnnotation), "immutable")
	}
	// Turning read-only workspace storage off would give a running workload write access it was
	// created without.
	if v1.IsWorkspaceStorageReadOnly(newWorkload) != v1.IsWorkspaceStorageReadOnly(oldWorkload) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkspaceStorageReadOnlyAnnotation), "immutable")
	}
	// The access mode of a mount is part of the Pod spec, which a running Pod cannot change.
	if v1.HasAnnotation(newWorkload, v1.WorkloadHostPathReadWriteAnnotation) !=
		v1.HasAnnotation(oldWorkload, v1.WorkloadHostPathReadWriteAnnotation) ||
		v1.GetAnnotation(newWorkload, v1.WorkloadHostPathReadWriteAnnotation) !=
			v1.GetAnnotation(oldWorkload, v1.WorkloadHostPathReadWriteAnnotation) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadHostPathReadWriteAnnotation), "immutable")
	}
	if v1.HasAnnotation(newWorkload, v1.WorkloadHostPathReadOnlyAnnotation) !=
		v1.HasAnnotation(oldWorkload, v1.WorkloadHostPathReadOnlyAnnotation) ||
		v1.GetAnnotation(newWorkload, v1.WorkloadHostPathReadOnlyAnnotation) !=
			v1.GetAnnotation(oldWorkload, v1.WorkloadHostPathReadOnlyAnnotation) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadHostPathReadOnlyAnnotation), "immutable")
	}
	// The mark of a directory key opens the workload to such keys: it can be taken off, and not put on.
	if v1.HasAnnotation(newWorkload, v1.WorkloadDirectoryKeyAnnotation) && !v1.HasAnnotation(oldWorkload, v1.WorkloadDirectoryKeyAnnotation) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadDirectoryKeyAnnotation), "immutable")
	}
	if v1.IsNodeVolumesOff(newWorkload) != v1.IsNodeVolumesOff(oldWorkload) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadNodeVolumesOffAnnotation), "immutable")
	}
	// A read-write hostpath is admitted only with workspace storage off.
	if readWrite, _ := v1.ReadWriteHostPaths(newWorkload); len(readWrite) > 0 &&
		v1.IsEnableWorkspaceStorage(newWorkload) != v1.IsEnableWorkspaceStorage(oldWorkload) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.UseWorkspaceStorageAnnotation),
			"immutable for a sandbox with a read-write hostpath")
	}
	// The egress sidecar is part of the Pod spec, which a running Pod cannot change.
	if (v1.GetAnnotation(newWorkload, v1.WorkloadEgressControlAnnotation) == v1.TrueStr) !=
		(v1.GetAnnotation(oldWorkload, v1.WorkloadEgressControlAnnotation) == v1.TrueStr) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadEgressControlAnnotation), "immutable")
	}
	// The Docker endpoint is part of the Pod spec, and turning it on takes a grant checked on create.
	if commonworkload.DockerInPod(newWorkload) != commonworkload.DockerInPod(oldWorkload) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadDockerInPodAnnotation), "immutable")
	}
	// The mark records the grant checked on create, and is what a later change is checked against.
	if v1.GetAnnotation(newWorkload, v1.WorkloadDockerInPodAuthzAnnotation) !=
		v1.GetAnnotation(oldWorkload, v1.WorkloadDockerInPodAuthzAnnotation) {
		return field.Forbidden(field.NewPath("annotations").Key(v1.WorkloadDockerInPodAuthzAnnotation), "immutable")
	}
	// The creator's id is what an external Pod's user id label carries, and with it the one user
	// directory the provider lets the Pod mount; changing it would hand the workload another
	// user's directory on its next dispatch.
	if v1.GetUserId(newWorkload) != v1.GetUserId(oldWorkload) {
		return field.Forbidden(field.NewPath("labels").Key(v1.UserIdLabel), "immutable")
	}
	if commonworkload.IsCICDScalingRunnerSet(newWorkload) {
		val1, _ := oldWorkload.Spec.Env[common.UnifiedJobEnable]
		val2, _ := newWorkload.Spec.Env[common.UnifiedJobEnable]
		if val1 != val2 {
			return field.Forbidden(field.NewPath("spec").Key("env").Key(common.UnifiedJobEnable), "immutable")
		}
	}
	if err := validatePrewarmExecutionUnchanged(newWorkload, oldWorkload); err != nil {
		return err
	}
	return nil
}

// validatePrewarmExecutionUnchanged keeps what a model prewarm workload runs, mounts and is placed on
// as it was created. The root privilege of its pod is granted to the generated workload only, so an
// update by its owner cannot change the image, the command, the environment, the hostPath or the node.
func validatePrewarmExecutionUnchanged(newWorkload, oldWorkload *v1.Workload) error {
	if !commonworkload.IsModelPrewarm(oldWorkload) {
		return nil
	}
	checks := []struct {
		name    string
		changed bool
	}{
		{"images", !equality.Semantic.DeepEqual(newWorkload.Spec.Images, oldWorkload.Spec.Images)},
		{"entryPoints", !equality.Semantic.DeepEqual(newWorkload.Spec.EntryPoints, oldWorkload.Spec.EntryPoints)},
		{"env", !equality.Semantic.DeepEqual(newWorkload.Spec.Env, oldWorkload.Spec.Env)},
		{"hostpath", !equality.Semantic.DeepEqual(newWorkload.Spec.Hostpath, oldWorkload.Spec.Hostpath)},
		{"customerLabels", !equality.Semantic.DeepEqual(newWorkload.Spec.CustomerLabels, oldWorkload.Spec.CustomerLabels)},
	}
	for _, check := range checks {
		if check.changed {
			return field.Forbidden(field.NewPath("spec").Key(check.name), "immutable for model prewarm workloads")
		}
	}
	return nil
}

// validateScope ensures the workspace supports the workload scope type.
func (v *WorkloadValidator) validateScope(ctx context.Context, workload *v1.Workload) error {
	if commonworkload.IsOpsJob(workload) {
		return nil
	}
	scope := commonworkload.GetScope(workload)
	if scope == "" {
		return commonerrors.NewBadRequest(fmt.Sprintf("unknown workload kind, %s", workload.SpecKind()))
	}
	workspace, err := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	if err != nil {
		return err
	}
	if workspace == nil || len(workspace.Spec.Scopes) == 0 {
		return nil
	}
	if !workspace.HasScope(scope) {
		return commonerrors.NewForbidden(
			fmt.Sprintf("The workspace only supports %v and does not support %s", workspace.Spec.Scopes, scope))
	}
	return nil
}

// validateCronJobs validates cron schedule syntax and unique identifiers.
func (v *WorkloadValidator) validateCronJobs(workload *v1.Workload) error {
	parseCronJob := func(job v1.CronJob) error {
		if job.Schedule == "" {
			return commonerrors.NewBadRequest("CronJob schedule is empty")
		}
		_, scheduleTime, err := timeutil.CvtTime3339ToCronStandard(job.Schedule)
		if err != nil {
			return err
		}
		if job.Action == v1.CronStart {
			if !workload.HasScheduled() {
				now := time.Now().UTC()
				oneYearLaterMinusOneMin := now.AddDate(1, 0, 0).Add(-time.Minute).UTC()
				if !scheduleTime.After(now) || scheduleTime.After(oneYearLaterMinusOneMin) {
					return commonerrors.NewBadRequest(fmt.Sprintf("Invalid schedulerTime(%s) of request, "+
						"it must be within one year in the future, currentTime: %s", job.Schedule, now.String()))
				}
			}
		}
		return nil
	}
	for _, cj := range workload.Spec.CronJobs {
		if err := parseCronJob(cj); err != nil {
			return err
		}
	}
	return nil
}

func (v *WorkloadValidator) validateSpecChanged(newWorkload, oldWorkload *v1.Workload) error {
	if newWorkload == nil || oldWorkload == nil {
		return nil
	}
	if commonworkload.IsApplication(newWorkload) || commonworkload.IsCICDScalingRunnerSet(oldWorkload) {
		return nil
	}
	if !v1.IsWorkloadDispatched(newWorkload) {
		return nil
	}
	isServiceChanged := func(newWorkload, oldWorkload *v1.Workload) bool {
		if newWorkload.Spec.Service == nil && oldWorkload.Spec.Service != nil {
			return true
		} else if oldWorkload.Spec.Service == nil && newWorkload.Spec.Service != nil {
			return true
		} else if newWorkload.Spec.Service != nil && oldWorkload.Spec.Service != nil {
			newService := *newWorkload.Spec.Service
			oldService := *oldWorkload.Spec.Service
			newService.Name = commonworkload.GetK8sServiceName(newWorkload)
			oldService.Name = commonworkload.GetK8sServiceName(oldWorkload)
			return !reflect.DeepEqual(newService, oldService)
		}
		return false
	}
	if !reflect.DeepEqual(newWorkload.Spec.Resources, oldWorkload.Spec.Resources) ||
		!equality.Semantic.DeepEqual(newWorkload.Spec.Images, oldWorkload.Spec.Images) ||
		!equality.Semantic.DeepEqual(newWorkload.Spec.EntryPoints, oldWorkload.Spec.EntryPoints) ||
		!equality.Semantic.DeepEqual(newWorkload.Spec.Env, oldWorkload.Spec.Env) ||
		!equality.Semantic.DeepEqual(newWorkload.Spec.CustomerLabels, oldWorkload.Spec.CustomerLabels) ||
		isServiceChanged(newWorkload, oldWorkload) {
		return commonerrors.NewConflict("Cannot update resource for a dispatched workload")
	}
	return nil
}

// getWorkload retrieves a workload by ID
func getWorkload(ctx context.Context, cli client.Client, workloadId string) (*v1.Workload, error) {
	workload := &v1.Workload{}
	if err := cli.Get(ctx, client.ObjectKey{Name: workloadId}, workload); err != nil {
		return nil, err
	}
	return workload, nil
}

func (m *WorkloadMutator) mutateCICDProxyOptIn(ctx context.Context, oldWorkload, workload *v1.Workload) error {
	if err := validateCICDProxyInput(ctx, m.Client, m.secretReader, workload, oldWorkload); err != nil {
		return err
	}
	if commonworkload.ExpectedCICDProxyOptIn(workload, oldWorkload) {
		v1.SetAnnotation(workload, v1.CICDProxyManagedAnnotation, v1.TrueStr)
	} else {
		v1.RemoveAnnotation(workload, v1.CICDProxyManagedAnnotation)
	}
	return nil
}

func validateCICDProxyAdmission(ctx context.Context, reader, secretReader client.Reader, workload, oldWorkload *v1.Workload) error {
	marker, present := workload.Annotations[v1.CICDProxyManagedAnnotation]
	expected := commonworkload.ExpectedCICDProxyOptIn(workload, oldWorkload)
	if present != expected || (present && marker != v1.TrueStr) {
		return fmt.Errorf("metadata.annotations[%s]: reserved admission marker does not match validated proxy opt-in", v1.CICDProxyManagedAnnotation)
	}
	return validateCICDProxyInput(ctx, reader, secretReader, workload, oldWorkload)
}

func validateCICDProxyInput(ctx context.Context, reader, secretReader client.Reader, workload, oldWorkload *v1.Workload) error {
	if !commonworkload.IsCICD(workload) || (oldWorkload != nil && reflect.DeepEqual(oldWorkload.Spec, workload.Spec)) {
		return nil
	}
	source := workload
	if commonworkload.IsCICDEphemeralRunner(workload) {
		config, err := commonworkload.ParseCICDProxy(workload.Spec.Env)
		if err != nil {
			return err
		}
		if config == nil {
			return nil
		}
		childEnv, _ := commonworkload.CICDProxyEnv(workload.Spec.Env)
		source, err = commonworkload.ResolveCICDProxySource(ctx, reader, workload)
		if err != nil {
			return err
		}
		if !commonworkload.IsCICDProxyManaged(source) {
			return nil
		}
		parentEnv, err := commonworkload.CICDProxyEnv(source.Spec.Env)
		if err != nil {
			return err
		}
		for _, key := range commonworkload.CICDProxyEnvKeys() {
			if value, exists := childEnv[key]; exists && value != parentEnv[key] {
				return fmt.Errorf("env.%s: must match the owning scale set Workload", key)
			}
		}
	}
	config, err := commonworkload.ParseCICDProxy(source.Spec.Env)
	if err != nil {
		return err
	}
	if secretReader == nil {
		secretReader = reader
	}
	return commonworkload.ReadCICDProxySecret(ctx, secretReader, source, config)
}
