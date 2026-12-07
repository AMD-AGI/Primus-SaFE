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
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// ListWorkloadPolicy returns every WorkloadPolicy. System administrators only.
func (h *Handler) ListWorkloadPolicy(c *gin.Context) {
	handle(c, h.listWorkloadPolicy)
}

// GetWorkloadPolicy returns one WorkloadPolicy. A workspace member may read a policy the
// workspace's config binds, by naming the workspace in the query.
func (h *Handler) GetWorkloadPolicy(c *gin.Context) {
	handle(c, h.getWorkloadPolicy)
}

// PutWorkloadPolicy creates or replaces one WorkloadPolicy. System administrators only.
func (h *Handler) PutWorkloadPolicy(c *gin.Context) {
	handle(c, h.putWorkloadPolicy)
}

// DeleteWorkloadPolicy deletes one WorkloadPolicy that no config binds. System administrators only.
func (h *Handler) DeleteWorkloadPolicy(c *gin.Context) {
	handle(c, h.deleteWorkloadPolicy)
}

// ListWorkloadPolicyConfig returns the WorkloadPolicyConfigs, filtered by targetKind and
// targetName. System administrators only.
func (h *Handler) ListWorkloadPolicyConfig(c *gin.Context) {
	handle(c, h.listWorkloadPolicyConfig)
}

// GetWorkloadPolicyConfig returns one WorkloadPolicyConfig. A workspace member may read the
// workspace's config; users other than the caller are left out unless the caller manages it.
func (h *Handler) GetWorkloadPolicyConfig(c *gin.Context) {
	handle(c, h.getWorkloadPolicyConfig)
}

// PutWorkloadPolicyConfig creates or replaces one WorkloadPolicyConfig. System administrators only.
func (h *Handler) PutWorkloadPolicyConfig(c *gin.Context) {
	handle(c, h.putWorkloadPolicyConfig)
}

// DeleteWorkloadPolicyConfig deletes one WorkloadPolicyConfig. System administrators only.
func (h *Handler) DeleteWorkloadPolicyConfig(c *gin.Context) {
	handle(c, h.deleteWorkloadPolicyConfig)
}

// BindWorkloadPolicy binds one policy in a config. System administrators only.
func (h *Handler) BindWorkloadPolicy(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.changeBinding(c, true) })
}

// UnbindWorkloadPolicy unbinds one policy from a config. System administrators only.
func (h *Handler) UnbindWorkloadPolicy(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.changeBinding(c, false) })
}

// GetEffectivePolicy returns what applies to one user's workloads of one kind in a workspace.
// A member may ask for themselves, a workspace manager for any member.
func (h *Handler) GetEffectivePolicy(c *gin.Context) {
	handle(c, h.getEffectivePolicy)
}

func (h *Handler) listWorkloadPolicy(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	list := &v1.WorkloadPolicyList{}
	if err := h.List(c.Request.Context(), list); err != nil {
		return nil, err
	}
	items := make([]view.WorkloadPolicyResponse, 0, len(list.Items))
	for i := range list.Items {
		items = append(items, view.NewWorkloadPolicyResponse(&list.Items[i]))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return &view.ListWorkloadPolicyResponse{Items: items}, nil
}

func (h *Handler) getWorkloadPolicy(c *gin.Context) (interface{}, error) {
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
			return nil, commonerrors.NewForbidden(fmt.Sprintf("workspace %s does not bind WorkloadPolicy %s", workspace, name))
		}
	}
	p, err := h.getWorkloadPolicyObject(ctx, name)
	if err != nil {
		return nil, err
	}
	return view.NewWorkloadPolicyResponse(p), nil
}

func (h *Handler) putWorkloadPolicy(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	if err := validateObjectName("WorkloadPolicy", name); err != nil {
		return nil, err
	}
	req := &view.PutWorkloadPolicyRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	p := &v1.WorkloadPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: req.ResourceVersion},
		Spec:       v1.WorkloadPolicySpec{WorkloadKinds: req.WorkloadKinds, Rules: req.Rules},
	}
	if err := h.putObject(c.Request.Context(), p, &v1.WorkloadPolicy{}, func(existing client.Object) {
		p.ObjectMeta = existing.(*v1.WorkloadPolicy).ObjectMeta
		p.ResourceVersion = req.ResourceVersion
	}); err != nil {
		return nil, err
	}
	return view.NewWorkloadPolicyResponse(p), nil
}

func (h *Handler) deleteWorkloadPolicy(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	p, err := h.getWorkloadPolicyObject(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	return nil, h.Delete(c.Request.Context(), p)
}

func (h *Handler) listWorkloadPolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	list := &v1.WorkloadPolicyConfigList{}
	if err := h.List(c.Request.Context(), list); err != nil {
		return nil, err
	}
	kind, target := c.Query("targetKind"), c.Query("targetName")
	items := make([]view.WorkloadPolicyConfigResponse, 0, len(list.Items))
	for i := range list.Items {
		t := list.Items[i].Spec.Target
		if (kind != "" && !strings.EqualFold(string(t.Kind), kind)) || (target != "" && t.Name != target) {
			continue
		}
		items = append(items, view.NewWorkloadPolicyConfigResponse(&list.Items[i]))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return &view.ListWorkloadPolicyConfigResponse{Items: items}, nil
}

func (h *Handler) getWorkloadPolicyConfig(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	cfg, err := h.getWorkloadPolicyConfigObject(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if adminErr := h.requireSystemAdminRead(c); adminErr != nil {
		if cfg.Spec.Target.Kind != v1.WorkloadPolicyTargetWorkspace {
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
	return view.NewWorkloadPolicyConfigResponse(cfg), nil
}

func (h *Handler) putWorkloadPolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	req := &view.PutWorkloadPolicyConfigRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	if want := v1.WorkloadPolicyConfigName(req.Target.Kind, req.Target.Name); name != want {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the name of the config of %s %s must be %q",
			req.Target.Kind, req.Target.Name, want))
	}
	cfg := &v1.WorkloadPolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: req.ResourceVersion},
		Spec:       v1.WorkloadPolicyConfigSpec{Target: req.Target, AllOf: req.AllOf, OneOf: req.OneOf},
	}
	if err := h.putObject(c.Request.Context(), cfg, &v1.WorkloadPolicyConfig{}, func(existing client.Object) {
		cfg.ObjectMeta = existing.(*v1.WorkloadPolicyConfig).ObjectMeta
		cfg.ResourceVersion = req.ResourceVersion
	}); err != nil {
		return nil, err
	}
	return view.NewWorkloadPolicyConfigResponse(cfg), nil
}

func (h *Handler) deleteWorkloadPolicyConfig(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	cfg, err := h.getWorkloadPolicyConfigObject(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	return nil, h.Delete(c.Request.Context(), cfg)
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
	var cfg *v1.WorkloadPolicyConfig
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if cfg, err = h.getWorkloadPolicyConfigObject(ctx, name); err != nil {
			return err
		}
		changed, err := changePolicyBinding(cfg, req, bind)
		if err != nil || !changed {
			return err
		}
		return h.Update(ctx, cfg)
	})
	if err != nil {
		return nil, err
	}
	return view.NewWorkloadPolicyConfigResponse(cfg), nil
}

// changePolicyBinding binds or unbinds a policy at one place of a config and reports whether
// the config changed.
func changePolicyBinding(cfg *v1.WorkloadPolicyConfig, req *view.PolicyBindingRequest, bind bool) (bool, error) {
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
	resp := &view.EffectivePolicyResponse{
		Workspace:    ws.Name,
		Cluster:      ws.Spec.Cluster,
		WorkloadKind: kind,
		User:         userId,
		Teams:        []string{},
		Config:       view.EffectiveConfig{Name: e.ConfigName(), Source: string(e.Source)},
		Matched:      []view.MatchedPolicy{},
		Missing:      e.Missing,
		LowUtilization: view.EffectiveLowUtil{
			AllOf: []view.LowUtilPolicyValue{},
			OneOf: []view.LowUtilPolicyValue{},
		},
	}
	allOf, oneOf := e.Matched(userId, nil, kind)
	for _, b := range append(allOf, oneOf...) {
		resp.Matched = append(resp.Matched, view.MatchedPolicy{Policy: b.Name(), Set: string(b.Set), Level: b.LevelName()})
	}
	if set := e.LowUtilization(userId, nil, kind); set != nil {
		for _, b := range set.AllOf {
			resp.LowUtilization.AllOf = append(resp.LowUtilization.AllOf, lowUtilValue(b))
		}
		for _, b := range set.OneOf {
			resp.LowUtilization.OneOf = append(resp.LowUtilization.OneOf, lowUtilValue(b))
		}
	}
	resp.LowUtilization.Exempt = h.lowUtilExempt(ctx, userId, ws.Name)
	if value, b := e.IdleTime(userId, nil, kind); b != nil {
		resp.IdleTime = view.EffectiveIdleTime{Value: value, Policy: b.Name()}
	}
	return resp, nil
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

func (h *Handler) getWorkloadPolicyObject(ctx context.Context, name string) (*v1.WorkloadPolicy, error) {
	p := &v1.WorkloadPolicy{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("WorkloadPolicy %s is not found", name))
		}
		return nil, err
	}
	return p, nil
}

func (h *Handler) getWorkloadPolicyConfigObject(ctx context.Context, name string) (*v1.WorkloadPolicyConfig, error) {
	cfg := &v1.WorkloadPolicyConfig{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("WorkloadPolicyConfig %s is not found", name))
		}
		return nil, err
	}
	return cfg, nil
}
