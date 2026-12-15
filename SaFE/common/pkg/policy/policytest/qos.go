/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package policytest builds the policies of test fixtures.
package policytest

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

// FromQos returns the objects with every Qos replaced by the tiers, personal policies, team totals
// and PolicyConfigs the quota migration makes of it and of the users' own Qos, which are the only
// ceilings read. A Qos whose workspace is not among the objects gets one. The other objects are
// returned as they are.
func FromQos(t testing.TB, scheme *runtime.Scheme, objs ...client.Object) []client.Object {
	t.Helper()
	workspaces := map[string]bool{}
	for _, o := range objs {
		if _, ok := o.(*v1.Workspace); ok {
			workspaces[o.GetName()] = true
		}
	}
	var out, in []client.Object
	for _, o := range objs {
		in = append(in, o.DeepCopyObject().(client.Object))
		if _, ok := o.(*v1.Qos); !ok {
			out = append(out, o)
			continue
		}
		if !workspaces[o.GetName()] {
			workspaces[o.GetName()] = true
			ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: o.GetName()}}
			out = append(out, ws)
			in = append(in, ws.DeepCopy())
		}
	}
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(in...).Build()
	plan, err := migrate.NewQuotaPlan(ctx, c, nil)
	if err != nil {
		t.Fatalf("plan the quota policies: %v", err)
	}
	if failed := plan.Apply(ctx, c); failed > 0 {
		for _, r := range plan.Results {
			if r.Error != "" {
				t.Errorf("workspace %s: %s", r.Workspace, r.Error)
			}
		}
		t.Fatalf("the quota policies of %d workspaces could not be made", failed)
	}
	policies := &v1.PolicyList{}
	configs := &v1.PolicyConfigList{}
	if err = c.List(ctx, policies); err != nil {
		t.Fatalf("list policies: %v", err)
	}
	if err = c.List(ctx, configs); err != nil {
		t.Fatalf("list configs: %v", err)
	}
	existing := map[string]bool{}
	for _, o := range objs {
		switch o.(type) {
		case *v1.Policy, *v1.PolicyConfig:
			existing[o.GetName()] = true
		}
	}
	for i := range policies.Items {
		if p := &policies.Items[i]; !existing[p.Name] {
			p.ResourceVersion = ""
			out = append(out, p)
		}
	}
	for i := range configs.Items {
		cfg := &configs.Items[i]
		cfg.ResourceVersion = ""
		if !existing[cfg.Name] {
			out = append(out, cfg)
			continue
		}
		for j, o := range out {
			if _, ok := o.(*v1.PolicyConfig); ok && o.GetName() == cfg.Name {
				out[j] = cfg
			}
		}
	}
	return out
}

// Ceiling returns a workspace and a config binding, at allOf.default, a policy holding the rules,
// which are not validated, so a test can hold a value the webhook refuses.
func Ceiling(workspace string, rules v1.PolicyRules) []client.Object {
	return []client.Object{
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: workspace}},
		&v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: workspace + "-ceiling"}, Spec: v1.PolicySpec{Rules: rules}},
		&v1.PolicyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, workspace)},
			Spec: v1.PolicyConfigSpec{
				Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: workspace},
				AllOf:  &v1.PolicyBindings{Default: []string{workspace + "-ceiling"}},
			},
		},
	}
}
