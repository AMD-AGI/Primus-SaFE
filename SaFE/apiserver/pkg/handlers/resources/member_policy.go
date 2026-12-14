/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

const (
	auditSetMemberPolicy   = "set-member-policy"
	auditSetWorkspaceTiers = "set-workspace-tiers"
)

// maxBatchMembers bounds the users of one batch.
const maxBatchMembers = 200

// ListMemberPolicies handles GET /workspaces/:name/member-policies: what the workspace config binds
// for each member at allOf.users and oneOf.users, for every member it binds something for and for
// the users named by the users query. System administrators, read-only ones included, and managers
// of the workspace.
func (h *Handler) ListMemberPolicies(c *gin.Context) {
	handle(c, h.listMemberPolicies)
}

// PutMemberPolicy handles PUT /workspaces/:name/members/:member/policy. A system administrator or a
// manager of the workspace may change any member, the manager included; only a system
// administrator changes a member's tier.
func (h *Handler) PutMemberPolicy(c *gin.Context) {
	handle(c, h.putMemberPolicy)
}

// BatchMemberPolicies handles POST /workspaces/:name/member-policies/batch: one tier for many
// members, each written on its own. System administrators only.
func (h *Handler) BatchMemberPolicies(c *gin.Context) {
	handle(c, h.batchMemberPolicies)
}

// memberPolicyState is what a member policy request reads.
type memberPolicyState struct {
	ws       *v1.Workspace
	config   *v1.PolicyConfig
	exists   bool
	configs  []v1.PolicyConfig
	policies map[string]*v1.Policy
	users    map[string]*v1.User
	// The workspace has no config and still holds legacy low utilization or idle time fields, which
	// a config made here would stop reading.
	legacy bool
}

func (h *Handler) loadMemberPolicyState(ctx context.Context, ws *v1.Workspace) (*memberPolicyState, error) {
	s := &memberPolicyState{ws: ws, policies: map[string]*v1.Policy{}, users: map[string]*v1.User{}}
	configs := &v1.PolicyConfigList{}
	if err := h.List(ctx, configs); err != nil {
		return nil, err
	}
	s.configs = configs.Items
	name := v1.PolicyConfigName(v1.PolicyTargetWorkspace, ws.Name)
	var cluster *v1.PolicyConfig
	for i := range configs.Items {
		switch configs.Items[i].Name {
		case name:
			s.config, s.exists = configs.Items[i].DeepCopy(), true
		case v1.PolicyConfigName(v1.PolicyTargetCluster, ws.Spec.Cluster):
			cluster = &configs.Items[i]
		}
	}
	if !s.exists {
		s.config = migrate.NewInheritingConfig(ws, cluster)
		legacy, _ := migrate.PhaseA(ws)
		s.legacy = len(legacy) > 0
	}
	policies := &v1.PolicyList{}
	if err := h.List(ctx, policies); err != nil {
		return nil, err
	}
	for i := range policies.Items {
		s.policies[policies.Items[i].Name] = &policies.Items[i]
	}
	users := &v1.UserList{}
	if err := h.List(ctx, users); err != nil {
		return nil, err
	}
	for i := range users.Items {
		s.users[users.Items[i].Name] = &users.Items[i]
	}
	return s, nil
}

// writable refuses a write that would make the workspace's config while the workspace still holds
// legacy low utilization or idle time fields.
func (s *memberPolicyState) writable() error {
	if !s.legacy {
		return nil
	}
	return commonerrors.NewConflict(fmt.Sprintf("workspace %s still sets lowUtilization or idleTime in its spec; "+
		"migrate them to Policies first (policy-migrate)", s.ws.Name))
}

// effective resolves the workspace with the state's config.
func (s *memberPolicyState) effective() *commonpolicy.Effective {
	return s.effectiveWith(s.config)
}

// effectiveWith resolves the workspace with cfg in place of the state's config.
func (s *memberPolicyState) effectiveWith(cfg *v1.PolicyConfig) *commonpolicy.Effective {
	configs := slices.DeleteFunc(slices.Clone(s.configs), func(c v1.PolicyConfig) bool { return c.Name == cfg.Name })
	configs = append(configs, *cfg)
	policies := make([]v1.Policy, 0, len(s.policies))
	for _, name := range slices.Sorted(maps.Keys(s.policies)) {
		policies = append(policies, *s.policies[name])
	}
	return commonpolicy.NewIndex([]v1.Workspace{*s.ws}, configs, policies).For(s.ws.Name)
}

// memberBindings is what the config binds for a member: at allOf.users the tier and other policies,
// at oneOf.users the personal policies and other policies.
type memberBindings struct {
	tier        []string
	allOfOthers []string
	personal    []string
	oneOfOthers []string
}

func (s *memberPolicyState) bindings(user string) memberBindings {
	var b memberBindings
	if allOf := s.config.Spec.AllOf; allOf != nil {
		for _, name := range allOf.Users[user] {
			if p := s.policies[name]; p != nil && p.IsTier() {
				b.tier = append(b.tier, name)
			} else {
				b.allOfOthers = append(b.allOfOthers, name)
			}
		}
	}
	if oneOf := s.config.Spec.OneOf; oneOf != nil {
		for _, name := range oneOf.Users[user] {
			if p := s.policies[name]; p != nil && p.IsPersonal() {
				b.personal = append(b.personal, name)
			} else {
				b.oneOfOthers = append(b.oneOfOthers, name)
			}
		}
	}
	return b
}

func (b memberBindings) allOfNames() []string {
	return slices.Concat(b.tier, b.allOfOthers)
}

func (b memberBindings) oneOfNames() []string {
	return slices.Concat(b.personal, b.oneOfOthers)
}

// tierName returns the first of the named policies that is a tier, "" for none.
func (s *memberPolicyState) tierName(names []string) string {
	for _, name := range names {
		if p := s.policies[name]; p != nil && p.IsTier() {
			return name
		}
	}
	return ""
}

// inheritedTier returns the tier a member gets without one bound: the tiers of the member's teams,
// else the default tier.
func (s *memberPolicyState) inheritedTier(teams []string) string {
	allOf := s.config.Spec.AllOf
	if allOf == nil {
		return ""
	}
	var names []string
	for _, team := range teams {
		if name := s.tierName(allOf.Teams[team]); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		return strings.Join(names, ", ")
	}
	return s.tierName(allOf.Default)
}

// tierPolicy returns the named tier when it is offered to the workspace.
func (s *memberPolicyState) tierPolicy(name string) (string, error) {
	if p := s.policies[name]; p != nil && commonpolicy.TierOfferedIn(p, s.ws) {
		return name, nil
	}
	return "", commonerrors.NewBadRequest(fmt.Sprintf("no tier %s is offered in cluster %s", name, s.ws.Spec.Cluster))
}

// personalOf reads the personal values from a member's personal policies.
func (s *memberPolicyState) personalOf(names []string) *view.MemberPersonal {
	out := &view.MemberPersonal{}
	for _, name := range names {
		r := &s.policies[name].Spec.Rules
		if r.MaxResources != nil {
			out.MaxResources = r.MaxResources.DeepCopy()
		}
		for scope, seconds := range r.MaxRuntime {
			if out.MaxRuntime == nil {
				out.MaxRuntime = map[string]int{}
			}
			out.MaxRuntime[scope] = seconds
		}
		if r.IdleTime != "" {
			out.IdleTime = r.IdleTime
		}
		if r.LowUtilization != nil && r.LowUtilization.Disabled {
			out.LowUtilizationExempt = true
		}
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// memberScopes are the workspace scopes a personal timeout may be keyed by.
var memberScopes = func() []v1.WorkspaceScope {
	var out []v1.WorkspaceScope
	for _, scope := range []v1.WorkspaceScope{v1.AuthoringScope, v1.CICDScope, v1.InferScope,
		v1.RayScope, v1.SandboxScope, v1.TrainScope} {
		if len(commonpolicy.KindsOfScope(scope)) > 0 {
			out = append(out, scope)
		}
	}
	return out
}()

// memberView returns what is bound for a member and the resource ceiling that results.
func (s *memberPolicyState) memberView(e *commonpolicy.Effective, user string) view.MemberPolicy {
	u := s.users[user]
	teams := commonpolicy.TeamsOf(u)
	b := s.bindings(user)
	item := view.MemberPolicy{
		User:          user,
		Teams:         append([]string{}, teams...),
		Tier:          s.tierName(b.tier),
		InheritedTier: s.inheritedTier(teams),
		Personal:      s.personalOf(b.personal),
		Others:        slices.Concat(b.allOfOthers, b.oneOfOthers),
	}
	if u != nil {
		item.UserName = v1.GetUserName(u)
	}
	item.PersonalByAdmin = item.Personal != nil &&
		!slices.ContainsFunc(b.personal, func(name string) bool { return teamCounted(s.policies[name]) })
	own := e.MaxResources(user, teams)
	item.MaxResources = view.EffectiveResources{CPU: own.CPU, Memory: own.Memory, GPU: own.GPU,
		CPUPolicy: boundName(own.CPUBy), MemoryPolicy: boundName(own.MemoryBy), GPUPolicy: boundName(own.GPUBy)}
	for _, t := range e.TeamTotals(user, teams, own) {
		item.TeamTotals = append(item.TeamTotals, view.EffectiveTeamTotal{Team: t.Team, CPU: t.CPU, Memory: t.Memory, GPU: t.GPU})
	}
	return item
}

// boundName returns the name of the policy a value comes from, "" for none.
func boundName(b *commonpolicy.Bound) string {
	if b == nil {
		return ""
	}
	return b.Name()
}

// authorizeMemberPolicyRead returns the workspace when the caller is a system administrator, a
// read-only one included, or manages it.
func (h *Handler) authorizeMemberPolicyRead(c *gin.Context) (*v1.Workspace, error) {
	ws, err := h.getAdminWorkspace(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if h.requireSystemAdminRead(c) != nil && !h.canManageWorkspace(c, ws) {
		return nil, commonerrors.NewForbidden(fmt.Sprintf("you do not manage workspace %s", ws.Name))
	}
	return ws, nil
}

func (h *Handler) listMemberPolicies(c *gin.Context) (interface{}, error) {
	ws, err := h.authorizeMemberPolicyRead(c)
	if err != nil {
		return nil, err
	}
	s, err := h.loadMemberPolicyState(c.Request.Context(), ws)
	if err != nil {
		return nil, err
	}
	var users []string
	for _, b := range []*v1.PolicyBindings{s.config.Spec.AllOf, s.config.Spec.OneOf} {
		if b == nil {
			continue
		}
		for u := range b.Users {
			if !slices.Contains(users, u) {
				users = append(users, u)
			}
		}
	}
	for _, u := range strings.Split(c.Query("users"), ",") {
		u = strings.TrimSpace(u)
		if u == "" || slices.Contains(users, u) || s.users[u] == nil ||
			!h.mayBeWorkspaceMember(c.Request.Context(), s.users[u], ws.Name) {
			continue
		}
		users = append(users, u)
	}
	slices.Sort(users)
	resp := s.workspaceView()
	e := s.effective()
	for _, u := range users {
		resp.Items = append(resp.Items, s.memberView(e, u))
	}
	return resp, nil
}

// workspaceView returns what the workspace config binds at allOf.default and allOf.teams, without
// members.
func (s *memberPolicyState) workspaceView() *view.ListMemberPolicyResponse {
	resp := &view.ListMemberPolicyResponse{Workspace: s.ws.Name, Cluster: s.ws.Spec.Cluster,
		Teams: []view.WorkspaceTeamPolicy{}, Items: []view.MemberPolicy{}}
	if s.exists {
		resp.Config, resp.ResourceVersion = s.config.Name, s.config.ResourceVersion
		resp.MigratedAt = v1.GetAnnotation(s.config, v1.PolicyMigratedAtAnnotation)
		resp.QuotaFromPolicies = commonconfig.IsWorkloadPolicyQuotaEnable() &&
			s.config.MigratedPhase() == v1.PolicyMigratedPhaseB
	}
	allOf := s.config.Spec.AllOf
	if allOf == nil {
		return resp
	}
	resp.DefaultTier = s.tierName(allOf.Default)
	for _, team := range slices.Sorted(maps.Keys(allOf.Teams)) {
		t := view.WorkspaceTeamPolicy{Team: team, Tier: s.tierName(allOf.Teams[team])}
		for _, name := range allOf.Teams[team] {
			p := s.policies[name]
			switch {
			case p != nil && p.IsTier():
			case p != nil && p.Spec.Rules.TeamMaxResources != nil && t.Total == nil:
				t.Total = p.Spec.Rules.TeamMaxResources.DeepCopy()
			default:
				t.Others = append(t.Others, name)
			}
		}
		resp.Teams = append(resp.Teams, t)
	}
	return resp
}

// PutWorkspaceTiers handles PUT /workspaces/:name/tiers: the shared tiers bound at allOf.default
// and allOf.teams. System administrators only.
func (h *Handler) PutWorkspaceTiers(c *gin.Context) {
	handle(c, h.putWorkspaceTiers)
}

// workspaceTiersAuditValue is what an audit records of the tiers of a workspace.
type workspaceTiersAuditValue struct {
	Default string            `json:"default,omitempty"`
	Teams   map[string]string `json:"teams,omitempty"`
}

func (h *Handler) putWorkspaceTiers(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	ws, err := h.getAdminWorkspace(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	req := &view.PutWorkspaceTiersRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	s, err := h.loadMemberPolicyState(ctx, ws)
	if err != nil {
		return nil, err
	}
	if err = s.writable(); err != nil {
		return nil, err
	}
	if req.ResourceVersion != "" && s.exists && s.config.ResourceVersion != req.ResourceVersion {
		return nil, commonerrors.NewConflict(fmt.Sprintf("PolicyConfig %s changed since it was read; reload and retry",
			s.config.Name))
	}
	cfg := s.config.DeepCopy()
	if cfg.Spec.AllOf == nil {
		cfg.Spec.AllOf = &v1.PolicyBindings{}
	}
	before := s.workspaceTiers(cfg.Spec.AllOf)
	retier := func(names []string, tier string) ([]string, error) {
		kept := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			p := s.policies[name]
			return p != nil && p.IsTier()
		})
		if tier = strings.TrimSpace(tier); tier == "" {
			return kept, nil
		}
		name, err := s.tierPolicy(tier)
		if err != nil {
			return nil, err
		}
		return append([]string{name}, kept...), nil
	}
	if req.Default != nil {
		if cfg.Spec.AllOf.Default, err = retier(cfg.Spec.AllOf.Default, *req.Default); err != nil {
			return nil, err
		}
	}
	for team, tier := range req.Teams {
		if team = strings.TrimSpace(team); team == "" {
			return nil, commonerrors.NewBadRequest("a team id is empty")
		}
		if cfg.Spec.AllOf.Teams == nil {
			cfg.Spec.AllOf.Teams = map[string][]string{}
		}
		names, err := retier(cfg.Spec.AllOf.Teams[team], tier)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			delete(cfg.Spec.AllOf.Teams, team)
		} else {
			cfg.Spec.AllOf.Teams[team] = names
		}
	}
	if len(cfg.Spec.AllOf.Teams) == 0 {
		cfg.Spec.AllOf.Teams = nil
	}
	if s.exists && equality.Semantic.DeepEqual(cfg.Spec, s.config.Spec) {
		return s.workspaceView(), nil
	}
	if err = h.storeConfig(ctx, s, cfg); err != nil {
		return nil, err
	}
	after := s.workspaceTiers(cfg.Spec.AllOf)
	var teams []string
	for team := range req.Teams {
		teams = append(teams, team)
	}
	slices.Sort(teams)
	entry := policyAuditEntry{action: auditSetWorkspaceTiers, kind: auditKindWorkspace, name: ws.Name,
		cluster: ws.Spec.Cluster, workspace: ws.Name, before: before, after: after}
	if len(teams) == 1 && req.Default == nil {
		entry.team = teams[0]
	}
	h.recordPolicyAudit(c, entry)
	return s.workspaceView(), nil
}

// workspaceTiers returns the tiers bound at allOf.default and allOf.teams.
func (s *memberPolicyState) workspaceTiers(allOf *v1.PolicyBindings) workspaceTiersAuditValue {
	out := workspaceTiersAuditValue{Default: s.tierName(allOf.Default)}
	for team, names := range allOf.Teams {
		if tier := s.tierName(names); tier != "" {
			if out.Teams == nil {
				out.Teams = map[string]string{}
			}
			out.Teams[team] = tier
		}
	}
	return out
}

// memberWriter is who changes a member's policies.
type memberWriter struct {
	id          string
	systemAdmin bool
}

// authorizeMemberPolicyWrite returns the workspace and the caller when the caller is a system
// administrator or manages the workspace.
func (h *Handler) authorizeMemberPolicyWrite(c *gin.Context) (*v1.Workspace, memberWriter, error) {
	w := memberWriter{id: c.GetString(common.UserId)}
	ws, err := h.getAdminWorkspace(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, w, err
	}
	w.systemAdmin = h.requireSystemAdmin(c) == nil
	if !w.systemAdmin && !h.canManageWorkspace(c, ws) {
		return nil, w, commonerrors.NewForbidden(fmt.Sprintf("you do not manage workspace %s", ws.Name))
	}
	return ws, w, nil
}

func (h *Handler) putMemberPolicy(c *gin.Context) (interface{}, error) {
	ws, writer, err := h.authorizeMemberPolicyWrite(c)
	if err != nil {
		return nil, err
	}
	req := &view.PutMemberPolicyRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	s, err := h.loadMemberPolicyState(c.Request.Context(), ws)
	if err != nil {
		return nil, err
	}
	member := strings.TrimSpace(c.Param(memberParam))
	item, err := h.setMemberPolicy(c, s, writer, member, &req.MemberPolicyChange, req.ResourceVersion)
	if err != nil {
		return nil, err
	}
	return item, nil
}

func (h *Handler) batchMemberPolicies(c *gin.Context) (interface{}, error) {
	ws, writer, err := h.authorizeMemberPolicyWrite(c)
	if err != nil {
		return nil, err
	}
	if !writer.systemAdmin {
		return nil, commonerrors.NewForbidden("only a system administrator changes members' tiers")
	}
	req := &view.BatchMemberPolicyRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if len(req.Users) == 0 || len(req.Users) > maxBatchMembers {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("users must name 1 to %d users", maxBatchMembers))
	}
	if req.Change.Personal != nil {
		return nil, commonerrors.NewBadRequest("personal values replace a member's own; set them one member at a time")
	}
	ctx := c.Request.Context()
	s, err := h.loadMemberPolicyState(ctx, ws)
	if err != nil {
		return nil, err
	}
	resp := &view.BatchMemberPolicyResponse{}
	for _, u := range req.Users {
		r := view.BatchMemberPolicyResult{User: u}
		if _, err := h.setMemberPolicy(c, s, writer, strings.TrimSpace(u), &req.Change, ""); err != nil {
			r.Error = err.Error()
			if s, err = h.loadMemberPolicyState(ctx, ws); err != nil {
				return nil, err
			}
		}
		resp.Results = append(resp.Results, r)
	}
	return resp, nil
}

// memberAuditValue is what an audit records of a member's policies.
type memberAuditValue struct {
	Tier     string               `json:"tier,omitempty"`
	Personal *view.MemberPersonal `json:"personal,omitempty"`
	// The personal values count against the team totals, see PolicyTeamCountedAnnotation.
	TeamCounted bool `json:"teamCounted,omitempty"`
}

// setMemberPolicy applies a change to what the workspace config binds for a member: the tier at
// allOf.users and the member's personal policy at oneOf.users, which the apiserver writes. Other
// policies bound for the member are kept. s is the state read for the workspace; it is kept current.
//
// The personal policy is checked before anything is written. When it changes, the config is touched
// first, so a change of it since it was read is a conflict before anything is written; then the
// personal policy is written and the bindings last. A failed write undoes the personal policy.
func (h *Handler) setMemberPolicy(c *gin.Context, s *memberPolicyState, writer memberWriter, member string,
	change *view.MemberPolicyChange, resourceVersion string) (*view.MemberPolicy, error) {
	ctx := c.Request.Context()
	ws := s.ws
	if member == "" {
		return nil, commonerrors.NewBadRequest("the member is empty")
	}
	if err := s.writable(); err != nil {
		return nil, err
	}
	target := s.users[member]
	if target == nil {
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("user %s is not found", member))
	}
	if !h.mayBeWorkspaceMember(ctx, target, ws.Name) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the user %s is not a member of workspace %s", member, ws.Name))
	}
	if resourceVersion != "" && s.exists && s.config.ResourceVersion != resourceVersion {
		return nil, commonerrors.NewConflict(fmt.Sprintf("PolicyConfig %s changed since it was read; reload and retry",
			s.config.Name))
	}
	current := s.bindings(member)
	counted := slices.ContainsFunc(current.personal, func(name string) bool { return teamCounted(s.policies[name]) })
	before := memberAuditValue{Tier: s.tierName(current.tier), Personal: s.personalOf(current.personal),
		TeamCounted: counted}

	var err error
	next := current
	if change.Tier != nil {
		next.tier = nil
		if tier := strings.TrimSpace(*change.Tier); tier != "" {
			name, err := s.tierPolicy(tier)
			if err != nil {
				return nil, err
			}
			next.tier = []string{name}
		}
		if !writer.systemAdmin && !slices.Equal(current.tier, next.tier) {
			return nil, commonerrors.NewForbidden("only a system administrator changes a member's tier")
		}
	}
	// Personal values only relax the member's quota. Those a workspace manager sets stay within the
	// hard limits and still count against the team totals; values kept from before, sent again or
	// not, keep how they count. A workspace manager does not change values a system administrator
	// set: they would start counting against the team totals.
	personal := before.Personal
	if change.Personal != nil {
		if personal, err = normalizePersonal(change.Personal); err != nil {
			return nil, err
		}
		if !equality.Semantic.DeepEqual(personal, before.Personal) {
			if !writer.systemAdmin && before.Personal != nil && !counted {
				return nil, commonerrors.NewForbidden(fmt.Sprintf("the personal values of %s were set by a system "+
					"administrator and are not counted against the team totals; only a system administrator changes them", member))
			}
			if err = s.checkRelaxes(member, next, personal, before.Personal); err != nil {
				return nil, err
			}
			if counted = !writer.systemAdmin; counted {
				if err = s.checkHardLimits(personal, commonpolicy.TeamsOf(target), next.allOfNames()); err != nil {
					return nil, err
				}
			}
		}
	}
	next.personal = nil
	var changed *v1.Policy
	if p := personalPolicy(ws, member, personal, counted); p != nil {
		if err = s.checkPersonal(p); err != nil {
			return nil, err
		}
		next.personal = []string{p.Name}
		if old := s.policies[p.Name]; old == nil || !old.IsPersonal() ||
			!equality.Semantic.DeepEqual(old.Spec, p.Spec) || teamCounted(old) != teamCounted(p) {
			changed = p
		}
	}
	var stale []string
	for _, name := range current.personal {
		if !slices.Contains(next.personal, name) {
			stale = append(stale, name)
		}
	}
	if changed == nil && len(stale) == 0 && slices.Equal(current.allOfNames(), next.allOfNames()) &&
		slices.Equal(current.oneOfNames(), next.oneOfNames()) {
		item := s.memberView(s.effective(), member)
		return &item, nil
	}

	var written []*v1.Policy
	if changed != nil {
		if err = h.claimConfig(ctx, s); err != nil {
			return nil, err
		}
		prev := s.policies[changed.Name]
		if prev == nil {
			prev = &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: changed.Name}}
		}
		if err = h.writePersonalPolicy(ctx, s, changed); err != nil {
			return nil, err
		}
		written = append(written, prev)
	}
	if err = h.writeMemberBindings(ctx, s, member, next); err != nil {
		h.undoPersonalPolicies(ctx, s, written)
		return nil, err
	}
	for _, name := range stale {
		if err := h.Delete(ctx, s.policies[name]); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete a personal policy no longer bound", "policy", name)
		}
		delete(s.policies, name)
	}

	after := memberAuditValue{Tier: s.tierName(next.tier), Personal: s.personalOf(next.personal),
		TeamCounted: counted && len(next.personal) > 0}
	if !equality.Semantic.DeepEqual(before, after) {
		h.recordPolicyAudit(c, policyAuditEntry{action: auditSetMemberPolicy, kind: auditKindMember,
			name: ws.Name + "/" + member, cluster: ws.Spec.Cluster, workspace: ws.Name,
			subjects: []string{member}, before: before, after: after})
	}
	item := s.memberView(s.effective(), member)
	return &item, nil
}

// checkPersonal checks a personal policy before it is written: its rules and labels, and that a
// policy of its name, if any, is the same member's personal policy in the same workspace.
func (s *memberPolicyState) checkPersonal(p *v1.Policy) error {
	errs := append(commonpolicy.ValidatePolicy(p, commonpolicy.ValidateOptions{PhaseB: true}), commonpolicy.LabelErrors(p)...)
	if len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, err := range errs {
			msgs = append(msgs, err.Error())
		}
		return commonerrors.NewBadRequest(fmt.Sprintf("personal policy %s: %s", p.Name, strings.Join(msgs, "; ")))
	}
	old := s.policies[p.Name]
	if old == nil {
		return nil
	}
	if !old.IsPersonal() || v1.GetLabel(old, v1.PolicyUserLabel) != v1.GetLabel(p, v1.PolicyUserLabel) ||
		v1.GetLabel(old, v1.PolicyWorkspaceLabel) != v1.GetLabel(p, v1.PolicyWorkspaceLabel) {
		return commonerrors.NewConflict(fmt.Sprintf("Policy %s exists and is not the member's personal policy", p.Name))
	}
	return nil
}

// normalizePersonal checks personal values and returns them in the form stored, nil for none.
func normalizePersonal(in *view.MemberPersonal) (*view.MemberPersonal, error) {
	if in.IsEmpty() {
		return nil, nil
	}
	out := &view.MemberPersonal{}
	if in.MaxResources != nil {
		memory := strings.TrimSpace(in.MaxResources.Memory)
		limits := view.NormalizeQosResources(in.MaxResources)
		if limits != nil && memory == v1.NoLimitStr {
			limits.Memory = v1.NoLimitStr
		}
		out.MaxResources = limits
	}
	for scope, seconds := range in.MaxRuntime {
		if !slices.Contains(memberScopes, v1.WorkspaceScope(scope)) {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("personal.maxRuntime: unknown scope %q", scope))
		}
		if seconds <= 0 && seconds != v1.NoLimit {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("personal.maxRuntime[%s]: must be positive or -1", scope))
		}
		if out.MaxRuntime == nil {
			out.MaxRuntime = map[string]int{}
		}
		out.MaxRuntime[scope] = seconds
	}
	if value := strings.TrimSpace(in.IdleTime); value != "" {
		if _, err := time.ParseDuration(value); err != nil && value != v1.NoLimitStr {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("personal.idleTime: invalid duration %q", value))
		}
		out.IdleTime = value
	}
	out.LowUtilizationExempt = in.LowUtilizationExempt
	if out.IsEmpty() {
		return nil, nil
	}
	return out, nil
}

// personalPolicy returns the personal policy holding a member's personal values, nil for none.
// counted marks it with PolicyTeamCountedAnnotation.
func personalPolicy(ws *v1.Workspace, member string, personal *view.MemberPersonal, counted bool) *v1.Policy {
	if personal == nil {
		return nil
	}
	rules := v1.PolicyRules{MaxResources: personal.MaxResources.DeepCopy(), IdleTime: personal.IdleTime}
	if len(personal.MaxRuntime) > 0 {
		rules.MaxRuntime = maps.Clone(personal.MaxRuntime)
	}
	if personal.LowUtilizationExempt {
		rules.LowUtilization = &v1.LowUtilizationPolicy{Disabled: true}
	}
	return migrate.NewPersonalPolicy(ws.Name, member, rules, counted)
}

// checkRelaxes refuses personal values that do not let more through than the member's quota, which
// the tiers and other policies give without the personal policy: a personal policy only relaxes,
// a lower quota is a lower tier. A runtime or idle time no policy limits is refused, since it has
// no effect; a resource value is not, as one a system administrator sets also keeps the member out
// of the team totals. A value the same as in the stored personal values, given as old, is not
// checked again, so the other values of a policy can change; the migration stores resource values
// equal to the member's tier.
func (s *memberPolicyState) checkRelaxes(member string, next memberBindings, personal, old *view.MemberPersonal) error {
	if personal == nil {
		return nil
	}
	if old == nil {
		old = &view.MemberPersonal{}
	}
	oldCap := v1.ResourceCap{}
	if old.MaxResources != nil {
		oldCap = *old.MaxResources
	}
	cfg := s.config.DeepCopy()
	setMemberEntry(cfg, member, next.allOfNames(), next.oneOfOthers)
	e := s.effectiveWith(cfg)
	teams := commonpolicy.TeamsOf(s.users[member])
	var errs []string
	refuse := func(field, value, quota string) {
		errs = append(errs, fmt.Sprintf("personal.%s: %s does not relax the quota %s; to tighten it, "+
			"clear the personal value and bind a lower tier", field, value, quota))
	}
	unlimited := func(field, value string) {
		errs = append(errs, fmt.Sprintf("personal.%s: %s has no effect, no policy limits it", field, value))
	}
	if c := personal.MaxResources; c != nil {
		quota := e.MaxResources(member, teams)
		for _, d := range []struct{ name, value, old, quota string }{
			{"gpu", c.GPU, oldCap.GPU, quota.GPU}, {"cpu", c.CPU, oldCap.CPU, quota.CPU},
			{"memory", c.Memory, oldCap.Memory, quota.Memory},
		} {
			if d.value != "" && d.value != d.old && d.quota != "" && !quantityAbove(d.value, d.quota) {
				refuse("maxResources."+d.name, d.value, d.quota)
			}
		}
	}
	for _, scope := range slices.Sorted(maps.Keys(personal.MaxRuntime)) {
		seconds := personal.MaxRuntime[scope]
		if was, ok := old.MaxRuntime[scope]; ok && was == seconds {
			continue
		}
		field := fmt.Sprintf("maxRuntime[%s]", scope)
		quota, _ := e.MaxRuntime(member, teams, commonpolicy.KindsOfScope(v1.WorkspaceScope(scope))[0])
		switch {
		case quota <= 0:
			unlimited(field, strconv.Itoa(seconds))
		case seconds != v1.NoLimit && seconds <= quota:
			refuse(field, strconv.Itoa(seconds), strconv.Itoa(quota))
		}
	}
	if value := personal.IdleTime; value != "" && value != old.IdleTime {
		quota, _ := e.IdleTime(member, teams, common.SandboxKind)
		switch {
		case quota == "" || quota == v1.NoLimitStr:
			unlimited("idleTime", value)
		case !durationAbove(value, quota):
			refuse("idleTime", value, quota)
		}
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(strings.Join(errs, "; "))
	}
	return nil
}

// teamCounted reports whether a personal policy's values count against the team totals.
func teamCounted(p *v1.Policy) bool {
	return v1.GetAnnotation(p, v1.PolicyTeamCountedAnnotation) == v1.TrueStr
}

// checkHardLimits refuses personal values above the hard limits of a member in the given teams: the
// policies that are not tiers among those bound at allOf.default, at allOf.teams of those teams and
// at the member's allOf.users entry, given as user. No limit, -1, is above any limit.
func (s *memberPolicyState) checkHardLimits(personal *view.MemberPersonal, teams, user []string) error {
	if personal == nil {
		return nil
	}
	names := slices.Clone(user)
	if allOf := s.config.Spec.AllOf; allOf != nil {
		names = append(names, allOf.Default...)
		for _, team := range teams {
			names = append(names, allOf.Teams[team]...)
		}
	}
	var hard []*v1.Policy
	for _, name := range names {
		if p := s.policies[name]; p != nil && !p.IsTier() && !slices.Contains(hard, p) {
			hard = append(hard, p)
		}
	}
	var errs []string
	above := func(field, value, limit, policy string) {
		errs = append(errs, fmt.Sprintf("personal.%s: %s is above the limit %s of Policy %s", field, value, limit, policy))
	}
	for _, p := range hard {
		r := &p.Spec.Rules
		if c := personal.MaxResources; c != nil && r.MaxResources != nil {
			for _, d := range []struct{ name, value, limit string }{
				{"gpu", c.GPU, r.MaxResources.GPU}, {"cpu", c.CPU, r.MaxResources.CPU}, {"memory", c.Memory, r.MaxResources.Memory},
			} {
				if quantityAbove(d.value, d.limit) {
					above("maxResources."+d.name, d.value, d.limit, p.Name)
				}
			}
		}
		for _, scope := range memberScopes {
			kinds := commonpolicy.KindsOfScope(scope)
			seconds, ok := personal.MaxRuntime[string(scope)]
			limit, limited := r.MaxRuntime[string(scope)]
			if ok && limited && limit != v1.NoLimit && appliesToAny(p, kinds) && (seconds == v1.NoLimit || seconds > limit) {
				above(fmt.Sprintf("maxRuntime[%s]", scope), strconv.Itoa(seconds), strconv.Itoa(limit), p.Name)
			}
		}
		if value := personal.IdleTime; value != "" && r.IdleTime != "" && r.IdleTime != v1.NoLimitStr &&
			appliesToAny(p, commonpolicy.RuleOf(commonpolicy.RuleIdleTime).Kinds) && durationAbove(value, r.IdleTime) {
			above("idleTime", value, r.IdleTime, p.Name)
		}
		if personal.LowUtilizationExempt && r.LowUtilization != nil && !r.LowUtilization.Disabled {
			errs = append(errs, fmt.Sprintf("personal.lowUtilizationExempt: Policy %s reclaims idle workloads of the workspace; "+
				"only a system administrator exempts a member from it", p.Name))
		}
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(strings.Join(errs, "; "))
	}
	return nil
}

// quantityAbove reports whether a ceiling lets more through than a limit; "" and -1 are no limit.
func quantityAbove(value, limit string) bool {
	if value == "" || limit == "" || limit == v1.NoLimitStr {
		return false
	}
	if value == v1.NoLimitStr {
		return true
	}
	v, errV := resource.ParseQuantity(value)
	l, errL := resource.ParseQuantity(limit)
	return errV == nil && errL == nil && v.Cmp(l) > 0
}

// durationAbove reports whether an idle time is longer than a limit; -1 is no limit.
func durationAbove(value, limit string) bool {
	if value == v1.NoLimitStr {
		return true
	}
	v, errV := time.ParseDuration(value)
	l, errL := time.ParseDuration(limit)
	return errV == nil && errL == nil && v > l
}

// appliesToAny reports whether a policy applies to one of the kinds.
func appliesToAny(p *v1.Policy, kinds []string) bool {
	return slices.ContainsFunc(kinds, func(kind string) bool { return commonpolicy.AppliesToKind(p, kind) })
}

// writePersonalPolicy creates or updates a personal policy checked by checkPersonal and keeps the
// state's copy current.
func (h *Handler) writePersonalPolicy(ctx context.Context, s *memberPolicyState, p *v1.Policy) error {
	old := s.policies[p.Name]
	if old == nil {
		if err := h.Create(ctx, p); err != nil {
			return err
		}
		s.policies[p.Name] = p
		return nil
	}
	updated := old.DeepCopy()
	updated.Spec = p.Spec
	for k, v := range p.Labels {
		v1.SetLabel(updated, k, v)
	}
	if teamCounted(p) {
		v1.SetAnnotation(updated, v1.PolicyTeamCountedAnnotation, v1.TrueStr)
	} else {
		v1.RemoveAnnotation(updated, v1.PolicyTeamCountedAnnotation)
	}
	if err := h.Update(ctx, updated); err != nil {
		return err
	}
	s.policies[p.Name] = updated
	return nil
}

// undoPersonalPolicies restores personal policies as they were before they were written, newest
// first: a policy that did not exist, given by its name alone, is deleted. Failures are logged.
func (h *Handler) undoPersonalPolicies(ctx context.Context, s *memberPolicyState, prev []*v1.Policy) {
	for i := len(prev) - 1; i >= 0; i-- {
		old, cur := prev[i], s.policies[prev[i].Name]
		if cur == nil {
			continue
		}
		var err error
		if old.ResourceVersion == "" {
			version := cur.ResourceVersion
			if err = h.Delete(ctx, cur, client.Preconditions{ResourceVersion: &version}); err == nil || apierrors.IsNotFound(err) {
				delete(s.policies, old.Name)
				err = nil
			}
		} else {
			restored := cur.DeepCopy()
			restored.Spec, restored.Labels, restored.Annotations = old.Spec, old.Labels, old.Annotations
			if err = h.Update(ctx, restored); err == nil {
				s.policies[old.Name] = restored
			}
		}
		if err != nil {
			klog.ErrorS(err, "failed to undo a personal policy write", "policy", old.Name)
		}
	}
}

// claimConfig touches the workspace config, creating it when it has none, so that a change of it
// since it was read is a conflict and its resourceVersion moves.
func (h *Handler) claimConfig(ctx context.Context, s *memberPolicyState) error {
	cfg := s.config.DeepCopy()
	v1.SetAnnotation(cfg, v1.PolicyMembersChangedAtAnnotation, time.Now().UTC().Format(time.RFC3339Nano))
	return h.storeConfig(ctx, s, cfg)
}

// storeConfig creates or updates the workspace config and keeps the state's copy current. A config
// changed meanwhile is a conflict.
func (h *Handler) storeConfig(ctx context.Context, s *memberPolicyState, cfg *v1.PolicyConfig) error {
	var err error
	if s.exists {
		err = h.Update(ctx, cfg)
	} else {
		err = h.Create(ctx, cfg)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return commonerrors.NewConflict(fmt.Sprintf("PolicyConfig %s changed meanwhile; reload and retry", cfg.Name))
	}
	if err != nil {
		return err
	}
	s.config, s.exists = cfg, true
	return nil
}

// writeMemberBindings stores what is bound for a member at allOf.users and oneOf.users in one
// update, creating the workspace config when it has none. A config changed meanwhile is a conflict.
func (h *Handler) writeMemberBindings(ctx context.Context, s *memberPolicyState, member string, b memberBindings) error {
	cfg := s.config.DeepCopy()
	setMemberEntry(cfg, member, b.allOfNames(), b.oneOfNames())
	if s.exists && equality.Semantic.DeepEqual(cfg.Spec, s.config.Spec) {
		return nil
	}
	return h.storeConfig(ctx, s, cfg)
}

// setMemberEntry sets the names bound for a member at allOf.users and oneOf.users, dropping empty
// bindings.
func setMemberEntry(cfg *v1.PolicyConfig, member string, allOf, oneOf []string) {
	cfg.Spec.AllOf = withUserEntry(cfg.Spec.AllOf, member, allOf)
	cfg.Spec.OneOf = withUserEntry(cfg.Spec.OneOf, member, oneOf)
}

// withUserEntry returns b with the names bound for a user set, nil when nothing is bound.
func withUserEntry(b *v1.PolicyBindings, user string, names []string) *v1.PolicyBindings {
	if b == nil {
		b = &v1.PolicyBindings{}
	}
	if b.Users == nil {
		b.Users = map[string][]string{}
	}
	if len(names) == 0 {
		delete(b.Users, user)
	} else {
		b.Users[user] = names
	}
	if len(b.Users) == 0 {
		b.Users = nil
	}
	if len(b.Default) == 0 && len(b.Teams) == 0 && len(b.Users) == 0 {
		return nil
	}
	return b
}
