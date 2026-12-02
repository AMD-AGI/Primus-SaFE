/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package qos

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

// UserQuotaReasonPrefix marks a workload that is waiting on its user's workspace ceiling.
// It is distinct from the workspace capacity reason so the scheduler does not describe it
// as blocked by earlier workloads.
const UserQuotaReasonPrefix = "In queue - user quota exceeded"

// UserQuotaCheckFailedPrefix marks a workload whose quota could not be evaluated, for example
// because a stored ceiling is not a valid quantity. Only that workload waits.
const UserQuotaCheckFailedPrefix = "In queue - user quota check failed"

// IsUserQuotaReason reports whether a pending reason comes from the per-user ceiling.
func IsUserQuotaReason(reason string) bool {
	return strings.HasPrefix(reason, UserQuotaReasonPrefix) || strings.HasPrefix(reason, UserQuotaCheckFailedPrefix)
}

// AdmissionBefore reports whether a is admitted ahead of b.
// An earlier creation time goes first. The same time keeps the higher priority.
// The same priority keeps the name that sorts first.
func AdmissionBefore(a, b *v1.Workload) bool {
	if a == nil || b == nil {
		return false
	}
	if a.CreationTimestamp.Time.Before(b.CreationTimestamp.Time) {
		return true
	}
	if b.CreationTimestamp.Time.Before(a.CreationTimestamp.Time) {
		return false
	}
	if a.Spec.Priority != b.Spec.Priority {
		return a.Spec.Priority > b.Spec.Priority
	}
	return a.Name < b.Name
}

// Limits is the ceiling that applies to one user in one workspace for one workspace scope.
// An empty resource field and a zero runtime mean that dimension is not limited.
type Limits struct {
	CPU            string
	Memory         string
	GPU            string
	RuntimeSeconds int
}

// Load returns the named Qos, or nil when it does not exist.
func Load(ctx context.Context, c client.Reader, name string) (*v1.Qos, error) {
	if name == "" {
		return nil, nil
	}
	qos := &v1.Qos{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, qos); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return qos, nil
}

// WorkspaceID is the workspace whose ceiling applies to the workload.
// The label is set when the workload is admitted. The spec is used before that.
func WorkspaceID(workload *v1.Workload) string {
	if workload == nil {
		return ""
	}
	if id := v1.GetWorkspaceId(workload); id != "" {
		return id
	}
	return workload.Spec.Workspace
}

// Ceiling loads the user and the workspace Qos, then resolves the workspace scope.
// A missing user or Qos is an empty contribution, not an error.
func Ceiling(ctx context.Context, c client.Reader, userID, workspaceID, scope string) (Limits, error) {
	var user *v1.User
	if userID != "" {
		user = &v1.User{}
		if err := c.Get(ctx, client.ObjectKey{Name: userID}, user); err != nil {
			if !apierrors.IsNotFound(err) {
				return Limits{}, err
			}
			user = nil
		}
	}
	workspaceQos, err := Load(ctx, c, workspaceID)
	if err != nil {
		return Limits{}, err
	}
	return Resolve(user, workspaceQos, workspaceID, scope), nil
}

// Resolve picks each field independently. A set value stops the search.
// Order: this user in the workspace, the teams of the user in the workspace, then the workspace ceiling.
// Among several teams, the strictest value of a field applies.
// scope is a workspace scope such as Train or Infer.
func Resolve(user *v1.User, workspaceQos *v1.Qos, workspaceID, scope string) Limits {
	var userWorkspace v1.UserQosScope
	if user != nil && user.Spec.Qos != nil {
		if item, ok := user.Spec.Qos.Workspaces[workspaceID]; ok {
			userWorkspace = item
		}
	}
	teams := teamScopes(user, workspaceQos)
	return Limits{
		CPU: firstSet(capCPU(userWorkspace.MaxResources),
			strictestQuantity(teams, capCPU), capCPU(specCap(workspaceQos))),
		Memory: firstSet(capMemory(userWorkspace.MaxResources),
			strictestQuantity(teams, capMemory), capMemory(specCap(workspaceQos))),
		GPU: firstSet(capGPU(userWorkspace.MaxResources),
			strictestQuantity(teams, capGPU), capGPU(specCap(workspaceQos))),
		RuntimeSeconds: firstRuntime(scope, userWorkspace.MaxRuntime, strictestRuntime(teams, scope),
			specRuntime(workspaceQos)),
	}
}

// identityTeamsInUse reports whether the teams recorded on users come from the identity service.
func identityTeamsInUse() bool {
	return commonconfig.GetAuthMode() == commonconfig.AuthModeExternal && commonconfig.IsSCIMEnabled()
}

// recordedTeams returns the team ids the identity service pushed to the user, or nil when
// they are not in use, not recorded or cannot be read.
func recordedTeams(user *v1.User) []string {
	if user == nil || !identityTeamsInUse() {
		return nil
	}
	raw := v1.GetAnnotation(user, v1.ScimTeamsAnnotation)
	if raw == "" {
		return nil
	}
	var teams []string
	if err := json.Unmarshal([]byte(raw), &teams); err != nil {
		return nil
	}
	return teams
}

// teamScopes returns the workspace Qos entries of the teams the user belongs to.
func teamScopes(user *v1.User, workspaceQos *v1.Qos) []v1.TeamQosScope {
	if workspaceQos == nil || len(workspaceQos.Spec.Teams) == 0 {
		return nil
	}
	var scopes []v1.TeamQosScope
	for _, team := range recordedTeams(user) {
		if scope, ok := workspaceQos.Spec.Teams[team]; ok {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// strictestQuantity returns the smallest set value that pick reads from the scopes.
// A value that is not a valid quantity is returned as is, so the check of the ceiling reports it.
func strictestQuantity(scopes []v1.TeamQosScope, pick func(*v1.ResourceCap) string) string {
	best, bestValue := "", resource.Quantity{}
	for _, scope := range scopes {
		value := firstSet(pick(scope.MaxResources))
		if value == "" {
			continue
		}
		parsed, err := resource.ParseQuantity(value)
		if err != nil {
			return value
		}
		if best == "" || parsed.Cmp(bestValue) < 0 {
			best, bestValue = value, parsed
		}
	}
	return best
}

// strictestRuntime returns the smallest positive timeout of the scopes for a workspace scope,
// as a timeout map, or nil when none is set.
func strictestRuntime(scopes []v1.TeamQosScope, scope string) map[string]int {
	best := 0
	for _, item := range scopes {
		if seconds := item.MaxRuntime[scope]; seconds > 0 && (best == 0 || seconds < best) {
			best = seconds
		}
	}
	if best == 0 {
		return nil
	}
	return map[string]int{scope: best}
}

// QuotaReason reports the dimensions where used plus request passes the ceiling.
// An empty result means the request fits.
func QuotaReason(userID, workspaceID string, used, request corev1.ResourceList, limits Limits) (string, error) {
	return Exceeded(userID, workspaceID, used, request, limits, true, true, true)
}

// ResourceGrew reports which of CPU, memory and GPU is larger in next than in prev.
func ResourceGrew(prev, next corev1.ResourceList) (cpu, memory, gpu bool) {
	prevCPU, nextCPU := quantityOf(prev, corev1.ResourceCPU), quantityOf(next, corev1.ResourceCPU)
	prevMemory, nextMemory := quantityOf(prev, corev1.ResourceMemory), quantityOf(next, corev1.ResourceMemory)
	prevGPU, nextGPU := gpuQuantity(prev), gpuQuantity(next)
	return nextCPU.Cmp(prevCPU) > 0, nextMemory.Cmp(prevMemory) > 0, nextGPU.Cmp(prevGPU) > 0
}

// Exceeded reports the dimensions where used plus request passes the ceiling.
// cpu, memory and gpu select which dimensions are checked.
func Exceeded(userID, workspaceID string, used, request corev1.ResourceList, limits Limits, cpu, memory, gpu bool) (string, error) {
	var parts []string
	checks := []struct {
		name  string
		on    bool
		limit string
		used  resource.Quantity
		ask   resource.Quantity
	}{
		{"cpu", cpu, limits.CPU, used[corev1.ResourceCPU], request[corev1.ResourceCPU]},
		{"memory", memory, limits.Memory, used[corev1.ResourceMemory], request[corev1.ResourceMemory]},
		{"gpu", gpu, limits.GPU, gpuQuantity(used), gpuQuantity(request)},
	}
	for _, check := range checks {
		if !check.on || strings.TrimSpace(check.limit) == "" {
			continue
		}
		ceiling, err := resource.ParseQuantity(check.limit)
		if err != nil {
			return "", fmt.Errorf("invalid %s qos limit %q: %w", check.name, check.limit, err)
		}
		total := check.used.DeepCopy()
		total.Add(check.ask)
		if total.Cmp(ceiling) > 0 {
			parts = append(parts, fmt.Sprintf("%s used %s + request %s > limit %s",
				check.name, check.used.String(), check.ask.String(), ceiling.String()))
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return fmt.Sprintf("%s: %s (user %s, workspace %s)",
		UserQuotaReasonPrefix, strings.Join(parts, "; "), userID, workspaceID), nil
}

// specCap returns the resource ceiling of a Qos, or nil when the object is absent.
func specCap(qos *v1.Qos) *v1.ResourceCap {
	if qos == nil {
		return nil
	}
	return qos.Spec.MaxResources
}

// specRuntime returns the timeout map of a Qos, or nil when the object is absent.
func specRuntime(qos *v1.Qos) map[string]int {
	if qos == nil {
		return nil
	}
	return qos.Spec.MaxRuntime
}

// capCPU returns the CPU ceiling, or empty when it is unset.
func capCPU(cap *v1.ResourceCap) string {
	if cap == nil {
		return ""
	}
	return strings.TrimSpace(cap.CPU)
}

// capMemory returns the memory ceiling, or empty when it is unset.
func capMemory(cap *v1.ResourceCap) string {
	if cap == nil {
		return ""
	}
	return strings.TrimSpace(cap.Memory)
}

// capGPU returns the GPU ceiling, or empty when it is unset.
func capGPU(cap *v1.ResourceCap) string {
	if cap == nil {
		return ""
	}
	return strings.TrimSpace(cap.GPU)
}

// firstSet returns the first quantity that is set. Empty and "0" fall through.
func firstSet(values ...string) string {
	for _, value := range values {
		if value != "" && value != "0" {
			return value
		}
	}
	return ""
}

// firstRuntime returns the first positive ceiling for a workspace scope.
func firstRuntime(scope string, runtimes ...map[string]int) int {
	for _, item := range runtimes {
		if seconds, ok := item[scope]; ok && seconds > 0 {
			return seconds
		}
	}
	return 0
}

// quantityOf returns one resource, or zero when it is absent.
func quantityOf(list corev1.ResourceList, name corev1.ResourceName) resource.Quantity {
	if list == nil {
		return resource.Quantity{}
	}
	return list[name]
}

// gpuQuantity sums NVIDIA and AMD GPU cards in a resource list.
func gpuQuantity(list corev1.ResourceList) resource.Quantity {
	total := resource.MustParse("0")
	for _, name := range []corev1.ResourceName{common.NvidiaGpu, common.AmdGpu} {
		if value, ok := list[name]; ok {
			total.Add(value)
		}
	}
	return total
}
