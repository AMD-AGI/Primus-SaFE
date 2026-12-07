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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func validSuiteSpec() v1.AddonSuiteSpec {
	return v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Names: []string{"c1", "c2"}},
		Services: []v1.SuiteService{
			{Name: "postgres", Chart: v1.SuiteChart{URL: "oci://r/postgres", Version: "1.0.0"}},
			{Name: "victoriametrics", Chart: v1.SuiteChart{URL: "oci://r/vm", Version: "1.0.0"},
				Values: "retention: {{ .params.retention }}d\ncluster: {{ .cluster.name }}\n"},
			{Name: "telemetry-gateway", Chart: v1.SuiteChart{URL: "oci://r/tg", Version: "1.0.0"},
				DependsOn: []string{"postgres", "victoriametrics"}},
			{Name: "rdma-exporter", Chart: v1.SuiteChart{URL: "oci://r/rdma", Version: "1.0.0"},
				DependsOn: []string{"telemetry-gateway"}},
		},
	}
}

func TestValidateAddonSuiteSpec(t *testing.T) {
	off := false
	cases := []struct {
		name   string
		mutate func(s *v1.AddonSuiteSpec)
		want   string
	}{
		{name: "valid", mutate: func(s *v1.AddonSuiteSpec) {}},
		{name: "a leaf disabled on one cluster", mutate: func(s *v1.AddonSuiteSpec) {
			s.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c1",
				Services: []v1.SuiteServiceOverride{{Name: "rdma-exporter", Enabled: &off}}}}
		}},
		{name: "unknown dependency", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[2].DependsOn = append(s.Services[2].DependsOn, "opensearch")
		}, want: "not a service of the suite"},
		{name: "cycle", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[0].DependsOn = []string{"rdma-exporter"}
		}, want: "cycle"},
		{name: "depends on a disabled service", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[0].Enabled = &off
		}, want: "telemetry-gateway depends on postgres, which is disabled"},
		{name: "depends on a service disabled on one cluster", mutate: func(s *v1.AddonSuiteSpec) {
			s.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c2",
				Services: []v1.SuiteServiceOverride{{Name: "victoriametrics", Enabled: &off}}}}
		}, want: "disabled on cluster c2"},
		{name: "override of an unknown service", mutate: func(s *v1.AddonSuiteSpec) {
			s.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c1",
				Services: []v1.SuiteServiceOverride{{Name: "grafana"}}}}
		}, want: "grafana is not a service of the suite"},
		{name: "override of a cluster that is not selected", mutate: func(s *v1.AddonSuiteSpec) {
			s.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c9"}}
		}, want: "c9 is not in clusters.names"},
		{name: "broken values template", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[1].Values = "retention: {{ .params.retention }"
		}, want: "values of victoriametrics"},
		{name: "values templates with the functions resource-manager renders with", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[1].Values = "url: {{ .params.endpoint | quote }}\nlabels: {{ toYaml .params | nindent 2 }}\n"
		}},
		{name: "a values template reading the environment", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[1].Values = "password: {{ env \"DB_PASSWORD\" }}"
		}, want: `function "env" not defined`},
		{name: "jobs", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[0].Jobs = []v1.SuiteJob{{Name: "migrate", Image: "i", RunOn: []v1.SuiteJobTrigger{v1.SuiteJobOnInstall}}}
		}, want: "jobs are not supported yet"},
		{name: "checks", mutate: func(s *v1.AddonSuiteSpec) {
			s.Services[0].Checks = &v1.SuiteChecks{StorageClass: "rbd"}
		}, want: "checks are not supported yet"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := validSuiteSpec()
			c.mutate(&spec)
			err := validateAddonSuiteSpec(&spec)
			if c.want == "" {
				assert.NilError(t, err)
				return
			}
			assert.Assert(t, err != nil && strings.Contains(err.Error(), c.want), "err = %v, want %q", err, c.want)
		})
	}
}

func suiteValidator(t *testing.T, objs ...client.Object) *AddonSuiteValidator {
	return &AddonSuiteValidator{decoder: newDecoder(t),
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()}
}

func TestAddonSuiteValidatorHandle(t *testing.T) {
	v := suiteValidator(t)
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	assert.Assert(t, v.Handle(context.Background(), newRequest(t, admissionv1.Create, suite, nil)).Allowed)

	suite.Spec.Services[0].DependsOn = []string{"postgres"}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, suite, suite))
	assert.Assert(t, !resp.Allowed)

	assert.Assert(t, v.Handle(context.Background(), newRequest(t, admissionv1.Delete, suite, nil)).Allowed)
}

func TestAddonSuiteValidatorRejects(t *testing.T) {
	foreign := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c2.dataplane.victoriametrics"}}
	// Suite "data" with service "plane-postgres" and suite "dataplane" with "postgres" share a template name.
	otherTemplate := &v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: "dataplane-postgres.1.0.0",
		Labels: map[string]string{v1.AddonSuiteLabel: "data"}}}
	cases := []struct {
		name   string
		objs   []client.Object
		mutate func(s *v1.AddonSuite)
		want   string
	}{
		{name: "name is not a label value", mutate: func(s *v1.AddonSuite) { s.Name = strings.Repeat("a", 64) }, want: "label value"},
		{name: "purge entry not cluster/service", mutate: func(s *v1.AddonSuite) {
			s.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "postgres"}
		}, want: "is not <cluster>/<service>"},
		{name: "purge entry for an unknown service", mutate: func(s *v1.AddonSuite) {
			s.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/redis"}
		}, want: "redis is not a service of the suite"},
		{name: "generated Addon name taken by an Addon made by hand", objs: []client.Object{foreign},
			want: "would generate Addon c2.dataplane.victoriametrics, which already exists and was not generated by a suite"},
		{name: "generated template name taken by another suite", objs: []client.Object{otherTemplate},
			want: "would generate AddonTemplate dataplane-postgres.1.0.0, which already belongs to AddonSuite data"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
			if c.mutate != nil {
				c.mutate(suite)
			}
			resp := suiteValidator(t, c.objs...).Handle(context.Background(), newRequest(t, admissionv1.Create, suite, nil))
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
}

func TestAddonSuiteValidatorAllows(t *testing.T) {
	own := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1.dataplane.postgres", Labels: map[string]string{v1.AddonSuiteLabel: "dataplane"}}}
	ownTemplate := &v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: "dataplane-postgres.1.0.0",
		Labels: map[string]string{v1.AddonSuiteLabel: "dataplane"}}}
	// A default component of the same name no longer collides: default Addons are <cluster>-<component>.
	defaultAddon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1-postgres"}}
	otherSuite := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1.other.postgres", Labels: map[string]string{v1.AddonSuiteLabel: "other"}}}
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane",
		Annotations: map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres"}}, Spec: validSuiteSpec()}
	resp := suiteValidator(t, own, ownTemplate, defaultAddon, otherSuite).Handle(context.Background(), newRequest(t, admissionv1.Update, suite, suite))
	assert.Assert(t, resp.Allowed, "its own objects, a default Addon and another suite's Addon do not collide: %v", resp.Result)
}

func releaseAddon(name, cluster, namespace, release string, labels map[string]string) *v1.Addon {
	return &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: v1.AddonSpec{
		Cluster:     &corev1.ObjectReference{Name: cluster},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: release, Namespace: namespace}},
	}}
}

func anotherSuite(clusters v1.SuiteClusterSelector, namespace string, services ...v1.SuiteService) *v1.AddonSuite {
	return &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec: v1.AddonSuiteSpec{Clusters: clusters, Namespace: namespace, Services: services}}
}

func TestAddonSuiteValidatorRejectsSharedReleases(t *testing.T) {
	ns := v1.DefaultDataplaneNamespace
	vm := v1.SuiteService{Name: "victoriametrics", Chart: v1.SuiteChart{URL: "oci://r/vm", Version: "2.0.0"}}
	labelled := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2", Labels: map[string]string{"dataplane": "true"}}}
	cases := []struct {
		name string
		objs []client.Object
		want string
	}{
		{name: "another suite selects the same release by name",
			objs: []client.Object{anotherSuite(v1.SuiteClusterSelector{Names: []string{"c2", "c3"}}, "", vm)},
			want: "service victoriametrics on cluster c2 would drive helm release primus-safe-dataplane/victoriametrics, which AddonSuite other drives"},
		{name: "another suite selects the same release by labels",
			objs: []client.Object{labelled, anotherSuite(v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"dataplane": "true"}}}, ns, vm)},
			want: "which AddonSuite other drives"},
		{name: "another suite's Addon drives the release",
			objs: []client.Object{releaseAddon("c1.other.postgres", "c1", ns, "postgres", map[string]string{v1.AddonSuiteLabel: "other"})},
			want: "service postgres on cluster c1 would drive helm release primus-safe-dataplane/postgres, which Addon c1.other.postgres of AddonSuite other drives"},
		{name: "a default Addon drives the release",
			objs: []client.Object{releaseAddon("c2-postgres", "c2", ns, "postgres", nil)},
			want: "which Addon c2-postgres drives"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
			resp := suiteValidator(t, c.objs...).Handle(context.Background(), newRequest(t, admissionv1.Create, suite, nil))
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
}

func TestAddonSuiteValidatorAllowsSeparateReleases(t *testing.T) {
	off := false
	ns := v1.DefaultDataplaneNamespace
	vm := v1.SuiteService{Name: "victoriametrics", Chart: v1.SuiteChart{URL: "oci://r/vm", Version: "2.0.0"}}
	disabledOnC1 := anotherSuite(v1.SuiteClusterSelector{Names: []string{"c1"}}, "", vm)
	disabledOnC1.Spec.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c1",
		Services: []v1.SuiteServiceOverride{{Name: "victoriametrics", Enabled: &off}}}}
	cases := map[string][]client.Object{
		"another namespace":            {anotherSuite(v1.SuiteClusterSelector{Names: []string{"c1"}}, "robust-dp", vm)},
		"another cluster":              {anotherSuite(v1.SuiteClusterSelector{Names: []string{"c9"}}, "", vm)},
		"disabled where they overlap":  {disabledOnC1},
		"its own Addon":                {releaseAddon("c1.dataplane.postgres", "c1", ns, "postgres", map[string]string{v1.AddonSuiteLabel: "dataplane"})},
		"a default Addon elsewhere":    {releaseAddon("c1-postgres", "c1", "", "postgres", nil)},
		"an Addon without helm source": {&v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1-x"}, Spec: v1.AddonSpec{Cluster: &corev1.ObjectReference{Name: "c1"}}}},
	}
	for name, objs := range cases {
		t.Run(name, func(t *testing.T) {
			suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
			resp := suiteValidator(t, objs...).Handle(context.Background(), newRequest(t, admissionv1.Update, suite, suite))
			assert.Assert(t, resp.Allowed, "%v", resp.Result)
		})
	}
}

func TestAddonSuiteValidatorChecksCollisionsOnlyWhenTheSpecChanges(t *testing.T) {
	// The suite was accepted; since then a default Addon took one of its releases.
	taken := releaseAddon("c2-postgres", "c2", v1.DefaultDataplaneNamespace, "postgres", nil)
	v := suiteValidator(t, taken)
	old := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	annotated := old.DeepCopy()
	annotated.Annotations = map[string]string{v1.AddonSuiteRetryAnnotation: "c1"}
	annotated.Finalizers = []string{v1.AddonSuiteFinalizer}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, annotated, old))
	assert.Assert(t, resp.Allowed, "annotations and finalizers alone are not checked again: %v", resp.Result)

	changed := annotated.DeepCopy()
	changed.Spec.Services[0].Chart.Version = "1.1.0"
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, changed, annotated))
	assert.Assert(t, !resp.Allowed, "a spec change is checked")
	assert.Assert(t, strings.Contains(resp.Result.Message, "which Addon c2-postgres drives"), resp.Result.Message)

	broken := annotated.DeepCopy()
	broken.Annotations[v1.AddonSuitePurgeDataAnnotation] = "postgres"
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, broken, annotated))
	assert.Assert(t, !resp.Allowed, "the annotations themselves are still validated")
}

func TestAddonSuiteValidatorKeepsAChartPerVersion(t *testing.T) {
	installed := &v1.AddonTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "dataplane-postgres.1.0.0", Labels: map[string]string{v1.AddonSuiteLabel: "dataplane"}},
		Spec:       v1.AddonTemplateSpec{URL: "oci://r/postgres", Version: "1.0.0"},
	}
	old := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	resp := suiteValidator(t, installed).Handle(context.Background(), newRequest(t, admissionv1.Create, old, nil))
	assert.Assert(t, resp.Allowed, "the same url under the same version: %v", resp.Result)

	forked := old.DeepCopy()
	forked.Spec.Services[0].Chart.URL = "oci://r/postgres-fork"
	resp = suiteValidator(t, installed).Handle(context.Background(), newRequest(t, admissionv1.Update, forked, old))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "a new chart url needs a new version"),
		"message %q", resp.Result.Message)

	upgraded := forked.DeepCopy()
	upgraded.Spec.Services[0].Chart.Version = "1.1.0"
	resp = suiteValidator(t, installed).Handle(context.Background(), newRequest(t, admissionv1.Update, upgraded, old))
	assert.Assert(t, resp.Allowed, "a new url under a new version is an upgrade: %v", resp.Result)
}

func TestAddonSuiteValidatorWarnsForSelectorMisses(t *testing.T) {
	matched := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Labels: map[string]string{"dataplane": "true"}}}
	unmatched := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2"}}
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	suite.Spec.Clusters = v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"dataplane": "true"}}}
	suite.Spec.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c1"}, {Cluster: "c2"}}
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c2", "c1"}}
	resp := suiteValidator(t, matched, unmatched).Handle(context.Background(), newRequest(t, admissionv1.Create, suite, nil))
	assert.Assert(t, resp.Allowed)
	assert.DeepEqual(t, resp.Warnings, []string{
		"clusterOverrides: cluster c2 is not matched by the selector now",
		"rollout.order: cluster c2 is not matched by the selector now",
	})
}
