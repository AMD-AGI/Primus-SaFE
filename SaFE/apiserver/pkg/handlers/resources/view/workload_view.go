/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

type CreateWorkloadRequest struct {
	v1.WorkloadSpec
	// GitHubAuth carries CICD runner authentication material. It is used to create
	// the ARC githubConfigSecret and must not be persisted on the workload env.
	GitHubAuth *GitHubAuthRequest `json:"githubAuth,omitempty"`
	// GitHubApp carries the GitHub App that removes the runners of a GithubRunner from GitHub
	// when the workload is deleted.
	GitHubApp *GitHubAppRequest `json:"githubApp,omitempty"`
	// ProxyAuth carries the egress proxy credential for a CICD runner.
	ProxyAuth *ProxyAuthRequest `json:"proxyAuth,omitempty"`
	// SpecifiedNodes defines the list of node names where the workload should run.
	SpecifiedNodes []string `json:"specifiedNodes,omitempty"`
	// NodesAffinity controls how strictly the workload adheres to SpecifiedNodes and ExcludedNodes.
	// This field only takes effect when SpecifiedNodes or ExcludedNodes is provided; it is ignored otherwise.
	// "required": Workload must run on nodes from SpecifiedNodes and must not run on ExcludedNodes (hard constraint).
	// "preferred": Workload prefers nodes from SpecifiedNodes and avoids ExcludedNodes, but can use
	// other nodes if needed (soft constraint).
	// Empty or unspecified: Defaults to "required" if SpecifiedNodes is provided; ExcludedNodes alone
	// is a hard constraint.
	NodesAffinity *string `json:"nodesAffinity,omitempty"`
	// ExcludedNodes is a list of node names that the workload should avoid running on.
	ExcludedNodes []string `json:"excludedNodes,omitempty"`
	// The Workload name(display only). Used to generate the workload ID,
	// which will do normalization processing, e.g. lowercase and random suffix
	DisplayName string `json:"displayName"`
	// The workload description
	Description string `json:"description,omitempty"`
	// Workspace ID to which the workload is delivered
	WorkspaceId string `json:"workspaceId,omitempty"`
	// If a workload ID is specified, use that ID directly instead of generating one from the display name.
	WorkloadId string `json:"workloadId,omitempty"`
	// User-defined labels. Keys cannot start with "primus-safe."
	Labels map[string]string `json:"labels,omitempty"`
	// User-defined annotations. Keys cannot start with "primus-safe."
	Annotations map[string]string `json:"annotations,omitempty"`
	// Preheat indicates whether to preheat the workload to prepare image in advance
	Preheat bool `json:"preheat,omitempty"`
	// Whether to run the workload in privileged mode. Creating one requires the workload/privileged grant.
	Privileged bool `json:"privileged,omitempty"`
	// Whether the workload's pods get a Docker endpoint (DOCKER_HOST). default false.
	// A workspace with external capacity needs no grant; elsewhere it requires the workload/privileged
	// grant, or workload/cicd-privileged for a CI/CD kind. An EphemeralRunner or UnifiedJob takes
	// the value of its scale set.
	DockerInPod *bool `json:"dockerInPod,omitempty"`
	// The workload will be created using that specific user ID and name. This field is only accessible to administrators.
	UserEntity *UserEntity `json:"userEntity,omitempty"`
	// Whether to use the workspace storage for workload. default true
	UseWorkspaceStorage *bool `json:"useWorkspaceStorage,omitempty"`
	// Whether to mount every workspace volume read-only, and leave the user directory out of a Pod
	// on an external node. It only takes write access away. default false
	WorkspaceStorageReadOnly bool `json:"workspaceStorageReadOnly,omitempty"`
	// Whether to use host network forcibly.
	// Default logic relies on task size: it triggers only for multi-node tasks using full GPU count
	ForceHostNetwork *bool `json:"forceHostNetwork,omitempty"`
	// The owner workload ID
	OwnerId string `json:"ownerId,omitempty"`
	// DynamoOptions carries DynamoDeployment-specific configuration that would
	// otherwise have to be passed as primus-safe.dynamo.* annotations. The
	// generic API path strips reserved-prefix annotations, so this struct is
	// the only supported channel to express role layout / multinode for the
	// DynamoDeployment kind via the API. See docs/apis/dynamo-options-design.md.
	DynamoOptions *DynamoOptions `json:"dynamoOptions,omitempty"`
	// InferaOptions carries InferaDeployment-specific configuration, the
	// Infera analogue of DynamoOptions. It reuses the same struct (identical
	// role / kv-backend / multinode knobs) and is converted into
	// primus-safe.infera.* annotations on the resulting Workload CR.
	InferaOptions *DynamoOptions `json:"inferaOptions,omitempty"`
	// Keep the workload out of its workspace's low utilization policy. Setting it requires the
	// workload/low-util-exempt grant in the workspace.
	LowUtilizationExempt *bool `json:"lowUtilizationExempt,omitempty"`
	// Set to false to mount an external workload's hostpath volumes whole, as when
	// external_execution.user_dir_mounts is off. Only a system administrator may set it.
	UserDirMounts *bool `json:"userDirMounts,omitempty"`
}

// DynamoOptions describes the dynamo-specific knobs that the API server
// converts into primus-safe.dynamo.* annotations on the resulting Workload CR.
// Leaving any field unset keeps the existing webhook auto-inference behavior
// (e.g. 2 resources -> "frontend,worker", 3 resources -> PD); set fields
// override the auto-inference. All validation is performed by the existing
// validateDynamoDeployment webhook, no duplicate checks are added here.
type DynamoOptions struct {
	// Backend framework. One of "sglang" | "vllm" | "trtllm". Empty falls back
	// to the cluster default (sglang).
	BackendFramework string `json:"backendFramework,omitempty"`

	// KV-cache transfer plane. One of "nixl" | "mori" | "mooncake". Only
	// effective when ServiceRoles contains both prefill and decode.
	KVTransferBackend string `json:"kvTransferBackend,omitempty"`

	// Explicit service role per Resources[] slot. Length must equal
	// len(Resources). Allowed values: frontend|worker|prefill|decode|planner|epp.
	// Example: ["frontend","worker"] (aggregated) or
	// ["frontend","prefill","decode"] (disaggregated).
	ServiceRoles []string `json:"serviceRoles,omitempty"`

	// MultinodeRoles lists the roles that run as a multi-node LeaderWorkerSet
	// (tensor parallel spanning multiple nodes). For a role listed here, the
	// node count is taken from that role's Resources[i].Replica, and the
	// dispatcher injects --nnodes / --node-rank / --dist-init-addr into the
	// sglang entrypoint automatically. A role NOT listed here treats Replica as
	// a plain Deployment replica count (independent scale-out). Each listed role
	// must also appear in ServiceRoles. Example: ["worker"] or ["prefill","decode"].
	MultinodeRoles []string `json:"multinodeRoles,omitempty"`

	// IdleRoles lists the roles whose pods deploy idle, with the engine
	// launched out-of-band over SSH afterwards. Such a worker never registers
	// and would sit NotReady forever, so its readiness probe is skipped. A
	// role that actually serves must NOT be listed: workers roll surge-first,
	// and without a probe the rollout retires the pod that is still serving.
	// Each listed role must also appear in ServiceRoles. Infera only; applied
	// at create.
	IdleRoles []string `json:"idleRoles,omitempty"`
}

type GitHubAuthRequest struct {
	Type           string `json:"type,omitempty"`
	Token          string `json:"token,omitempty"`
	AppId          string `json:"appId,omitempty"`
	InstallationId string `json:"installationId,omitempty"`
	PrivateKey     string `json:"privateKey,omitempty"`
}

// GitHubAppRequest identifies a GitHub App installation. It is written to a Secret that
// stays in the control plane.
type GitHubAppRequest struct {
	AppId          string `json:"appId,omitempty"`
	InstallationId string `json:"installationId,omitempty"`
	PrivateKey     string `json:"privateKey,omitempty"`
}

// ProxyAuthRequest carries the credential for the egress proxy a CICD runner
// registers through. It is written to the runner's Secret and never to the
// workload, whose env only ever names that Secret.
type ProxyAuthRequest struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func (req *CreateWorkloadRequest) GetNodesAffinity() string {
	if req.NodesAffinity != nil {
		return *req.NodesAffinity
	}
	return ""
}

type CreateWorkloadResponse struct {
	// Workload ID
	WorkloadId string `json:"workloadId"`
}

type ListWorkloadRequest struct {
	// Filter results by workspace ID
	WorkspaceId string `form:"workspaceId" binding:"omitempty,max=64"`
	// Filter by status: Succeeded/Failed/Pending/Running/Stopped (comma-separated)
	Phase string `form:"phase" binding:"omitempty"`
	// Filter results by cluster ID
	ClusterId string `form:"clusterId" binding:"omitempty,max=64"`
	// Filter results by user ID
	UserId string `form:"userId" binding:"omitempty,max=64"`
	// Filter results by username (fuzzy match)
	UserName string `form:"userName" binding:"omitempty"`
	// Filter by workload kind: Deployment/PyTorchJob/StatefulSet/Authoring/AutoscalingRunnerSet/GithubRunner(comma-separated)/Sandbox/MonarchJob
	Kind string `form:"kind" binding:"omitempty"`
	// Filter by description (fuzzy match)
	Description string `form:"description" binding:"omitempty"`
	// Starting offset for the results. default 0
	Offset int `form:"offset" binding:"omitempty,min=0"`
	// Limit the number of returned results. default 100
	Limit int `form:"limit" binding:"omitempty,min=1"`
	// Sort field. default creation_time
	SortBy string `form:"sortBy" binding:"omitempty"`
	// Sort order: desc/asc, default desc
	Order string `form:"order" binding:"omitempty,oneof=desc asc"`
	// Query the start time of the workload, based on the workload creation time.
	// RFC3339 format, e.g. '2006-01-02T15:04:05.000Z'
	Since string `form:"since" binding:"omitempty"`
	// Query the end time of the workload, similar to since
	Until string `form:"until" binding:"omitempty"`
	// Filter by workload ID (fuzzy match)
	WorkloadId string `form:"workloadId" binding:"omitempty,max=64"`
	// Filter by scale runner set.
	ScaleRunnerSet string `form:"scaleRunnerSet" binding:"omitempty,max=64"`
	// Filter by GitHub action runner id.
	ScaleRunnerId string `form:"scaleRunnerId" binding:"omitempty,max=64"`
	// Filter by environment variable key. When set without envValue, filters
	// workloads that contain this env key.
	EnvKey string `form:"envKey" binding:"omitempty,max=256"`
	// Filter by environment variable value. Only effective together with
	// envKey, matching the exact value of that key.
	EnvValue string `form:"envValue" binding:"omitempty,max=1024"`
}

type ListWorkloadResponse struct {
	// The total number of workloads, not limited by pagination
	TotalCount int                    `json:"totalCount"`
	Items      []WorkloadResponseItem `json:"items"`
}

type WorkloadResponseItem struct {
	// Workload ID
	WorkloadId string `json:"workloadId"`
	// The workspace which workload belongs to
	WorkspaceId string `json:"workspaceId"`
	// Workload resource requirements
	Resources []v1.WorkloadResource `json:"resources"`
	// Workload name (display only)
	DisplayName string `json:"displayName"`
	// Workload description
	Description string `json:"description"`
	// The user ID of workload submitter
	UserId string `json:"userId"`
	// The username of workload submitter
	UserName string `json:"userName"`
	// The cluster which the workload belongs to
	ClusterId string `json:"clusterId"`
	// The status of workload, e.g. Succeeded, Failed, Pending, Running, Stopped, Updating
	Phase string `json:"phase"`
	// Shows the pending reason, the wait of a dispatched workload no node has taken
	// yet (NotReady), or the failure reason (Failed)
	Message string `json:"message"`
	// Workload scheduling Priority (0-2), default 0
	Priority int `json:"priority"`
	// Workload creation time (RFC3339Short, e.g. "2025-07-08T10:31:46")
	CreationTime string `json:"creationTime"`
	// Workload start time (RFC3339Short)
	StartTime string `json:"startTime"`
	// Workload end time (RFC3339Short)
	EndTime string `json:"endTime"`
	// Workload deletion time (RFC3339Short)
	DeletionTime string `json:"deletionTime"`
	// Duration represents the total execution time of the workload.
	// It is calculated from the start time to the end time (or current time if still running).
	// Format examples: "1h2m3s" (1 hour, 2 minutes, 3 seconds) or "1h15s" (1 hour, 15 seconds)
	Duration string `json:"duration"`
	// Seconds remaining before workload timeout. Only applicable if a timeout is set.
	// Seconds remaining until timeout, calculated from the start time. If it has not yet started, return -1
	SecondsUntilTimeout int64 `json:"secondsUntilTimeout"`
	// Show the queue position of the workload if it is pending.
	QueuePosition int `json:"queuePosition"`
	// Number of dispatch attempts
	DispatchCount int `json:"dispatchCount"`
	// Whether to tolerate all node taints
	IsTolerateAll bool `json:"isTolerateAll"`
	// Defines the group, version, and kind of the workload. Currently, the group is not used
	GroupVersionKind v1.GroupVersionKind `json:"groupVersionKind"`
	// Timeout seconds (0 means no timeout)
	Timeout *int `json:"timeout"`
	// Maximum time to start in seconds (0 or absent means disabled). Only returned until the workload starts
	PendingTimeout *int `json:"pendingTimeout,omitempty"`
	// Workload UID
	WorkloadUid string `json:"workloadUid"`
	// Average GPU usage in the last 3 hours. Returns -1 if no statistics available
	AvgGpuUsage float64 `json:"avgGpuUsage"`
	// If it is a CI/CD workload, it would be associated with a scale runner set.
	ScaleRunnerSet string `json:"scaleRunnerSet,omitempty"`
	// If it is a CI/CD workload, it would be associated with a github runner action id.
	ScaleRunnerId string `json:"scaleRunnerId,omitempty"`
	// Failure retry limit. default 0
	MaxRetry int `json:"maxRetry"`
}

type GetWorkloadResponse struct {
	WorkloadResponseItem
	// The node specified by the user when creating the workload
	SpecifiedNodes []string `json:"specifiedNodes,omitempty"`
	// NodesAffinity specifies the node affinity mode. supports required/preferred/""
	NodesAffinity string `json:"nodesAffinity,omitempty"`
	// ExcludedNodes is a list of node names that the workload should avoid running on.
	ExcludedNodes []string `json:"excludedNodes,omitempty"`
	// The address of the image used by the workload
	Images []string `json:"images"`
	// Workload startup command, in base64 encoding
	EntryPoints []string `json:"entryPoints"`
	// Supervision flag for the workload. When enabled, it performs operations like hang detection
	IsSupervised bool `json:"isSupervised"`
	// The lifecycle after completion, in seconds, default 60.
	TTLSecondsAfterFinished *int `json:"ttlSecondsAfterFinished"`
	// Detailed processing workflow of the workload
	Conditions []metav1.Condition `json:"conditions"`
	// Pod info related to the workload
	Pods []WorkloadPodWrapper `json:"pods"`
	// The node used for each workload execution. If the workload is retried multiple times, there will be multiple entries.
	Nodes [][]string `json:"nodes"`
	// The rank is only valid for the PyTorch job and corresponds one-to-one with the nodes listed above.
	Ranks [][]string `json:"ranks"`
	// The nodes used by earlier runs of this workload id, kept when a resume
	// overwrote them. Oldest run first, up to the last 10 runs.
	NodesHistory []WorkloadNodesHistoryItem `json:"nodesHistory,omitempty"`
	// Workload will run on nodes with the user-specified labels.
	// If multiple labels are specified, all of them must be satisfied.
	CustomerLabels map[string]string `json:"customerLabels"`
	// Environment variables key-value pairs
	Env map[string]string `json:"env"`
	// K8s liveness check. used for deployment/statefulSet
	Liveness *v1.HealthCheck `json:"liveness,omitempty"`
	// K8s readiness check. used for deployment/statefulSet
	Readiness *v1.HealthCheck `json:"readiness,omitempty"`
	// Service configuration
	Service *v1.Service `json:"service,omitempty"`
	// Dependencies defines a list of other Workloads that must complete successfully
	// before this Workload can start execution. If any dependency fails, this Workload
	// will not be scheduled and is considered failed.
	Dependencies []string `json:"dependencies,omitempty"`
	// Cron Job configuration
	CronJobs []v1.CronJob `json:"cronJobs,omitempty"`
	// The secrets used by the workload. Only the user themselves or an administrator can get this info.
	Secrets []v1.SecretEntity `json:"secrets,omitempty"`
	// Whether to run the workload in privileged mode. Creating one requires the workload/privileged grant.
	Privileged bool `json:"privileged"`
	// Whether the workload's pods get a Docker endpoint
	DockerInPod bool `json:"dockerInPod"`
	// Whether to use the workspace storage
	UseWorkspaceStorage bool `json:"useWorkspaceStorage"`
	// Whether to use host network forcibly.
	ForceHostNetwork bool `json:"forceHostNetwork"`
	// Extra host paths mounted into the workload (spec.hostpath)
	Hostpath []string `json:"hostpath,omitempty"`
	// Whether the workload is kept out of its workspace's low utilization policy
	LowUtilizationExempt bool `json:"lowUtilizationExempt"`
}

// WorkloadNodesHistoryItem describes one earlier run of the same workload id.
type WorkloadNodesHistoryItem struct {
	// Number of times the run was dispatched
	DispatchCount int `json:"dispatchCount"`
	// Phase the run ended in
	Phase string `json:"phase,omitempty"`
	// Time the run started
	StartTime string `json:"startTime,omitempty"`
	// Time the run ended
	EndTime string `json:"endTime,omitempty"`
	// The node used for each dispatch of the run
	Nodes [][]string `json:"nodes"`
	// The rank corresponding to each node of the run
	Ranks [][]string `json:"ranks,omitempty"`
}

type WorkloadPodWrapper struct {
	v1.WorkloadPod
	// SSH command for direct login into the container
	SSHCommand string `json:"sshCommand,omitempty"`
}

type PatchWorkloadRequest struct {
	// GitHubAuth carries updated CICD runner authentication material.
	GitHubAuth *GitHubAuthRequest `json:"githubAuth,omitempty"`
	// GitHubApp sets or replaces the GitHub App that removes the runners of a GithubRunner.
	GitHubApp *GitHubAppRequest `json:"githubApp,omitempty"`
	// ProxyAuth carries an updated egress proxy credential.
	ProxyAuth *ProxyAuthRequest `json:"proxyAuth,omitempty"`
	// Workload scheduling Priority (0-2), default 0
	Priority *int `json:"priority,omitempty"`
	// Workload resource requirements
	Resources *[]v1.WorkloadResource `json:"resources"`
	// The image address used by workload
	Images *[]string `json:"images,omitempty"`
	// Workload startup command, required in base64 encoding
	EntryPoints *[]string `json:"entryPoints,omitempty"`
	// Environment variable for workload
	Env *map[string]string `json:"env,omitempty"`
	// Workload description
	Description *string `json:"description,omitempty"`
	// Timeout seconds (0 means no timeout)
	Timeout *int `json:"timeout,omitempty"`
	// Maximum time to start in seconds (0 disables it). Only a workload that has not started accepts a change
	PendingTimeout *int `json:"pendingTimeout,omitempty"`
	// Failure retry limit
	MaxRetry *int `json:"maxRetry,omitempty"`
	// Cron Job configuration
	CronJobs *[]v1.CronJob `json:"cronJobs,omitempty"`
	// Service configuration
	Service *v1.Service `json:"service,omitempty"`
	// Set or clear the exemption of the workload from its workspace's low utilization policy.
	// A change requires the workload/low-util-exempt grant in the workspace.
	LowUtilizationExempt *bool `json:"lowUtilizationExempt,omitempty"`
}

type GetPodLogRequest struct {
	// Retrieve the last n lines of logs. default 1000
	TailLines int64 `form:"tailLines" binding:"omitempty,min=1"`
	// Return logs for the corresponding container
	Container string `form:"container" binding:"omitempty"`
	// Start time for retrieving logs, in seconds
	SinceSeconds int64 `form:"sinceSeconds" binding:"omitempty"`
}

type GetWorkloadPodLogResponse struct {
	// Workload ID
	WorkloadId string `json:"workloadId"`
	// The pod ID
	PodId string `json:"podId"`
	// The namespace which the workload belongs to
	Namespace string `json:"namespace"`
	// An array of log lines, returned in the same order as they appear in the original logs
	Logs []string `json:"logs"`
}

type BatchWorkloadsRequest struct {
	// List of workload IDs to be processed
	WorkloadIds []string `json:"workloadIds"`
}

type GetWorkloadServiceResponse struct {
	// The Service port information (protocol/port/targetPort) from the first port.
	Port corev1.ServicePort `json:"port"`
	// Externally accessible URL via Higress when enabled and system host is configured; empty otherwise.
	ExternalDomain string `json:"externalDomain"`
	// In-cluster DNS address of the Service with port, e.g. <name>.<namespace>.svc.cluster.local:<port>.
	InternalDomain string `json:"internalDomain"`
	// ClusterIP assigned to the Service (empty for headless or None).
	ClusterIp string `json:"clusterIp"`
	// Kubernetes Service type: ClusterIP, NodePort.
	Type corev1.ServiceType `json:"type"`
}

type WorkloadSlice []v1.Workload

// Len implements sort.Interface by returning the length of the slice.
func (ws WorkloadSlice) Len() int {
	return len(ws)
}

// Swap implements sort.Interface by swapping elements at the given indices.
func (ws WorkloadSlice) Swap(i, j int) {
	ws[i], ws[j] = ws[j], ws[i]
}

// Less implements sort.Interface for sorting.
func (ws WorkloadSlice) Less(i, j int) bool {
	if ws[i].CreationTimestamp.Time.Before(ws[j].CreationTimestamp.Time) {
		return true
	}
	if ws[i].CreationTimestamp.Time.Equal(ws[j].CreationTimestamp.Time) && ws[i].Name < ws[j].Name {
		return true
	}
	return false
}

// GetWorkloadPodContainersResponse represents the response containing the list of containers and supported shells for a workload pod.
type GetWorkloadPodContainersResponse struct {
	Containers []GetWorkloadPodContainersItem `json:"containers"` // List of containers in the workload pod.
	Shells     []string                       `json:"shells"`     // Supported shells, should allow user customization.
}

// GetWorkloadPodContainersItem represents a single container item in the response.
type GetWorkloadPodContainersItem struct {
	Name string `json:"name"` // Name of the container.
}

// WorkloadPendingReasonResponse is the explanation of a Pending workload: Reason is one sentence with the
// core cause, and Detail holds further lines when there are any.
// Reason is empty when the workload is not Pending.
type WorkloadPendingReasonResponse struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}
