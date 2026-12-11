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
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// The values of the type filter of GET /policies.
const (
	policyFilterTier      = "tier"
	policyFilterPrivilege = "privilege"
	policyFilterPersonal  = "personal"
)

// GetPolicyReferences handles GET /policies/:name/references. System administrators only.
func (h *Handler) GetPolicyReferences(c *gin.Context) {
	handle(c, h.getPolicyReferences)
}

func (h *Handler) getPolicyReferences(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	p, err := h.getPolicyObject(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	configs := &v1.PolicyConfigList{}
	if err = h.List(ctx, configs); err != nil {
		return nil, err
	}
	refs := policyReferences(configs.Items, p.Name)
	return &view.PolicyReferencesResponse{Policy: p.Name, Count: len(refs), References: refs}, nil
}

// policyReferences returns every place the configs bind the named policy at, in config order.
func policyReferences(configs []v1.PolicyConfig, name string) []view.PolicyReference {
	sorted := slices.Clone(configs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	refs := []view.PolicyReference{}
	for i := range sorted {
		cfg := &sorted[i]
		if !cfg.GetDeletionTimestamp().IsZero() {
			continue
		}
		for _, place := range commonpolicy.Placements(cfg, name) {
			refs = append(refs, view.PolicyReference{
				Config:     cfg.Name,
				TargetKind: cfg.Spec.Target.Kind,
				TargetName: cfg.Spec.Target.Name,
				Set:        string(place.Set),
				Level:      string(place.Level),
				Key:        place.Key,
			})
		}
	}
	return refs
}

// referenceCounts returns the number of places the configs bind each policy at.
func referenceCounts(configs []v1.PolicyConfig) map[string]int {
	counts := map[string]int{}
	for i := range configs {
		if !configs[i].GetDeletionTimestamp().IsZero() {
			continue
		}
		for _, b := range []*v1.PolicyBindings{configs[i].Spec.AllOf, configs[i].Spec.OneOf} {
			if b == nil {
				continue
			}
			lists := [][]string{b.Default}
			for _, l := range b.Teams {
				lists = append(lists, l)
			}
			for _, l := range b.Users {
				lists = append(lists, l)
			}
			for _, l := range lists {
				for _, name := range slices.Compact(slices.Sorted(slices.Values(l))) {
					counts[name]++
				}
			}
		}
	}
	return counts
}

// policyListFilter is the filter of GET /policies.
type policyListFilter struct {
	kind      string
	cluster   string
	grantable bool
	// The workspaces a caller who is not a system administrator manages; the tiers listed are the
	// ones offered to them.
	managed []*v1.Workspace
}

// parsePolicyListFilter reads type, cluster and grantable.
func parsePolicyListFilter(c *gin.Context) (*policyListFilter, error) {
	f := &policyListFilter{kind: c.Query("type"), cluster: c.Query("cluster")}
	switch f.kind {
	case "", policyFilterTier, policyFilterPrivilege, policyFilterPersonal:
	default:
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("type must be one of [%s, %s, %s]",
			policyFilterTier, policyFilterPrivilege, policyFilterPersonal))
	}
	if g := c.Query("grantable"); g != "" {
		v, err := strconv.ParseBool(g)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid grantable %q", g))
		}
		f.grantable = v
	}
	return f, nil
}

// matches reports whether a policy passes the filter. A tier without a cluster is offered in every cluster.
func (f *policyListFilter) matches(p *v1.Policy) bool {
	switch {
	case f.kind == policyFilterTier && !p.IsSharedTier(),
		f.kind == policyFilterPrivilege && !p.IsPrivilege(),
		f.kind == policyFilterPersonal && !p.IsPersonal():
		return false
	case f.cluster != "" && commonpolicy.TierCluster(p) != "" && commonpolicy.TierCluster(p) != f.cluster:
		return false
	case f.grantable && v1.GetLabel(p, v1.PolicyPrivilegeGrantableLabel) != v1.PolicyGrantableWorkspaceAdmin:
		return false
	case f.managed != nil && p.IsTier() &&
		!slices.ContainsFunc(f.managed, func(ws *v1.Workspace) bool { return commonpolicy.TierOfferedIn(p, ws) }):
		return false
	}
	return true
}

// grantableReader reports whether the caller, not a system administrator, may list the policies the
// filter asks for: the shared tiers and the privileges a workspace manager may grant, to a manager of
// a workspace. It records the workspaces the caller manages in the filter.
func (h *Handler) grantableReader(c *gin.Context, f *policyListFilter) bool {
	if (f.kind != policyFilterPrivilege || !f.grantable) && f.kind != policyFilterTier {
		return false
	}
	ctx := c.Request.Context()
	u, err := h.accessController.GetRequestUser(ctx, c.GetString(common.UserId))
	if err != nil {
		return false
	}
	for _, name := range commonuser.GetManagedWorkspace(u) {
		ws := &v1.Workspace{}
		if err := h.Get(ctx, client.ObjectKey{Name: name}, ws); err == nil {
			f.managed = append(f.managed, ws)
		} else if !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to get a managed workspace", "workspace", name)
		}
	}
	return len(f.managed) > 0
}

// tierOrder is the sort key of a policy: tiers by their order label, then everything by name.
func tierOrder(p view.PolicyResponse) (int, bool) {
	v, ok := p.Labels[v1.PolicyTierOrderLabel]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	return n, err == nil
}

func sortPolicies(items []view.PolicyResponse) {
	sort.SliceStable(items, func(i, j int) bool {
		oi, hi := tierOrder(items[i])
		oj, hj := tierOrder(items[j])
		switch {
		case hi != hj:
			return hi
		case hi && oi != oj:
			return oi < oj
		}
		return items[i].Name < items[j].Name
	})
}

// findPolicy returns the named policy, or nil when there is none.
func (h *Handler) findPolicy(ctx context.Context, name string) (*v1.Policy, error) {
	p := &v1.Policy{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

var (
	// policyDisplayLabels are the labels a caller sets on a policy.
	policyDisplayLabels = []string{v1.PolicyTierOrderLabel, v1.PolicyTierClusterLabel, v1.PolicyPrivilegeGrantableLabel}
	// policyOwnerLabels are written by the platform; a caller may only send them back unchanged.
	policyOwnerLabels = []string{v1.PolicyWorkspaceLabel, v1.PolicyUserLabel}
)

// policyMeta works out the labels and annotations of a policy written through PUT /policies from the
// existing policy, nil when it is new, and the request. The type and tier name labels follow the spec.
func policyMeta(existing, p *v1.Policy, req *view.PutPolicyRequest) (map[string]string, map[string]string, error) {
	labels, annotations := map[string]string{}, map[string]string{}
	if existing != nil {
		maps.Copy(labels, existing.Labels)
		maps.Copy(annotations, existing.Annotations)
	}
	for _, k := range slices.Sorted(maps.Keys(req.Labels)) {
		v := req.Labels[k]
		switch {
		case k == v1.PolicyTypeLabel || k == v1.PolicyTierNameLabel:
		case slices.Contains(policyOwnerLabels, k):
			if v != labels[k] {
				return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: written by the platform only", k))
			}
		case k == v1.PolicyTierOrderLabel:
			if _, err := strconv.Atoi(v); err != nil {
				return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: must be an integer, got %q", k, v))
			}
		case k == v1.PolicyTierClusterLabel:
			if msgs := validation.IsValidLabelValue(v); v == "" || len(msgs) > 0 {
				return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: invalid cluster %q", k, v))
			}
		case k == v1.PolicyPrivilegeGrantableLabel:
			if v != v1.PolicyGrantableWorkspaceAdmin {
				return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: must be %q",
					k, v1.PolicyGrantableWorkspaceAdmin))
			}
		default:
			return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: not a label of a Policy, use one of [%s]",
				k, strings.Join(view.PolicyLabelKeys, ", ")))
		}
	}
	if req.Labels != nil {
		for _, k := range policyDisplayLabels {
			if v, ok := req.Labels[k]; ok {
				labels[k] = v
			} else {
				delete(labels, k)
			}
		}
	}
	for k, kinds := range map[string]bool{
		v1.PolicyTierOrderLabel:          p.IsSharedTier(),
		v1.PolicyTierClusterLabel:        p.IsSharedTier(),
		v1.PolicyPrivilegeGrantableLabel: p.IsPrivilege(),
	} {
		if kinds {
			continue
		}
		if _, sent := req.Labels[k]; sent {
			return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("labels[%s]: does not apply to this kind of Policy", k))
		}
		delete(labels, k)
	}
	if t := commonpolicy.PolicyType(p, labels[v1.PolicyTypeLabel]); t != "" {
		labels[v1.PolicyTypeLabel] = t
	} else {
		delete(labels, v1.PolicyTypeLabel)
	}
	if p.IsTier() && p.Spec.Tier.Name != "" {
		labels[v1.PolicyTierNameLabel] = p.Spec.Tier.Name
	} else {
		delete(labels, v1.PolicyTierNameLabel)
	}

	for _, k := range slices.Sorted(maps.Keys(req.Annotations)) {
		switch k {
		case v1.PolicyDisplayNameAnnotation:
		case v1.PolicyTierGenerationAnnotation:
			if req.Annotations[k] != annotations[k] {
				return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("annotations[%s]: written by the platform only", k))
			}
		default:
			return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("annotations[%s]: not an annotation of a Policy, use one of [%s]",
				k, strings.Join(view.PolicyAnnotationKeys, ", ")))
		}
	}
	if req.Annotations != nil {
		if v := req.Annotations[v1.PolicyDisplayNameAnnotation]; v != "" {
			annotations[v1.PolicyDisplayNameAnnotation] = v
		} else {
			delete(annotations, v1.PolicyDisplayNameAnnotation)
		}
	}
	if len(labels) == 0 {
		labels = nil
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	return labels, annotations, nil
}

// checkExpectReferences compares the number of places configs bind a policy at with the count the
// caller confirmed, and returns it. Updating a bound tier or privilege needs the count.
func (h *Handler) checkExpectReferences(ctx context.Context, existing, p *v1.Policy, expect *int) (int, error) {
	configs := &v1.PolicyConfigList{}
	if err := h.List(ctx, configs); err != nil {
		return 0, err
	}
	refs := len(policyReferences(configs.Items, p.Name))
	guarded := existing.IsTier() || existing.IsPrivilege() || p.IsTier() || p.IsPrivilege()
	switch {
	case expect == nil && guarded && refs > 0:
		return refs, commonerrors.NewBadRequest(fmt.Sprintf("Policy %s is bound at %d places; "+
			"set expectReferences to the count you confirmed", p.Name, refs))
	case expect != nil && *expect != refs:
		return refs, commonerrors.NewConflict(fmt.Sprintf("Policy %s is bound at %d places, not %d; "+
			"reload its references and confirm again", p.Name, refs, *expect))
	}
	return refs, nil
}

// policyAuditActions returns the audit kind and the create, update and delete actions of a policy.
func policyAuditActions(p *v1.Policy) (kind, create, update, del string) {
	switch {
	case p.IsTier():
		return auditKindTier, auditCreateTier, auditUpdateTier, auditDeleteTier
	case p.IsPrivilege():
		return auditKindPrivilege, auditCreatePrivilege, auditUpdatePrivilege, auditDeletePrivilege
	}
	return auditKindPolicy, auditCreatePolicy, auditUpdatePolicy, auditDeletePolicy
}
