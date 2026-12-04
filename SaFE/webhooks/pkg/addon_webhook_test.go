/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"strings"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func addonOn(name, cluster string, labels map[string]string) *v1.Addon {
	return &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: v1.AddonSpec{Cluster: &corev1.ObjectReference{Name: cluster}}}
}

func onRelease(addon *v1.Addon, namespace, release string) *v1.Addon {
	addon.Spec.AddonSource.HelmRepository = &v1.HelmRepository{ReleaseName: release, Namespace: namespace}
	return addon
}

func TestAddonValidatorKeepsSuiteNames(t *testing.T) {
	byName := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	bySelector := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"edge": "true"}}},
		Services: []v1.SuiteService{{Name: "vk-log-puller"}},
	}}
	edge := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "e1", Labels: map[string]string{"edge": "true"}}}
	plain := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "e2"}}
	v := &AddonValidator{decoder: newDecoder(t),
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(byName, bySelector, edge, plain).Build()}

	cases := []struct {
		name  string
		addon *v1.Addon
		want  string
	}{
		{name: "a suite name on a selected cluster", addon: addonOn("c1.dataplane.postgres", "c1", nil),
			want: "is the name AddonSuite dataplane generates for service postgres on cluster c1"},
		{name: "a suite name on a cluster selected by labels", addon: addonOn("e1.edge.vk-log-puller", "e1", nil),
			want: "AddonSuite edge generates"},
		{name: "the suite's own Addon", addon: addonOn("c1.dataplane.postgres", "c1", map[string]string{v1.AddonSuiteLabel: "dataplane"})},
		{name: "a cluster the suite does not select", addon: addonOn("c3.dataplane.postgres", "c3", nil)},
		{name: "a cluster the selector does not match", addon: addonOn("e2.edge.vk-log-puller", "e2", nil)},
		{name: "a default Addon of the same component", addon: addonOn("c1-postgres", "c1", nil)},
		{name: "another name on a suite's release", addon: onRelease(addonOn("c1-foo", "c1", nil), v1.DefaultDataplaneNamespace, "postgres"),
			want: "Addon c1-foo would drive helm release primus-safe-dataplane/postgres on cluster c1, which AddonSuite dataplane installs"},
		{name: "a suite's release on a cluster selected by labels", addon: onRelease(addonOn("e1-puller", "e1", nil), v1.DefaultDataplaneNamespace, "vk-log-puller"),
			want: "which AddonSuite edge installs"},
		{name: "the same release name in another namespace", addon: onRelease(addonOn("c1-foo", "c1", nil), "", "postgres")},
		{name: "a suite's release on a cluster it does not select", addon: onRelease(addonOn("c3-foo", "c3", nil), v1.DefaultDataplaneNamespace, "postgres")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, c.addon, nil))
			if c.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
				return
			}
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, addonOn("c1.dataplane.postgres", "c1", nil), nil))
	assert.Assert(t, resp.Allowed, "only creation is checked; names cannot change")
}
