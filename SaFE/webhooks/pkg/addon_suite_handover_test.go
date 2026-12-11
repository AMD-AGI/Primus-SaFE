/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
	assert.DeepEqual(t, resp.Warnings, []string{
		"service postgres on cluster c1 waits for Addon c1-postgres, which hands its release over; delete it to complete the handover"})
}

// failingClient fails a List of the given type and a Get of a Cluster, and serves everything else from objs.
func failingClient(t *testing.T, failList client.ObjectList, failClusterGet bool, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if failList != nil && fmt.Sprintf("%T", list) == fmt.Sprintf("%T", failList) {
				return errors.New("the apiserver is gone")
			}
			return c.List(ctx, list, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1.Cluster); ok && failClusterGet {
				return errors.New("the apiserver is gone")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}

func TestAddonSuiteValidatorReportsWhatItCannotReadAboutReleases(t *testing.T) {
	badSelector := anotherSuite(v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "edge", Operator: "Bogus", Values: []string{"true"}}}}}, "")
	for name, c := range map[string]struct {
		failList client.ObjectList
		objs     []client.Object
		want     string
	}{
		"addons":                       {failList: &v1.AddonList{}, want: "the apiserver is gone"},
		"suites":                       {failList: &v1.AddonSuiteList{}, want: "the apiserver is gone"},
		"another suite's bad selector": {objs: []client.Object{badSelector}, want: "clusters.selector"},
	} {
		t.Run(name, func(t *testing.T) {
			v := &AddonSuiteValidator{decoder: newDecoder(t), Client: failingClient(t, c.failList, false, c.objs...)}
			resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, suiteWithOwnNamespace(), nil))
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
}

func TestAddonValidatorReportsWhatItCannotReadAboutKeepRelease(t *testing.T) {
	old := onRelease(addonOn("e1-vk", "e1", nil), v1.DefaultDataplaneNamespace, "vk-log-puller")
	old.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
	updated := old.DeepCopy()
	updated.Annotations = nil
	bySelector := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"edge": "true"}}},
		Services: []v1.SuiteService{{Name: "vk-log-puller"}}}}
	v := &AddonValidator{decoder: newDecoder(t), Client: failingClient(t, nil, false, bySelector)}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, updated, old))
	assert.Assert(t, resp.Allowed, "a selector selects no cluster that does not exist: %v", resp.Result)

	for name, cl := range map[string]client.Client{
		"suites":  failingClient(t, &v1.AddonSuiteList{}, false),
		"cluster": failingClient(t, nil, true, bySelector),
	} {
		t.Run(name, func(t *testing.T) {
			v := &AddonValidator{decoder: newDecoder(t), Client: cl}
			resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, updated, old))
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, "the apiserver is gone"), "message %q", resp.Result.Message)
		})
	}
}

// checkKeepRelease is reached only for Addons outside a suite through Handle; called directly, it leaves out the
// Addon's own suite and a suite being deleted, neither of which waits for the release.
func TestCheckKeepReleaseLeavesOutTheOwnSuiteAndASuiteBeingDeleted(t *testing.T) {
	old := onRelease(addonOn("c1.dataplane.postgres", "c1", map[string]string{v1.AddonSuiteLabel: "dataplane"}), "pg-system", "postgres")
	old.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
	updated := old.DeepCopy()
	updated.Annotations = nil
	deleting := suiteWithOwnNamespace()
	deleting.Name = "other"
	now := metav1.Now()
	deleting.DeletionTimestamp, deleting.Finalizers = &now, []string{"test"}
	v := &AddonValidator{decoder: newDecoder(t),
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(suiteWithOwnNamespace(), deleting).Build()}
	assert.NilError(t, v.checkKeepRelease(context.Background(), old, updated))

	old.Labels = nil
	err := v.checkKeepRelease(context.Background(), old, updated)
	assert.ErrorContains(t, err, "over to AddonSuite dataplane, which waits for it")
}

func TestAddonValidatorKeepsKeepReleaseWhileASuiteWaits(t *testing.T) {
	handing := func(release string) *v1.Addon {
		a := onRelease(addonOn("c1-postgres", "c1", nil), release, "postgres")
		a.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
		return a
	}
	off := false
	disabled := suiteWithOwnNamespace()
	disabled.Spec.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c1", Services: []v1.SuiteServiceOverride{
		{Name: "postgres", Enabled: &off}, {Name: "telemetry-gateway", Enabled: &off}, {Name: "rdma-exporter", Enabled: &off}}}}
	cases := []struct {
		name   string
		suite  *v1.AddonSuite
		ns     string
		mutate func(a *v1.Addon)
		want   string
	}{
		{name: "remove it while the suite waits", suite: suiteWithOwnNamespace(), ns: "pg-system",
			mutate: func(a *v1.Addon) { delete(a.Annotations, v1.AddonKeepReleaseAnnotation) },
			want:   "Addon c1-postgres hands helm release pg-system/postgres over to AddonSuite dataplane, which waits for it"},
		{name: "set it to false while the suite waits", suite: suiteWithOwnNamespace(), ns: "pg-system",
			mutate: func(a *v1.Addon) { a.Annotations[v1.AddonKeepReleaseAnnotation] = "false" },
			want:   "primus-safe.addon.keep-release stays until the Addon is deleted"},
		{name: "change another annotation", suite: suiteWithOwnNamespace(), ns: "pg-system",
			mutate: func(a *v1.Addon) { a.Annotations["note"] = "x" }},
		{name: "remove it with no suite waiting", ns: "pg-system",
			mutate: func(a *v1.Addon) { delete(a.Annotations, v1.AddonKeepReleaseAnnotation) }},
		{name: "remove it when the suite installs another release", suite: suiteWithOwnNamespace(), ns: "default",
			mutate: func(a *v1.Addon) { delete(a.Annotations, v1.AddonKeepReleaseAnnotation) }},
		{name: "remove it when the suite disables the service there", suite: disabled, ns: "pg-system",
			mutate: func(a *v1.Addon) { delete(a.Annotations, v1.AddonKeepReleaseAnnotation) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(newScheme(t))
			if c.suite != nil {
				builder = builder.WithObjects(c.suite)
			}
			v := &AddonValidator{decoder: newDecoder(t), Client: builder.Build()}
			old := handing(c.ns)
			updated := old.DeepCopy()
			c.mutate(updated)
			resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, updated, old))
			if c.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
				return
			}
			assert.Assert(t, !resp.Allowed)
			assert.Assert(t, strings.Contains(resp.Result.Message, c.want), "message %q, want %q", resp.Result.Message, c.want)
		})
	}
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

// A service removed and added back in another namespace is refused while its Addon still runs the release in the old
// one, though the old spec no longer names the service; an Addon being deleted is waited for.
func TestAddonSuiteValidatorRefusesAServiceAddedBackInAnotherNamespace(t *testing.T) {
	removed := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "dataplane"}, Spec: validSuiteSpec()}
	removed.Spec.Services = removed.Spec.Services[1:]
	addon := releaseAddon("c1.dataplane.postgres", "c1", v1.DefaultDataplaneNamespace, "postgres",
		map[string]string{v1.AddonSuiteLabel: "dataplane"})

	resp := suiteValidator(t, addon).Handle(context.Background(), newRequest(t, admissionv1.Update, suiteWithOwnNamespace(), removed))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message,
		"service postgres on cluster c1 is installed in namespace primus-safe-dataplane by Addon c1.dataplane.postgres and cannot move to pg-system"),
		resp.Result.Message)

	going := addon.DeepCopy()
	now := metav1.Now()
	going.DeletionTimestamp, going.Finalizers = &now, []string{v1.AddonFinalizer}
	resp = suiteValidator(t, going).Handle(context.Background(), newRequest(t, admissionv1.Update, suiteWithOwnNamespace(), removed))
	assert.Assert(t, resp.Allowed, "%v", resp.Result)
}
