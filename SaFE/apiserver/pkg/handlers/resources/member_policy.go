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
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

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
// for each member at oneOf.users, for every member it binds something for and for the users named
// by the users query. System administrators, read-only ones included, and managers of the workspace.
func (h *Handler) ListMemberPolicies(c *gin.Context) {
	handle(c, h.listMemberPolicies)
}

// PutMemberPolicy handles PUT /workspaces/:name/members/:member/policy. A system administrator may
// change any member; a manager of the workspace any other member, with the privileges that admit it.
func (h *Handler) PutMemberPolicy(c *gin.Context) {
	handle(c, h.putMemberPolicy)
}

// BatchMemberPolicies handles POST /workspaces/:name/member-policies/batch: one change for many
// members, each written on its own.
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

// effective resolves the workspace with the state's config.
func (s *memberPolicyState) effective() *commonpolicy.Effective {
	configs := slices.DeleteFunc(slices.Clone(s.configs), func(c v1.PolicyConfig) bool { return c.Name == s.config.Name })
	configs = append(configs, *s.config)
	policies := make([]v1.Policy, 0, len(s.policies))
	for _, name := range slices.Sorted(maps.Keys(s.policies)) {
		policies = append(policies, *s.policies[name])
	}
	return commonpolicy.NewIndex([]v1.Workspace{*s.ws}, configs, policies).For(s.ws.Name)
}

// memberBindings is what oneOf.users binds for a member, by kind of policy.
type memberBindings struct {
	tier       []string
	personal   []string
	privileges []string
	others     []string
}

func (s *memberPolicyState) bindings(user string) memberBindings {
	var b memberBindings
	if s.config.Spec.OneOf == nil {
		return b
	}
	for _, name := range s.config.Spec.OneOf.Users[user] {
		p := s.policies[name]
		switch {
		case p == nil:
			b.others = append(b.others, name)
		case p.IsPersonal():
			b.personal = append(b.personal, name)
		case p.IsTier():
			b.tier = append(b.tier, name)
		case p.IsPrivilege():
			b.privileges = append(b.privileges, name)
		default:
			b.others = append(b.others, name)
		}
	}
	return b
}

func (b memberBindings) names() []string {
	return slices.Concat(b.tier, b.personal, b.privileges, b.others)
}

// tierName returns the tier name of the first of the named policies that is a tier, "" for none.
func (s *memberPolicyState) tierName(names []string) string {
	for _, name := range names {
		if p := s.policies[name]; p != nil && p.IsTier() {
			return p.Spec.Tier.Name
		}
	}
	return ""
}

// inheritedTier returns the tier a member gets without one chosen: the tiers of the member's teams,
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

// sharedTierPolicies returns the policies of a shared tier offered in the workspace's cluster, sorted.
func (s *memberPolicyState) sharedTierPolicies(tier string) []string {
	var names []string
	for name, p := range s.policies {
		if p.IsSharedTier() && p.Spec.Tier.Name == tier &&
			(commonpolicy.TierCluster(p) == "" || commonpolicy.TierCluster(p) == s.ws.Spec.Cluster) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// personalOf reads the personal values from a member's personal policies.
func (s *memberPolicyState) personalOf(names []string) *view.MemberPersonal {
	out := &view.MemberPersonal{}
	for _, name := range names {
		p := s.policies[name]
		r := &p.Spec.Rules
		if r.MaxResources != nil {
			out.MaxResources = r.MaxResources.DeepCopy()
		}
		for _, scope := range personalScopes(p) {
			if r.MaxRuntime != nil {
				if out.MaxRuntime == nil {
					out.MaxRuntime = map[string]int{}
				}
				out.MaxRuntime[string(scope)] = *r.MaxRuntime
			}
			if r.IdleTime != "" {
				if out.IdleTime == nil {
					out.IdleTime = map[string]string{}
				}
				out.IdleTime[string(scope)] = r.IdleTime
			}
		}
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// personalScopes returns the workspace scopes a personal policy covers: every scope when it names no
// kind, else the scopes of its kinds.
func personalScopes(p *v1.Policy) []v1.WorkspaceScope {
	var out []v1.WorkspaceScope
	for _, scope := range memberScopes {
		if len(p.Spec.WorkloadKinds) == 0 || slices.ContainsFunc(p.Spec.WorkloadKinds,
			func(kind string) bool { return commonpolicy.ScopeOfKind(kind) == scope }) {
			out = append(out, scope)
		}
	}
	return out
}

// memberScopes are the workspace scopes a personal timeout or idle time may be keyed by.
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
		Privileges:    append([]string{}, b.privileges...),
		Others:        b.others,
	}
	if u != nil {
		item.UserName = v1.GetUserName(u)
	}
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
	if s.config.Spec.OneOf != nil {
		users = slices.Collect(maps.Keys(s.config.Spec.OneOf.Users))
	}
	for _, u := range strings.Split(c.Query("users"), ",") {
		if u = strings.TrimSpace(u); u != "" && !slices.Contains(users, u) {
			users = append(users, u)
		}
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
		Teams: []view.WorkspaceTeamPolicy{}, QuotaFromPolicies: commonconfig.IsWorkloadPolicyQuotaEnable(),
		Items: []view.MemberPolicy{}}
	if s.exists {
		resp.Config, resp.ResourceVersion = s.config.Name, s.config.ResourceVersion
		resp.MigratedAt = v1.GetAnnotation(s.config, v1.PolicyMigratedAtAnnotation)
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
		policies := s.sharedTierPolicies(tier)
		if len(policies) == 0 {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("no tier %s is offered in cluster %s", tier, ws.Spec.Cluster))
		}
		return append(policies, kept...), nil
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
	if s.exists {
		err = h.Update(ctx, cfg)
	} else {
		err = h.Create(ctx, cfg)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return nil, commonerrors.NewConflict(fmt.Sprintf("PolicyConfig %s changed meanwhile; reload and retry", cfg.Name))
	}
	if err != nil {
		return nil, err
	}
	s.config, s.exists = cfg, true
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
	member := strings.TrimSpace(c.Param(memberParam))
	item, err := h.setMemberPolicy(c, ws, writer, member, &req.MemberPolicyChange, req.ResourceVersion)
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
	req := &view.BatchMemberPolicyRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if len(req.Users) == 0 || len(req.Users) > maxBatchMembers {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("users must name 1 to %d users", maxBatchMembers))
	}
	resp := &view.BatchMemberPolicyResponse{}
	for _, u := range req.Users {
		r := view.BatchMemberPolicyResult{User: u}
		if _, err := h.setMemberPolicy(c, ws, writer, strings.TrimSpace(u), &req.Change, ""); err != nil {
			r.Error = err.Error()
		}
		resp.Results = append(resp.Results, r)
	}
	return resp, nil
}

// memberAuditValue is what an audit records of a member's policies.
type memberAuditValue struct {
	Tier       string               `json:"tier,omitempty"`
	Personal   *view.MemberPersonal `json:"personal,omitempty"`
	Privileges []string             `json:"privileges,omitempty"`
}

// setMemberPolicy applies a change to what the workspace config binds for a member at oneOf.users:
// the policies of the chosen shared tier, the member's personal policies, which the apiserver
// writes, and privileges. Other policies bound for the member are kept.
func (h *Handler) setMemberPolicy(c *gin.Context, ws *v1.Workspace, writer memberWriter, member string,
	change *view.MemberPolicyChange, resourceVersion string) (*view.MemberPolicy, error) {
	ctx := c.Request.Context()
	if member == "" {
		return nil, commonerrors.NewBadRequest("the member is empty")
	}
	if !writer.systemAdmin && member == writer.id {
		return nil, commonerrors.NewForbidden("a workspace manager may not change their own policies")
	}
	s, err := h.loadMemberPolicyState(ctx, ws)
	if err != nil {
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
	before := memberAuditValue{Tier: s.tierName(current.tier), Personal: s.personalOf(current.personal),
		Privileges: current.privileges}

	next := current
	if change.Tier != nil {
		next.tier = nil
		if tier := strings.TrimSpace(*change.Tier); tier != "" {
			if next.tier = s.sharedTierPolicies(tier); len(next.tier) == 0 {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("no tier %s is offered in cluster %s", tier, ws.Spec.Cluster))
			}
		}
	}
	if change.Privileges != nil {
		if next.privileges, err = s.privilegeChange(writer, current.privileges, *change.Privileges); err != nil {
			return nil, err
		}
	}
	personal := before.Personal
	if change.Personal != nil {
		if personal, err = normalizePersonal(change.Personal); err != nil {
			return nil, err
		}
	}
	base := s.tierName(next.tier)
	if base == "" && s.config.Spec.AllOf != nil {
		base = s.tierName(s.config.Spec.AllOf.Default)
	}
	if base == "" {
		base = migrate.DefaultTierName(ws.Name)
	}
	desired := personalPolicies(ws, member, base, personal)
	next.personal = nil
	for _, p := range desired {
		next.personal = append(next.personal, p.Name)
	}

	// A personal policy bound now that moves to another tier would, for a moment, sit next to a tier
	// of another name, which the webhook refuses: unbind the personal policies first.
	retier := false
	for _, p := range desired {
		if old := s.policies[p.Name]; old != nil && old.IsPersonal() && old.Spec.Tier.Name != base &&
			slices.Contains(current.personal, p.Name) {
			retier = true
		}
	}
	if retier {
		interim := next
		interim.personal = nil
		if err = h.writeMemberBindings(ctx, s, member, interim.names()); err != nil {
			return nil, err
		}
	}
	for _, p := range desired {
		if err = h.writePersonalPolicy(ctx, s, p); err != nil {
			return nil, err
		}
	}
	if err = h.writeMemberBindings(ctx, s, member, next.names()); err != nil {
		return nil, err
	}
	for _, name := range current.personal {
		if slices.Contains(next.personal, name) {
			continue
		}
		if err := h.Delete(ctx, s.policies[name]); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete a personal policy no longer bound", "policy", name)
		}
		delete(s.policies, name)
	}

	after := memberAuditValue{Tier: s.tierName(next.tier), Personal: s.personalOf(next.personal), Privileges: next.privileges}
	if !equality.Semantic.DeepEqual(before, after) {
		h.recordPolicyAudit(c, policyAuditEntry{action: auditSetMemberPolicy, kind: auditKindMember,
			name: ws.Name + "/" + member, cluster: ws.Spec.Cluster, workspace: ws.Name,
			subjects: []string{member}, before: before, after: after})
	}
	item := s.memberView(s.effective(), member)
	return &item, nil
}

// privilegeChange checks a requested list of privileges. A workspace manager may only grant and
// revoke the privileges that admit it; the others the member holds are kept.
func (s *memberPolicyState) privilegeChange(writer memberWriter, current, requested []string) ([]string, error) {
	var out []string
	for _, name := range requested {
		name = strings.TrimSpace(name)
		p := s.policies[name]
		if p == nil || !p.IsPrivilege() {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("%s is not a privilege", name))
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if writer.systemAdmin {
		return out, nil
	}
	grantable := func(name string) bool {
		p := s.policies[name]
		return p != nil && v1.GetLabel(p, v1.PolicyPrivilegeGrantableLabel) == v1.PolicyGrantableWorkspaceAdmin
	}
	for _, name := range out {
		if !slices.Contains(current, name) && !grantable(name) {
			return nil, commonerrors.NewForbidden(fmt.Sprintf("privilege %s is granted by system administrators only", name))
		}
	}
	for _, name := range current {
		if !slices.Contains(out, name) && !grantable(name) {
			out = append(out, name)
		}
	}
	return out, nil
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
	idle := commonpolicy.RuleOf(commonpolicy.RuleIdleTime)
	for scope, value := range in.IdleTime {
		if !slices.Contains(memberScopes, v1.WorkspaceScope(scope)) || len(idleKinds(idle, v1.WorkspaceScope(scope))) == 0 {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("personal.idleTime: scope %q has no idle time", scope))
		}
		value = strings.TrimSpace(value)
		if _, err := time.ParseDuration(value); err != nil && value != v1.NoLimitStr {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("personal.idleTime[%s]: invalid duration %q", scope, value))
		}
		if out.IdleTime == nil {
			out.IdleTime = map[string]string{}
		}
		out.IdleTime[scope] = value
	}
	if out.IsEmpty() {
		return nil, nil
	}
	return out, nil
}

// idleKinds returns the kinds of a scope the idle time applies to.
func idleKinds(idle *commonpolicy.Rule, scope v1.WorkspaceScope) []string {
	var out []string
	for _, kind := range commonpolicy.KindsOfScope(scope) {
		if idle.AppliesTo(kind) {
			out = append(out, kind)
		}
	}
	return out
}

// personalPolicies returns the personal policies holding a member's personal values, as tier base:
// one for the resource ceiling and one per scope for each timeout and idle time.
func personalPolicies(ws *v1.Workspace, member, base string, personal *view.MemberPersonal) []*v1.Policy {
	if personal == nil {
		return nil
	}
	tier := v1.PolicyTier{Name: base, Personal: true}
	newPolicy := func(name string, kinds []string, rules v1.PolicyRules) *v1.Policy {
		p := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1.PolicySpec{WorkloadKinds: kinds, Rules: rules, Tier: tier.DeepCopy()}}
		v1.SetLabel(p, v1.PolicyTypeLabel, v1.PolicyTypePersonal)
		v1.SetLabel(p, v1.PolicyWorkspaceLabel, ws.Name)
		v1.SetLabel(p, v1.PolicyUserLabel, member)
		v1.SetLabel(p, v1.PolicyTierNameLabel, base)
		return p
	}
	var out []*v1.Policy
	if personal.MaxResources != nil {
		out = append(out, newPolicy(migrate.PersonalPolicyName(ws.Name, member, ""), nil,
			v1.PolicyRules{MaxResources: personal.MaxResources.DeepCopy()}))
	}
	for _, scope := range memberScopes {
		if seconds, ok := personal.MaxRuntime[string(scope)]; ok {
			out = append(out, newPolicy(migrate.PersonalPolicyName(ws.Name, member, scope),
				commonpolicy.KindsOfScope(scope), v1.PolicyRules{MaxRuntime: &seconds}))
		}
	}
	idle := commonpolicy.RuleOf(commonpolicy.RuleIdleTime)
	for _, scope := range memberScopes {
		if value, ok := personal.IdleTime[string(scope)]; ok {
			out = append(out, newPolicy(migrate.PolicyName(ws.Name, member, "idle", string(scope)),
				idleKinds(idle, scope), v1.PolicyRules{IdleTime: value}))
		}
	}
	return out
}

// writePersonalPolicy creates or updates a personal policy and keeps the state's copy current.
func (h *Handler) writePersonalPolicy(ctx context.Context, s *memberPolicyState, p *v1.Policy) error {
	old := s.policies[p.Name]
	if old == nil {
		if err := h.Create(ctx, p); err != nil {
			return err
		}
		s.policies[p.Name] = p
		return nil
	}
	if !old.IsPersonal() || v1.GetLabel(old, v1.PolicyUserLabel) != v1.GetLabel(p, v1.PolicyUserLabel) {
		return commonerrors.NewConflict(fmt.Sprintf("Policy %s exists and is not the member's personal policy", p.Name))
	}
	if equality.Semantic.DeepEqual(old.Spec, p.Spec) && maps.Equal(old.Labels, p.Labels) {
		return nil
	}
	updated := old.DeepCopy()
	updated.Spec = p.Spec
	for k, v := range p.Labels {
		v1.SetLabel(updated, k, v)
	}
	if err := h.Update(ctx, updated); err != nil {
		return err
	}
	s.policies[p.Name] = updated
	return nil
}

// writeMemberBindings stores the names bound for a member at oneOf.users, creating the workspace
// config when it has none. A config changed meanwhile is a conflict.
func (h *Handler) writeMemberBindings(ctx context.Context, s *memberPolicyState, member string, names []string) error {
	cfg := s.config.DeepCopy()
	if cfg.Spec.OneOf == nil {
		cfg.Spec.OneOf = &v1.PolicyBindings{}
	}
	if cfg.Spec.OneOf.Users == nil {
		cfg.Spec.OneOf.Users = map[string][]string{}
	}
	if len(names) == 0 {
		delete(cfg.Spec.OneOf.Users, member)
	} else {
		cfg.Spec.OneOf.Users[member] = names
	}
	if len(cfg.Spec.OneOf.Users) == 0 {
		cfg.Spec.OneOf.Users = nil
	}
	if len(cfg.Spec.OneOf.Default) == 0 && len(cfg.Spec.OneOf.Teams) == 0 && len(cfg.Spec.OneOf.Users) == 0 {
		cfg.Spec.OneOf = nil
	}
	if s.exists && equality.Semantic.DeepEqual(cfg.Spec, s.config.Spec) {
		return nil
	}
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
