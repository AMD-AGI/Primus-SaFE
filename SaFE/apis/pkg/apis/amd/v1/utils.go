/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GetLabel retrieves the value of a label by key from a Kubernetes object.
// Returns an empty string if the object is nil, has no labels, or the key doesn't exist.
func GetLabel(obj metav1.Object, key string) string {
	if obj == nil || len(obj.GetLabels()) == 0 {
		return ""
	}
	val, ok := obj.GetLabels()[key]
	if !ok {
		return ""
	}
	return val
}

// GetAnnotation retrieves the value of an annotation by key from a Kubernetes object.
// Returns an empty string if the object is nil, has no annotations, or the key doesn't exist.
func GetAnnotation(obj metav1.Object, key string) string {
	if obj == nil || len(obj.GetAnnotations()) == 0 {
		return ""
	}
	val, ok := obj.GetAnnotations()[key]
	if !ok {
		return ""
	}
	return val
}

// HasLabel checks if a label key exists on a Kubernetes object.
// Returns false if the object is nil or has no labels.
func HasLabel(obj metav1.Object, key string) bool {
	if obj == nil || len(obj.GetLabels()) == 0 {
		return false
	}
	_, ok := obj.GetLabels()[key]
	return ok
}

// HasAnnotation checks if an annotation key exists on a Kubernetes object.
// Returns false if the object is nil or has no annotations.
func HasAnnotation(obj metav1.Object, key string) bool {
	if obj == nil || len(obj.GetAnnotations()) == 0 {
		return false
	}
	_, ok := obj.GetAnnotations()[key]
	return ok
}

// RemoveLabel removes a label from a Kubernetes object.
// Returns true if the label was removed, false if the object is nil or the label didn't exist.
func RemoveLabel(obj metav1.Object, key string) bool {
	if obj == nil || len(obj.GetLabels()) == 0 {
		return false
	}
	if _, ok := obj.GetLabels()[key]; !ok {
		return false
	}
	delete(obj.GetLabels(), key)
	return true
}

// RemoveEmptyLabel removes a label from a Kubernetes object if its value is empty.
// Returns true if the label was removed, false otherwise.
func RemoveEmptyLabel(obj metav1.Object, key string) bool {
	if obj == nil || len(obj.GetLabels()) == 0 {
		return false
	}
	val, ok := obj.GetLabels()[key]
	if ok && val == "" {
		delete(obj.GetLabels(), key)
		return true
	}
	return false
}

// RemoveAnnotation removes an annotation from a Kubernetes object.
// Returns true if the annotation was removed, false if the object is nil or the annotation didn't exist.
func RemoveAnnotation(obj metav1.Object, key string) bool {
	if obj == nil || len(obj.GetAnnotations()) == 0 {
		return false
	}
	if _, ok := obj.GetAnnotations()[key]; !ok {
		return false
	}
	delete(obj.GetAnnotations(), key)
	return true
}

// InheritLabels copies labels from src onto dst. A key already present on dst is left unchanged.
func InheritLabels(dst, src metav1.Object) {
	if dst == nil || src == nil {
		return
	}
	for key, val := range src.GetLabels() {
		if _, exists := dst.GetLabels()[key]; exists {
			continue
		}
		SetLabel(dst, key, val)
	}
}

// SetLabel sets a label on a Kubernetes object, creating the labels map if needed.
func SetLabel(obj metav1.Object, key, val string) bool {
	if obj == nil {
		return false
	}
	if obj.GetLabels() == nil {
		obj.SetLabels(make(map[string]string))
	}
	if currentVal, ok := obj.GetLabels()[key]; ok && currentVal == val {
		return false
	}
	obj.GetLabels()[key] = val
	return true
}

// SetAnnotation sets an annotation on a Kubernetes object, creating the annotations map if needed.
func SetAnnotation(obj metav1.Object, key, val string) bool {
	if obj == nil {
		return false
	}
	if obj.GetAnnotations() == nil {
		obj.SetAnnotations(make(map[string]string))
	}
	if currentVal, ok := obj.GetAnnotations()[key]; ok && currentVal == val {
		return false
	}
	obj.GetAnnotations()[key] = val
	return true
}

// GetNodeGpuCount retrieves the expected GPU count of node
func GetNodeGpuCount(obj metav1.Object) int {
	return atoi(GetLabel(obj, NodeGpuCountLabel))
}

// GetNodeStartupTime retrieves the node startup timestamp from labels.
func GetNodeStartupTime(obj metav1.Object) string {
	return GetLabel(obj, NodeStartupTimeLabel)
}

// GetClusterId returns the cluster ID from the request.
func GetClusterId(obj metav1.Object) string {
	return GetLabel(obj, ClusterIdLabel)
}

// GetWorkspaceId returns the workspace ID from the request.
func GetWorkspaceId(obj metav1.Object) string {
	return GetLabel(obj, WorkspaceIdLabel)
}

// GetNodeId retrieves the node ID from a resource.
func GetNodeId(obj metav1.Object) string {
	return GetLabel(obj, NodeIdLabel)
}

// GetNodeFlavorId retrieves the node flavor ID from a resource's labels.
func GetNodeFlavorId(obj metav1.Object) string {
	return GetLabel(obj, NodeFlavorIdLabel)
}

// GetDisplayName retrieves the display name label from a resource.
func GetDisplayName(obj metav1.Object) string {
	return GetLabel(obj, DisplayNameLabel)
}

// GetGpuResourceName retrieves the GPU resource name from annotations.
func GetGpuResourceName(obj metav1.Object) string {
	return GetAnnotation(obj, GpuResourceNameAnnotation)
}

// GetNodeLabelAction retrieves the node label action from annotations.
func GetNodeLabelAction(obj metav1.Object) string {
	return GetAnnotation(obj, NodeLabelAction)
}

// GetNodeAnnotationAction retrieves the node annotation action from annotations.
func GetNodeAnnotationAction(obj metav1.Object) string {
	return GetAnnotation(obj, NodeAnnotationAction)
}

// IsNodeTemplateInstalled checks if the node template has been installed.
func IsNodeTemplateInstalled(obj metav1.Object) bool {
	return GetAnnotation(obj, NodeTemplateInstalledAnnotation) == TrueStr
}

// GetWorkspaceNodesAction retrieves the workspace nodes action from annotations.
func GetWorkspaceNodesAction(obj metav1.Object) string {
	return GetAnnotation(obj, WorkspaceNodesAction)
}

// BuildMigrateAction renders the nodes-action value that moves a node to targetWorkspaceId.
func BuildMigrateAction(targetWorkspaceId string) string {
	return NodeActionMigrate + ":" + targetWorkspaceId
}

// ParseMigrateAction reads back what BuildMigrateAction wrote. It reports false for every
// other action value, so callers can keep treating add and remove as the bare verbs they
// have always been -- and false for a migrate carrying no target, which is not a migration
// anyone can carry out and must be refused rather than defaulted.
func ParseMigrateAction(action string) (string, bool) {
	target, ok := strings.CutPrefix(action, NodeActionMigrate+":")
	if !ok || target == "" {
		return "", false
	}
	return target, true
}

// GetNodeMigrateInfo returns the migration a node is in the middle of, or nil when it is not
// migrating. Unparseable content is nil too: the annotation only ever arrives from
// SetNodeMigrateInfo, so anything else is corruption, and reporting a migration whose target
// cannot be read would strand the node instead of letting the source workspace restart it.
func GetNodeMigrateInfo(obj metav1.Object) *NodeMigrateInfo {
	val := GetAnnotation(obj, NodeMigrateAnnotation)
	if val == "" {
		return nil
	}
	info := &NodeMigrateInfo{}
	if err := json.Unmarshal([]byte(val), info); err != nil {
		return nil
	}
	if info.Target == "" {
		return nil
	}
	return info
}

// IsNodeReleasedFor reports whether the node was released by one named workspace for another.
// Both ends have to match: the target alone would let any workspace take over a crossing
// someone else started, leaving two of them driving one node.
func IsNodeReleasedFor(obj metav1.Object, from, target string) bool {
	info := GetNodeMigrateInfo(obj)
	return info != nil && info.From == from && info.Target == target
}

// IsNodeMigrationExpired reports whether a migration has been under way for longer than a
// migration should take.
//
// A reservation with no start time cannot be aged and is treated as expired whatever the
// timeout: nothing this code writes is missing one, so it was written by hand, and a
// reservation that can never expire is the one outcome with no way back. The nil check comes
// first for that reason -- ordering it after the timeout check would make a hand-written
// reservation permanent exactly when timeouts are switched off.
func IsNodeMigrationExpired(info *NodeMigrateInfo, timeout time.Duration) bool {
	if info == nil {
		return false
	}
	if info.StartTime == nil {
		return true
	}
	if timeout <= 0 {
		return false
	}
	return time.Since(info.StartTime.Time) > timeout
}

// SetNodeMigrateInfo records the migration on the node, reporting whether anything changed.
func SetNodeMigrateInfo(obj metav1.Object, info *NodeMigrateInfo) bool {
	data, err := json.Marshal(info)
	if err != nil {
		return false
	}
	return SetAnnotation(obj, NodeMigrateAnnotation, string(data))
}

// IsWorkloadDispatched checks if a workload has been dispatched for execution.
func IsWorkloadDispatched(obj metav1.Object) bool {
	return HasAnnotation(obj, WorkloadDispatchedAnnotation)
}

// IsWorkloadScheduled checks if a workload has been scheduled.
func IsWorkloadScheduled(obj metav1.Object) bool {
	return HasAnnotation(obj, WorkloadScheduledAnnotation)
}

// IsWorkloadStatusOffloadEnabled reports whether the workload opts into storing
// large status fields (per-pod detail, dispatch history) in the database. The
// marker is stamped at creation time, so workloads created before this feature
// have no marker and stay on the pure-etcd path.
func IsWorkloadStatusOffloadEnabled(obj metav1.Object) bool {
	return HasAnnotation(obj, WorkloadStatusOffloadAnnotation)
}

// IsControlPlane checks if a node is a control plane node.
func IsControlPlane(obj metav1.Object) bool {
	return HasLabel(obj, KubernetesControlPlane)
}

// IsAdoptedWorkload reports a workload imported from the SaFE of an adopted cluster.
func IsAdoptedWorkload(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkloadAdoptAnnotation) == TrueStr
}

// IsAdoptedWorkspace reports a workspace recorded from a data plane that already has it.
func IsAdoptedWorkspace(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkspaceAdoptAnnotation) == TrueStr
}

// IsAdoptedCluster reports a cluster that SaFE manages without owning its data plane lifecycle.
func IsAdoptedCluster(cluster *Cluster) bool {
	return cluster != nil && GetAnnotation(cluster, ClusterAdoptAnnotation) == TrueStr
}

// IsReleasingAdoptedCluster reports an adopted cluster that is being deleted. Its admin records
// are removed while the data plane objects they describe stay in place.
func IsReleasingAdoptedCluster(cluster *Cluster) bool {
	return IsAdoptedCluster(cluster) && !cluster.GetDeletionTimestamp().IsZero()
}

// GetAdoptControlPlaneIPs returns the trimmed, non-empty control plane IPs of an adopted cluster.
func GetAdoptControlPlaneIPs(obj metav1.Object) []string {
	ips := make([]string, 0)
	for _, ip := range strings.Split(GetAnnotation(obj, ClusterAdoptControlPlaneIPsAnnotation), ",") {
		if ip = strings.TrimSpace(ip); ip != "" {
			ips = append(ips, ip)
		}
	}
	return ips
}

// GetApiserverPort returns the data plane apiserver port of a cluster, or DefaultApiserverPort
// when the annotation is absent or not a valid port.
func GetApiserverPort(obj metav1.Object) int {
	port, err := strconv.Atoi(strings.TrimSpace(GetAnnotation(obj, ClusterApiserverPortAnnotation)))
	if err != nil || port <= 0 || port > 65535 {
		return DefaultApiserverPort
	}
	return port
}

// GetApiserverServerName returns the TLS server name sent to the data plane apiserver; empty means none.
func GetApiserverServerName(obj metav1.Object) string {
	return strings.TrimSpace(GetAnnotation(obj, ClusterApiserverServerNameAnnotation))
}

// IsExternalWorkspace reports whether the workspace draws capacity from an external
// execution provider. The label must be set to "true"; any other value is native.
func IsExternalWorkspace(obj metav1.Object) bool {
	return GetLabel(obj, WorkspaceExternalLabel) == TrueStr
}

// IsKubeSchedulerPlacement reports whether a workspace places via kube-scheduler.
// External workspaces always use that path; the legacy label switch is ignored.
func IsKubeSchedulerPlacement(obj metav1.Object) bool {
	return IsExternalWorkspace(obj)
}

// ExternalWorkspaceIDFromLabels returns the workspace id stamped on a VK node,
// accepting both the current and legacy provider label keys.
func ExternalWorkspaceIDFromLabels(labels map[string]string) string {
	return firstLabel(labels, ExternalWorkspaceLabel, ExternalWorkspaceLabelLegacy)
}

// ExternalProviderFromLabels returns the provider id from current or legacy keys.
func ExternalProviderFromLabels(labels map[string]string) string {
	return firstLabel(labels, ExternalProviderLabel, ExternalProviderLabelLegacy)
}

// ExternalAllocationIDFromLabels returns the allocation id from current or legacy keys.
func ExternalAllocationIDFromLabels(labels map[string]string) string {
	return firstLabel(labels, ExternalAllocationIdLabel, ExternalAllocationIdLabelLegacy)
}

// ExternalGenerationFromLabels returns the generation label from current or legacy keys.
func ExternalGenerationFromLabels(labels map[string]string) string {
	return firstLabel(labels, ExternalGenerationLabel, ExternalGenerationLabelLegacy)
}

// ExternalLeaseEndFromLabels returns the lease end stamped on a VK node, in unix
// seconds, from the current key or, when that is not set, the legacy one. A
// value that is missing, does not parse or is not positive is no lease.
func ExternalLeaseEndFromLabels(labels map[string]string) (time.Time, bool) {
	raw := firstLabel(labels, ExternalLeaseEndLabel, ExternalLeaseEndLabelLegacy)
	if raw == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// ExternalHostKeyFromAnnotations returns the host key from current or legacy keys.
func ExternalHostKeyFromAnnotations(annotations map[string]string) string {
	return firstLabel(annotations, ExternalHostKeyAnnotation, ExternalHostKeyAnnotationLegacy)
}

// FitExternalBookingName shortens a ProvisioningRequest name so
// namespace+"."+name stays within ExternalBookingKeyMaxLen. Autopilot's
// ledger.BookingKey and the booking taint value use that pair verbatim.
// Returns an error when the namespace alone leaves no room for a name.
func FitExternalBookingName(namespace, name string) (string, error) {
	// ExternalBookingKeyMaxLen is 63, so maxName is always <= 62.
	maxName := ExternalBookingKeyMaxLen - len(namespace) - 1
	if maxName < 1 {
		return "", fmt.Errorf("namespace %q leaves no room for booking name within %d chars",
			namespace, ExternalBookingKeyMaxLen)
	}
	if len(name) <= maxName {
		return name, nil
	}
	sum := sha256.Sum256([]byte(name))
	digest := hex.EncodeToString(sum[:8]) // 16 hex chars
	if maxName <= len(digest) {
		return digest[:maxName], nil
	}
	prefixLen := maxName - len(digest) - 1
	if prefixLen < 1 {
		// Room for the digest only (no hyphen+prefix). Never slice past len(digest).
		return digest, nil
	}
	prefix := strings.TrimRight(name[:prefixLen], "-")
	if prefix == "" {
		return digest, nil
	}
	return prefix + "-" + digest, nil
}

func firstLabel(m map[string]string, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v := m[k]; v != "" {
			return v
		}
	}
	return ""
}

// ExternalVirtualKubeletTaintKeys are identity taints pods must tolerate on VK nodes.
func ExternalVirtualKubeletTaintKeys() []string {
	return []string{
		ExternalVirtualKubeletTaint,
		ExternalVirtualKubeletTaintScoped,
		ExternalVirtualKubeletTaintLegacy,
	}
}

// IsProtected checks if a resource is protected from deletion.
func IsProtected(obj metav1.Object) bool {
	return HasLabel(obj, ProtectLabel)
}

// GetUserName retrieves the username annotation from a resource.
func GetUserName(obj metav1.Object) string {
	return GetAnnotation(obj, UserNameAnnotation)
}

// GetUserEmail retrieves the user email from annotations.
func GetUserEmail(obj metav1.Object) string {
	return GetAnnotation(obj, UserEmailAnnotation)
}

// GetUserAccount retrieves the submitter account (NTID) annotation from a resource.
func GetUserAccount(obj metav1.Object) string {
	return GetAnnotation(obj, UserAccountAnnotation)
}

// NtidFromPreferredName takes the local part of a preferred name. "<ntid>@<domain>"
// yields the NTID; a value with no domain is already one. Interior whitespace
// disqualifies it so a display name is not treated as an NTID.
func NtidFromPreferredName(preferredName string) string {
	ntid, _, _ := strings.Cut(preferredName, "@")
	ntid = strings.TrimSpace(ntid)
	if ntid == "" || strings.ContainsAny(ntid, " \t\r\n\v\f") {
		return ""
	}
	return ntid
}

// GetUserAvatarUrl retrieves the user avatar URL from annotations.
func GetUserAvatarUrl(obj metav1.Object) string {
	return GetAnnotation(obj, UserAvatarUrlAnnotation)
}

// GetUserId retrieves the user ID label from a resource.
func GetUserId(obj metav1.Object) string {
	return GetLabel(obj, UserIdLabel)
}

// GetWorkloadDispatchCnt returns the number of times a workload has been dispatched.
func GetWorkloadDispatchCnt(obj metav1.Object) int {
	return atoi(GetLabel(obj, WorkloadDispatchCntLabel))
}

// GetDescription retrieves the description annotation from a resource.
func GetDescription(obj metav1.Object) string {
	return GetAnnotation(obj, DescriptionAnnotation)
}

// GetMainContainer returns the name of the main container from a workload.
func GetMainContainer(obj metav1.Object) string {
	return GetAnnotation(obj, MainContainerAnnotation)
}

// GetCICDRunnerScaleSetId returns the cicd runner scale set id
func GetCICDRunnerScaleSetId(obj metav1.Object) string {
	return GetAnnotation(obj, CICDScaleSetIdAnnotation)
}

// GetWorkloadId retrieves the workload ID from a resource's labels.
func GetWorkloadId(obj metav1.Object) string {
	return GetLabel(obj, WorkloadIdLabel)
}

// IsWorkloadDisableFailover checks if failover is disabled for a workload.
func IsWorkloadDisableFailover(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkloadDisableFailoverAnnotation) == TrueStr
}

// IsWorkloadReScheduled checks if a workload has been rescheduled.
func IsWorkloadReScheduled(obj metav1.Object) bool {
	return HasAnnotation(obj, WorkloadReScheduledAnnotation)
}

// IsWorkloadEnablePreempt checks if preemption is enabled for a workload.
func IsWorkloadEnablePreempt(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkloadEnablePreemptAnnotation) == TrueStr
}

// IsWorkloadPreempted checks if a workload has been preempted.
func IsWorkloadPreempted(obj metav1.Object) bool {
	return HasAnnotation(obj, WorkloadPreemptedAnnotation)
}

// GetRetryCount retrieves the retry count from annotations.
func GetRetryCount(obj metav1.Object) int {
	return atoi(GetAnnotation(obj, RetryCountAnnotation))
}

// GetOpsJobId retrieves the operations job ID from a resource's labels.
func GetOpsJobId(obj metav1.Object) string {
	return GetLabel(obj, OpsJobIdLabel)
}

// GetOpsJobType retrieves the operations job type from labels.
func GetOpsJobType(obj metav1.Object) string {
	return GetLabel(obj, OpsJobTypeLabel)
}

// IsSecurityOperation checks if an operations job is a security upgrade.
func IsSecurityOperation(obj metav1.Object) bool {
	return GetAnnotation(obj, OpsJobSecurityOperationAnnotation) == TrueStr
}

// GetOpsJobBatchCount retrieves the batch count for an operations job.
func GetOpsJobBatchCount(obj metav1.Object) int {
	return atoi(GetAnnotation(obj, OpsJobBatchCountAnnotation))
}

// GetOpsJobAvailRatio retrieves the availability ratio for an operations job.
func GetOpsJobAvailRatio(obj metav1.Object) float64 {
	return atof(GetAnnotation(obj, OpsJobAvailRatioAnnotation))
}

// GetSecretType retrieves the secret type from a resource's labels.
func GetSecretType(obj metav1.Object) string {
	return GetLabel(obj, SecretTypeLabel)
}

// GetCronjobTimestamp retrieves the cronjob timestamp from annotations.
func GetCronjobTimestamp(obj metav1.Object) string {
	return GetAnnotation(obj, CronJobTimestampAnnotation)
}

func GetEnvToBeRemoved(obj metav1.Object) []string {
	str := GetAnnotation(obj, EnvToBeRemovedAnnotation)
	if str == "" {
		return nil
	}
	var result []string
	if json.Unmarshal([]byte(str), &result) != nil {
		return nil
	}
	return result
}

func GetGithubSecretId(obj metav1.Object) string {
	return GetAnnotation(obj, GithubSecretIdAnnotation)
}

func GetAdminControlPlane(obj metav1.Object) string {
	return GetAnnotation(obj, AdminControlPlaneAnnotation)
}

func IsRequireNodeSpread(obj metav1.Object) bool {
	return GetAnnotation(obj, RequireNodeSpreadAnnotation) == TrueStr
}

func IsPrivileged(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkloadPrivilegedAnnotation) == TrueStr
}
func GetRootWorkloadId(obj metav1.Object) string {
	return GetLabel(obj, RootWorkloadIdLabel)
}

func GetResourceId(obj metav1.Object) (int, bool) {
	str := GetAnnotation(obj, ResourceIdAnnotation)
	if str == "" {
		return 0, false
	}
	n, err := strconv.Atoi(str)
	if err != nil {
		return 0, false
	}
	return n, true
}

func GetGroupId(obj metav1.Object) string {
	return GetLabel(obj, GroupIdLabel)
}

func GetSourceWorkloadId(obj metav1.Object) string {
	return GetLabel(obj, SourceWorkloadIdLabel)
}

func GetNodesAffinity(obj metav1.Object) string {
	return GetAnnotation(obj, NodesAffinityAnnotation)
}

func IsRetryingOnOriginal(obj metav1.Object) bool {
	return GetAnnotation(obj, RetryOnOriginalNodesAnnotation) == TrueStr
}
func IsEnableWorkspaceStorage(obj metav1.Object) bool {
	return GetAnnotation(obj, UseWorkspaceStorageAnnotation) == TrueStr
}

// IsWorkspaceStorageReadOnly reports whether the workload mounts its workspace volumes read-only.
func IsWorkspaceStorageReadOnly(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkspaceStorageReadOnlyAnnotation) == TrueStr
}

// ReadWriteHostPaths returns the paths WorkloadHostPathReadWriteAnnotation lists, nil when the
// annotation is absent. It returns an error when the value is not a JSON array of clean absolute
// paths.
func ReadWriteHostPaths(obj metav1.Object) ([]string, error) {
	return annotatedHostPaths(obj, WorkloadHostPathReadWriteAnnotation)
}

// ReadOnlyHostPaths is ReadWriteHostPaths for WorkloadHostPathReadOnlyAnnotation.
func ReadOnlyHostPaths(obj metav1.Object) ([]string, error) {
	return annotatedHostPaths(obj, WorkloadHostPathReadOnlyAnnotation)
}

// annotatedHostPaths returns the paths the annotation lists, nil when it is absent, and an error when
// its value is not a JSON array of clean absolute paths.
func annotatedHostPaths(obj metav1.Object, annotation string) ([]string, error) {
	if !HasAnnotation(obj, annotation) {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal([]byte(GetAnnotation(obj, annotation)), &paths); err != nil {
		return nil, fmt.Errorf("must be a JSON array of paths: %v", err)
	}
	if paths == nil {
		return nil, fmt.Errorf("must be a JSON array of paths")
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return nil, fmt.Errorf("%q must be a clean absolute path", p)
		}
	}
	return paths, nil
}

// IsReadWriteHostPath reports whether WorkloadHostPathReadWriteAnnotation lists the hostpath entry.
// An annotation that cannot be read lists nothing.
func IsReadWriteHostPath(obj metav1.Object, hostpath string) bool {
	paths, err := ReadWriteHostPaths(obj)
	if err != nil {
		return false
	}
	cleaned := filepath.Clean(hostpath)
	for _, p := range paths {
		if p == cleaned {
			return true
		}
	}
	return false
}

// IsNodeVolumesOff reports whether the workload gets empty volumes for the node paths of its template.
func IsNodeVolumesOff(obj metav1.Object) bool {
	return GetAnnotation(obj, WorkloadNodeVolumesOffAnnotation) == TrueStr
}

// IsReadOnlyHostPath reports whether WorkloadHostPathReadOnlyAnnotation lists the hostpath entry. An
// annotation that cannot be read lists every entry.
func IsReadOnlyHostPath(obj metav1.Object, hostpath string) bool {
	paths, err := ReadOnlyHostPaths(obj)
	return err != nil || slices.Contains(paths, filepath.Clean(hostpath))
}

func IsForceHostNetwork(obj metav1.Object) bool {
	return GetAnnotation(obj, ForceHostNetworkAnnotation) == TrueStr
}

func IsUserEnableNotification(obj metav1.Object) bool {
	return GetAnnotation(obj, UserEnableNotificationAnnotation) == TrueStr
}

// TakesPlatformNotice reports whether a user is told of the trouble the platform has with the user's workloads: as the
// user chose, else byDefault.
func TakesPlatformNotice(obj metav1.Object, byDefault bool) bool {
	switch GetAnnotation(obj, UserPlatformNoticeAnnotation) {
	case TrueStr:
		return true
	case "false":
		return false
	}
	return byDefault
}

// atoi converts a string to an integer, returning 0 if conversion fails.
func atoi(str string) int {
	if str == "" {
		return 0
	}
	n, err := strconv.Atoi(str)
	if err != nil {
		return 0
	}
	return n
}

func atol(str string) int64 {
	if str == "" {
		return 0
	}
	n, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// atof converts a string to a float64, returning 0.0 if conversion fails.
func atof(str string) float64 {
	if str == "" {
		return 0
	}
	f, err := strconv.ParseFloat(str, 64)
	if err != nil {
		return 0
	}
	return f
}
