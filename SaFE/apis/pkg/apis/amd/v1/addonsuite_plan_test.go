/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func suiteServices(deps map[string][]string) []SuiteService {
	var out []SuiteService
	for name, ds := range deps {
		out = append(out, SuiteService{Name: name, DependsOn: ds})
	}
	return out
}

func TestSuiteLayers(t *testing.T) {
	layers, err := SuiteLayers(suiteServices(map[string][]string{
		"postgres":          nil,
		"opensearch":        nil,
		"victoriametrics":   nil,
		"telemetry-gateway": {"postgres", "victoriametrics", "opensearch"},
		"fault-manager":     {"postgres"},
		"device-exporter":   {"telemetry-gateway"},
		"observability-web": {"device-exporter", "postgres"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"opensearch", "postgres", "victoriametrics"},
		{"fault-manager", "telemetry-gateway"},
		{"device-exporter"},
		{"observability-web"},
	}
	if !reflect.DeepEqual(layers, want) {
		t.Fatalf("got %v, want %v", layers, want)
	}
}

func TestSuiteLayersRejects(t *testing.T) {
	cases := []struct {
		name string
		deps map[string][]string
		want string
	}{
		{name: "self", deps: map[string][]string{"a": {"a"}}, want: "depends on itself"},
		{name: "unknown", deps: map[string][]string{"a": {"b"}}, want: "not a service of the suite"},
		{name: "cycle", deps: map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"a"}}, want: "cycle"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := SuiteLayers(suiteServices(c.deps))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

func TestSuiteOverrides(t *testing.T) {
	off, on := false, true
	spec := &AddonSuiteSpec{
		Params: map[string]string{"retention": "30", "storageClass": "ceph"},
		Services: []SuiteService{
			{Name: "rdma-exporter"},
			{Name: "debug", Enabled: &off},
		},
		ClusterOverrides: []SuiteClusterOverride{{
			Cluster:  "c1",
			Params:   map[string]string{"storageClass": "rbd"},
			Services: []SuiteServiceOverride{{Name: "rdma-exporter", Enabled: &off}, {Name: "debug", Enabled: &on}},
		}},
	}
	if spec.EnabledOn(spec.Service("rdma-exporter"), "c1") || !spec.EnabledOn(spec.Service("rdma-exporter"), "c2") {
		t.Fatal("the cluster override of rdma-exporter was not applied")
	}
	if !spec.EnabledOn(spec.Service("debug"), "c1") || spec.EnabledOn(spec.Service("debug"), "c2") {
		t.Fatal("the cluster override of debug was not applied")
	}
	if got := spec.ParamsFor("c1"); got["storageClass"] != "rbd" || got["retention"] != "30" {
		t.Fatalf("params for c1: %v", got)
	}
	if got := spec.ParamsFor("c2"); got["storageClass"] != "ceph" {
		t.Fatalf("params for c2: %v", got)
	}
	if spec.ParamsFor("c1"); spec.Params["storageClass"] != "ceph" {
		t.Fatal("ParamsFor changed spec.params")
	}
	if spec.TargetNamespace() != DefaultDataplaneNamespace || spec.MaxParallel() != DefaultSuiteMaxParallelServices {
		t.Fatal("defaults")
	}
}

func TestServiceNamespace(t *testing.T) {
	own := &SuiteService{Name: "lws", Namespace: "lws-system"}
	plain := &SuiteService{Name: "postgres"}
	spec := &AddonSuiteSpec{}
	if spec.ServiceNamespace(own) != "lws-system" || spec.ServiceNamespace(plain) != DefaultDataplaneNamespace ||
		spec.ServiceNamespace(nil) != DefaultDataplaneNamespace {
		t.Fatal("namespaces in the default suite namespace")
	}
	spec.Namespace = "platform"
	if spec.ServiceNamespace(own) != "lws-system" || spec.ServiceNamespace(plain) != "platform" {
		t.Fatal("namespaces in a suite namespace")
	}
}

func TestParseSuitePurgeData(t *testing.T) {
	got, err := ParseSuitePurgeData(" c1/postgres, c2/opensearch ,")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]bool{"c1/postgres": true, "c2/opensearch": true}) {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"postgres", "c1/", "/postgres", "c1/a/b"} {
		if _, err := ParseSuitePurgeData(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	s := &AddonSuite{}
	s.Annotations = map[string]string{AddonSuitePurgeDataAnnotation: "c1/postgres"}
	if !s.PurgesData("c1", "postgres") || s.PurgesData("c2", "postgres") {
		t.Fatal("PurgesData does not follow the annotation")
	}
	s.Annotations[AddonSuitePurgeDataAnnotation] = "broken"
	if s.PurgesData("c1", "postgres") {
		t.Fatal("a value that does not parse purged data")
	}
}

func TestSuiteClusterSelectorSelects(t *testing.T) {
	byName := &SuiteClusterSelector{Names: []string{"c1", "c2"}}
	byLabels := &SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"dataplane": "true"}}}
	for _, tc := range []struct {
		sel    *SuiteClusterSelector
		name   string
		labels map[string]string
		want   bool
	}{
		{byName, "c1", nil, true},
		{byName, "c3", map[string]string{"dataplane": "true"}, false},
		{byLabels, "c3", map[string]string{"dataplane": "true"}, true},
		{byLabels, "c1", nil, false},
	} {
		got, err := tc.sel.Selects(tc.name, tc.labels)
		if err != nil || got != tc.want {
			t.Errorf("%+v selects %s with labels %v: %v, %v; want %v", tc.sel, tc.name, tc.labels, got, err, tc.want)
		}
	}
	bad := &SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "dataplane", Operator: "Bogus", Values: []string{"true"}}}}}
	if _, err := bad.Selects("c1", map[string]string{"dataplane": "true"}); err == nil {
		t.Fatal("an invalid selector was not an error")
	}
}
