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

// planWorkspacePolicy handles the lowUtilization and idleTime fields of a workspace patch without
// writing anything. A field equal to what applies now is dropped. Changing one needs a system
// administrator. A workspace that has its own WorkloadPolicyConfig gets the change as policies
// bound by the config: the fields are dropped from the request and the returned changes are
// written by applyScopeChanges once the rest of the patch is saved; the legacy fields follow by
// write-back. Otherwise the fields stay in the request and are written as before. A change the
// config cannot take fails here with a conflict, before anything is written.
func (h *Handler) planWorkspacePolicy(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, req *view.PatchWorkspaceRequest) ([]scopeValue, error) {
	if req.LowUtilization == nil && req.IdleTime == nil {
		return nil, nil
	}
	e, err := commonpolicy.Load(ctx, h.Client, workspace.Name)
	if err != nil {
		return nil, err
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
			return nil, nil
		}
		return nil, h.authorizePolicyChange(ctx, requestUser)
	}
	lowUtil, idle, unexpressed := migrate.LegacyPhaseA(e)
	var changes []scopeValue
	if req.LowUtilization != nil {
		lowUtilChanged := lowUtilChanges(normalizedLowUtil(*req.LowUtilization), lowUtil)
		// The field replaces every scope, and a scope it cannot express would silently stay.
		if len(lowUtilChanged) > 0 && len(unexpressed) > 0 {
			return nil, countConflict(commonerrors.NewConflict(fmt.Sprintf(
				"%s of workspace %s is set by WorkloadPolicies the workspace API cannot express; edit them through the WorkloadPolicy API",
				strings.Join(unexpressed, ", "), workspace.Name)))
		}
		changes = append(changes, lowUtilChanged...)
	}
	if req.IdleTime != nil {
		want := normalizedIdle(*req.IdleTime)
		for _, scope := range commonpolicy.IdleTimeScopes() {
			if want[scope] == idle[scope] {
				continue
			}
			c := scopeValue{rule: commonpolicy.RuleIdleTime, scope: scope}
			if want[scope] != "" {
				c.value = &v1.PolicyRules{IdleTime: want[scope]}
			}
			changes = append(changes, c)
		}
	}
	req.LowUtilization, req.IdleTime = nil, nil
	if len(changes) == 0 {
		return nil, nil
	}
	if err = h.authorizePolicyChange(ctx, requestUser); err != nil {
		return nil, err
	}
	configs := &v1.WorkloadPolicyConfigList{}
	if err = h.List(ctx, configs); err != nil {
		return nil, err
	}
	if _, err = scopeChanges(e, configs.Items, workspace.Name, changes); err != nil {
		return nil, countConflict(err)
	}
	return changes, nil
}

// countConflict counts a conflict refusing a workspace policy change and returns the error.
func countConflict(err error) error {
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

// scopeUpdate is how the config of a workspace and its scope policies change.
type scopeUpdate struct {
	config  *v1.WorkloadPolicyConfig
	upserts []*v1.WorkloadPolicy
	unbound []string
}

// scopeChanges works out the changes on the workspace's config. A scope that cannot be expressed
// per scope, or whose policy another config also binds and would change under it, is a conflict.
func scopeChanges(e *commonpolicy.Effective, configs []v1.WorkloadPolicyConfig, workspace string,
	changes []scopeValue) (*scopeUpdate, error) {
	if e.Source != commonpolicy.SourceWorkspace {
		return nil, commonerrors.NewConflict(fmt.Sprintf("the WorkloadPolicyConfig of workspace %s changed, retry", workspace))
	}
	u := &scopeUpdate{config: e.Config.DeepCopy()}
	policies := make(map[string]*v1.WorkloadPolicy, len(e.Policies))
	for name, p := range e.Policies {
		policies[name] = p
	}
	for _, c := range changes {
		change, err := migrate.SetScope(u.config, policies, workspace, c.rule, c.scope, c.value)
		if err != nil {
			return nil, commonerrors.NewConflict(err.Error())
		}
		if p := change.Upsert; p != nil {
			if old := policies[p.Name]; old == nil || !reflect.DeepEqual(old.Spec, p.Spec) {
				if other := otherReferrer(configs, p.Name, u.config.Name); other != "" {
					return nil, commonerrors.NewConflict(fmt.Sprintf(
						"WorkloadPolicy %s is also bound by WorkloadPolicyConfig %s; edit it through the WorkloadPolicy API", p.Name, other))
				}
			}
			u.upserts = append(u.upserts, p)
			policies[p.Name] = p
		}
		u.unbound = append(u.unbound, change.Unbound...)
	}
	return u, nil
}

// otherReferrer returns a config other than the named one that binds the policy, or "".
func otherReferrer(configs []v1.WorkloadPolicyConfig, policyName, configName string) string {
	for i := range configs {
		if configs[i].Name != configName && configs[i].References(policyName) {
			return configs[i].Name
		}
	}
	return ""
}

// applyScopeChanges writes the planned changes into the workspace's config: it creates or
// updates the policy of each scope, binds it, and deletes the replaced policies that nothing
// binds any more. Sending the same changes again writes nothing new.
func (h *Handler) applyScopeChanges(ctx context.Context, workspace string, changes []scopeValue) error {
	var unbound []string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		unbound = nil
		e, err := commonpolicy.Load(ctx, h.Client, workspace)
		if err != nil {
			return err
		}
		configs := &v1.WorkloadPolicyConfigList{}
		if err = h.List(ctx, configs); err != nil {
			return err
		}
		u, err := scopeChanges(e, configs.Items, workspace, changes)
		if err != nil {
			return err
		}
		for _, p := range u.upserts {
			if err := h.upsertWorkloadPolicy(ctx, p); err != nil {
				return err
			}
		}
		unbound = u.unbound
		if reflect.DeepEqual(u.config.Spec, e.Config.Spec) {
			return nil
		}
		return h.Update(ctx, u.config)
	})
	if err != nil {
		return countConflict(err)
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
