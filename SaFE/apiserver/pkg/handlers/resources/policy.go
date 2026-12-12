/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// ListPolicy returns every Policy. System administrators only.
func (h *Handler) ListPolicy(c *gin.Context) {
	handle(c, h.listPolicy)
}

// GetPolicy returns one Policy. A workspace member may read a policy the
// workspace's config binds, by naming the workspace in the query.
func (h *Handler) GetPolicy(c *gin.Context) {
	handle(c, h.getPolicy)
}

// PutPolicy creates or replaces one Policy. System administrators only.
func (h *Handler) PutPolicy(c *gin.Context) {
	handle(c, h.putPolicy)
}

// DeletePolicy deletes one Policy that no config binds. System administrators only.
func (h *Handler) DeletePolicy(c *gin.Context) {
	handle(c, h.deletePolicy)
}

// ListPolicyConfig returns the PolicyConfigs, filtered by targetKind and
// targetName. System administrators only.
func (h *Handler) ListPolicyConfig(c *gin.Context) {
	handle(c, h.listPolicyConfig)
}

// GetPolicyConfig returns one PolicyConfig. A workspace member may read the
// workspace's config; users other than the caller are left out unless the caller manages it.
func (h *Handler) GetPolicyConfig(c *gin.Context) {
	handle(c, h.getPolicyConfig)
}

// PutPolicyConfig creates or replaces one PolicyConfig. System administrators only.
func (h *Handler) PutPolicyConfig(c *gin.Context) {
	handle(c, h.putPolicyConfig)
}

// DeletePolicyConfig deletes one PolicyConfig. System administrators only.
func (h *Handler) DeletePolicyConfig(c *gin.Context) {
	handle(c, h.deletePolicyConfig)
}

// BindPolicy binds one policy in a config. System administrators only.
func (h *Handler) BindPolicy(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.changeBinding(c, true) })
}

// UnbindPolicy unbinds one policy from a config. System administrators only.
func (h *Handler) UnbindPolicy(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.changeBinding(c, false) })
}

// GetEffectivePolicy returns what applies to one user's workloads of one kind in a workspace.
// A member may ask for themselves, a workspace manager for any member.
func (h *Handler) GetEffectivePolicy(c *gin.Context) {
	handle(c, h.getEffectivePolicy)
}

func (h *Handler) listPolicy(c *gin.Context) (interface{}, error) {
	filter, err := parsePolicyListFilter(c)
	if err != nil {
		return nil, err
	}
	if err = h.requireSystemAdminRead(c); err != nil && !h.grantableReader(c, filter) {
		return nil, err
	}
	ctx := c.Request.Context()
	list := &v1.PolicyList{}
	if err = h.List(ctx, list); err != nil {
		return nil, err
	}
	configs := &v1.PolicyConfigList{}
	if err = h.List(ctx, configs); err != nil {
		return nil, err
	}
	counts := referenceCounts(configs.Items)
	items := make([]view.PolicyResponse, 0, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		if !filter.matches(p) {
			continue
		}
		item := view.NewPolicyResponse(p)
		refs := counts[p.Name]
		item.References = &refs
		items = append(items, item)
	}
	sortPolicies(items)
	return &view.ListPolicyResponse{Items: items}, nil
}

func (h *Handler) getPolicy(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	if err := h.requireSystemAdminRead(c); err != nil {
		workspace := c.Query("workspace")
		if workspace == "" {
			return nil, err
		}
		ws, err := h.authorizeWorkspaceRead(c, workspace)
		if err != nil {
			return nil, err
		}
		e, err := commonpolicy.Load(ctx, h.Client, ws.Name)
		if err != nil {
			return nil, err
		}
		if e.Config == nil || e.Source == commonpolicy.SourceLegacy || !e.Config.References(name) {
			return nil, commonerrors.NewForbidden(fmt.Sprintf("workspace %s does not bind Policy %s", workspace, name))
		}
	}
	p, err := h.getPolicyObject(ctx, name)
	if err != nil {
		return nil, err
	}
	return view.NewPolicyResponse(p), nil
}

func (h *Handler) putPolicy(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	if err := validateObjectName("Policy", name); err != nil {
		return nil, err
	}
	req := &view.PutPolicyRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if req.Tier != nil && req.Tier.Personal {
		return nil, commonerrors.NewBadRequest("tier.personal: personal policies are written by the platform only")
	}
	ctx := c.Request.Context()
	existing, err := h.findPolicy(ctx, name)
	if err != nil {
		return nil, err
	}
	if existing.IsPersonal() {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("Policy %s is a personal policy, written by the platform only", name))
	}
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: req.ResourceVersion},
		Spec: v1.PolicySpec{WorkloadKinds: req.WorkloadKinds, Rules: req.Rules,
			Tier: req.Tier, Privilege: req.Privilege},
	}
	labels, annotations, err := policyMeta(existing, p, req)
	if err != nil {
		return nil, err
	}
	refs := 0
	if existing != nil && req.ResourceVersion != "" {
		if refs, err = h.checkExpectReferences(ctx, existing, p, req.ExpectReferences); err != nil {
			return nil, err
		}
	}
	p.Labels, p.Annotations = labels, annotations
	var before *policyAuditValue
	if err = h.putObject(ctx, p, &v1.Policy{}, func(existing client.Object) {
		before = newPolicyAuditValue(existing.(*v1.Policy).DeepCopy())
		p.ObjectMeta = existing.(*v1.Policy).ObjectMeta
		p.ResourceVersion = req.ResourceVersion
		p.Labels, p.Annotations = labels, annotations
	}); err != nil {
		return nil, err
	}
	kind, action, update, _ := policyAuditActions(p)
	entry := policyAuditEntry{kind: kind, name: name, before: before, after: newPolicyAuditValue(p)}
	if before != nil {
		action = update
		if kind != auditKindPolicy {
			entry.summary = fmt.Sprintf("references: %d", refs)
		}
	}
	entry.action = action
	h.recordPolicyAudit(c, entry)
	return view.NewPolicyResponse(p), nil
}

func (h *Handler) deletePolicy(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	p, err := h.getPolicyObject(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.Delete(c.Request.Context(), p); err != nil {
		return nil, err
	}
	kind, _, _, action := policyAuditActions(p)
	h.recordPolicyAudit(c, policyAuditEntry{action: action, kind: kind, name: p.Name, before: newPolicyAuditValue(p)})
	return nil, nil
}

// policyAuditValue is what an audit records of a policy: the spec and the labels and annotations,
// which hold the tier order, the cluster a tier is offered in and who may grant a privilege.
type policyAuditValue struct {
	v1.PolicySpec
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

func newPolicyAuditValue(p *v1.Policy) *policyAuditValue {
	return &policyAuditValue{PolicySpec: p.Spec, Labels: p.Labels, Annotations: p.Annotations}
}

func (h *Handler) listPolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	list := &v1.PolicyConfigList{}
	if err := h.List(c.Request.Context(), list); err != nil {
		return nil, err
	}
	kind, target := c.Query("targetKind"), c.Query("targetName")
	items := make([]view.PolicyConfigResponse, 0, len(list.Items))
	for i := range list.Items {
		t := list.Items[i].Spec.Target
		if (kind != "" && !strings.EqualFold(string(t.Kind), kind)) || (target != "" && t.Name != target) {
			continue
		}
		items = append(items, view.NewPolicyConfigResponse(&list.Items[i]))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return &view.ListPolicyConfigResponse{Items: items}, nil
}

func (h *Handler) getPolicyConfig(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	cfg, err := h.getPolicyConfigObject(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if adminErr := h.requireSystemAdminRead(c); adminErr != nil {
		if cfg.Spec.Target.Kind != v1.PolicyTargetWorkspace {
			return nil, adminErr
		}
		ws, err := h.authorizeWorkspaceRead(c, cfg.Spec.Target.Name)
		if err != nil {
			return nil, err
		}
		if !h.canManageWorkspace(c, ws) {
			userId := c.GetString(common.UserId)
			for _, b := range []*v1.PolicyBindings{cfg.Spec.AllOf, cfg.Spec.OneOf} {
				if b != nil && len(b.Users) > 0 {
					own := b.Users[userId]
					b.Users = nil
					if own != nil {
						b.Users = map[string][]string{userId: own}
					}
				}
			}
		}
	}
	return view.NewPolicyConfigResponse(cfg), nil
}

func (h *Handler) putPolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	req := &view.PutPolicyConfigRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if want := v1.PolicyConfigName(req.Target.Kind, req.Target.Name); name != want {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the name of the config of %s %s must be %q",
			req.Target.Kind, req.Target.Name, want))
	}
	cfg := &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: req.ResourceVersion},
		Spec:       v1.PolicyConfigSpec{Target: req.Target, AllOf: req.AllOf, OneOf: req.OneOf},
	}
	var before *v1.PolicyConfigSpec
	if err := h.putObject(c.Request.Context(), cfg, &v1.PolicyConfig{}, func(existing client.Object) {
		before = existing.(*v1.PolicyConfig).Spec.DeepCopy()
		cfg.ObjectMeta = existing.(*v1.PolicyConfig).ObjectMeta
		cfg.ResourceVersion = req.ResourceVersion
	}); err != nil {
		return nil, err
	}
	action := auditCreatePolicyConfig
	if before != nil {
		action = auditUpdatePolicyConfig
	}
	cluster, workspace := configAuditScope(cfg.Spec.Target)
	h.recordPolicyAudit(c, policyAuditEntry{action: action, kind: auditKindPolicyConfig, name: name,
		cluster: cluster, workspace: workspace, before: before, after: cfg.Spec})
	return view.NewPolicyConfigResponse(cfg), nil
}

func (h *Handler) deletePolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	cfg, err := h.getPolicyConfigObject(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.Delete(c.Request.Context(), cfg); err != nil {
		return nil, err
	}
	cluster, workspace := configAuditScope(cfg.Spec.Target)
	h.recordPolicyAudit(c, policyAuditEntry{action: auditDeletePolicyConfig, kind: auditKindPolicyConfig,
		name: cfg.Name, cluster: cluster, workspace: workspace, before: cfg.Spec})
	return nil, nil
}

// putObject creates obj when it does not exist, with no resourceVersion, or replaces the spec
// of the existing one at the given resourceVersion. keepMeta copies the existing metadata onto
// obj before the update, so labels, annotations and owners set by webhooks are kept.
func (h *Handler) putObject(ctx context.Context, obj, existing client.Object, keepMeta func(client.Object)) error {
	err := h.Get(ctx, client.ObjectKey{Name: obj.GetName()}, existing)
	switch {
	case apierrors.IsNotFound(err):
		if obj.GetResourceVersion() != "" {
			return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("%s does not exist", obj.GetName()))
		}
		return h.Create(ctx, obj)
	case err != nil:
		return err
	case obj.GetResourceVersion() == "":
		return commonerrors.NewConflict(fmt.Sprintf("%s already exists; set resourceVersion to update it", obj.GetName()))
	}
	keepMeta(existing)
	return h.Update(ctx, obj)
}

func (h *Handler) changeBinding(c *gin.Context, bind bool) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.PolicyBindingRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if req.Policy == "" {
		return nil, commonerrors.NewBadRequest("policy is required")
	}
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	var cfg *v1.PolicyConfig
	var before *v1.PolicyConfigSpec
	changed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if cfg, err = h.getPolicyConfigObject(ctx, name); err != nil {
			return err
		}
		before = cfg.Spec.DeepCopy()
		if changed, err = changePolicyBinding(cfg, req, bind); err != nil || !changed {
			return err
		}
		return h.Update(ctx, cfg)
	})
	if err != nil {
		return nil, err
	}
	if changed {
		h.recordPolicyAudit(c, bindingAuditEntry(cfg, before, req, bind))
	}
	return view.NewPolicyConfigResponse(cfg), nil
}

// bindingAuditEntry describes binding or unbinding one policy in a config.
func bindingAuditEntry(cfg *v1.PolicyConfig, before *v1.PolicyConfigSpec,
	req *view.PolicyBindingRequest, bind bool) policyAuditEntry {
	cluster, workspace := configAuditScope(cfg.Spec.Target)
	e := policyAuditEntry{action: auditUnbindPolicy, kind: auditKindPolicyConfig, name: cfg.Name,
		cluster: cluster, workspace: workspace, before: before, after: cfg.Spec}
	verb, place := "unbind", fmt.Sprintf("%s.%s", req.Set, req.Level)
	if bind {
		e.action, verb = auditBindPolicy, "bind"
	}
	switch commonpolicy.Level(req.Level) {
	case commonpolicy.LevelTeam:
		e.team = req.Key
		place += "[" + req.Key + "]"
	case commonpolicy.LevelUser:
		e.subjects = []string{req.Key}
		place += "[" + req.Key + "]"
	}
	e.summary = fmt.Sprintf("%s Policy %s at %s", verb, req.Policy, place)
	return e
}

// changePolicyBinding binds or unbinds a policy at one place of a config and reports whether
// the config changed.
func changePolicyBinding(cfg *v1.PolicyConfig, req *view.PolicyBindingRequest, bind bool) (bool, error) {
	var b **v1.PolicyBindings
	switch commonpolicy.Set(req.Set) {
	case commonpolicy.SetAllOf:
		b = &cfg.Spec.AllOf
	case commonpolicy.SetOneOf:
		b = &cfg.Spec.OneOf
	default:
		return false, commonerrors.NewBadRequest(fmt.Sprintf("set must be %s or %s", commonpolicy.SetAllOf, commonpolicy.SetOneOf))
	}
	if *b == nil {
		if !bind {
			return false, nil
		}
		*b = &v1.PolicyBindings{}
	}
	var list *[]string
	var entries *map[string][]string
	switch commonpolicy.Level(req.Level) {
	case commonpolicy.LevelDefault:
		if req.Key != "" {
			return false, commonerrors.NewBadRequest("key must be empty at the default level")
		}
		list = &(*b).Default
	case commonpolicy.LevelTeam, commonpolicy.LevelUser:
		if req.Key == "" {
			return false, commonerrors.NewBadRequest(fmt.Sprintf("key is required at the %s level", req.Level))
		}
		entries = &(*b).Teams
		if commonpolicy.Level(req.Level) == commonpolicy.LevelUser {
			entries = &(*b).Users
		}
		if *entries == nil {
			*entries = map[string][]string{}
		}
		names := (*entries)[req.Key]
		list = &names
	default:
		return false, commonerrors.NewBadRequest(fmt.Sprintf("level must be %s, %s or %s",
			commonpolicy.LevelDefault, commonpolicy.LevelTeam, commonpolicy.LevelUser))
	}
	has := slices.Contains(*list, req.Policy)
	switch {
	case bind && has, !bind && !has:
		return false, nil
	case bind:
		*list = append(*list, req.Policy)
	default:
		*list = slices.DeleteFunc(*list, func(n string) bool { return n == req.Policy })
	}
	if entries != nil {
		if len(*list) == 0 {
			delete(*entries, req.Key)
		} else {
			(*entries)[req.Key] = *list
		}
		if len(*entries) == 0 {
			*entries = nil
		}
	}
	if len((*b).Default) == 0 && len((*b).Teams) == 0 && len((*b).Users) == 0 {
		*b = nil
	}
	return true, nil
}

func (h *Handler) getEffectivePolicy(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	ws, err := h.authorizeWorkspaceRead(c, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	kind := c.Query("workloadKind")
	if !commonpolicy.IsKnownKind(kind) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("workloadKind must be one of [%s]",
			strings.Join(commonpolicy.Kinds(), ", ")))
	}
	userId := c.GetString(common.UserId)
	if u := c.Query("user"); u != "" && u != userId {
		if h.requireSystemAdminRead(c) != nil && !h.canManageWorkspace(c, ws) {
			return nil, commonerrors.NewForbidden("only a workspace manager may ask for another member")
		}
		userId = u
	}
	e, err := commonpolicy.Load(ctx, h.Client, ws.Name)
	if err != nil {
		return nil, err
	}
	teams, err := commonpolicy.UserTeams(ctx, h.Client, userId)
	if err != nil {
		return nil, err
	}
	resp := &view.EffectivePolicyResponse{
		Workspace:    ws.Name,
		Cluster:      ws.Spec.Cluster,
		WorkloadKind: kind,
		User:         userId,
		Teams:        append([]string{}, teams...),
		Config:       view.EffectiveConfig{Name: e.ConfigName(), Source: string(e.Source)},
		Matched:      []view.MatchedPolicy{},
		Missing:      e.Missing,
		LowUtilization: view.EffectiveLowUtil{
			AllOf: []view.LowUtilPolicyValue{},
			OneOf: []view.LowUtilPolicyValue{},
		},
	}
	allOf, oneOf := e.Matched(userId, teams, kind)
	for _, b := range append(allOf, oneOf...) {
		resp.Matched = append(resp.Matched, view.MatchedPolicy{Policy: b.Name(), Set: string(b.Set), Level: b.LevelName()})
	}
	if set := e.LowUtilization(userId, teams, kind); set != nil {
		for _, b := range set.AllOf {
			resp.LowUtilization.AllOf = append(resp.LowUtilization.AllOf, lowUtilValue(b))
		}
		for _, b := range set.OneOf {
			resp.LowUtilization.OneOf = append(resp.LowUtilization.OneOf, lowUtilValue(b))
		}
	}
	resp.LowUtilization.Exempt = h.lowUtilExempt(ctx, userId, ws.Name)
	if value, b := e.IdleTime(userId, teams, kind); b != nil {
		resp.IdleTime = view.EffectiveIdleTime{Value: value, Policy: b.Name()}
	}
	if nodes, b := e.WorkloadMaxNodes(userId, teams, kind); b != nil {
		resp.WorkloadMaxNodes = &view.EffectiveWorkloadMaxNodes{Nodes: nodes, Policy: b.Name()}
	}
	if resp.MaxResources, resp.TeamTotals, err = effectiveResources(ctx, h.Client, e, userId, teams, ws.Name, kind); err != nil {
		return nil, err
	}
	seconds, b, err := commonpolicy.RuntimeCeiling(ctx, h.Client, userId, ws.Name, kind)
	if err != nil {
		return nil, err
	}
	switch {
	case b != nil:
		resp.MaxRuntime = view.EffectiveMaxRuntime{Seconds: seconds, Source: view.MaxRuntimeFromPolicy, Policy: b.Name()}
	case seconds > 0:
		resp.MaxRuntime = view.EffectiveMaxRuntime{Seconds: seconds, Source: view.MaxRuntimeFromQos}
	}
	return resp, nil
}

// effectiveResources returns the resource ceiling of a user and the totals of the user's teams: from
// the policies when they decide the workspace's quotas, else from the Qos.
func effectiveResources(ctx context.Context, c client.Reader, e *commonpolicy.Effective, userId string, teams []string,
	workspace, kind string) (view.EffectiveResources, []view.EffectiveTeamTotal, error) {
	var out view.EffectiveResources
	var totals []view.EffectiveTeamTotal
	if commonpolicy.QuotaFromPolicies(e) {
		own := e.MaxResources(userId, teams)
		out = view.EffectiveResources{CPU: own.CPU, Memory: own.Memory, GPU: own.GPU, CPUPolicy: boundName(own.CPUBy),
			MemoryPolicy: boundName(own.MemoryBy), GPUPolicy: boundName(own.GPUBy), Source: view.MaxRuntimeFromPolicy}
		for _, t := range e.TeamTotals(userId, teams, own) {
			totals = append(totals, view.EffectiveTeamTotal{Team: t.Team, CPU: t.CPU, Memory: t.Memory, GPU: t.GPU})
		}
		return out, totals, nil
	}
	limits, teamLimits, err := qos.OwnCeilings(ctx, c, userId, workspace, string(commonpolicy.ScopeOfKind(kind)))
	if err != nil {
		return out, nil, err
	}
	out = view.EffectiveResources{CPU: limits.CPU, Memory: limits.Memory, GPU: limits.GPU, Source: view.MaxRuntimeFromQos}
	for _, t := range teamLimits {
		totals = append(totals, view.EffectiveTeamTotal{Team: t.Team, CPU: t.CPU, Memory: t.Memory, GPU: t.GPU})
	}
	return out, totals, nil
}

func lowUtilValue(b commonpolicy.Bound) view.LowUtilPolicyValue {
	return view.LowUtilPolicyValue{Policy: b.Name(), Level: b.LevelName(), Value: *b.Policy.Spec.Rules.LowUtilization}
}

// lowUtilExempt tells whether the low utilization controller leaves the user's workloads in the
// workspace alone: the user is an important user or a manager of it.
func (h *Handler) lowUtilExempt(ctx context.Context, userId, workspace string) *view.LowUtilExempt {
	u := &v1.User{}
	if err := h.Get(ctx, client.ObjectKey{Name: userId}, u); err != nil {
		return nil
	}
	if slices.Contains(commonuser.GetImportantWorkspace(u), workspace) {
		return &view.LowUtilExempt{User: true, Reason: "important"}
	}
	if slices.Contains(commonuser.GetManagedWorkspace(u), workspace) {
		return &view.LowUtilExempt{User: true, Reason: "manager"}
	}
	return nil
}

// authorizeWorkspaceRead returns the workspace when the caller may read it.
func (h *Handler) authorizeWorkspaceRead(c *gin.Context, name string) (*v1.Workspace, error) {
	ctx := c.Request.Context()
	ws, err := h.getAdminWorkspace(ctx, name)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		ResourceKind: v1.WorkspaceKind,
		Resource:     ws,
		Verb:         v1.GetVerb,
		Workspaces:   []string{ws.Name},
		UserId:       c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	return ws, nil
}

// canManageWorkspace reports whether the caller may update the workspace.
func (h *Handler) canManageWorkspace(c *gin.Context, ws *v1.Workspace) bool {
	ok, err := h.accessController.Allowed(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.WorkspaceKind,
		Resource:     ws,
		Verb:         v1.UpdateVerb,
		Workspaces:   []string{ws.Name},
		UserId:       c.GetString(common.UserId),
	})
	return err == nil && ok
}

// requireSystemAdminRead rejects every caller that is not a system administrator, read-only
// administrators included.
func (h *Handler) requireSystemAdminRead(c *gin.Context) error {
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, true)
}

func validateObjectName(kind, name string) error {
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("invalid %s name %q: %s", kind, name, strings.Join(msgs, "; ")))
	}
	return nil
}

func (h *Handler) getPolicyObject(ctx context.Context, name string) (*v1.Policy, error) {
	p := &v1.Policy{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("Policy %s is not found", name))
		}
		return nil, err
	}
	return p, nil
}

func (h *Handler) getPolicyConfigObject(ctx context.Context, name string) (*v1.PolicyConfig, error) {
	cfg := &v1.PolicyConfig{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("PolicyConfig %s is not found", name))
		}
		return nil, err
	}
	return cfg, nil
}
