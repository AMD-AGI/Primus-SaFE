/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type (
	WorkloadPhase string
	CronAction    string
)

const (
	WorkloadKind = "Workload"

	WorkloadSucceeded WorkloadPhase = "Succeeded"
	WorkloadFailed    WorkloadPhase = "Failed"
	WorkloadPending   WorkloadPhase = "Pending"
	WorkloadRunning   WorkloadPhase = "Running"
	// only for deployment/statefulSet
	WorkloadUpdating WorkloadPhase = "Updating"
	// only for deployment/statefulSet/AutoscalingRunnerSet/MonarchJob
	WorkloadNotReady WorkloadPhase = "NotReady"
	WorkloadStopped  WorkloadPhase = "Stopped"

	CronStart CronAction = "start"
	CronScale CronAction = "scale"
)

type WorkloadConditionType string

const (
	AdminScheduling WorkloadConditionType = "AdminScheduling"
	AdminScheduled  WorkloadConditionType = "AdminScheduled"
	AdminDispatched WorkloadConditionType = "AdminDispatched"
	K8sPending      WorkloadConditionType = "K8sPending"
	K8sSucceeded    WorkloadConditionType = "K8sSucceeded"
	K8sFailed       WorkloadConditionType = "K8sFailed"
	// only for deployment/statefulSet/Sandbox
	K8sNotReady   WorkloadConditionType = "K8sNotReady"
	K8sRunning    WorkloadConditionType = "K8sRunning"
	K8sUpdating   WorkloadConditionType = "K8sUpdating"
	K8sDeleted    WorkloadConditionType = "K8sDeleted"
	AdminFailover WorkloadConditionType = "AdminFailover"
	AdminFailed   WorkloadConditionType = "AdminFailed"
	AdminStopped  WorkloadConditionType = "AdminStopped"

	AdminLowUtilization WorkloadConditionType = "AdminLowUtilization"
	// A timeout above the runtime ceiling was set by a user holding workload/long-runtime.
	RuntimeExtended WorkloadConditionType = "RuntimeExtended"
	// The workload was exempted from, or put back under, the low utilization policy by a user
	// holding workload/low-util-exempt. Reason Set or Cleared.
	LowUtilizationExempt WorkloadConditionType = "LowUtilizationExempt"
)

type WorkloadResource struct {
	// Number of requested nodes
	Replica int `json:"replica"`
	// Requested CPU core count (e.g., 128)
	CPU string `json:"cpu"`
	// Requested GPU card count (e.g., 8)
	GPU string `json:"gpu,omitempty"`
	// This field is set internally. e.g. amd.com/gpu
	GPUName string `json:"gpuName,omitempty"`
	// Requested Memory size (e.g., 128Gi)
	Memory string `json:"memory"`
	// Requested Shared Memory size (e.g., 128Gi). Used for sharing data between processes. default: Memory/2
	SharedMemory string `json:"sharedMemory,omitempty"`
	// Ephemeral-storage for pod. default 50Gi
	// It is the request the pod is scheduled with, and also its limit unless EphemeralStorageLimit is set.
	EphemeralStorage string `json:"ephemeralStorage,omitempty"`
	// Ephemeral-storage limit for pod (e.g., 100Gi). Optional; when empty the limit equals EphemeralStorage.
	// When set it must not be smaller than EphemeralStorage. Only the limit is raised: scheduling and quota
	// still count EphemeralStorage, and the kubelet evicts the pod when its usage passes this limit.
	EphemeralStorageLimit string `json:"ephemeralStorageLimit,omitempty"`
	// RDMA resource is effective only with hostNetwork enabled (default: 1).
	// This field is set internally
	RdmaResource string `json:"rdmaResource,omitempty"`
}

func (w *WorkloadResource) HasGpu() bool {
	if w.GPU != "" && w.GPU != "0" {
		return true
	}
	return false
}

type HealthCheck struct {
	// Liveness probe HTTP path
	Path string `json:"path"`
	// Liveness probe port
	Port int `json:"port"`
	// Initial delay seconds. default 600s
	InitialDelaySeconds int `json:"initialDelaySeconds,omitempty"`
	// Period check interval. default 3s
	PeriodSeconds int `json:"periodSeconds,omitempty"`
	// Failure retry limit. default 3
	FailureThreshold int `json:"failureThreshold,omitempty"`
	// Probe timeout. When unset, the Kubernetes default of 1s is used.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

type Service struct {
	// Kubernetes Service object name. When empty, the webhook defaults it to
	// the workload name and stamps ServiceNameLabel on the Workload.
	Name string `json:"name,omitempty"`
	// Service protocol, e.g. TCP/UDP, default TCP
	Protocol corev1.Protocol `json:"protocol"`
	// Service port for external access, Defaults to targetPort.
	Port int `json:"port,omitempty"`
	// Port of Host Node (for NodePort type)
	NodePort int `json:"nodePort,omitempty"`
	// Target container port
	TargetPort int `json:"targetPort"`
	// Service type, e.g. ClusterIP/NodePort
	ServiceType corev1.ServiceType `json:"serviceType"`
	// Extra label selectors merged on top of the default workload selector
	// when dispatcher creates the K8s Service. Use case: a multi-pod workload
	// (e.g. RayJob head + workers) where only one role actually listens on
	// the target port — pass {primus-safe.amd.com/ray-role: head} to limit
	// endpoints to the head pod, otherwise traffic round-robins to workers
	// and hits connection refused.
	ExtraSelectors map[string]string `json:"extraSelectors,omitempty"`
	// Extended environment variable
	Extends map[string]string `json:"extends,omitempty"`
}

type CronJob struct {
	// Scheduled execution time, e.g. "2025-09-30T16:04:00.000Z" or "0 3 * * *"
	// Note: Only minute-level input is supported; seconds are not supported.
	Schedule string `json:"schedule"`
	// The action to take when the schedule is triggered. e.g. start or scale
	Action CronAction `json:"action"`
}

type SecretEntity struct {
	// Secret id, required
	Id string `json:"id"`
	// Secret type, optional. e.g. ssh/image/general
	Type SecretType `json:"type,omitempty"`
	// AsEnv also exposes the keys of a general secret to every container as environment variables, optional.
	// Only keys that are valid environment variable names (e.g. WANDB_API_KEY) are exposed; the kubelet skips others such as config.json.
	AsEnv bool `json:"asEnv,omitempty"`
}

type WorkloadSpec struct {
	// Resource requirements, It may involve multiple resources, e.g., a PyTorchJob with master and worker roles.
	Resources []WorkloadResource `json:"resources,omitempty"`
	// Requested workspace id
	Workspace string `json:"workspace"`
	// The address of the image used by the workload
	// It must match the length of resources.
	Images []string `json:"images,omitempty"`
	// Workload startup command, required in base64 encoding
	// It must match the length of resources.
	EntryPoints []string `json:"entryPoints,omitempty"`
	// The container port for workload(only for pytorch-job), This field is set internally
	JobPort int `json:"jobPort,omitempty"`
	// Environment variable for workload
	Env map[string]string `json:"env,omitempty"`
	// Supervision flag for the workload. When enabled, it performs operations like hang detection
	IsSupervised bool `json:"isSupervised,omitempty"`
	// Group: An extension field that is not currently in use
	// Version: version of workload, default value is v1
	// Kind: kind of workload, Valid values includes: PyTorchJob/Deployment/StatefulSet/Authoring/AutoscalingRunnerSet/GithubRunner, default PyTorchJob
	// AutoscalingRunnerSet is a CI/CD configuration, and if enabled, it requires NFS storage support.
	// GithubRunner is a persistent self-hosted GitHub Actions runner StatefulSet.
	GroupVersionKind `json:"groupVersionKind"`
	// Failure retry limit. default: 0
	MaxRetry int `json:"maxRetry,omitempty"`
	// Workload scheduling priority. Defaults is 0, valid range: 0–2
	Priority int `json:"priority"`
	// The lifecycle of the workload after completion, in seconds. default 60.
	TTLSecondsAfterFinished *int `json:"ttlSecondsAfterFinished,omitempty"`
	// Workload timeout in seconds. default 0 (no timeout).
	// Counted from status.startTime, once the workload is running, for all
	// replicas at once. Time spent queued, before startTime, does not count. A
	// PATCH may change it on a running workload; the new value is still counted
	// from startTime, and a value that is already reached stops the workload.
	// The pods of a workload that runs to completion carry the timeout in the
	// annotation autopilot.amd.com/timeout-seconds, which is rewritten when
	// it changes; the pods have no activeDeadlineSeconds of their own.
	Timeout *int `json:"timeout,omitempty"`
	// Maximum time in seconds the workload may wait to start. default 0 (disabled).
	// Counted from the creation of the workload, or from its scheduled start time when that is later,
	// until status.startTime is set, that is,
	// while the workload is queued, or dispatched and not running yet. A workload that has not
	// started when it is reached is stopped. A PATCH may change it until the workload starts.
	PendingTimeout *int `json:"pendingTimeout,omitempty"`
	// The workload will run on nodes with the user-specified labels.
	// If multiple labels are specified, all of them must be satisfied.
	CustomerLabels map[string]string `json:"customerLabels,omitempty"`
	// K8s liveness check. used for deployment/statefulSet
	Liveness *HealthCheck `json:"liveness,omitempty"`
	// K8s readiness check. used for deployment/statefulSet
	Readiness *HealthCheck `json:"readiness,omitempty"`
	// Service configuration
	Service *Service `json:"service,omitempty"`
	// Indicates whether the workload tolerates node taints
	IsTolerateAll bool `json:"isTolerateAll,omitempty"`
	// The workload will automatically mount the volumes defined in the workspace,
	// and you can also define specific hostPath for mounting.
	Hostpath []string `json:"hostpath,omitempty"`
	// Dependencies defines a list of other Workloads that must complete successfully
	// before this Workload can start execution. If any dependency fails, this Workload
	// will not be scheduled and is considered failed.
	Dependencies []string `json:"dependencies,omitempty"`
	// Cron Job configuration
	CronJobs []CronJob `json:"cronJobs,omitempty"`
	// The secrets used by the workload. Including some token secrets (only for CI/CD) and specified image secrets.
	// Image secrets automatically use all image secrets bound to the workspace.
	Secrets []SecretEntity `json:"secrets,omitempty"`
}

type WorkloadStatus struct {
	// Workload start time. calculated from when the workload begins running.
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// Workload end time
	EndTime *metav1.Time `json:"endTime,omitempty"`
	// Detailed processing workflow of the workload
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// The status of workload, e.g. Pending, Running, Succeeded, Failed, Stopped, Updating
	Phase WorkloadPhase `json:"phase,omitempty"`
	// Scheduling explanations for Pending workloads and diagnostics for Failed workloads.
	Message string `json:"message,omitempty"`
	// The current position of the workload in the queue, only for pending
	QueuePosition int `json:"queuePosition,omitempty"`
	// Pod info related to the workload.
	//
	// Deprecated: kept only for backward compatibility with pre-offload workloads.
	// For offloaded workloads per-pod detail lives in the DB (workload_pod) and
	// etcd keeps only the NodeUsage aggregate; this field will be removed once all
	// workloads have migrated. Do not add new readers/writers of it.
	Pods []WorkloadPod `json:"pods,omitempty"`
	// The node used for each workload execution. If the workload is retried multiple times, there will be multiple entries.
	//
	// Deprecated: kept only for backward compatibility with pre-offload workloads.
	// The per-dispatch node history now lives in the DB (workload_dispatch_node);
	// this field will be removed once all workloads have migrated.
	Nodes [][]string `json:"nodes,omitempty"`
	// The node's rank is only valid for the PyTorch job and corresponds one-to-one with the nodes listed above.
	//
	// Deprecated: kept only for backward compatibility with pre-offload workloads.
	// The per-dispatch rank history now lives in the DB (workload_dispatch_node);
	// this field will be removed once all workloads have migrated.
	Ranks [][]string `json:"ranks,omitempty"`
	// The corresponding ID applied to the cicd AutoscalingRunnerSet object.
	RunnerScaleSetId string `json:"runnerScaleSetId,omitempty"`
	// The phase of each dependency workload.
	DependenciesPhase map[string]WorkloadPhase `json:"dependenciesPhase,omitempty"`
	// The phase of each torchFT object. key is group-id
	TorchFTPhase map[string]WorkloadPhase `json:"torchFTPhase,omitempty"`
	// NodeUsage is an O(node) aggregate of this workload's pods grouped by admin
	// node, used by the resource/scheduling hot path in place of the per-pod Pods
	// array so very large workloads (>10k pods) do not exceed the etcd object
	// size limit. Full per-pod detail (incl. containers/failedMessage) and the
	// Nodes/Ranks history live in the DB (workload_pod / workload_dispatch_node).
	// Pods/Nodes/Ranks above are retained for backward compatibility and are read
	// as a fallback when NodeUsage is empty.
	NodeUsage []NodePodUsage `json:"nodeUsage,omitempty"`
	// Bookkeeping for workloads admitted through an external capacity provider. Absent on
	// the native path.
	ExternalExecution *WorkloadExternalExecution `json:"externalExecution,omitempty"`
}

// WorkloadExternalExecution records what a workload needs to resume its own demand and
// claim after a restart or a lost reply.
//
// Every identifier here is written before the request it belongs to is sent. A request
// whose response never arrived can only be reconciled by replaying the same id with the
// same body: allocating a fresh one would ask the provider for a second reservation while
// the first may already exist, and nothing afterwards would notice the surplus.
type WorkloadExternalExecution struct {
	// PlacementMode selects capacity acquisition. Empty or "claim" is the legacy HTTP path;
	// "kube-scheduler" uses Pod/PodTemplate/ProvisioningRequest and keeps claim fields empty.
	PlacementMode string `json:"placementMode,omitempty"`
	// ProvisioningRequest is the name of the autoscaling ProvisioningRequest for a gang on
	// the kube-scheduler path. Empty for single-pod workloads.
	ProvisioningRequest string `json:"provisioningRequest,omitempty"`
	// ProvisioningAttempt counts BookingExpired/CapacityRevoked rebuilds within one
	// dispatch generation so PR/PodTemplate names stay unique without bumping dispatch-count.
	ProvisioningAttempt int32 `json:"provisioningAttempt,omitempty"`
	// ProvisioningCondition is the last observed PR condition type/reason/message for UI.
	ProvisioningCondition string `json:"provisioningCondition,omitempty"`
	// ResolvedImages is unused: Autopilot VK pins digests at bind. Kept omitempty for
	// compatibility with stored status from older job-manager builds.
	ResolvedImages []string `json:"resolvedImages,omitempty"`
	// ResolvedImageSources is unused; kept omitempty for compatibility with older status.
	ResolvedImageSources []string `json:"resolvedImageSources,omitempty"`
	// The dispatch generation these identifiers belong to
	DispatchGeneration int32 `json:"dispatchGeneration,omitempty"`
	// Demand identity and the revision last published
	DemandId        string `json:"demandId,omitempty"`
	DemandRevision  int32  `json:"demandRevision,omitempty"`
	DemandRequestId string `json:"demandRequestId,omitempty"`
	// Observation and expiry of the current demand revision. They are stored rather than
	// recomputed because the contract refuses a revision whose body changed, and both
	// timestamps are part of that body: taking the clock again on every pass would turn an
	// intended replay into a conflict.
	DemandObservedAt *metav1.Time `json:"demandObservedAt,omitempty"`
	DemandExpiresAt  *metav1.Time `json:"demandExpiresAt,omitempty"`
	// Queue and capacity snapshot revisions sent with the current demand revision. They
	// are part of the body and fixed with the revision for the same reason.
	DemandQueueSnapshot    string `json:"demandQueueSnapshot,omitempty"`
	DemandCapacitySnapshot string `json:"demandCapacitySnapshot,omitempty"`
	// Set once the demand has been withdrawn, so the withdrawal is published exactly once.
	// Repeating it would reuse a revision number under a changed body, which the contract
	// refuses, and would eventually collide with a revision issued for the opposite meaning.
	DemandWithdrawn bool `json:"demandWithdrawn,omitempty"`
	// Claim identity, the request id that created it and the phase last observed
	ClaimId        string `json:"claimId,omitempty"`
	ClaimRequestId string `json:"claimRequestId,omitempty"`
	ClaimRevision  int32  `json:"claimRevision,omitempty"`
	ClaimPhase     string `json:"claimPhase,omitempty"`
	// ReleaseRequestId is persisted before ReleaseClaim so a lost reply is retried with
	// the same idempotency key rather than a new one.
	ReleaseRequestId string `json:"releaseRequestId,omitempty"`
	// Expected revision and reason sent with ReleaseRequestId. They are fixed with the id
	// because the provider binds a request id to the body it first carried.
	ReleaseExpectedRevision int32  `json:"releaseExpectedRevision,omitempty"`
	ReleaseReason           string `json:"releaseReason,omitempty"`
	// Placements approved by the provider, kept so the dispatcher builds the pod from the
	// reservation that was granted rather than asking for a new plan
	Placements []WorkloadExternalPlacement `json:"placements,omitempty"`
	// Set once the workload is finished but the provider has not confirmed release. The
	// resources stay charged to the workspace while it is true.
	Reclaiming bool `json:"reclaiming,omitempty"`
	// Stage is the stage of the workload on the kube-scheduler path (ExternalStage*). Empty
	// when no stage has been recorded, as on objects written before the field existed.
	Stage string `json:"stage,omitempty"`
	// StageSince is when the workload entered Stage.
	StageSince *metav1.Time `json:"stageSince,omitempty"`
	// StageReason is the waiting reason last read for Stage: one of the job-manager queue
	// reasons while queued, the reason of the pod's NodeProvisioning condition while a pod
	// waits for a node, or of the ProvisioningRequest's Provisioned condition while it is not
	// provisioned. Empty when none was read.
	StageReason string `json:"stageReason,omitempty"`
}

// externalStageRanks orders the stages of a dispatch generation.
var externalStageRanks = map[string]int{
	ExternalStageQueued:       1,
	ExternalStageProvisioning: 2,
	ExternalStageWaitingNode:  3,
	ExternalStageStarting:     4,
	ExternalStageRunning:      5,
	ExternalStageReleasing:    6,
}

// ExternalStageRank returns the position of a stage in a dispatch generation, from 1 for
// queued, and 0 for an empty or unknown stage.
func ExternalStageRank(stage string) int {
	return externalStageRanks[stage]
}

// WorkloadExternalPlacement is one unit's approved seat in the provider's inventory.
type WorkloadExternalPlacement struct {
	// Stable role/index key identifying which pod this seat belongs to
	UnitKey string `json:"unitKey"`
	// Virtual node the pod must be bound to
	NodeName string `json:"nodeName"`
	// Image reference and digest frozen by the provider at claim time
	ImageRef    string `json:"imageRef"`
	ImageDigest string `json:"imageDigest"`
	// Allocation backing the seat
	AllocationId         string `json:"allocationId"`
	AllocationGeneration int32  `json:"allocationGeneration"`
	// Devices reserved for this unit
	DeviceIds []string `json:"deviceIds,omitempty"`
	// Approved resource vector, kept so dispatch can bind requests=limits without a
	// second GetClaim after verifyExternalClaim.
	CPUMillis    int64  `json:"cpuMillis,omitempty"`
	MemoryBytes  int64  `json:"memoryBytes,omitempty"`
	ScratchBytes int64  `json:"scratchBytes,omitempty"`
	GPUResource  string `json:"gpuResource,omitempty"`
	GPUCount     int32  `json:"gpuCount,omitempty"`
}

// NodePodUsage aggregates a workload's pods on a single admin node, bucketed by
// the workload resource index (resourceId). It lets the resource/scheduling
// hot path compute usage without per-pod records:
//
//	usage(node) = sum over rid of count * perPodResource[rid]
//
// Running counts pods in the Running phase (current actual usage); Active counts
// non-terminated pods (Pending/Running/Unknown — reserved usage used by quota /
// scheduling). Terminated pods (Succeeded/Failed) are excluded from both.
type NodePodUsage struct {
	// Node is the admin node name these pods are scheduled on.
	Node string `json:"node"`
	// Running maps resourceId (decimal string, e.g. "0") -> number of running
	// pods of that resource on this node. CRD/OpenAPI map keys must be strings,
	// so the int8 resourceId is encoded as its decimal string.
	Running map[string]int `json:"running,omitempty"`
	// Active maps resourceId (decimal string) -> number of non-terminated pods
	// of that resource on this node.
	Active map[string]int `json:"active,omitempty"`
}

type WorkloadPod struct {
	// The podId
	PodId string `json:"podId"`
	// The uid of the pod. A pod of the same name created later has another.
	PodUid string `json:"podUid,omitempty"`
	// The id of workload resources that the pod is bound to.
	// If the value is less than 0, it means the pod does not belong to any resource.
	ResourceId int8 `json:"resourceId,omitempty"`
	// The admin node that the Pod is scheduled on
	AdminNodeName string `json:"adminNodeName,omitempty"`
	// Pod status: Pending, Running, Succeeded, Failed, Unknown
	Phase corev1.PodPhase `json:"phase,omitempty"`
	// The node's IP address where the Pod is running
	HostIp string `json:"hostIP,omitempty"`
	// The Pod's own IP address inside the cluster Pod network.
	PodIp string `json:"podIP,omitempty"`
	// The rank of pod, only for pytorch-job
	Rank string `json:"rank,omitempty"`
	// Pod start time
	StartTime string `json:"startTime,omitempty"`
	// Pod end time
	EndTime string `json:"endTime,omitempty"`
	// Pod failed reason. may be empty
	FailedMessage string `json:"failedMessage,omitempty"`
	// The Container info of pod
	Containers []Container `json:"containers,omitempty"`
	// The group id of pod
	// for torchft. 0 lighthouse, > 0 worker
	// for monarch. -1 client, >= 0 mesh
	GroupId int8 `json:"groupId,omitempty"`
}

type Container struct {
	// Container name
	Name string `json:"name"`
	// Why the container last terminated, as the kubelet named it: OOMKilled,
	// Error, ContainerCannotRun, DeadlineExceeded, Completed.
	//
	// Distinct from Message, which is free text. This is the only place OOM is
	// stated: the pod-level status.reason that WorkloadPod.FailedMessage carries
	// covers the kill decisions made above the container (Evicted, Preempted,
	// NodeLost), and a container the kernel killed for memory leaves that field
	// empty. Consumers were left inferring it from exit code 137, which is any
	// SIGKILL and therefore also every eviction and every deliberate stop.
	Reason string `json:"reason,omitempty"`
	// Message regarding the last termination of the container
	Message string `json:"message,omitempty"`
	// Exit status from the last termination of the container
	ExitCode int32 `json:"exitCode"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-workload,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=workloads,verbs=create;update,versions=v1,name=mworkload.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-workload,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=workloads,verbs=create;update,versions=v1,name=vworkload.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:rbac:groups=amd.com,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=workloads/status,verbs=get;update;patch

type Workload struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkloadSpec   `json:"spec,omitempty"`
	Status WorkloadStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type WorkloadList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Workload `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Workload{}, &WorkloadList{})
}

// IsPending returns true if the operations job is pending execution.
func (w *Workload) IsPending() bool {
	if w.Status.Phase == "" || w.Status.Phase == WorkloadPending {
		return true
	}
	return false
}

// IsRunning returns true if the workload is in Running phase.
func (w *Workload) IsRunning() bool {
	if w.Status.Phase == WorkloadRunning {
		return true
	}
	return false
}

// IsEnd returns true if the workload is terminated
func (w *Workload) IsEnd() bool {
	if IsWorkloadPhaseEnded(w.Status.Phase) {
		return true
	}
	if !w.GetDeletionTimestamp().IsZero() {
		return true
	}
	return false
}

// EndTime returns the workload end time, or zero time if not set.
func (w *Workload) EndTime() time.Time {
	if w.Status.EndTime == nil || w.Status.EndTime.IsZero() {
		return time.Time{}
	}
	return w.Status.EndTime.Time
}

// IsTimeout returns true if the operations job has timed out.
func (w *Workload) IsTimeout() bool {
	if w.GetTimeout() <= 0 || w.Status.StartTime == nil {
		return false
	}
	duration := int(time.Now().UTC().Sub(w.Status.StartTime.Time).Seconds())
	return duration >= w.GetTimeout()
}

// HasStartedPhase returns true if the phase of the workload shows that it has started:
// it runs or is being updated, or its object finished or failed before it was seen running.
func (w *Workload) HasStartedPhase() bool {
	switch w.Status.Phase {
	case WorkloadRunning, WorkloadUpdating, WorkloadSucceeded, WorkloadFailed:
		return true
	}
	return false
}

// IsWaitingToStart returns true if the workload has not started and has not ended:
// it is queued, or dispatched with its pods not running yet.
func (w *Workload) IsWaitingToStart() bool {
	return w.Status.StartTime == nil && !w.HasStartedPhase() && !w.IsEnd()
}

// IsPendingTimeout returns true if the workload has waited to start for at least its pending timeout.
// The wait is counted from the later of the creation time and notBefore.
func (w *Workload) IsPendingTimeout(notBefore time.Time) bool {
	if w.GetPendingTimeout() <= 0 || !w.IsWaitingToStart() {
		return false
	}
	return w.PendingTimeoutRemaining(notBefore) <= 0
}

// PendingTimeoutRemaining returns how long the workload may still wait to start.
// The wait is counted from the later of the creation time and notBefore.
func (w *Workload) PendingTimeoutRemaining(notBefore time.Time) time.Duration {
	since := w.CreationTimestamp.Time
	if notBefore.After(since) {
		since = notBefore
	}
	return time.Until(since.Add(time.Duration(w.GetPendingTimeout()) * time.Second))
}

// GetPendingTimeout returns the pending timeout value in seconds for the workload.
func (w *Workload) GetPendingTimeout() int {
	if w.Spec.PendingTimeout == nil {
		return 0
	}
	return *w.Spec.PendingTimeout
}

// GetTimeout returns the timeout value in seconds for the workload.
func (w *Workload) GetTimeout() int {
	if w.Spec.Timeout == nil {
		return 0
	}
	return *w.Spec.Timeout
}

// GetTTLSecond returns the TTL (time to live) in seconds for the workload after completion.
func (w *Workload) GetTTLSecond() int {
	if w.Spec.TTLSecondsAfterFinished == nil {
		return 0
	}
	return *w.Spec.TTLSecondsAfterFinished
}

// GetLastCondition returns the most recent condition in the workload status.
func (w *Workload) GetLastCondition() *metav1.Condition {
	l := len(w.Status.Conditions)
	if l == 0 {
		return nil
	}
	return &w.Status.Conditions[l-1]
}

// IsPodRunning returns true if the pod is in Running phase.
func IsPodRunning(p *WorkloadPod) bool {
	return corev1.PodSucceeded != p.Phase &&
		corev1.PodFailed != p.Phase &&
		p.AdminNodeName != ""
}

// IsPodTerminated returns true if the pod is in terminated phase. WorkloadStopped
// is included because pod_handler.go stamps stopped/replaced pods (e.g. CICD
// ephemeral runners) with that phase instead of a standard corev1.PodPhase value.
func IsPodTerminated(p *WorkloadPod) bool {
	return corev1.PodSucceeded == p.Phase ||
		corev1.PodFailed == p.Phase ||
		corev1.PodPhase(WorkloadStopped) == p.Phase
}

// ToSchemaGVK converts the resource template GVK to schema.GroupVersionKind.
func (w *Workload) ToSchemaGVK() schema.GroupVersionKind {
	return w.Spec.GroupVersionKind.ToSchemaGVK()
}

// SpecKind returns the kind string from the resource spec.
func (w *Workload) SpecKind() string {
	return w.Spec.GroupVersionKind.Kind
}

// SpecVersion returns the version string from the workload spec.
func (w *Workload) SpecVersion() string {
	return w.Spec.GroupVersionKind.Version
}

// SetDependenciesPhase sets the phase of a dependency workload.
func (w *Workload) SetDependenciesPhase(workloadId string, phase WorkloadPhase) {
	if w.Status.DependenciesPhase == nil {
		w.Status.DependenciesPhase = make(map[string]WorkloadPhase)
	}
	w.Status.DependenciesPhase[workloadId] = phase
}

// GetDependenciesPhase gets the phase of a dependency workload.
func (w *Workload) GetDependenciesPhase(workloadId string) (WorkloadPhase, bool) {
	if w.Status.DependenciesPhase == nil {
		return WorkloadPending, false
	}
	phase, ok := w.Status.DependenciesPhase[workloadId]
	return phase, ok
}

// IsDependenciesEnd checks if all dependencies are terminated.
func (w *Workload) IsDependenciesEnd() bool {
	for _, dep := range w.Spec.Dependencies {
		phase, ok := w.GetDependenciesPhase(dep)
		if !ok || !IsWorkloadPhaseEnded(phase) {
			return false
		}
	}
	return true
}

// HasScheduled checks if the workload has been scheduled at least once.
func (w *Workload) HasScheduled() bool {
	if IsWorkloadScheduled(w) || GetWorkloadDispatchCnt(w) > 0 {
		return true
	}
	return false
}

// HasSpecifiedNodes checks if the workload has specified node constraints.
// It returns true if CustomerLabels contains a non-empty K8sHostName label
func (w *Workload) HasSpecifiedNodes() bool {
	if len(w.Spec.CustomerLabels) > 0 {
		if val, ok := w.Spec.CustomerLabels[K8sHostName]; ok && val != "" {
			return true
		}
	}
	return false
}

// GetEnv retrieves the value of an environment variable by name from the workload's spec.
// It returns the value if found, otherwise returns an empty string.
func (w *Workload) GetEnv(name string) string {
	if len(w.Spec.Env) == 0 {
		return ""
	}
	val, ok := w.Spec.Env[name]
	if ok {
		return val
	}
	return ""
}

// HasHostNetwork checks if the workload uses hostNetwork.
// Note: Setting hostNetwork at the Workload level does not mean all Pods inherit it; network mode is defined per Pod
func (w *Workload) HasHostNetwork() bool {
	if IsForceHostNetwork(w) {
		return true
	}
	for _, res := range w.Spec.Resources {
		if res.RdmaResource != "" {
			return true
		}
	}
	return false
}

// IsWorkloadPhaseEnded checks if the given workload phase indicates the workload has ended.
// Returns true for terminal phases: Succeeded, Failed, or Stopped.
func IsWorkloadPhaseEnded(phase WorkloadPhase) bool {
	if phase == WorkloadSucceeded ||
		phase == WorkloadFailed ||
		phase == WorkloadStopped {
		return true
	}
	return false
}

// HasOwnerWorkload reports whether this workload is bound to another Workload
// via Spec.OwnerWorkloadId.
func (w *Workload) HasOwnerWorkload() bool {
	return GetLabel(w, OwnerLabel) != ""
}

// GetOwnerWorkloadId returns Spec.OwnerWorkloadId or empty string.
func (w *Workload) GetOwnerWorkloadId() string {
	return GetLabel(w, OwnerLabel)
}
