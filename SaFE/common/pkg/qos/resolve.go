/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package qos

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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

// Limits is the ceiling of one user, or of one team total, in one workspace for one workspace scope.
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

// TeamLimit is the total ceiling of one team in one workspace, summed over all members.
// An empty field is not limited. Members holds the ids of the users recorded as members of the team.
type TeamLimit struct {
	Team    string
	CPU     string
	Memory  string
	GPU     string
	Members []string
}

// Quota is what the request of one user in one workspace is checked against.
type Quota struct {
	// Ceilings of the user, each checked against the user's usage.
	Users []Limits
	// Team totals, each checked against the usage of all the team's members.
	Teams []TeamLimit
	// Ceilings of the user any one of which, when the request fits it, lets the request pass
	// without checking Users and Teams.
	OneOf []Limits
}

// Empty reports whether nothing limits the request.
func (q Quota) Empty() bool {
	return len(q.Users) == 0 && len(q.Teams) == 0 && len(q.OneOf) == 0
}

// LegacyQuota is the quota of a user from the user's own Qos in the workspace and the workspace
// Qos, see Resolve and ResolveTeams. Team members are not filled.
func LegacyQuota(user *v1.User, workspaceQos *v1.Qos, workspaceID string) Quota {
	var q Quota
	if limits := Resolve(user, workspaceQos, workspaceID, ""); limits.HasResource() {
		q.Users = []Limits{{CPU: limits.CPU, Memory: limits.Memory, GPU: limits.GPU}}
	}
	q.Teams = ResolveTeams(user, workspaceQos, workspaceID)
	return q
}

// HasLegacyQuota reports whether the workspace Qos, or the user's own Qos in the workspace, sets
// a resource ceiling or a team total.
func HasLegacyQuota(user *v1.User, workspaceQos *v1.Qos, workspaceID string) bool {
	if workspaceQos != nil {
		if (Limits{CPU: capCPU(specCap(workspaceQos)), Memory: capMemory(specCap(workspaceQos)),
			GPU: capGPU(specCap(workspaceQos))}).HasResource() || len(workspaceQos.Spec.Teams) > 0 {
			return true
		}
	}
	own := userScope(user, workspaceID).MaxResources
	return (Limits{CPU: capCPU(own), Memory: capMemory(own), GPU: capGPU(own)}).HasResource()
}

// HasResource reports whether a CPU, memory or GPU ceiling is set.
func (l Limits) HasResource() bool {
	return firstSet(l.CPU) != "" || firstSet(l.Memory) != "" || firstSet(l.GPU) != ""
}

// Ceiling loads the user and the workspace Qos, then resolves the per-user ceiling.
// A missing user or Qos is an empty contribution, not an error.
func Ceiling(ctx context.Context, c client.Reader, userID, workspaceID, scope string) (Limits, error) {
	user, workspaceQos, err := LoadUserAndQos(ctx, c, userID, workspaceID)
	if err != nil {
		return Limits{}, err
	}
	return Resolve(user, workspaceQos, workspaceID, scope), nil
}

// LoadUserAndQos loads the user and the workspace Qos. A missing one is returned as nil.
func LoadUserAndQos(ctx context.Context, c client.Reader, userID, workspaceID string) (*v1.User, *v1.Qos, error) {
	var user *v1.User
	if userID != "" {
		user = &v1.User{}
		if err := c.Get(ctx, client.ObjectKey{Name: userID}, user); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, nil, err
			}
			user = nil
		}
	}
	workspaceQos, err := Load(ctx, c, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	return user, workspaceQos, nil
}

// Resolve picks each field independently. A set value stops the search.
// Order: this user in the workspace, then the workspace per-user ceiling.
// scope is a workspace scope such as Train or Infer.
func Resolve(user *v1.User, workspaceQos *v1.Qos, workspaceID, scope string) Limits {
	userWorkspace := userScope(user, workspaceID)
	return Limits{
		CPU:            firstSet(capCPU(userWorkspace.MaxResources), capCPU(specCap(workspaceQos))),
		Memory:         firstSet(capMemory(userWorkspace.MaxResources), capMemory(specCap(workspaceQos))),
		GPU:            firstSet(capGPU(userWorkspace.MaxResources), capGPU(specCap(workspaceQos))),
		RuntimeSeconds: firstRuntime(scope, userWorkspace.MaxRuntime, specRuntime(workspaceQos)),
	}
}

// ResolveTeams returns the team totals of the workspace that apply to the user.
// A dimension for which the user has an own ceiling in the workspace is left to that ceiling,
// so the team total does not apply to it. A team without any applicable dimension is dropped.
// Members are not filled.
func ResolveTeams(user *v1.User, workspaceQos *v1.Qos, workspaceID string) []TeamLimit {
	if workspaceQos == nil || len(workspaceQos.Spec.Teams) == 0 {
		return nil
	}
	own := userScope(user, workspaceID).MaxResources
	ownCPU, ownMemory, ownGPU := firstSet(capCPU(own)) != "", firstSet(capMemory(own)) != "", firstSet(capGPU(own)) != ""
	var result []TeamLimit
	for _, team := range RecordedTeams(user) {
		scope, ok := workspaceQos.Spec.Teams[team]
		if !ok {
			continue
		}
		item := TeamLimit{Team: team}
		if !ownCPU {
			item.CPU = firstSet(capCPU(scope.MaxResources))
		}
		if !ownMemory {
			item.Memory = firstSet(capMemory(scope.MaxResources))
		}
		if !ownGPU {
			item.GPU = firstSet(capGPU(scope.MaxResources))
		}
		if item.CPU != "" || item.Memory != "" || item.GPU != "" {
			result = append(result, item)
		}
	}
	return result
}

// userScope returns the user's own ceiling in the workspace, or an empty scope.
func userScope(user *v1.User, workspaceID string) v1.UserQosScope {
	if user == nil || user.Spec.Qos == nil {
		return v1.UserQosScope{}
	}
	return user.Spec.Qos.Workspaces[workspaceID]
}

// FillMembers lists the users recorded as members of each team. The requesting user is always a member.
func FillMembers(ctx context.Context, c client.Reader, userID string, teams []TeamLimit) error {
	if len(teams) == 0 {
		return nil
	}
	users := &v1.UserList{}
	if err := c.List(ctx, users); err != nil {
		return err
	}
	for i := range teams {
		members := map[string]bool{}
		if userID != "" {
			members[userID] = true
		}
		for j := range users.Items {
			if slices.Contains(RecordedTeams(&users.Items[j]), teams[i].Team) {
				members[users.Items[j].Name] = true
			}
		}
		teams[i].Members = make([]string, 0, len(members))
		for name := range members {
			teams[i].Members = append(teams[i].Members, name)
		}
		sort.Strings(teams[i].Members)
	}
	return nil
}

// identityTeamsInUse reports whether the teams recorded on users come from the identity service.
func identityTeamsInUse() bool {
	return commonconfig.GetAuthMode() == commonconfig.AuthModeExternal && commonconfig.IsSCIMEnabled()
}

// RecordedTeams returns the team ids the identity service pushed to the user, or nil when
// they are not in use, not recorded or cannot be read.
func RecordedTeams(user *v1.User) []string {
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

// UsageFunc returns the resources held by the users in the workspace.
type UsageFunc func(users []string) (corev1.ResourceList, error)

// CheckQuota reports the first ceiling that used plus request passes, or empty when the request fits.
// When the request fits one ceiling of q.OneOf it fits. Otherwise each ceiling of q.Users is
// checked against the user's usage and each team total against the usage of all its members.
// These ceilings have no order: any one of them can hold the request.
// cpu, memory and gpu select which dimensions are checked.
func CheckQuota(userID, workspaceID string, request corev1.ResourceList, q Quota,
	usage UsageFunc, cpu, memory, gpu bool) (string, error) {
	var own corev1.ResourceList
	ownUsage := func() (corev1.ResourceList, error) {
		if own != nil {
			return own, nil
		}
		used, err := usage([]string{userID})
		if err != nil {
			return nil, err
		}
		if own = used; own == nil {
			own = corev1.ResourceList{}
		}
		return own, nil
	}
	for _, limits := range q.OneOf {
		used, err := ownUsage()
		if err != nil {
			return "", err
		}
		reason, err := Exceeded(userID, workspaceID, used, request, limits, cpu, memory, gpu)
		if err != nil {
			return "", err
		}
		if reason == "" {
			return "", nil
		}
	}
	for _, limits := range q.Users {
		if !limits.HasResource() {
			continue
		}
		used, err := ownUsage()
		if err != nil {
			return "", err
		}
		reason, err := Exceeded(userID, workspaceID, used, request, limits, cpu, memory, gpu)
		if err != nil || reason != "" {
			return reason, err
		}
	}
	for _, team := range q.Teams {
		teamLimits := Limits{CPU: team.CPU, Memory: team.Memory, GPU: team.GPU}
		if !(cpu && team.CPU != "") && !(memory && team.Memory != "") && !(gpu && team.GPU != "") {
			continue
		}
		used, err := usage(team.Members)
		if err != nil {
			return "", err
		}
		reason, err := exceeded(fmt.Sprintf("team %s", team.Team), workspaceID, used, request, teamLimits, cpu, memory, gpu)
		if err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// NoUsage is a UsageFunc for a request checked on its own.
func NoUsage([]string) (corev1.ResourceList, error) {
	return corev1.ResourceList{}, nil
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
	return exceeded("user "+userID, workspaceID, used, request, limits, cpu, memory, gpu)
}

// exceeded is Exceeded for a named subject, such as a user or a team.
func exceeded(subject, workspaceID string, used, request corev1.ResourceList, limits Limits, cpu, memory, gpu bool) (string, error) {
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
		if limit := strings.TrimSpace(check.limit); !check.on || limit == "" || limit == v1.NoLimitStr {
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
	return fmt.Sprintf("%s: %s (%s, workspace %s)",
		UserQuotaReasonPrefix, strings.Join(parts, "; "), subject, workspaceID), nil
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
