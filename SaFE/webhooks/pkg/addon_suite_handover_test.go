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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// suiteWithOwnNamespace is the valid suite with postgres in a namespace of its own.
func suiteWithOwnNamespace() *v1.AddonSuite {
	suite := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	suite.Spec.Services[0].Namespace = "pg-system"
	return suite
}

func TestAddonSuiteValidatorChecksAServiceInItsOwnNamespace(t *testing.T) {
	vm := v1.SuiteService{Name: "postgres", Namespace: "pg-system", Chart: v1.SuiteChart{URL: "oci://r/pg", Version: "2.0.0"}}
	cases := []struct {
		name string
		objs []client.Object
		want string
	}{
		{name: "a default Addon drives the release in the service's namespace",
			objs: []client.Object{releaseAddon("c1-postgres", "c1", "pg-system", "postgres", nil)},
			want: "service postgres on cluster c1 would drive helm release pg-system/postgres, which Addon c1-postgres drives"},
		{name: "another suite puts its service in the same namespace",
			objs: []client.Object{anotherSuite(v1.SuiteClusterSelector{Names: []string{"c2"}}, "robust-dp", vm)},
			want: "helm release pg-system/postgres, which AddonSuite other drives"},
		{name: "the suite's namespace is free, but not the service's",
			objs: []client.Object{releaseAddon("c2-postgres", "c2", "pg-system", "postgres", nil),
				releaseAddon("c1-victoriametrics-elsewhere", "c1", "pg-system", "victoriametrics", nil)},
			want: "which Addon c2-postgres drives"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := suiteValidator(t, c.objs...).Handle(context.Background(), newRequest(t, admissionv1.Create, suiteWithOwnNamespace(), nil))
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}

	free := releaseAddon("c1-postgres", "c1", v1.DefaultDataplaneNamespace, "postgres", nil)
	resp := suiteValidator(t, free).Handle(context.Background(), newRequest(t, admissionv1.Create, suiteWithOwnNamespace(), nil))
	assert.Assert(t, resp.Allowed, "postgres no longer installs into the suite's namespace: %v", resp.Result)
}

func TestAddonSuiteValidatorKeepsAServiceInItsNamespace(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *v1.AddonSuite)
		want   string
	}{
		{name: "move a service to another namespace", mutate: func(s *v1.AddonSuite) { s.Spec.Services[0].Namespace = "db" },
			want: "service postgres is installed in namespace pg-system and cannot move to db"},
		{name: "drop a service's own namespace", mutate: func(s *v1.AddonSuite) { s.Spec.Services[0].Namespace = "" },
			want: "cannot move to primus-safe-dataplane"},
		{name: "give a service a namespace of its own", mutate: func(s *v1.AddonSuite) { s.Spec.Services[1].Namespace = "vm" },
			want: "service victoriametrics is installed in namespace primus-safe-dataplane and cannot move to vm"},
		{name: "name the suite's namespace explicitly", mutate: func(s *v1.AddonSuite) {
			s.Spec.Services[1].Namespace = v1.DefaultDataplaneNamespace
		}},
		{name: "upgrade a service", mutate: func(s *v1.AddonSuite) { s.Spec.Services[0].Chart.Version = "1.0.1" }},
		{name: "add a service with a namespace of its own", mutate: func(s *v1.AddonSuite) {
			s.Spec.Services = append(s.Spec.Services, v1.SuiteService{Name: "lws", Namespace: "lws-system",
				Chart: v1.SuiteChart{URL: "oci://r/lws", Version: "v0.8.0"}})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old := suiteWithOwnNamespace()
			updated := old.DeepCopy()
			c.mutate(updated)
			resp := suiteValidator(t).Handle(context.Background(), newRequest(t, admissionv1.Update, updated, old))
			if c.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
				return
			}
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
}

func TestAddonSuiteValidatorLetsAReleaseBeHandedOver(t *testing.T) {
	holder := releaseAddon("c1-postgres", "c1", "pg-system", "postgres", nil)
	resp := suiteValidator(t, holder).Handle(context.Background(), newRequest(t, admissionv1.Create, suiteWithOwnNamespace(), nil))
	assert.Assert(t, !resp.Allowed, "an Addon that keeps its release blocks the suite")

	holder.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
	resp = suiteValidator(t, holder).Handle(context.Background(), newRequest(t, admissionv1.Create, suiteWithOwnNamespace(), nil))
	assert.Assert(t, resp.Allowed, "an Addon handing its release over does not: %v", resp.Result)
}

func TestAddonValidatorKeepsAServicesOwnNamespace(t *testing.T) {
	v := &AddonValidator{decoder: newDecoder(t),
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(suiteWithOwnNamespace()).Build()}
	onto := onRelease(addonOn("c1-postgres", "c1", nil), "pg-system", "postgres")
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, onto, nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message,
		"Addon c1-postgres would drive helm release pg-system/postgres on cluster c1, which AddonSuite dataplane installs"),
		"message %q", resp.Result.Message)

	suiteNamespace := onRelease(addonOn("c1-postgres", "c1", nil), v1.DefaultDataplaneNamespace, "postgres")
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, suiteNamespace, nil))
	assert.Assert(t, resp.Allowed, "%v", resp.Result)
}
