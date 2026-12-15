/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// PolicyName joins the parts into a valid object name that also fits a label value. A name that
// had to be changed or cut gets a hash of the parts, so different parts keep different names.
func PolicyName(parts ...string) string {
	joined := strings.Join(parts, "-")
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(joined), "-"), "-")
	if len(name) <= validation.LabelValueMaxLength && name == strings.ToLower(joined) {
		return name
	}
	sum := sha256.Sum256([]byte(joined))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	if max := validation.LabelValueMaxLength - len(suffix); len(name) > max {
		name = strings.TrimRight(name[:max], "-")
	}
	return name + suffix
}

// PersonalPolicyName returns the name of the personal policy of a user in a workspace.
func PersonalPolicyName(workspace, user string) string {
	return PolicyName(workspace, user)
}

// NewPersonalPolicy returns the personal policy of a user in a workspace holding the rules.
func NewPersonalPolicy(workspace, user string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: PersonalPolicyName(workspace, user)},
		Spec:       v1.PolicySpec{Rules: rules},
	}
	v1.SetLabel(p, v1.PolicyWorkspaceLabel, workspace)
	v1.SetLabel(p, v1.PolicyUserLabel, user)
	return p
}

// NewWorkspaceConfig returns the config of a workspace binding the named policies under
// allOf.default.
func NewWorkspaceConfig(ws *v1.Workspace, names []string) *v1.PolicyConfig {
	c := &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, ws.Name),
		},
		Spec: v1.PolicyConfigSpec{
			Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: ws.Name},
		},
	}
	AttachDefault(c, names...)
	SetOwner(c, ws, v1.WorkspaceKind)
	v1.SetLabel(c, v1.WorkspaceIdLabel, ws.Name)
	v1.SetLabel(c, v1.ClusterIdLabel, ws.Spec.Cluster)
	return c
}

// NewInheritingConfig returns a config for a workspace that has none, binding what the workspace
// falls back to now: the default bindings of its cluster's config, which may be nil. Later changes
// to the cluster config no longer reach the workspace.
func NewInheritingConfig(ws *v1.Workspace, cluster *v1.PolicyConfig) *v1.PolicyConfig {
	c := NewWorkspaceConfig(ws, nil)
	if cluster == nil {
		return c
	}
	if cluster.Spec.AllOf != nil {
		AttachDefault(c, cluster.Spec.AllOf.Default...)
	}
	if cluster.Spec.OneOf != nil && len(cluster.Spec.OneOf.Default) > 0 {
		c.Spec.OneOf = &v1.PolicyBindings{Default: slices.Clone(cluster.Spec.OneOf.Default)}
	}
	return c
}

// AttachDefault binds policies under allOf.default, keeping the ones already bound. It reports
// whether the config changed.
func AttachDefault(c *v1.PolicyConfig, names ...string) bool {
	changed := false
	for _, name := range names {
		if c.Spec.AllOf == nil {
			c.Spec.AllOf = &v1.PolicyBindings{}
		}
		if !slices.Contains(c.Spec.AllOf.Default, name) {
			c.Spec.AllOf.Default = append(c.Spec.AllOf.Default, name)
			changed = true
		}
	}
	return changed
}

// SetOwner makes the target own the config, so the config goes with it.
func SetOwner(c metav1.Object, owner metav1.Object, kind string) {
	if owner.GetUID() == "" {
		return
	}
	ref := metav1.OwnerReference{
		APIVersion: v1.SchemeGroupVersion.String(),
		Kind:       kind,
		Name:       owner.GetName(),
		UID:        owner.GetUID(),
	}
	refs := c.GetOwnerReferences()
	for _, existing := range refs {
		if existing.UID == ref.UID {
			return
		}
	}
	c.SetOwnerReferences(append(refs, ref))
}
