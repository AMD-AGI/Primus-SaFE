/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/concurrent"
	sliceutil "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
)

// GetK8sServiceName returns the data-plane Kubernetes Service object name.
// It reads ServiceNameLabel first, then Spec.Service.Name, and only then the
// workload name so callers do not treat Workload.Name as the Service name.
func GetK8sServiceName(w *v1.Workload) string {
	if w == nil {
		return ""
	}
	if name := v1.GetLabel(w, v1.ServiceNameLabel); name != "" {
		return name
	}
	if w.Spec.Service != nil && w.Spec.Service.Name != "" {
		return w.Spec.Service.Name
	}
	return w.Name
}

// GetK8sServiceOwner returns the workload identity recorded on a Service.
func GetK8sServiceOwner(service *corev1.Service) string {
	if service == nil {
		return ""
	}
	if owner := service.Labels[v1.WorkloadIdLabel]; owner != "" {
		return owner
	}
	return service.Name
}

// GetTotalReplica returns the total replica count across all resources in the workload
func GetTotalReplica(w *v1.Workload) int {
	n := 0
	for _, res := range w.Spec.Resources {
		n += res.Replica
	}
	return n
}

// GetTotalGpuReplica returns the total replica count across GPU-bearing
// resources only. Each GPU resource's Replica is its per-role pod count (an LWS
// node count for a multinode role, a Deployment replica count otherwise), so a
// result > 1 means the GPU workload spans more than one pod. Non-GPU roles
// (e.g. an Infera CPU frontend) are excluded so they do not inflate the count.
func GetTotalGpuReplica(w *v1.Workload) int {
	n := 0
	for _, res := range w.Spec.Resources {
		if res.HasGpu() {
			n += res.Replica
		}
	}
	return n
}

// GetInUseNodeCount returns the number of unique nodes currently in use by the
// workload's non-terminated pods. Terminated pods (Succeeded/Failed) release
// their node and are excluded, matching the paired used-quota computation and the
// NodePodUsage aggregate (also built from non-terminated pods only).
func GetInUseNodeCount(w *v1.Workload) int {
	// Prefer the etcd NodePodUsage aggregate; fall back to Status.Pods when it is
	// absent.
	if len(w.Status.NodeUsage) > 0 {
		return totalNodeCountFromUsage(w.Status.NodeUsage)
	}
	uniqNodeSet := sets.NewSet()
	for i := range w.Status.Pods {
		if v1.IsPodTerminated(&w.Status.Pods[i]) {
			continue
		}
		uniqNodeSet.Insert(w.Status.Pods[i].AdminNodeName)
	}
	return uniqNodeSet.Len()
}

// GetWorkloadsOfWorkspace retrieves workloads belonging to specified workspace(s) and cluster.
func GetWorkloadsOfWorkspace(ctx context.Context, cli client.Client, clusterName string, workspaceNames []string,
	filterFunc func(*v1.Workload) bool) ([]*v1.Workload, error) {
	var labelSelector = labels.NewSelector()
	if clusterName != "" {
		req, _ := labels.NewRequirement(v1.ClusterIdLabel, selection.Equals, []string{clusterName})
		labelSelector = labelSelector.Add(*req)
	}
	if len(workspaceNames) != 0 {
		req, _ := labels.NewRequirement(v1.WorkspaceIdLabel, selection.In, workspaceNames)
		labelSelector = labelSelector.Add(*req)
	}
	listOptions := &client.ListOptions{LabelSelector: labelSelector}
	workloadList := &v1.WorkloadList{}
	if err := cli.List(ctx, workloadList, listOptions); err != nil {
		return nil, err
	}
	result := make([]*v1.Workload, 0, len(workloadList.Items))
	for i, w := range workloadList.Items {
		if filterFunc != nil && filterFunc(&w) {
			continue
		}
		result = append(result, &workloadList.Items[i])
	}
	return result, nil
}

// GetWorkloadsOfK8sNode retrieves workload names running on a specific Kubernetes node.
func GetWorkloadsOfK8sNode(ctx context.Context, k8sClient kubernetes.Interface, k8sNodeName, namespace string) ([]string, error) {
	if namespace == "" {
		return nil, nil
	}
	pods, err := commonnodes.ListPods(ctx, k8sClient, []string{k8sNodeName}, namespace)
	if err != nil {
		return nil, err
	}
	var results []string
	for _, p := range pods {
		name, ok := p.GetLabels()[v1.WorkloadIdLabel]
		if ok && name != "" {
			results = append(results, name)
		}
	}
	return results, nil
}

// GetResourcesPerNode calculates resource usage per node for a workload.
func GetResourcesPerNode(workload *v1.Workload, adminNodeName string) (map[string]corev1.ResourceList, error) {
	if GetTotalReplica(workload) == 0 {
		return nil, nil
	}
	allPodResources, err := toPodResourceLists(workload)
	if err != nil {
		return nil, err
	}

	// Dual-read: prefer the etcd NodePodUsage aggregate; fall back to Status.Pods.
	if len(workload.Status.NodeUsage) > 0 {
		return resourcesPerNodeFromUsage(workload.Status.NodeUsage, allPodResources, adminNodeName), nil
	}

	result := map[string]corev1.ResourceList{}
	for _, pod := range workload.Status.Pods {
		if !v1.IsPodRunning(&pod) || pod.ResourceId >= int8(len(allPodResources)) {
			continue
		}
		if adminNodeName != "" && adminNodeName != pod.AdminNodeName {
			continue
		}
		podResources := allPodResources[pod.ResourceId]
		resList, ok := result[pod.AdminNodeName]
		if ok {
			result[pod.AdminNodeName] = quantity.AddResource(resList, podResources)
		} else {
			result[pod.AdminNodeName] = podResources
		}
	}
	return result, nil
}

func GetMainContainer(obj metav1.Object, kind string, resourceId int) string {
	if kind == common.RayJobKind && resourceId == 0 {
		return common.RayJobSubmitterName
	}
	return v1.GetMainContainer(obj)
}

func GetMainContainerByPod(obj metav1.Object, kind, podName string) string {
	if kind == common.RayJobKind && podName != "" {
		if !strings.Contains(podName, "-head-") && !strings.Contains(podName, "-worker-") {
			return common.RayJobSubmitterName
		}
	}
	return v1.GetMainContainer(obj)
}

// ResolvePodSpecPath returns the absolute path to a resource spec's pod spec,
// followed by fields. The pod spec location is declared data: it comes from the
// ResourceTemplate's podSpecPaths, which both the write path (dispatcher) and
// the read path (jobutils) resolve from the same ResourceSpec.
//
// ResourceTemplates rendered by charts that predate podSpecPaths carry no
// value, so kind supplies the built-in default from PodSpecSegment.
func ResolvePodSpecPath(t *v1.ResourceSpec, kind string, fields ...string) []string {
	base := t.PodSpecPath()
	if base == nil {
		return BuildPodSpecPath(t.TemplatePath(), PodSpecSegment(kind), fields...)
	}
	out := make([]string, 0, len(base)+len(fields))
	out = append(out, base...)
	out = append(out, fields...)
	return out
}

// PodSpecSegment returns the path segment that sits between a
// ResourceTemplate's templatePaths and the pod spec fields (containers,
// volumes, ...), for the given workload kind. It is the default that
// ResolvePodSpecPath applies to a ResourceTemplate with no podSpecPaths.
//
// PyTorchJob / Deployment / RayJob and friends wrap pods in a
// PodTemplateSpec, so the pod spec is one "spec" level down. DynamoDeployment
// and InferaDeployment slots instead embed a core/v1 PodSpec inline in
// extraPodSpec (see dynamo operator/api/v1alpha1/common.go::ExtraPodSpec and
// Infera's ServiceSpec.ExtraPodSpec), so their templatePaths already point at
// the pod spec and there is no segment to traverse. MonarchMesh nests its pod
// under podTemplate.
//
// Read and write paths must agree here: when they disagree, the readers report
// "not found", drift detection concludes nothing changed, and spec updates are
// silently dropped.
//
// kind is a SaFE Workload kind on the write path (Workload.SpecKind) and the
// rendered CR kind on the read path (ResourceTemplate.SpecKind). The two
// namespaces hold different strings for some kinds — a SaFE DynamoDeployment
// renders a DynamoGraphDeployment — so each non-"spec" case lists every
// spelling that reaches it.
func PodSpecSegment(kind string) string {
	switch kind {
	case common.MonarchMesh:
		return "podTemplate"
	case common.DynamoDeploymentKind, common.DynamoGraphDeploymentKind, common.InferaDeploymentKind:
		return ""
	default:
		return "spec"
	}
}

// BuildPodSpecPath joins templatePath, the pod spec segment and fields into a
// fresh slice, skipping an empty segment.
//
// Emitting "" as a path segment would look up or write a map key named "",
// which surfaces as CRD schema warnings and path-not-found failures. The
// result never aliases templatePath's backing array.
func BuildPodSpecPath(templatePath []string, podSpec string, fields ...string) []string {
	out := make([]string, 0, len(templatePath)+1+len(fields))
	out = append(out, templatePath...)
	if podSpec != "" {
		out = append(out, podSpec)
	}
	out = append(out, fields...)
	return out
}

// GetWorkloadResourceUsage retrieves active resources based on the input workload.
// It filters out terminated pods and applies node filtering criteria.
func GetWorkloadResourceUsage(workload *v1.Workload, filterNode func(nodeName string) bool) (
	corev1.ResourceList, corev1.ResourceList, []string, error) {
	if GetTotalReplica(workload) == 0 ||
		(len(workload.Status.Pods) == 0 && len(workload.Status.NodeUsage) == 0) {
		return nil, nil, nil, nil
	}
	allPodResources, err := toPodResourceLists(workload)
	if err != nil {
		return nil, nil, nil, err
	}

	// Dual-read: prefer the etcd NodePodUsage aggregate; fall back to Status.Pods.
	if len(workload.Status.NodeUsage) > 0 {
		total, avail, nodes := workloadResourceUsageFromUsage(workload.Status.NodeUsage, allPodResources, filterNode)
		return total, avail, nodes, nil
	}

	type input struct {
		id  int
		pod *v1.WorkloadPod
	}
	type output struct {
		isFiltered   bool
		isTerminated bool
		resourceId   int
	}

	count := len(workload.Status.Pods)
	outputs := make([]output, count)
	ch := make(chan *input, count)
	defer close(ch)
	for i := range workload.Status.Pods {
		ch <- &input{
			id:  i,
			pod: &workload.Status.Pods[i],
		}
	}

	concurrent.Exec(count, func() error {
		in := <-ch
		if v1.IsPodTerminated(in.pod) {
			outputs[in.id].isTerminated = true
			return nil
		}
		outputs[in.id].resourceId = int(in.pod.ResourceId)
		if filterNode != nil && filterNode(in.pod.AdminNodeName) {
			outputs[in.id].isFiltered = true
			return nil
		}
		return nil
	})
	totalResource := make(corev1.ResourceList)
	availableResource := make(corev1.ResourceList)
	availableNodes := make([]string, 0, count)
	for i := range outputs {
		resourceId := outputs[i].resourceId
		if outputs[i].isTerminated || resourceId >= len(allPodResources) {
			continue
		}
		podResource := allPodResources[resourceId]
		totalResource = quantity.AddResource(totalResource, podResource)
		if !outputs[i].isFiltered {
			availableResource = quantity.AddResource(availableResource, podResource)
			availableNodes = append(availableNodes, workload.Status.Pods[i].AdminNodeName)
		}
	}
	return totalResource, availableResource, availableNodes, nil
}

// GetTotalResourceList converts workload resources to total resource list by summing up all workload resources.
func GetTotalResourceList(workload *v1.Workload) (corev1.ResourceList, error) {
	result := make(corev1.ResourceList)
	for _, res := range workload.Spec.Resources {
		resourceList, err := quantity.CvtToResourceList(res.CPU, res.Memory, res.GPU,
			res.GPUName, res.EphemeralStorage, res.RdmaResource, float64(res.Replica))
		if err != nil {
			return nil, commonerrors.NewBadRequest(err.Error())
		}
		result = quantity.AddResource(result, resourceList)
	}
	return result, nil
}

// GetPodResources converts workload resource specification to per-pod ResourceList
func GetPodResourceList(res *v1.WorkloadResource) (corev1.ResourceList, error) {
	if res == nil {
		return nil, fmt.Errorf("the input resource is empty")
	}
	result, err := quantity.CvtToResourceList(res.CPU, res.Memory, res.GPU,
		res.GPUName, res.EphemeralStorage, res.RdmaResource, 1)
	if err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	return result, nil
}

// GetPodLimitList returns the per-pod limits of a workload resource. It equals
// GetPodResourceList except that ephemeral-storage is EphemeralStorageLimit when
// that is set, so a pod can be scheduled on a small ephemeral-storage request and
// still be allowed to grow to a larger limit.
func GetPodLimitList(res *v1.WorkloadResource) (corev1.ResourceList, error) {
	result, err := GetPodResourceList(res)
	if err != nil || res.EphemeralStorageLimit == "" {
		return result, err
	}
	limit, err := quantity.CvtToResourceList("", "", "", "", res.EphemeralStorageLimit, "", 1)
	if err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	result[corev1.ResourceEphemeralStorage] = limit[corev1.ResourceEphemeralStorage]
	return result, nil
}

// toPodResourceLists converts workload resources to a list of resource lists
func toPodResourceLists(workload *v1.Workload) ([]corev1.ResourceList, error) {
	result := make([]corev1.ResourceList, len(workload.Spec.Resources))
	for i, res := range workload.Spec.Resources {
		var err error
		if result[i], err = GetPodResourceList(&res); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// GetScope determines the workspace scope based on workload kind.
func GetScope(w *v1.Workload) v1.WorkspaceScope {
	return policy.ScopeOfKind(w.SpecKind())
}

// IsApplication returns true if the workload follows the "create-once + sync update"
// lifecycle handled by syncWorkloadToObject (Deployment, StatefulSet, DynamoDeployment).
// DynamoDeployment is included because its underlying DGD CR is reconciled by the
// Dynamo operator and supports in-place spec updates without re-creation.
func IsApplication(w *v1.Workload) bool {
	if w.SpecKind() == common.DeploymentKind ||
		w.SpecKind() == common.StatefulSetKind ||
		w.SpecKind() == common.DynamoDeploymentKind ||
		w.SpecKind() == common.InferaDeploymentKind ||
		w.SpecKind() == common.AtomKind ||
		w.SpecKind() == common.SGLangRouterKind ||
		w.SpecKind() == common.CICDGithubRunnerKind {
		return true
	}
	return false
}

// IsAuthoring returns true if the workload is authoring type.
func IsAuthoring(w *v1.Workload) bool {
	if w.SpecKind() == common.AuthoringKind {
		return true
	}
	return false
}

// IsCICD returns true if workload is about cicd
func IsCICD(w *v1.Workload) bool {
	if w.SpecKind() == common.CICDScaleRunnerSetKind || w.SpecKind() == common.CICDEphemeralRunnerKind ||
		w.SpecKind() == common.CICDGithubRunnerKind {
		return true
	}
	return false
}

// IsCICDScalingRunnerSet returns true if the workload is an AutoscalingRunnerSet type.
func IsCICDScalingRunnerSet(w *v1.Workload) bool {
	if w.SpecKind() == common.CICDScaleRunnerSetKind {
		return true
	}
	return false
}

// IsCICDEphemeralRunner returns true if the workload is an EphemeralRunner type.
func IsCICDEphemeralRunner(w *v1.Workload) bool {
	if w.SpecKind() == common.CICDEphemeralRunnerKind {
		return true
	}
	return false
}

// IsCICDGithubRunner returns true if the workload is a persistent GithubRunner type.
func IsCICDGithubRunner(w *v1.Workload) bool {
	if w.SpecKind() == common.CICDGithubRunnerKind {
		return true
	}
	return false
}

// IsTorchFT returns true if the workload is an TorchFT type.
func IsTorchFT(w *v1.Workload) bool {
	if w.SpecKind() == common.TorchFTKind {
		return true
	}
	return false
}

// IsRayJob returns true if the workload is an RayJob type.
func IsRayJob(w *v1.Workload) bool {
	if w.SpecKind() == common.RayJobKind {
		return true
	}
	return false
}

// IsDynamoDeployment returns true if the workload is a DynamoDeployment type.
// DynamoDeployment wraps the upstream DynamoGraphDeployment (DGD) CR managed by
// the Dynamo operator. See plan Phase 2 for the full design.
func IsDynamoDeployment(w *v1.Workload) bool {
	return w.SpecKind() == common.DynamoDeploymentKind
}

// GetDynamoServiceRoles returns the parsed service roles for a DynamoDeployment.
// Each element corresponds positionally to one Workload.Spec.Resources entry.
//
// Source of truth:
//  1. annotation primus-safe.dynamo.service-roles (comma separated, e.g. "frontend,prefill,decode,planner")
//  2. fallback inference based on len(Resources):
//     - 2 -> ["frontend", "worker"]              (aggregated minimal)
//     - 3 -> ["frontend", "worker", "planner"]   (aggregated + planner)
//     - other counts -> nil (the webhook should reject these; defensive return)
//
// Returns nil for non-DynamoDeployment workloads.
func GetDynamoServiceRoles(w *v1.Workload) []string {
	if !IsDynamoDeployment(w) {
		return nil
	}
	val := v1.GetAnnotation(w, v1.DynamoServiceRolesAnnotation)
	if val != "" {
		roles := make([]string, 0, 4)
		for _, r := range strings.Split(val, ",") {
			if r = strings.TrimSpace(r); r != "" {
				roles = append(roles, r)
			}
		}
		return roles
	}
	switch len(w.Spec.Resources) {
	case 2:
		return []string{common.DynamoRoleFrontend, common.DynamoRoleWorker}
	case 3:
		return []string{common.DynamoRoleFrontend, common.DynamoRoleWorker, common.DynamoRolePlanner}
	default:
		return nil
	}
}

// GetDynamoKVTransferBackend returns the KV transfer backend for disaggregated
// serving (nixl / mori / mooncake). Returns the default (nixl) when annotation
// is missing or empty.
func GetDynamoKVTransferBackend(w *v1.Workload) string {
	val := v1.GetAnnotation(w, v1.DynamoKVTransferBackendAnnotation)
	if val == "" {
		return common.DynamoDefaultKVBackend
	}
	return val
}

// GetDynamoMultinodeRoles returns the set of service roles that run as a
// multi-node LeaderWorkerSet, parsed from the multinode-roles annotation
// (comma-separated). For a role in this set the node count is its
// Resources[i].Replica. Returns nil when the annotation is absent.
func GetDynamoMultinodeRoles(w *v1.Workload) []string {
	val := v1.GetAnnotation(w, v1.DynamoMultinodeRolesAnnotation)
	if val == "" {
		return nil
	}
	roles := make([]string, 0, 2)
	for _, r := range strings.Split(val, ",") {
		if r = strings.TrimSpace(r); r != "" {
			roles = append(roles, r)
		}
	}
	return roles
}

// IsDynamoMultinodeRole reports whether the given role is configured to run as
// a multi-node LeaderWorkerSet. When true, the role's Resources[i].Replica is
// the LeaderWorkerSet node count rather than a Deployment replica count.
func IsDynamoMultinodeRole(w *v1.Workload, role string) bool {
	for _, r := range GetDynamoMultinodeRoles(w) {
		if r == role {
			return true
		}
	}
	return false
}

// GetDynamoBackendFramework returns the chosen backend framework
// (sglang / vllm / trtllm). Returns the default (sglang) when annotation
// is missing or empty.
func GetDynamoBackendFramework(w *v1.Workload) string {
	val := v1.GetAnnotation(w, v1.DynamoBackendFrameworkAnnotation)
	if val == "" {
		return common.DynamoDefaultBackendFramework
	}
	return val
}

// IsInferaDeployment returns true if the workload is an InferaDeployment.
// InferaDeployment renders a infera.amd.com/v1alpha1 InferaDeployment
// reconciled by the standalone Infera operator (the Infera analogue of
// DynamoDeployment). Roles/KV-backend/framework reuse the Dynamo constants.
func IsInferaDeployment(w *v1.Workload) bool {
	return w.SpecKind() == common.InferaDeploymentKind
}

// IsAtom reports whether the workload serves through atomesh, prefill and decode.
func IsAtom(w *v1.Workload) bool {
	return w.SpecKind() == common.AtomKind
}

// IsSGLangRouter reports a prefill/decode cluster fronted by the SGLang model gateway.
func IsSGLangRouter(w *v1.Workload) bool {
	return w != nil && w.SpecKind() == common.SGLangRouterKind
}

// AtomDeploymentGVK is the Kubernetes object created for every Atom role.
func AtomDeploymentGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group: "apps", Version: common.DefaultVersion, Kind: common.DeploymentKind,
	}
}

var (
	atomListenFlag    = regexp.MustCompile(`(?:^|\s)--port(?:=|\s+)(\d+)`)
	atomBootstrapFlag = regexp.MustCompile(`(?:^|\s)--disaggregation-bootstrap-port(?:=|\s+)(\d+)`)
)

// AtomCommand returns the decoded startup command of one Atom role.
func AtomCommand(workload *v1.Workload, role string) string {
	if workload == nil {
		return ""
	}
	index := AtomRoleIndex(role)
	if index < 0 || index >= len(workload.Spec.EntryPoints) {
		return ""
	}
	return DecodeEntryPoint(workload.Spec.EntryPoints[index])
}

// DecodeEntryPoint returns the command text, decoding a base64 payload when present.
func DecodeEntryPoint(raw string) string {
	if stringutil.IsBase64(raw) {
		if decoded := stringutil.Base64Decode(raw); decoded != "" {
			return decoded
		}
	}
	return raw
}

// AtomListenPort returns the container port of an Atom role.
// The router uses service.targetPort when it is set, the same field as a Deployment.
// Prefill and decode follow --port in the entrypoint, the same way an Infera frontend does.
func AtomListenPort(serviceTarget int, command, role string) int {
	if role == common.AtomRoleRouter && serviceTarget > 0 {
		return serviceTarget
	}
	if port := flagPort(command, atomListenFlag); port > 0 {
		return port
	}
	switch role {
	case common.AtomRolePrefill:
		return common.AtomPrefillPort
	case common.AtomRoleDecode:
		return common.AtomDecodePort
	default:
		return common.AtomRouterPort
	}
}

// AtomBootstrapPort returns the Mooncake bootstrap port of an Atom engine role.
// A --disaggregation-bootstrap-port flag in the entrypoint overrides the default.
func AtomBootstrapPort(command, role string) int {
	switch role {
	case common.AtomRolePrefill:
		if port := flagPort(command, atomBootstrapFlag); port > 0 {
			return port
		}
		return common.AtomPrefillBootstrapPort
	case common.AtomRoleDecode:
		if port := flagPort(command, atomBootstrapFlag); port > 0 {
			return port
		}
		return common.AtomDecodeBootstrapPort
	default:
		return 0
	}
}

// AtomEntrypointPort returns the --port value in a startup command.
func AtomEntrypointPort(command string) (int, bool) {
	port := flagPort(command, atomListenFlag)
	return port, port > 0
}

// flagPort returns the first positive port captured by pattern.
func flagPort(command string, pattern *regexp.Regexp) int {
	match := pattern.FindStringSubmatch(command)
	if len(match) < 2 {
		return 0
	}
	port, err := strconv.Atoi(match[1])
	if err != nil || port <= 0 {
		return 0
	}
	return port
}

// AtomRoleIndex returns the resource, image and entrypoint index of an Atom role.
func AtomRoleIndex(role string) int {
	switch role {
	case common.AtomRoleRouter:
		return 0
	case common.AtomRolePrefill:
		return 1
	case common.AtomRoleDecode:
		return 2
	default:
		return -1
	}
}

// AtomRoleObjectName returns the Deployment and Service name for an Atom role.
func AtomRoleObjectName(rootName, role string) string {
	if role == common.AtomRoleRouter {
		return rootName
	}
	return rootName + "-" + role
}

// AtomServiceEndpoint returns the in-cluster address of an Atom role Service.
func AtomServiceEndpoint(name, namespace string, port int) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", name, namespace, port)
}

// GetInferaServiceRoles returns the parsed service roles for an
// InferaDeployment, positionally matching Workload.Spec.Resources.
// Source: annotation primus-safe.infera.service-roles (comma-separated);
// fallback by len(Resources): 2 -> [frontend,worker], 3 -> [frontend,prefill,decode].
// Returns nil for non-InferaDeployment workloads.
func GetInferaServiceRoles(w *v1.Workload) []string {
	if !IsInferaDeployment(w) {
		return nil
	}
	val := v1.GetAnnotation(w, v1.InferaServiceRolesAnnotation)
	if val != "" {
		roles := make([]string, 0, 4)
		for _, r := range strings.Split(val, ",") {
			if r = strings.TrimSpace(r); r != "" {
				roles = append(roles, r)
			}
		}
		return roles
	}
	switch len(w.Spec.Resources) {
	case 2:
		return []string{common.DynamoRoleFrontend, common.DynamoRoleWorker}
	case 3:
		return []string{common.DynamoRoleFrontend, common.DynamoRolePrefill, common.DynamoRoleDecode}
	default:
		return nil
	}
}

// GetInferaKVTransferBackend returns the KV transfer backend (nixl/mori/
// mooncake) for disaggregated serving; default nixl when annotation absent.
func GetInferaKVTransferBackend(w *v1.Workload) string {
	val := v1.GetAnnotation(w, v1.InferaKVTransferBackendAnnotation)
	if val == "" {
		return common.InferaDefaultKVBackend
	}
	return val
}

// GetInferaMultinodeRoles returns the roles that run as a multi-node
// LeaderWorkerSet (node count = that role's Resources[i].Replica).
func GetInferaMultinodeRoles(w *v1.Workload) []string {
	val := v1.GetAnnotation(w, v1.InferaMultinodeRolesAnnotation)
	if val == "" {
		return nil
	}
	roles := make([]string, 0, 2)
	for _, r := range strings.Split(val, ",") {
		if r = strings.TrimSpace(r); r != "" {
			roles = append(roles, r)
		}
	}
	return roles
}

// IsInferaMultinodeRole reports whether the given role runs as a multi-node
// LeaderWorkerSet.
func IsInferaMultinodeRole(w *v1.Workload, role string) bool {
	for _, r := range GetInferaMultinodeRoles(w) {
		if r == role {
			return true
		}
	}
	return false
}

// GetInferaIdleRoles returns the roles whose pods deploy idle, with the engine
// launched out-of-band; their readiness probe is skipped.
func GetInferaIdleRoles(w *v1.Workload) []string {
	val := v1.GetAnnotation(w, v1.InferaIdleRolesAnnotation)
	if val == "" {
		return nil
	}
	roles := make([]string, 0, 2)
	for _, r := range strings.Split(val, ",") {
		if r = strings.TrimSpace(r); r != "" {
			roles = append(roles, r)
		}
	}
	return roles
}

// IsInferaIdleRole reports whether the given role deploys idle.
func IsInferaIdleRole(w *v1.Workload, role string) bool {
	for _, r := range GetInferaIdleRoles(w) {
		if r == role {
			return true
		}
	}
	return false
}

// GetInferaBackendFramework returns the chosen backend framework
// (sglang/vllm); default sglang when annotation absent.
func GetInferaBackendFramework(w *v1.Workload) string {
	val := v1.GetAnnotation(w, v1.InferaBackendFrameworkAnnotation)
	if val == "" {
		return common.InferaDefaultBackendFramework
	}
	return val
}

func IsMonarchJob(w *v1.Workload) bool {
	if w.SpecKind() == common.MonarchJob {
		return true
	}
	return false
}

func IsMonarchMesh(w *v1.Workload) bool {
	if w.SpecKind() == common.MonarchMesh {
		return true
	}
	return false
}

func IsSandBox(w *v1.Workload) bool {
	if w.SpecKind() == common.SandboxKind {
		return true
	}
	return false
}

// IsOpsJob returns true if the workload is about ops job
func IsOpsJob(w *v1.Workload) bool {
	return v1.GetOpsJobId(w) != ""
}

// IsModelPrewarm returns true if the workload is the prewarm pod of a model-prewarm ops job.
func IsModelPrewarm(w *v1.Workload) bool {
	return IsOpsJob(w) && v1.GetOpsJobType(w) == string(v1.OpsJobModelPrewarmType)
}

// EvaluationDescription is the description of the workload of an evaluation.
const EvaluationDescription = "Model evaluation task"

// evaluationJudgeKey matches "api_key" in the JSON arguments of the judge model of an evaluation.
var evaluationJudgeKey = regexp.MustCompile(`("api_key":")((?:[^"\\]|\\.)*)`)

// shellEnvName matches the name part of a shell environment reference such as $EVAL_MODEL_API_KEY.
var shellEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isShellEnvRef reports whether v is a shell expansion of one environment variable ($NAME or
// ${NAME}).
func isShellEnvRef(v string) bool {
	if len(v) > 1 && v[0] == '$' && shellEnvName.MatchString(v[1:]) {
		return true
	}
	if len(v) > 3 && strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return shellEnvName.MatchString(v[2 : len(v)-1])
	}
	return false
}

// isShellCommandBoundary reports whether s starts a new shell command rather than more of the
// current argument.
func isShellCommandBoundary(s string) bool {
	return strings.HasPrefix(s, "&&") || strings.HasPrefix(s, "||") || strings.HasPrefix(s, ";") ||
		strings.HasPrefix(s, "|") || strings.HasPrefix(s, "\n")
}

// isEvaluationRunner reports whether cmd runs evalscope eval, the evaluation ops job runner.
func isEvaluationRunner(cmd string) bool {
	return strings.Contains(cmd, "evalscope eval")
}

// readAPIKeyArg reads the value of --api-key from the start of s. expandable is true only for a
// double-quoted or bare shell expansion that stands alone before the next flag or command.
// Single-quoted values are always literal. Ambiguous legacy values take the rest of s.
func readAPIKeyArg(s string) (val, quote string, n int, expandable bool) {
	if s == "" {
		return "", "", 0, false
	}
	switch s[0] {
	case '"':
		i := 1
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if s[i] == '"' {
				content := s[1:i]
				after := i + 1
				if after < len(s) && s[after] != ' ' && s[after] != '\t' {
					return content, `"`, len(s), false
				}
				rest := strings.TrimLeft(s[after:], " \t")
				if rest != "" && !strings.HasPrefix(rest, "--") && !isShellCommandBoundary(rest) {
					return content, `"`, len(s), false
				}
				return content, `"`, after, isShellEnvRef(content)
			}
			i++
		}
		return s[1:], `"`, len(s), false
	case '\'':
		if i := strings.IndexByte(s[1:], '\''); i >= 0 {
			content := s[1 : 1+i]
			after := i + 2
			if after < len(s) && s[after] != ' ' && s[after] != '\t' {
				return content, "'", len(s), false
			}
			rest := strings.TrimLeft(s[after:], " \t")
			if rest != "" && !strings.HasPrefix(rest, "--") && !isShellCommandBoundary(rest) {
				return content, "'", len(s), false
			}
			return content, "'", after, false
		}
		return s[1:], "'", len(s), false
	default:
		end := len(s)
		if i := strings.IndexAny(s, " \t"); i >= 0 {
			end = i
		}
		if isShellEnvRef(s[:end]) {
			rest := strings.TrimLeft(s[end:], " \t")
			if rest == "" || strings.HasPrefix(rest, "--") || isShellCommandBoundary(rest) {
				return s[:end], "", end, true
			}
		}
		return s, "", len(s), false
	}
}

// redactAPIKeyFlags replaces literal --api-key values in cmd; expandable shell references stay.
func redactAPIKeyFlags(cmd string) string {
	const flag = "--api-key "
	var b strings.Builder
	rest := cmd
	for {
		i := strings.Index(rest, flag)
		if i < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:i+len(flag)])
		rest = rest[i+len(flag):]
		_, quote, n, expandable := readAPIKeyArg(rest)
		if expandable {
			b.WriteString(rest[:n])
			rest = rest[n:]
			continue
		}
		// Literal or ambiguous values have no safe boundary; hide the rest of the command.
		b.WriteString(quote + "[REDACTED]" + quote)
		rest = ""
	}
	return b.String()
}

// literalAPIKeyFlag reports whether cmd has an --api-key value that is not an expandable shell
// reference.
func literalAPIKeyFlag(cmd string) bool {
	const flag = "--api-key "
	rest := cmd
	for {
		i := strings.Index(rest, flag)
		if i < 0 {
			return false
		}
		rest = rest[i+len(flag):]
		_, _, n, expandable := readAPIKeyArg(rest)
		if !expandable {
			return true
		}
		rest = rest[n:]
	}
}

// EmbedsEvaluationKeys reports whether cmd is an evaluation runner command that still carries API
// keys inline. Expandable shell references of --api-key are not counted. Values inside the judge
// JSON are always counted: that JSON is single-quoted in the command, so a $ there is literal.
func EmbedsEvaluationKeys(cmd string) bool {
	if !isEvaluationRunner(cmd) {
		return false
	}
	if literalAPIKeyFlag(cmd) {
		return true
	}
	for _, sub := range evaluationJudgeKey.FindAllStringSubmatch(cmd, -1) {
		if len(sub) >= 3 && sub[2] != "" {
			return true
		}
	}
	return false
}

// RedactEvaluationKeys removes embedded model and judge API keys from an evaluation runner
// command. Expandable shell references of --api-key stay as they are. Values inside the judge JSON
// are always hidden. Other commands, including scripts that only mention evalscope, are returned
// as they are.
func RedactEvaluationKeys(cmd string) string {
	if !isEvaluationRunner(cmd) {
		return cmd
	}
	cmd = redactAPIKeyFlags(cmd)
	return evaluationJudgeKey.ReplaceAllStringFunc(cmd, func(match string) string {
		sub := evaluationJudgeKey.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		return sub[1] + "[REDACTED]"
	})
}

// HoldsEvaluationKeys returns true if the workload is the evaluation of an ops job that takes API
// keys from a Secret or still embeds them in its command. The user it belongs to may use the keys
// through it but not read them.
func HoldsEvaluationKeys(w *v1.Workload) bool {
	if !IsOpsJob(w) || v1.GetOpsJobType(w) != string(v1.OpsJobEvaluationType) {
		return false
	}
	for _, s := range w.Spec.Secrets {
		if s.AsEnv {
			return true
		}
	}
	for _, ep := range w.Spec.EntryPoints {
		if EmbedsEvaluationKeys(DecodeEntryPoint(ep)) {
			return true
		}
	}
	return false
}

// IsPostTraining returns true if the workload belongs to a Post Training run.
func IsPostTraining(w *v1.Workload) bool {
	return v1.GetLabel(w, v1.PostTrainingRunIdLabel) != ""
}

// IsResourceEqual compares the resource specifications of two workloads.
// Returns true if both workloads have the same resource including replica counts
func IsResourceEqual(workload1, workload2 *v1.Workload) bool {
	if GetTotalReplica(workload1) != GetTotalReplica(workload2) ||
		len(workload1.Spec.Resources) != len(workload2.Spec.Resources) {
		return false
	}
	resourceList1, err1 := GetTotalResourceList(workload1)
	if err1 != nil {
		return false
	}
	resourceList2, err2 := GetTotalResourceList(workload2)
	if err2 != nil {
		return false
	}
	return quantity.Equal(resourceList1, resourceList2)
}

// GenerateDispatchReason generates a dispatch reason string based on count.
func GenerateDispatchReason(count int) string {
	return "run_" + strconv.Itoa(count) + "_times"
}

// GeneratePriorityClass generates priority class name for a workload.
// External workloads use Never classes ensured by cluster-controller; native workloads keep
// the per-cluster names also created by resource-manager. The external check matches the
// dispatcher: PlacementMode kube-scheduler or a non-empty ClaimId.
func GeneratePriorityClass(workload *v1.Workload) string {
	strPriority := GeneratePriority(workload.Spec.Priority)
	if usesExternalPriorityClass(workload) {
		return ExternalPriorityClass(strPriority)
	}
	clusterId := v1.GetClusterId(workload)
	return commonutils.GenerateClusterPriorityClass(clusterId, strPriority)
}

// usesExternalPriorityClass reports whether the workload should reference the shared
// autopilot-external-* PriorityClasses.
func usesExternalPriorityClass(workload *v1.Workload) bool {
	if workload == nil || workload.Status.ExternalExecution == nil {
		return false
	}
	state := workload.Status.ExternalExecution
	return state.PlacementMode == v1.ExternalPlacementKubeScheduler || state.ClaimId != ""
}

// ExternalPriorityClass maps SaFE priority to the external PriorityClass names.
func ExternalPriorityClass(priority string) string {
	switch priority {
	case common.HighPriority:
		return v1.ExternalPriorityClassHigh
	case common.MedPriority:
		return v1.ExternalPriorityClassMed
	default:
		return v1.ExternalPriorityClassLow
	}
}

// GeneratePriority converts integer priority to string representation. A value out of range takes the nearest
// priority, the one the workload webhook stores for it.
func GeneratePriority(priority int) string {
	strPriority := ""
	switch {
	case priority >= common.HighPriorityInt:
		strPriority = common.HighPriority
	case priority == common.MedPriorityInt:
		strPriority = common.MedPriority
	default:
		strPriority = common.LowPriority
	}
	return strPriority
}

// GetWorkloadTemplate retrieves the ConfigMap template for a workload based on its version, kind and cluster.
// The template labeled with the cluster id is preferred; otherwise the default template is used.
// Note that this GVK must be a workload GVK.
func GetWorkloadTemplate(ctx context.Context, cli client.Client,
	gvk schema.GroupVersionKind, clusterId string) (*corev1.ConfigMap, error) {
	if clusterId != "" {
		cm, err := listWorkloadTemplate(ctx, cli, gvk, v1.ClusterIdLabel, clusterId)
		if err != nil {
			return nil, err
		}
		if cm != nil {
			return cm, nil
		}
	}
	cm, err := listWorkloadTemplate(ctx, cli, gvk, v1.WorkloadDefaultLabel, "true")
	if err != nil {
		return nil, err
	}
	if cm != nil {
		return cm, nil
	}
	return nil, commonerrors.NewInternalError(
		fmt.Sprintf("failed to find workload template. gvk: %s, cluster: %s", gvk.String(), clusterId))
}

// listWorkloadTemplate returns the first template ConfigMap matching the gvk and the label key=value.
func listWorkloadTemplate(ctx context.Context, cli client.Client,
	gvk schema.GroupVersionKind, key, value string) (*corev1.ConfigMap, error) {
	selector := labels.SelectorFromSet(map[string]string{
		v1.WorkloadVersionLabel: gvk.Version, v1.WorkloadKindLabel: gvk.Kind, key: value})
	listOptions := &client.ListOptions{LabelSelector: selector, Namespace: common.PrimusSafeNamespace}
	configmapList := &corev1.ConfigMapList{}
	if err := cli.List(ctx, configmapList, listOptions); err != nil {
		return nil, err
	}
	if len(configmapList.Items) == 0 {
		return nil, nil
	}
	return &configmapList.Items[0], nil
}

// GetResourceTemplate Retrieve the corresponding resource_template based on the workload's GVK.
// For TorchFT or Monarch workload: cannot be looked up directly because it corresponds to multiple objects
// For other workloads: the workload GVK can be used directly to find the resource template
// (PyTorchJob and Deployment), so the template lookup needs to be handled differently
func GetResourceTemplate(ctx context.Context, cli client.Client, workload *v1.Workload) (*v1.ResourceTemplate, error) {
	return GetResourceTemplateByGVK(ctx, cli, workload.ToSchemaGVK())
}

// GetResourceTemplateByGVK Retrieve the corresponding resource_template based on the specified GVK.
// Note that the GetResourceTemplate function mentioned above is primarily used and this is specific to TorchFT.
func GetResourceTemplateByGVK(ctx context.Context, cli client.Client, gvk schema.GroupVersionKind) (*v1.ResourceTemplate, error) {
	templateList := &v1.ResourceTemplateList{}
	labelSelector := labels.SelectorFromSet(map[string]string{v1.WorkloadVersionLabel: gvk.Version})
	if err := cli.List(ctx, templateList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		return nil, err
	}
	for i, item := range templateList.Items {
		kinds := strings.Split(v1.GetAnnotation(&item, v1.WorkloadKindLabel), ",")
		if sliceutil.Contains(kinds, gvk.Kind) {
			return &templateList.Items[i], nil
		}
	}
	return nil, commonerrors.NewInternalError(
		fmt.Sprintf("the resource template is not found, kind: %s, version: %s", gvk.Kind, gvk.Version))
}

// ConvertResourceToList converts a single workload resource to a list of workload resources
func ConvertResourceToList(workloadResource v1.WorkloadResource, kind string) []v1.WorkloadResource {
	if workloadResource.Replica <= 0 {
		return nil
	}
	result := make([]v1.WorkloadResource, 0, 2)
	if kind == common.PytorchJobKind || kind == common.UnifiedJobKind {
		result = append(result, workloadResource)
		result[0].Replica = 1
		if workloadResource.Replica > 1 {
			result = append(result, workloadResource)
			result[1].Replica = workloadResource.Replica - 1
		}
	} else {
		result = append(result, workloadResource)
	}
	return result
}

// GetReplicaCount retrieves the replica group count from the workload's environment variables.
// The replica group is used for torchFT workload.
// Returns an error if the environment variable is not set or cannot be converted to a valid integer.
func GetReplicaCount(workload *v1.Workload, key string) (int, error) {
	val, ok := workload.Spec.Env[key]
	if !ok || val == "" {
		return 0, fmt.Errorf("the %s of workload environment variables is empty", key)
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// GetWorkloadGVK returns the GroupVersionKind(s) for a workload
// For TorchFT workloads: returns multiple GVKs since TorchFT consists of multiple resource types
//   - PyTorchJob GVK for the training job components
//   - Deployment GVK for the lighthouse deployment component
//
// For MonarhchJob workloads: returns multiple GVKs since Moranch consists of multiple resource types
//   - MonarchMesh GVK for the training job components
//   - MonarchClient GVK for the client component
//
// For other workloads: returns the single GVK specified in the workload spec
func GetWorkloadGVK(workload *v1.Workload) []schema.GroupVersionKind {
	result := make([]schema.GroupVersionKind, 0, 2)
	if IsTorchFT(workload) {
		result = append(result, schema.GroupVersionKind{
			Group: "kubeflow.org", Version: common.DefaultVersion, Kind: common.PytorchJobKind,
		})
		result = append(result, schema.GroupVersionKind{
			Group: "apps", Version: common.DefaultVersion, Kind: common.DeploymentKind,
		})
	} else if IsMonarchJob(workload) {
		result = append(result, schema.GroupVersionKind{
			Group: "", Version: common.DefaultVersion, Kind: common.MonarchClient,
		})
		result = append(result, MonarchMeshWorkloadGVK())
	} else if IsAtom(workload) || IsSGLangRouter(workload) {
		result = append(result, AtomDeploymentGVK())
	} else {
		result = append(result, workload.ToSchemaGVK())
	}
	return result
}

func MonarchMeshWorkloadGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group: "monarch.pytorch.org", Version: common.DefaultVersion, Kind: common.MonarchMesh,
	}
}

// SetMainContainerViaTemplate retrieves and sets the main container name for a workload
// Returns false if the workload is TorchFT or already has a main container annotation
// Otherwise, fetches the workload template and sets the main container annotation
func SetMainContainerViaTemplate(ctx context.Context, cli client.Client, workload *v1.Workload) bool {
	if IsTorchFT(workload) || v1.GetMainContainer(workload) != "" {
		return false
	}
	cm, err := GetWorkloadTemplate(ctx, cli, workload.ToSchemaGVK(), v1.GetClusterId(workload))
	if err == nil {
		v1.SetAnnotation(workload, v1.MainContainerAnnotation, v1.GetMainContainer(cm))
	}
	return true
}

// GetUsedHostPorts returns a set of all host ports currently in use by workloads in the specified cluster.
// It collects: (1) JobPort and SSHPort from RDMA workloads (hostNetwork pods); (2) Service.NodePort;
// Atom and SGLangRouter prefill and decode listen and bootstrap ports are included when the role requests RDMA.
// When Spec.Env carries MN_SSH_PORT, those hostNetwork roles also reserve the sshd port window.
// (3) GcsServer and Dashboard Port for RayJob; (4) DynamoFrontendPort for DGD when any worker uses RDMA
// (Frontend is promoted to hostNetwork in IsEnabledHostNetwork to dodge the same-node Pod->hostIP hairpin).
// The returned map acts as a set where keys are port numbers and values are empty structs.
func GetUsedHostPorts(ctx context.Context, cli client.Client, clusterId string) map[int]struct{} {
	ports := make(map[int]struct{})
	workloadList := &v1.WorkloadList{}
	labelSelector := labels.SelectorFromSet(map[string]string{v1.ClusterIdLabel: clusterId})
	if cli.List(ctx, workloadList, &client.ListOptions{LabelSelector: labelSelector}) == nil {
		for _, item := range workloadList.Items {
			if IsAtom(&item) || IsSGLangRouter(&item) {
				for port := range atomEngineHostPorts(&item) {
					ports[port] = struct{}{}
				}
				for port := range atomSSHHostPorts(&item) {
					ports[port] = struct{}{}
				}
			}
			if item.HasHostNetwork() {
				if item.Spec.JobPort > 0 {
					ports[item.Spec.JobPort] = struct{}{}
				}
				if IsRayJob(&item) {
					ports[common.RayJobDashboardPort] = struct{}{}
					ports[common.RayJobGcsServerPort] = struct{}{}
					ports[common.RayJobMetricsPort] = struct{}{}
				}
				if IsMonarchJob(&item) {
					ports[common.MonarchMeshPortNum] = struct{}{}
				}
				if IsDynamoDeployment(&item) || IsInferaDeployment(&item) {
					ports[common.DynamoFrontendPort] = struct{}{}
				}
			}
			if item.Spec.Service != nil && item.Spec.Service.NodePort > 0 {
				ports[item.Spec.Service.NodePort] = struct{}{}
			}
		}
	}
	return ports
}

// atomEngineHostPorts returns listen and bootstrap ports of prefill and decode roles that request RDMA.
func atomEngineHostPorts(workload *v1.Workload) map[int]struct{} {
	ports := map[int]struct{}{}
	roles := []string{common.AtomRoleRouter, common.AtomRolePrefill, common.AtomRoleDecode}
	for i, role := range roles {
		if role == common.AtomRoleRouter || i >= len(workload.Spec.Resources) {
			continue
		}
		res := workload.Spec.Resources[i]
		if !HasRDMAResource(&res) {
			continue
		}
		command := AtomCommand(workload, role)
		ports[AtomListenPort(0, command, role)] = struct{}{}
		if bootstrap := AtomBootstrapPort(command, role); bootstrap > 0 {
			ports[bootstrap] = struct{}{}
		}
	}
	return ports
}

// atomSSHHostPorts returns sshd listen ports for RDMA prefill and decode when MN_SSH_PORT is set.
func atomSSHHostPorts(workload *v1.Workload) map[int]struct{} {
	ports := map[int]struct{}{}
	if workload == nil || workload.Spec.Env == nil {
		return ports
	}
	base, err := strconv.Atoi(strings.TrimSpace(workload.Spec.Env[common.MNSSHPortEnv]))
	if err != nil || base < 1 || base > 65535 {
		return ports
	}
	roles := []string{common.AtomRolePrefill, common.AtomRoleDecode}
	for _, role := range roles {
		index := AtomRoleIndex(role)
		if index < 0 || index >= len(workload.Spec.Resources) {
			continue
		}
		res := workload.Spec.Resources[index]
		if !HasRDMAResource(&res) {
			continue
		}
		port := base
		if role == common.AtomRoleDecode {
			port = base + common.MNSSHPortDecodeOffset
		}
		if port >= 1 && port <= 65535 {
			ports[port] = struct{}{}
		}
	}
	return ports
}

// GetSpecifiedNodes retrieves the list of nodes specified for the workload to run on.
func GetSpecifiedNodes(workload *v1.Workload) []string {
	keys := []string{common.SpecifiedNodes, v1.K8sHostName}
	for _, key := range keys {
		if val, _ := workload.Spec.CustomerLabels[key]; val != "" {
			return strings.Split(val, " ")
		}
	}
	return nil
}

// IsExternalRDMAGang reports whether the workload has the shape external capacity runs as a
// host-network whole-node gang: an RDMA PyTorchJob with one master and at least one worker.
func IsExternalRDMAGang(workload *v1.Workload) bool {
	if workload.SpecKind() != common.PytorchJobKind {
		return false
	}
	res := workload.Spec.Resources
	if len(res) != 2 || res[0].Replica != 1 || res[1].Replica < 1 {
		return false
	}
	return HasRDMAResource(&res[0]) && HasRDMAResource(&res[1])
}

// HoldsExternalBooking reports whether a workload holds a ProvisioningRequest booking. Machines
// are bought or kept for it from the booking until the scheduler releases it, which happens
// after the workload has ended. A workload that is rebuilding an expired or revoked booking
// holds it too, though the name of the next request is not recorded yet.
func HoldsExternalBooking(workload *v1.Workload) bool {
	if workload == nil || workload.Status.ExternalExecution == nil {
		return false
	}
	state := workload.Status.ExternalExecution
	if state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return false
	}
	return state.ProvisioningRequest != "" || (!workload.IsEnd() && state.ProvisioningAttempt > 1)
}

// HasRDMAResource reports whether a resource requests RDMA devices.
func HasRDMAResource(res *v1.WorkloadResource) bool {
	return res.RdmaResource != "" && res.RdmaResource != "0"
}

func IsEnabledHostNetwork(workload *v1.Workload, resourceId int) bool {
	if v1.IsForceHostNetwork(workload) {
		return true
	}
	if resourceId >= len(workload.Spec.Resources) || resourceId < 0 {
		return false
	}
	// RayJob submitterPodTemplate is resource index 0; headGroupSpec is index 1.
	// When the head uses hostNetwork (non-empty RdmaResource), keep the submitter Job
	// on hostNetwork too so a co-scheduled submitter can reach the Ray Dashboard without
	// same-node Pod-CIDR -> node-primary-IP hairpin timeouts to :8265.
	if IsRayJob(workload) && resourceId == 0 && len(workload.Spec.Resources) > 1 {
		if workload.Spec.Resources[1].RdmaResource != "" {
			return true
		}
	}
	// DGD: Resources[0] is the Frontend service; Resources[1..N-1] are workers
	// (Worker / PrefillWorker / DecodeWorker / Planner / Epp). When any worker uses
	// hostNetwork (non-empty RdmaResource), keep the Frontend on hostNetwork too so a
	// co-scheduled Frontend can reach worker hostIPs without same-node Pod-CIDR ->
	// node-primary-IP hairpin timeouts on dynamo TCP request plane ports.
	if (IsDynamoDeployment(workload) || IsInferaDeployment(workload)) && resourceId == 0 && len(workload.Spec.Resources) > 1 {
		for i := 1; i < len(workload.Spec.Resources); i++ {
			if workload.Spec.Resources[i].RdmaResource != "" {
				return true
			}
		}
	}
	return workload.Spec.Resources[resourceId].RdmaResource != ""
}
