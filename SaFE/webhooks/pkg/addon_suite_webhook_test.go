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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

func TestAddonSuiteValidatorHandle(t *testing.T) {
	v := &AddonSuiteValidator{decoder: newDecoder(t)}
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	assert.Assert(t, v.Handle(context.Background(), newRequest(t, admissionv1.Create, suite, nil)).Allowed)

	suite.Spec.Services[0].DependsOn = []string{"postgres"}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, suite, suite))
	assert.Assert(t, !resp.Allowed)

	assert.Assert(t, v.Handle(context.Background(), newRequest(t, admissionv1.Delete, suite, nil)).Allowed)
}
