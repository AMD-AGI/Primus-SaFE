/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

// scopeValue is one scope's value of a rule set through the workspace API; nil removes it.
type scopeValue struct {
	rule  string
	scope v1.WorkspaceScope
	value *v1.PolicyRules
}

// transcribeWorkspacePolicy handles the lowUtilization and idleTime fields of a workspace patch.
// A field equal to what applies now is dropped. Changing one needs a system administrator. A
// workspace that has its own WorkloadPolicyConfig gets the change as policies bound by the
// config and the fields are dropped; the legacy fields follow by write-back. Otherwise the
// fields are written as before.
func (h *Handler) transcribeWorkspacePolicy(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, req *view.PatchWorkspaceRequest) error {
	if req.LowUtilization == nil && req.IdleTime == nil {
		return nil
	}
	e, err := commonpolicy.Load(ctx, h.Client, workspace.Name)
	if err != nil {
		return err
	}
	if e.Source != commonpolicy.SourceWorkspace {
		if req.LowUtilization != nil && reflect.DeepEqual(normalizedLowUtil(*req.LowUtilization),
			normalizedLowUtil(workspace.Spec.LowUtilization)) {
			req.LowUtilization = nil
		}
		if req.IdleTime != nil && reflect.DeepEqual(normalizedIdle(*req.IdleTime), normalizedIdle(workspace.Spec.IdleTime)) {
			req.IdleTime = nil
		}
		if req.LowUtilization == nil && req.IdleTime == nil {
			return nil
		}
		return h.authorizePolicyChange(ctx, requestUser)
	}
	lowUtil, idle, _ := migrate.LegacyPhaseA(e)
	var changes []scopeValue
	if req.LowUtilization != nil {
		changes = append(changes, lowUtilChanges(normalizedLowUtil(*req.LowUtilization), lowUtil)...)
	}
	if req.IdleTime != nil {
		want, have := normalizedIdle(*req.IdleTime)[v1.SandboxScope], idle[v1.SandboxScope]
		if want != have {
			c := scopeValue{rule: commonpolicy.RuleIdleTime, scope: v1.SandboxScope}
			if want != "" {
				c.value = &v1.PolicyRules{IdleTime: want}
			}
			changes = append(changes, c)
		}
	}
	req.LowUtilization, req.IdleTime = nil, nil
	if len(changes) == 0 {
		return nil
	}
	if err = h.authorizePolicyChange(ctx, requestUser); err != nil {
		return err
	}
	err = h.applyScopeChanges(ctx, workspace.Name, changes)
	if apierrors.IsConflict(err) {
		apimetrics.WorkspacePolicyConflictsTotal.Inc()
	}
	return err
}

// lowUtilChanges returns the scopes whose low utilization differs, in scope order.
func lowUtilChanges(want, have map[v1.WorkspaceScope]v1.LowUtilizationPolicy) []scopeValue {
	scopes := map[v1.WorkspaceScope]bool{}
	for s := range want {
		scopes[s] = true
	}
	for s := range have {
		scopes[s] = true
	}
	sorted := make([]v1.WorkspaceScope, 0, len(scopes))
	for s := range scopes {
		sorted = append(sorted, s)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var changes []scopeValue
	for _, s := range sorted {
		w, inWant := want[s]
		cur, inHave := have[s]
		if inWant == inHave && reflect.DeepEqual(w, migrate.NormalizeLowUtil(cur)) {
			continue
		}
		c := scopeValue{rule: commonpolicy.RuleLowUtilization, scope: s}
		if inWant {
			c.value = &v1.PolicyRules{LowUtilization: &w}
		}
		changes = append(changes, c)
	}
	return changes
}

// applyScopeChanges writes the changes into the workspace's config: it creates or updates the
// policy of each scope, binds it, and deletes the replaced policies that nothing binds any more.
// A scope that cannot be expressed this way fails with a conflict.
func (h *Handler) applyScopeChanges(ctx context.Context, workspace string, changes []scopeValue) error {
	var unbound []string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		unbound = nil
		e, err := commonpolicy.Load(ctx, h.Client, workspace)
		if err != nil {
			return err
		}
		if e.Source != commonpolicy.SourceWorkspace {
			return commonerrors.NewConflict(fmt.Sprintf("the WorkloadPolicyConfig of workspace %s changed, retry", workspace))
		}
		cfg := e.Config.DeepCopy()
		var upserts []*v1.WorkloadPolicy
		for _, c := range changes {
			change, err := migrate.SetScope(cfg, e.Policies, workspace, c.rule, c.scope, c.value)
			if err != nil {
				return commonerrors.NewConflict(err.Error())
			}
			if change.Upsert != nil {
				upserts = append(upserts, change.Upsert)
				e.Policies[change.Upsert.Name] = change.Upsert
			}
			unbound = append(unbound, change.Unbound...)
		}
		for _, p := range upserts {
			if err := h.upsertWorkloadPolicy(ctx, p); err != nil {
				return err
			}
		}
		return h.Update(ctx, cfg)
	})
	if err != nil {
		return err
	}
	h.deleteUnboundPolicies(ctx, workspace, unbound)
	return nil
}

// upsertWorkloadPolicy creates the policy or replaces the spec of the existing one.
func (h *Handler) upsertWorkloadPolicy(ctx context.Context, p *v1.WorkloadPolicy) error {
	existing := &v1.WorkloadPolicy{}
	err := h.Get(ctx, client.ObjectKey{Name: p.Name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		return h.Create(ctx, p)
	case err != nil:
		return err
	case reflect.DeepEqual(existing.Spec, p.Spec):
		return nil
	}
	existing.Spec = p.Spec
	return h.Update(ctx, existing)
}

// deleteUnboundPolicies deletes the replaced policies that were made for a scope or by the
// migration and that no config binds any more. Policies made by hand are kept. Failures are
// logged; the webhook refuses to delete a policy that is still bound.
func (h *Handler) deleteUnboundPolicies(ctx context.Context, workspace string, names []string) {
	if len(names) == 0 {
		return
	}
	configs := &v1.WorkloadPolicyConfigList{}
	if err := h.List(ctx, configs); err != nil {
		klog.ErrorS(err, "failed to list WorkloadPolicyConfigs, the unbound policies are kept", "policies", names)
		return
	}
	for _, name := range names {
		if !strings.HasPrefix(name, workspace+"-") && !strings.HasPrefix(name, migrate.MigratedPolicyPrefix) {
			continue
		}
		bound := false
		for i := range configs.Items {
			if configs.Items[i].References(name) {
				bound = true
				break
			}
		}
		if bound {
			continue
		}
		p := &v1.WorkloadPolicy{}
		p.Name = name
		if err := h.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
			klog.ErrorS(err, "failed to delete the unbound WorkloadPolicy", "policy", name)
		}
	}
}

func (h *Handler) authorizePolicyChange(ctx context.Context, requestUser *v1.User) error {
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{Context: ctx, User: requestUser}, false)
}

// normalizedLowUtil drops the scopes without a value and turns the legacy single rule into rules.
func normalizedLowUtil(m map[v1.WorkspaceScope]v1.LowUtilizationPolicy) map[v1.WorkspaceScope]v1.LowUtilizationPolicy {
	out := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{}
	for scope, lu := range m {
		if len(lu.EffectiveRules()) == 0 && !lu.Disabled {
			continue
		}
		out[scope] = migrate.NormalizeLowUtil(lu)
	}
	return out
}

// normalizedIdle drops the scopes without a value; "0" means none.
func normalizedIdle(m map[v1.WorkspaceScope]string) map[v1.WorkspaceScope]string {
	out := map[v1.WorkspaceScope]string{}
	for scope, value := range m {
		if value != "" && value != "0" {
			out[scope] = value
		}
	}
	return out
}
