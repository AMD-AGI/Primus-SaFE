/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type RequestWorkQueue = workqueue.TypedRateLimitingInterface[reconcile.Request]

const (
	PrimusSafePrefix = "primus-safe."
	PrimusSafeDomain = "primus-safe/"

	// general
	DisplayNameLabel = PrimusSafePrefix + "display.name"
	// Corresponding resource names in Kubernetes ResourceList, e.g. amd.com/gpu or nvidia.com/gpu
	GpuResourceNameAnnotation = PrimusSafePrefix + "gpu.resource.name"
	GpuProductAnnotation      = PrimusSafePrefix + "gpu.product"
	// the label for Control-plane node
	KubernetesControlPlane = "node-role.kubernetes.io/control-plane"
	// total retry count
	RetryCountAnnotation        = PrimusSafePrefix + "retry.count"
	DescriptionAnnotation       = PrimusSafePrefix + "description"
	ProtectLabel                = PrimusSafePrefix + "protect"
	MainContainerAnnotation     = PrimusSafePrefix + "main.container"
	OwnerLabel                  = PrimusSafePrefix + "owner"
	RequireNodeSpreadAnnotation = PrimusSafePrefix + "require.node.spread"
	// set to "false" on an AddonTemplate or an Addon to exclude it from automatic template upgrades
	AddonAutoUpgradeLabel = PrimusSafePrefix + "addon.auto.upgrade"

	// cicd
	CICDScaleSetIdAnnotation         = "runner-scale-set-id"
	CICDProxyManagedAnnotation       = PrimusSafePrefix + "cicd.proxy.managed"
	CICDScaleRunnerIdLabel           = PrimusSafePrefix + "scale.runner.id"
	GithubSecretIdAnnotation         = PrimusSafePrefix + "github.secret.id"
	GithubPreviousSecretIdAnnotation = PrimusSafePrefix + "github.previous.secret.id"
	// The Secret with the GitHub App that removes the runners of a GithubRunner from GitHub
	GithubAppSecretIdAnnotation = PrimusSafePrefix + "github.app.secret.id"
	// The label the runner registrations of a GithubRunner carry, recorded before its first dispatch
	GithubRunnerOwnerAnnotation = PrimusSafePrefix + "github.runner.owner"

	// node
	NodePrefix    = PrimusSafePrefix + "node."
	NodeFinalizer = PrimusSafeDomain + "node.finalizer"
	// The expected GPU count for the node, it should be annotated as a label
	NodeGpuCountLabel = NodePrefix + "gpu.count"
	// The node's last startup time
	NodeStartupTimeLabel            = NodePrefix + "startup.time"
	NodeHostnameLabel               = NodePrefix + "hostname"
	NodeLabelAction                 = NodePrefix + "label.action"
	NodeAnnotationAction            = NodePrefix + "annotation.action"
	NodeTemplateInstalledAnnotation = NodePrefix + "template.installed"
	NodeSubnetAnnotation            = NodePrefix + "subnet"
	// NodeScaledUpAnnotation marks a node that joined an adopted cluster through a KubeSpray scale-up.
	NodeScaledUpAnnotation = NodePrefix + "scaled.up"
	// disk.info: specifies the storage requirement with disk type (e.g., nvme) and expected block count.
	// node-agent will validate that available blocks meet or exceed this expectation.
	NodeDiskAnnotation        = NodePrefix + "disk.info"
	NodeIdLabel               = NodePrefix + "id"
	NodeManageRebootLabel     = "manage.reboot"
	NodeUnmanageNoRebootLabel = "unmanage.noreboot"
	NodeActionAdd             = "add"
	NodeActionRemove          = "remove"
	// NodeActionMigrate moves a node from the workspace carrying the action to another one.
	// Unlike add and remove it needs a target, so the annotation value is not the bare verb
	// but "migrate:<targetWorkspaceId>"; see BuildMigrateAction and ParseMigrateAction.
	NodeActionMigrate = "migrate"
	// NodeMigrateAnnotation marks a node that has been released by its source workspace and
	// is on its way to the target one. It is written in the same patch that clears
	// spec.workspace, so a node is never unbound without it, and scale-up skips a node
	// reserved for someone else -- without that, the window between the two bindings is
	// open to any workspace in the cluster looking for a node of the same flavor.
	NodeMigrateAnnotation = NodePrefix + "migrate.info"
	// DefaultNodeMigrateTimeout bounds how long a node may sit reserved for a migration that
	// never completes. It lives here because two components have to agree on it: the
	// reconciler gives up on the migration at this point, and the node webhook stops
	// honouring the reservation at the same point. Were the webhook the stricter of the two,
	// a reservation nobody is driving any more would keep the node unbindable for good.
	DefaultNodeMigrateTimeout = 30 * time.Minute

	// cluster
	ClusterPrefix                 = PrimusSafePrefix + "cluster."
	ClusterFinalizer              = PrimusSafeDomain + "cluster.finalizer"
	ClusterManagePrefix           = ClusterPrefix + "manage."
	ClusterManageActionLabel      = ClusterManagePrefix + "action"
	ClusterManageClusterLabel     = ClusterManagePrefix + "cluster"
	ClusterManageNodeLabel        = ClusterManagePrefix + "node"
	ClusterManageNodeClusterLabel = ClusterManagePrefix + "node.cluster"
	ClusterManageScaleDownLabel   = ClusterManagePrefix + "scale.down"
	ClusterIdLabel                = ClusterPrefix + "id"
	ClusterControlPlaneLabel      = ClusterPrefix + "control-plane"
	// ClusterAppliedKubeVersionAnnotation records the kube_version last applied by kubespray.
	ClusterAppliedKubeVersionAnnotation = ClusterPrefix + "applied.kube.version"
	// ClusterAppliedKubeSprayImageAnnotation records the kubespray image last applied.
	ClusterAppliedKubeSprayImageAnnotation = ClusterPrefix + "applied.kubespray.image"
	// ClusterAppliedKubeletMaxPodsAnnotation records the kubelet_max_pods last applied.
	ClusterAppliedKubeletMaxPodsAnnotation = ClusterPrefix + "applied.kubelet.max-pods"
	// ClusterUpgradeRetryCountAnnotation records failed attempts for the current target.
	ClusterUpgradeRetryCountAnnotation = ClusterPrefix + "upgrade.retry.count"
	// ClusterUpgradeRetryTargetAnnotation records the target the retry count belongs to.
	ClusterUpgradeRetryTargetAnnotation = ClusterPrefix + "upgrade.retry.target"
	// ClusterAdoptAnnotation marks an existing Kubernetes cluster that must be adopted, never installed.
	ClusterAdoptAnnotation = ClusterPrefix + "adopt"
	// ClusterAdoptNodeFlavorAnnotation names the NodeFlavor used for nodes that carry no flavor label.
	ClusterAdoptNodeFlavorAnnotation = ClusterPrefix + "adopt.node-flavor"
	// ClusterAdoptNodeTemplateAnnotation names the NodeTemplate whose addons are installed on adopted nodes.
	ClusterAdoptNodeTemplateAnnotation = ClusterPrefix + "adopt.node-template"
	// ClusterAdoptControlPlaneIPsAnnotation lists comma-separated control plane IPs used to read an adopted kubeconfig.
	ClusterAdoptControlPlaneIPsAnnotation = ClusterPrefix + "adopt.control-plane-ips"
	// ClusterAdoptWorkloadsAnnotation requests one import of the unfinished data plane Workloads of an adopted cluster.
	// It is removed once the import pass completes.
	ClusterAdoptWorkloadsAnnotation = ClusterPrefix + "adopt.workloads"
	// ClusterApiserverPortAnnotation sets the port used to reach the data plane apiserver on each control plane IP.
	ClusterApiserverPortAnnotation = ClusterPrefix + "apiserver.port"
	// ClusterApiserverServerNameAnnotation sets the TLS server name (SNI) sent to the data plane apiserver.
	ClusterApiserverServerNameAnnotation = ClusterPrefix + "apiserver.server-name"
	// DefaultApiserverPort is the data plane apiserver port used when no port annotation is set.
	DefaultApiserverPort = 6443

	// storage
	StoragePrefix              = PrimusSafePrefix + "storage."
	StorageFinalizer           = PrimusSafeDomain + "storage.finalizer"
	StorageDefaultClusterLabel = StoragePrefix + "default.cluster"
	StorageClusterNameLabel    = StoragePrefix + "cluster.name"

	// nodeflavor
	NodeFlavorPrefix  = PrimusSafePrefix + "nodeflavor."
	NodeFlavorIdLabel = NodeFlavorPrefix + "id"

	// workspace
	WorkspacePrefix    = PrimusSafePrefix + "workspace."
	WorkspaceFinalizer = PrimusSafeDomain + "workspace.finalizer"
	WorkspaceIdLabel   = WorkspacePrefix + "id"
	// WorkspaceAdoptAnnotation marks a workspace that already exists on the data plane.
	// The workspace controller records it and does not create or delete data plane resources.
	WorkspaceAdoptAnnotation = WorkspacePrefix + "adopt"
	// WorkspaceExternalLabel marks a workspace whose capacity is supplied by an external
	// execution provider rather than by managed physical nodes. The value "true" selects the
	// external path; any other value is native. It is immutable after creation, because flipping
	// it would change queue admission, scaling and node lifecycle under running workloads.
	WorkspaceExternalLabel = WorkspacePrefix + "external"
	// WorkspaceKubeSchedulerLabel is retained for compatibility with older objects that still
	// carry it. External workspaces always place via kube-scheduler; the label is ignored.
	WorkspaceKubeSchedulerLabel = WorkspacePrefix + "kube-scheduler"
	// ExternalBudgetQuotaName is the ResourceQuota, in the workspace's own namespace on its
	// data-plane cluster, whose spec.hard is the capacity budget of an external workspace. It
	// is maintained by whoever supplies the capacity; SaFE only reads it.
	ExternalBudgetQuotaName = "external-budget"
	WorkspaceNodesAction    = WorkspacePrefix + "nodes.action"
	WorkspaceForcedAction   = WorkspacePrefix + "forced.action"
	// WorkspaceNodesActionError carries why entries of a nodes.action request were
	// dropped instead of applied. Written by the controller when it gives up on a request that
	// cannot succeed on a retry, cleared by the mutating webhook when the next request is
	// accepted. It is also the mark that webhook reads a withdrawal by, so that it can give
	// back the replica it charged for the entries being dropped -- writing it beside a
	// nodes.action annotation that is not shrinking, or leaving it off one that is, changes
	// what a workspace ends up asking for.
	WorkspaceNodesActionError = WorkspacePrefix + "nodes.action.error"
	// WorkspaceGrantPending lists, comma separated, the user grants of a newly created workspace
	// that are applied once the workspace is stored: the workspace does not exist yet while its
	// admission runs, so the users are updated afterwards. Set by the mutating webhook on
	// creation, cleared by resource-manager when the grants are applied.
	WorkspaceGrantPending = WorkspacePrefix + "grant.pending"
	// WorkspaceGrantDefault is a pending grant of the workspace to every user.
	WorkspaceGrantDefault = "default"
	// WorkspaceGrantManagers is a pending grant of the workspace to its managers.
	WorkspaceGrantManagers = "managers"
	WorkspaceIdsAnnotation = WorkspacePrefix + "ids"
	SourceWorkloadIdLabel  = "source.workload.id"

	// WorkspaceSelectorAnnotation, on a Secret in the primus-safe namespace, is a label
	// selector in kubectl -l syntax over Workspace labels. resource-manager mirrors the Secret
	// into the namespace of every Workspace it matches, in addition to those listed in
	// WorkspaceIdsAnnotation, and removes the copies it made once a Workspace stops matching.
	// An empty value selects nothing. An invalid one (unparsable, a label outside
	// PrimusSafePrefix, a negative operator such as !=, notin or !key, a label other than the system-derived
	// WorkspaceSandboxScopeLabel, or a Secret not marked
	// with SecretBroadcastAnnotation) freezes the selector: nothing new is mirrored by it and
	// no copy is removed, and WorkspaceSelectorErrorAnnotation records why. Unlike the ids list it grants nothing:
	// checks that read WorkspaceIdsAnnotation as an authorisation do not read this.
	// Only WorkspaceSandboxScopeLabel may be selected on: other labels take their value from
	// what a workspace's creator submits, and so could pull the Secret into their namespace.
	WorkspaceSelectorAnnotation = WorkspacePrefix + "selector"
	// WorkspaceSelectorAppliedAnnotation is written by resource-manager: the workspaces a valid
	// selector last selected (a JSON array). While the selector is invalid it marks which
	// copies are the selector's, so only those are frozen. A missing or unreadable record is
	// unknown: every existing copy is left as it is until the selector is valid again or removed.
	WorkspaceSelectorAppliedAnnotation = WorkspacePrefix + "selector.applied"
	// SecretBroadcastAnnotation, set to "true" on a Secret, marks it as safe to copy into every
	// workspace a selector matches. A selector is only honoured on a Secret that carries it:
	// even a reserved label such as the sandbox scope is derived from Spec.Scopes, which the
	// people with update rights on a workspace can change, so they could pull a credential
	// into their own namespace. Do not set it on credentials; a CA bundle is the intended use.
	// Removing it, or setting it to anything but "true", freezes the selector: copies already
	// made stay and nothing new is mirrored. To stop mirroring, remove WorkspaceSelectorAnnotation.
	SecretBroadcastAnnotation = PrimusSafePrefix + "secret.broadcast"
	// WorkspaceSelectorErrorAnnotation is written by resource-manager on a Secret whose
	// selector was rejected, with the reason, and removed once the selector is valid again.
	WorkspaceSelectorErrorAnnotation = WorkspacePrefix + "selector.error"
	// WorkspaceMirrorConflictsAnnotation is written by resource-manager on a Secret in the
	// primus-safe namespace: the workspaces (a JSON array) whose namespace already holds a Secret
	// of the same name that resource-manager did not make and will not take over, so the Secret
	// was not mirrored there. Removed once there is no such workspace.
	WorkspaceMirrorConflictsAnnotation = WorkspacePrefix + "mirror.conflicts"
	// WorkspaceSandboxScopeLabel is derived from Spec.Scopes: "true" when the workspace accepts
	// Sandbox workloads (no scopes, or Sandbox among them), absent otherwise. The workspace
	// webhook sets it on each write; a workspace not written since the label existed may lack it,
	// so the Secret mirror matches selectors against the value derived from Spec.Scopes, and
	// kubectl -l can disagree for such a workspace until its next update. It exists so a
	// selector can name "every workspace that runs sandboxes".
	WorkspaceSandboxScopeLabel = WorkspacePrefix + "scope.sandbox"

	// external execution
	//
	// These reach the execution cluster on the pod itself and are what the provider
	// rechecks after binding. They are derived from the approved workload, never
	// copied from user input: an annotation a user could write by hand would otherwise be
	// an authorisation.
	ExternalExecutionPrefix = "autopilot.amd.com/"
	// ExternalExecutionPrefixLegacy is the pre-rename provider prefix. Read paths accept both
	// prefixes while Autopilot finishes flipping node labels.
	ExternalExecutionPrefixLegacy  = "safe-exec.amd.com/"
	ExternalExecutionLabel         = ExternalExecutionPrefix + "external"
	ExternalWorkloadUIDAnnotation  = ExternalExecutionPrefix + "workload-uid"
	ExternalDispatchGenAnnotation  = ExternalExecutionPrefix + "dispatch-generation"
	ExternalGangKeyAnnotation      = ExternalExecutionPrefix + "gang-key"
	ExternalAllocationIdAnnotation = ExternalExecutionPrefix + "allocation-id"
	// Identity the provider stamps on virtual Nodes in the execution cluster. SaFE admits
	// those Nodes into the admin plane; the provider never writes the SaFE Node CR.
	VirtualKubeletTypeLabelValue    = "virtual-kubelet"
	VirtualKubeletTypeLabelKey      = "type"
	ExternalWorkspaceLabel          = ExternalExecutionPrefix + "w"
	ExternalWorkspaceLabelLegacy    = ExternalExecutionPrefixLegacy + "w"
	ExternalProviderLabel           = ExternalExecutionPrefix + "provider"
	ExternalProviderLabelLegacy     = ExternalExecutionPrefixLegacy + "provider"
	ExternalAllocationIdLabel       = ExternalExecutionPrefix + "allocation-id"
	ExternalAllocationIdLabelLegacy = ExternalExecutionPrefixLegacy + "allocation-id"
	ExternalGenerationLabel         = ExternalExecutionPrefix + "generation"
	ExternalGenerationLabelLegacy   = ExternalExecutionPrefixLegacy + "generation"
	// ExternalLeaseEndLabel is the unix-seconds lease end stamped on VK nodes. Pods require
	// lease-end Gt <now+runtime+overhead> so they only land on nodes with enough remaining lease.
	ExternalLeaseEndLabel       = ExternalExecutionPrefix + "lease-end"
	ExternalLeaseEndLabelLegacy = ExternalExecutionPrefixLegacy + "lease-end"
	// ExternalProvisioningRequestTaint is the booking taint key for ProvisioningRequest nodes.
	ExternalProvisioningRequestTaint        = ExternalExecutionPrefix + "provisioning-request"
	ExternalHostKeyAnnotation               = ExternalExecutionPrefix + "host-key"
	ExternalHostKeyAnnotationLegacy         = ExternalExecutionPrefixLegacy + "host-key"
	ExternalObservedAtAnnotation            = ExternalExecutionPrefix + "observed-at"
	ExternalObservedAtAnnotationLegacy      = ExternalExecutionPrefixLegacy + "observed-at"
	ExternalValidUntilAnnotation            = ExternalExecutionPrefix + "valid-until"
	ExternalValidUntilAnnotationLegacy      = ExternalExecutionPrefixLegacy + "valid-until"
	ExternalAllocationPhaseAnnotation       = ExternalExecutionPrefix + "allocation-phase"
	ExternalAllocationPhaseAnnotationLegacy = ExternalExecutionPrefixLegacy + "allocation-phase"
	// ExternalFrontEndIPv4Annotation is the front-end IPv4 of the host behind a virtual
	// kubelet. SaFE mirrors it onto the admitted Node on every reconcile.
	ExternalFrontEndIPv4Annotation = ExternalExecutionPrefix + "front-end-ipv4"
	// ExternalBookingKeyMaxLen is the Kubernetes label/taint value limit. Autopilot
	// ledger.BookingKey refuses longer <namespace>.<prName> pairs.
	ExternalBookingKeyMaxLen = 63
	// ExternalVirtualKubeletTaint is the community-standard provider identity taint.
	// It selects pods onto the virtual node and must not by itself make the node
	// unavailable for capacity accounting.
	ExternalVirtualKubeletTaint = "virtual-kubelet.io/provider"
	// ExternalVirtualKubeletTaintScoped is the Autopilot-scoped identity taint.
	ExternalVirtualKubeletTaintScoped = ExternalExecutionPrefix + "virtual-kubelet"
	// ExternalVirtualKubeletTaintLegacy is the pre-rename SaFE-scoped taint key.
	ExternalVirtualKubeletTaintLegacy = ExternalExecutionPrefixLegacy + "virtual-kubelet"
	// ExternalSingleUnitKey is the unit key of a single-replica workload and of the master
	// unit of an RDMA gang, whose units all carry the same approved vector and image.
	ExternalSingleUnitKey = "master/0"
	// ExternalWorkerUnitKeyPrefix prefixes the unit key of each worker of an RDMA gang.
	ExternalWorkerUnitKeyPrefix = "worker/"
	// External PriorityClasses (preemptionPolicy=Never) are ensured by resource-manager
	// cluster-controller when external_execution.enabled is true. Pods only reference the names.
	ExternalPriorityClassHigh = "autopilot-external-high-priority"
	ExternalPriorityClassMed  = "autopilot-external-med-priority"
	ExternalPriorityClassLow  = "autopilot-external-low-priority"
	// PriorityClassManagedLabel marks PriorityClass objects created by SaFE. Cluster cleanup
	// deletes only objects that carry this label so pre-existing shared names are left alone.
	PriorityClassManagedLabel = PrimusSafePrefix + "priority-class.managed"

	// ExternalPlacementClaim is the legacy HTTP demand/claim path.
	ExternalPlacementClaim = "claim"
	// ExternalPlacementKubeScheduler places via kube-scheduler and ProvisioningRequest.
	ExternalPlacementKubeScheduler = "kube-scheduler"

	// Stages of a workload on the kube-scheduler external path, in the order a dispatch
	// generation passes them (see ExternalStageRank).
	// ExternalStageQueued: waiting in the SaFE queue before dispatch.
	ExternalStageQueued = "queued"
	// ExternalStageProvisioning: a gang's ProvisioningRequest is not provisioned yet.
	ExternalStageProvisioning = "provisioning"
	// ExternalStageWaitingNode: dispatched, a pod has no node. The waiting reason, as
	// NodeBootstrapping once a node is coming up, is recorded with the stage.
	ExternalStageWaitingNode = "waiting_node"
	// ExternalStageStarting: every pod has a node, not all of them run.
	ExternalStageStarting = "starting"
	// ExternalStageRunning: every pod runs.
	ExternalStageRunning = "running"
	// ExternalStageReleasing: the workload has ended or is being deleted and pods remain.
	ExternalStageReleasing = "releasing"

	// ProvisioningRequestClassName is the upstream class for atomic gang scale-up.
	ProvisioningRequestClassName = "best-effort-atomic-scale-up.autoscaling.x-k8s.io"
	// ConsumeProvisioningRequestAnnotation marks a Pod as consuming a ProvisioningRequest.
	ConsumeProvisioningRequestAnnotation = "autoscaling.x-k8s.io/consume-provisioning-request"
	// ExternalSchedulerName is the scheduler used on the virtual-kubelet cluster.
	ExternalSchedulerName = "kube-scheduler-plugins"

	// fault
	FaultPrefix    = PrimusSafePrefix + "fault."
	FaultFinalizer = PrimusSafeDomain + "fault.finalizer"
	FaultMonitorId = FaultPrefix + "monitor.id"

	// workload
	WorkloadPrefix               = PrimusSafePrefix + "workload."
	WorkloadFinalizer            = PrimusSafeDomain + "workload.finalizer"
	MonarchMeshFinalizer         = PrimusSafeDomain + "monarch.mesh.finalizer"
	WorkloadIdLabel              = WorkloadPrefix + "id"
	WorkloadUidLabel             = WorkloadPrefix + "uid"
	WorkloadDispatchedAnnotation = WorkloadPrefix + "dispatched"
	WorkloadScheduledAnnotation  = WorkloadPrefix + "scheduled"
	// WorkloadStopReasonAnnotation records why SaFE stopped the workload: low_utilization, timeout,
	// owner_cascade or manual. It is written before the workload is stopped and read when the pods
	// of the workload are removed. The sandbox control plane writes manual before an E2B kill deletes
	// the Workload.
	WorkloadStopReasonAnnotation = WorkloadPrefix + "stop-reason"
	// WorkloadStoppedByAnnotation is the id of the user who stopped the workload: the name of the User,
	// which, unlike the display name, is unique and does not change. It is written together with the
	// manual stop reason and read when the pods of the workload are removed: by the apiserver for a
	// stop through its API, and by the workload webhook, as the sandbox's user, when the sandbox control
	// plane records a manual stop before it deletes the Workload (an E2B kill).
	WorkloadStoppedByAnnotation = WorkloadPrefix + "stopped-by"
	// "true" keeps the workload out of its workspace's low GPU utilization policy.
	WorkloadLowUtilExemptAnnotation = "primus-safe.amd.com/low-util-exempt"
	// RFC3339 time the workload was first found idle under the low GPU utilization policy.
	WorkloadLowUtilDetectedAtAnnotation = "primus-safe.amd.com/low-util-detected-at"
	// RFC3339 time the stop countdown of an idle workload started: its detection, or the switch
	// of a dry-run policy to enforcement. Absent while the policy is a dry run.
	WorkloadLowUtilEnforcedAtAnnotation = "primus-safe.amd.com/low-util-enforced-at"
	// RFC3339 time the owner was last told of a low GPU utilization stop. Written after the
	// Detected entries the notice lists, and kept when the workload recovers.
	WorkloadLowUtilNotifiedAtAnnotation = "primus-safe.amd.com/low-util-notified-at"
	// RFC3339 time a detected workload was first found active again. Its detection is cleared
	// once it stays active for the policy cooldown.
	WorkloadLowUtilActiveSinceAnnotation = "primus-safe.amd.com/low-util-active-since"
	// QosRunningResourcesAnnotation stores the resource list still running while a
	// larger spec waits for the dispatcher to admit it.
	QosRunningResourcesAnnotation = WorkloadPrefix + "qos.running.resources"
	WorkloadPreemptedAnnotation   = WorkloadPrefix + "preempted"
	// WorkloadPlatformFaultAnnotation names the Fault that records that the platform ended the workload.
	WorkloadPlatformFaultAnnotation = WorkloadPrefix + "platform.fault"
	WorkloadKindLabel               = WorkloadPrefix + "kind"
	WorkloadVersionLabel            = WorkloadPrefix + "version"
	// WorkloadDefaultLabel marks the workload template that a cluster without its own template falls back to.
	WorkloadDefaultLabel              = WorkloadPrefix + "default"
	WorkloadDispatchCntLabel          = WorkloadPrefix + "dispatch.count"
	WorkloadReScheduledAnnotation     = WorkloadPrefix + "rescheduled"
	WorkloadDisableFailoverAnnotation = WorkloadPrefix + "disable.failover"
	WorkloadEnablePreemptAnnotation   = WorkloadPrefix + "enable.preempt"
	WorkloadPrivilegedAnnotation      = WorkloadPrefix + "privileged"
	WorkloadStatusOffloadAnnotation   = WorkloadPrefix + "status.offload"
	CronJobTimestampAnnotation        = WorkloadPrefix + "cronjob"
	EnvToBeRemovedAnnotation          = WorkloadPrefix + "env.to.remove"
	AdminControlPlaneAnnotation       = WorkloadPrefix + "admin.control.plane"
	ResourceIdAnnotation              = WorkloadPrefix + "resource.id"
	GroupIdLabel                      = WorkloadPrefix + "group.id"
	RootWorkloadIdLabel               = WorkloadPrefix + "root.id"
	K8sObjectIdLabel                  = PrimusSafePrefix + "k8s.object.id"
	// WorkloadAdoptAnnotation marks a Workload imported from the SaFE of an adopted cluster.
	WorkloadAdoptAnnotation = WorkloadPrefix + "adopt"
	// WorkloadAdoptUidAnnotation records the UID of the imported Workload on the data plane SaFE,
	// which the data plane objects it dispatched carry in their workload uid label.
	WorkloadAdoptUidAnnotation = WorkloadPrefix + "adopt.uid"
	// Set by the apiserver once the creator was authorized for workload/privileged in the workspace,
	// so the workload may mount host paths its workspace does not declare. Requests cannot set it:
	// the apiserver drops every primus-safe annotation a request carries.
	WorkloadHostPathAuthzAnnotation = WorkloadPrefix + "hostpath.authorized"
	// Set by the apiserver to the id of the user who was authorized for workload/long-runtime and
	// gave the workload a timeout above its runtime ceiling, or no timeout; removed when a later
	// patch brings the timeout back within it. Requests cannot set it: the apiserver drops every
	// primus-safe annotation a request carries, and the create check removes the mark before it
	// decides.
	WorkloadRuntimeExtendedByAnnotation = PrimusSafePrefix + "amd.com/runtime-extended-by"
	// Set on the pods of a workload that runs to completion, to the workload's timeout in seconds,
	// counted from the workload's start. Autopilot reads it, under its own domain, to place the pod
	// on a node that lives long enough. It is rewritten on running pods when the timeout changes.
	WorkloadTimeoutSecondsAnnotation = ExternalExecutionPrefix + "timeout-seconds"
	// Set by the apiserver once the creator was authorized for workload/privileged (workload/cicd-privileged
	// for a workload carrying WorkloadCICDPrivilegedAuthzAnnotation) in a workspace
	// with a volume that has requiresPrivilegedGrant, so the dispatcher mounts such volumes into the
	// workload. Requests cannot set it: the apiserver drops every primus-safe annotation a request
	// carries, and the check removes the mark before it decides.
	WorkloadPrivilegedVolumesAuthzAnnotation = WorkloadPrefix + "privileged.volumes.authorized"
	// Set by the apiserver once the creator was authorized for workload/cicd-privileged in the workspace,
	// for a CI/CD kind whose chart template runs privileged containers. Requests cannot set it: the
	// apiserver drops every primus-safe annotation a request carries, and the check removes the mark
	// before it decides.
	WorkloadCICDPrivilegedAuthzAnnotation = WorkloadPrefix + "cicd.privileged.authorized"
	// WorkloadDockerInPodAnnotation set to "true" gives the workload's pods a Docker endpoint: the
	// node's per-pod Docker socket on external capacity, a Docker daemon sidecar elsewhere. It is set
	// on create and cannot be changed afterwards. An EphemeralRunner or UnifiedJob takes the value of
	// its scale set.
	WorkloadDockerInPodAnnotation = WorkloadPrefix + "docker.in.pod"
	// Set by the apiserver once the creator was authorized for workload/privileged in a workspace
	// without external capacity, for a workload with WorkloadDockerInPodAnnotation whose kind has no
	// privileged template. Requests cannot set it: the apiserver drops every primus-safe annotation a
	// request carries, and the check removes the mark before it decides. The sandbox control plane
	// sets it on the workloads it creates, and the admission webhook admits it for an asserted user
	// who holds the grant.
	WorkloadDockerInPodAuthzAnnotation = WorkloadPrefix + "docker.in.pod.authorized"
	// Set by the apiserver when a system administrator created the workload with userDirMounts false.
	// An external workload with it mounts its hostPath volumes whole and refuses subPath entries, even
	// when external_execution.user_dir_mounts is on. Requests cannot set it: the apiserver drops every
	// primus-safe annotation a request carries.
	WorkloadUserDirMountsOffAnnotation = WorkloadPrefix + "user.dir.mounts.off"
	// WorkloadModelPrewarmDirAnnotation marks the pod of a model prewarm job on an external node, which
	// mounts its model directory below the declared root. Only the webhook sets it, for a verified job.
	WorkloadModelPrewarmDirAnnotation = WorkloadPrefix + "model.prewarm.dir"
	// Data-plane Kubernetes Service object name. Dispatcher and the service
	// API read this label instead of treating Workload.Name as the Service name.
	ServiceNameLabel              = PrimusSafePrefix + "service.name"
	UseWorkspaceStorageAnnotation = WorkloadPrefix + "use.workspace.storage"
	// WorkspaceStorageReadOnlyAnnotation set to "true" mounts every workspace volume into the
	// workload read-only, whatever the volume's access mode, and keeps an external Pod's user
	// directory out of it. It only takes write access away: a workload that does not use workspace
	// storage mounts nothing either way.
	WorkspaceStorageReadOnlyAnnotation = WorkloadPrefix + "workspace.storage.readonly"
	// WorkloadHostPathReadWriteAnnotation lists, as a JSON array, the spec.hostpath entries a Sandbox
	// mounts read-write; its other hostpath entries are mounted read-only. It is accepted only with
	// workspace storage off, and it is set on create and cannot be changed afterwards.
	WorkloadHostPathReadWriteAnnotation = WorkloadPrefix + "hostpath.readwrite"
	// WorkloadHostPathReadOnlyAnnotation lists, as a JSON array, the spec.hostpath entries a workload mounts
	// read-only. The apiserver sets it on create for the read-only directories of an API key. Requests cannot
	// set it: the apiserver drops every primus-safe annotation a request carries. It cannot be changed afterwards.
	WorkloadHostPathReadOnlyAnnotation = WorkloadPrefix + "hostpath.readonly"
	// WorkloadNodeVolumesOffAnnotation set to "true" replaces the node paths that the template of the workload's
	// kind mounts, such as /var/log, by empty volumes. The apiserver sets it on create for an API key limited to
	// directories, the admission webhook for the workloads of an isolated user. It cannot be changed afterwards.
	WorkloadNodeVolumesOffAnnotation = WorkloadPrefix + "node.volumes.off"
	// WorkloadDirectoryKeyAnnotation set to "true" marks a workload created with an API key limited to directories.
	// The apiserver sets it on create, and takes it off when another credential puts a secret value into the
	// workload's environment. It cannot be set afterwards.
	WorkloadDirectoryKeyAnnotation = WorkloadPrefix + "directory.key"
	// WorkloadEgressControlAnnotation set to "true" on a Sandbox gives its Pod the egress sidecar.
	// It is set on create and cannot be changed afterwards.
	WorkloadEgressControlAnnotation = "agent-sandbox.io/egress-control"
	ForceHostNetworkAnnotation      = WorkloadPrefix + "force.host.network"
	// For full-GPU jobs with required affinity, the system reserves a node during retries to ensure reuse.
	// Note: This feature is disabled when preemption is enabled
	RetryOnOriginalNodesAnnotation = PrimusSafePrefix + "retry.on.original.nodes"
	NodesAffinityAnnotation        = PrimusSafePrefix + "nodes.affinity"

	// user
	UserPrefix                  = PrimusSafePrefix + "user."
	UserIdLabel                 = UserPrefix + "id"
	UserNameAnnotation          = UserPrefix + "name"
	UserNameMd5Label            = UserPrefix + "name.md5"
	UserEmailAnnotation         = UserPrefix + "email"
	UserEmailMd5Label           = UserPrefix + "email.md5"
	UserAvatarUrlAnnotation     = UserPrefix + "avatar.url"
	UserTypeLabel               = UserPrefix + "type"
	UserPreferredNameAnnotation = UserPrefix + "preferred.name"
	// UserAccountAnnotation carries the submitter's NTID (local part of preferred name).
	// External execution uses it as the workload identity for container runAs mapping.
	UserAccountAnnotation = UserPrefix + "account"
	// UserEncryptedAPIKeyAnnotation holds the caller's API key ciphertext (AES via crypto secret).
	// Set on CICD create; job-manager decrypts it into USER_APIKEY.
	UserEncryptedAPIKeyAnnotation    = UserPrefix + "encrypted-api-key"
	UserEnableNotificationAnnotation = UserPrefix + "enable.notification"
	// UserPlatformNoticeAnnotation, "true" or "false", is whether a user is told of the trouble the platform has with the
	// user's workloads; the installation's default without it.
	UserPlatformNoticeAnnotation = UserPrefix + "platform.notice"

	// secret
	SecretPrefix    = PrimusSafePrefix + "secret."
	SecretFinalizer = PrimusSafeDomain + "secret.finalizer"
	SecretTypeLabel = SecretPrefix + "type"

	// exporter
	ExporterFinalizer = PrimusSafeDomain + "exporter.finalizer"

	// job
	OpsJobPrefix                      = PrimusSafePrefix + "ops.job."
	OpsJobIdLabel                     = OpsJobPrefix + "id"
	OpsJobTypeLabel                   = OpsJobPrefix + "type"
	OpsJobSecurityOperationAnnotation = OpsJobPrefix + "security.operation"
	OpsJobBatchCountAnnotation        = OpsJobPrefix + "batch.count"
	OpsJobAvailRatioAnnotation        = OpsJobPrefix + "avail.ratio"
	// Short keys (mp.r/mp.s) keep request+job UID within the 63-char annotation limit.
	OpsJobModelPrewarmPrefix            = OpsJobPrefix + "mp."
	OpsJobModelPrewarmRequestAnnotation = OpsJobModelPrewarmPrefix + "r."
	OpsJobModelPrewarmResultAnnotation  = OpsJobModelPrewarmPrefix + "s."
	// Holds the terminal results of the external nodes of a model prewarm job, by admin node name.
	OpsJobModelPrewarmExternalResultsAnnotation = OpsJobModelPrewarmPrefix + "e"
	OpsJobFinalizer                             = PrimusSafeDomain + "ops.job.finalizer"

	// addon
	AddonPrefix       = PrimusSafePrefix + "addon."
	AddonFinalizer    = AddonPrefix + "finalizer"
	AddonDefaultLabel = AddonPrefix + "default"
	// Comma-separated cluster names that do not receive a default AddonTemplate.
	AddonDefaultSkipClustersAnnotation = AddonPrefix + "default.skip-clusters"
	// Marks an Addon whose chart was already installed in an adopted cluster by another release.
	AddonPreinstalledAnnotation = AddonPrefix + "preinstalled"
	// Set to "true" on an Addon before deleting it to leave its helm release installed, so that another Addon, such
	// as one of an AddonSuite, can take the release over.
	AddonKeepReleaseAnnotation = AddonPrefix + "keep-release"
	// Set on the AddonTemplates and Addons an AddonSuite generates: the suite and the service they belong to.
	AddonSuiteLabel   = AddonPrefix + "suite"
	AddonServiceLabel = AddonPrefix + "service"
	// Set on an AddonSuite to a cluster name to wait again for the failed services on that cluster, with their
	// timeouts counted from then; removed once picked up. helm itself is retried by the Addon controller.
	AddonSuiteRetryAnnotation = AddonPrefix + "suite.retry"
	// Set on an AddonSuite to a comma-separated list of <cluster>/<service>: uninstalling those services also deletes
	// their persistent volume claims. Without it, uninstalling keeps the data.
	AddonSuitePurgeDataAnnotation = AddonPrefix + "suite.purge-data"
	AddonSuiteFinalizer           = AddonPrefix + "suite.finalizer"
	// Set by a chart on a Service of its release manifest: the Addon health probe
	// GETs this path through the data-plane apiserver's service proxy, on the port named or numbered by
	// AddonHealthPortAnnotation (the Service's first port when absent). Any 2xx answer counts as healthy.
	AddonHealthPathAnnotation = AddonPrefix + "health-path"
	AddonHealthPortAnnotation = AddonPrefix + "health-port"
	// The scheme the health path is called with: http (the default) or https.
	AddonHealthSchemeAnnotation = AddonPrefix + "health-scheme"

	// model
	ModelPrefix              = PrimusSafePrefix + "model."
	ModelIdLabel             = ModelPrefix + "id"
	ModelS3ImportLabel       = ModelPrefix + "s3-import"          // value "true": model created via API accessMode s3_sync
	ModelS3SourceSecretAnn   = ModelPrefix + "s3-source-secret"   // annotation: Secret name in primus-safe namespace
	ModelS3SourceEndpointAnn = ModelPrefix + "s3-source-endpoint" // annotation: user-provided HTTP(S) endpoint for the source bucket
	SourceModelIdLabel       = PrimusSafePrefix + "source-model"
	// ModelInspectAnnotation records that the model's config.json was read once: "done" or "failed".
	ModelInspectAnnotation = ModelPrefix + "inspect"
	// ModelInspectErrorAnnotation records why reading the model's config.json failed.
	ModelInspectErrorAnnotation = ModelPrefix + "inspect-error"
	// PostTrainingRegistryConfigMap is the ConfigMap of the Post Training registry; it exists only when Post
	// Training is enabled.
	PostTrainingRegistryConfigMap = "post-training-registry"

	// post training: workloads and models of a Post Training run carry the run id;
	// workloads also carry their role in the run.
	PostTrainingPrefix     = PrimusSafePrefix + "post-training."
	PostTrainingRunIdLabel = PostTrainingPrefix + "run-id"
	PostTrainingRoleLabel  = PostTrainingPrefix + "role"
	PostTrainingRoleTrain  = "train"
	// PostTrainingConvertCacheLabel carries the id of the conversion cache a model-cleanup job removes.
	PostTrainingConvertCacheLabel = PostTrainingPrefix + "convert-cache"

	// dynamo (DynamoDeployment workload kind; see Phase 2 of the dynamo
	// integration plan). Webhook/dispatcher read these to decide deployment
	// shape (aggregated / disagg / multi-node TP) without extending the
	// Workload CRD schema.
	DynamoPrefix = PrimusSafePrefix + "dynamo."
	// service-roles: comma-separated role names, positionally matching
	// Workload.Spec.Resources, e.g. "frontend,prefill,decode,planner".
	DynamoServiceRolesAnnotation = DynamoPrefix + "service-roles"
	// kv-transfer-backend: nixl|mori|mooncake; default nixl.
	DynamoKVTransferBackendAnnotation = DynamoPrefix + "kv-transfer-backend"
	// multinode-roles: comma-separated role names that run as a multi-node
	// LeaderWorkerSet (tensor parallel spanning multiple nodes), e.g.
	// "primus-safe.dynamo.multinode-roles: worker". For a role listed here the
	// node count is taken from that role's Resources[i].Replica; a role not
	// listed uses Replica as plain Deployment replica count instead.
	DynamoMultinodeRolesAnnotation = DynamoPrefix + "multinode-roles"
	// backend-framework: sglang|vllm|trtllm; default sglang.
	DynamoBackendFrameworkAnnotation = DynamoPrefix + "backend-framework"

	// infera (InferaDeployment workload kind). The Infera analogue
	// of the dynamo.* annotations above: same semantics, but the dispatcher
	// renders a infera.amd.com/v1alpha1 InferaDeployment reconciled by the
	// standalone Infera operator (no upstream nvidia.com dynamo operator).
	InferaPrefix = PrimusSafePrefix + "infera."
	// service-roles: comma-separated role names positionally matching
	// Workload.Spec.Resources, e.g. "frontend,prefill,decode".
	InferaServiceRolesAnnotation = InferaPrefix + "service-roles"
	// kv-transfer-backend: nixl|mori|mooncake; default nixl.
	InferaKVTransferBackendAnnotation = InferaPrefix + "kv-transfer-backend"
	// multinode-roles: comma-separated roles that run as a multi-node
	// LeaderWorkerSet (node count = that role's Resources[i].Replica).
	InferaMultinodeRolesAnnotation = InferaPrefix + "multinode-roles"
	// backend-framework: sglang|vllm; default sglang.
	InferaBackendFrameworkAnnotation = InferaPrefix + "backend-framework"
	// idle-roles: comma-separated roles whose pods deploy idle, with the engine
	// launched out-of-band over SSH afterwards. Such a worker never registers,
	// so it never opens its readiness port and would sit NotReady forever;
	// the operator's readiness probe is therefore skipped for it. Every other
	// role keeps the probe, which is what holds a surge rollout back until the
	// replacement can actually serve.
	InferaIdleRolesAnnotation = InferaPrefix + "idle-roles"
)

type SecretType string

const (
	TrueStr = "true"

	K8sHostName = "kubernetes.io/hostname"

	AddonMonitorId       = "501"
	StickyNodesMonitorId = "502"

	SecretImage   SecretType = "image"
	SecretSSH     SecretType = "ssh"
	SecretGeneral SecretType = "general"
)

// NodeMigrateInfo is the payload of NodeMigrateAnnotation: the migration a node is in the
// middle of. From is kept so an abandoned migration can be rolled back to where it started,
// and StartTime so it can be recognised as abandoned in the first place.
type NodeMigrateInfo struct {
	From      string       `json:"from,omitempty"`
	Target    string       `json:"target,omitempty"`
	StartTime *metav1.Time `json:"startTime,omitempty"`
}

type DiskInfo struct {
	// disk type, e.g. "ssd", "sata", "nvme"
	Type StorageType `json:"type,omitempty"`
	// Number of disks when diskFlavor is set
	Count            int   `json:"count,omitempty"`
	EphemeralStorage int64 `json:"ephemeralStorage,omitempty"`
}
