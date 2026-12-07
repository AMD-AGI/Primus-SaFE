/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func releaseObject(kind, name string) *resource.Info {
	return &resource.Info{
		Name:    name,
		Mapping: &meta.RESTMapping{GroupVersionKind: schema.GroupVersionKind{Kind: kind}},
	}
}

// notReady reports the named objects as not ready, and records what it was asked about.
type notReady struct {
	names map[string]bool
	err   error
	// errs answers the named objects with an error, as helm's checker does for some states.
	errs  map[string]error
	asked []string
}

func (c *notReady) IsReady(_ context.Context, info *resource.Info) (bool, error) {
	c.asked = append(c.asked, resourceKind(info)+"/"+info.Name)
	if c.err != nil {
		return false, c.err
	}
	if err := c.errs[info.Name]; err != nil {
		return false, err
	}
	return !c.names[info.Name], nil
}

func TestWantedKinds(t *testing.T) {
	byDefault := wantedKinds(nil)
	for _, kind := range []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "Job"} {
		assert.True(t, byDefault[kind], "%s is waited for by default", kind)
	}
	assert.False(t, byDefault["CustomResourceDefinition"], "CRDs are waited for only when the service asks")
	assert.False(t, byDefault["Service"], "a Service is not waited for")

	assert.Equal(t, map[string]bool{"CustomResourceDefinition": true}, wantedKinds([]v1.SuiteWaitTarget{v1.SuiteWaitCRDs}))
	assert.Equal(t, map[string]bool{"Pod": true}, wantedKinds([]v1.SuiteWaitTarget{v1.SuiteWaitPods}))
}

func TestFirstNotReady(t *testing.T) {
	resources := []*resource.Info{
		releaseObject("ConfigMap", "vm-config"),
		releaseObject("Deployment", "vmselect"),
		releaseObject("Job", "migrate"),
		releaseObject("CustomResourceDefinition", "vmclusters.operator.victoriametrics.com"),
	}

	checker := &notReady{}
	reason, err := firstNotReady(context.Background(), checker, resources, wantedKinds(nil))
	require.NoError(t, err)
	assert.Empty(t, reason)
	assert.Equal(t, []string{"Deployment/vmselect", "Job/migrate"}, checker.asked,
		"only the objects of a waited kind are checked, the ConfigMap and the CRD are not")

	checker = &notReady{names: map[string]bool{"migrate": true}}
	reason, err = firstNotReady(context.Background(), checker, resources, wantedKinds(nil))
	require.NoError(t, err)
	assert.Equal(t, "job migrate is not ready", reason, "a migration Job that never succeeds holds the service")

	checker = &notReady{names: map[string]bool{"vmclusters.operator.victoriametrics.com": true}}
	reason, err = firstNotReady(context.Background(), checker, resources,
		wantedKinds([]v1.SuiteWaitTarget{v1.SuiteWaitCRDs}))
	require.NoError(t, err)
	assert.Equal(t, "customresourcedefinition vmclusters.operator.victoriametrics.com is not ready", reason)

	checker = &notReady{err: errors.New("cannot read the cluster")}
	_, err = firstNotReady(context.Background(), checker, resources, wantedKinds(nil))
	assert.Error(t, err, "a cluster that cannot be read is an error, not an unready service")
}

func TestFirstNotReadyTellsObjectStatesFromReadErrors(t *testing.T) {
	gone := func(resource, name string) error {
		return apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: resource}, name)
	}
	resources := []*resource.Info{releaseObject("Job", "migrate"), releaseObject("Deployment", "vmselect")}
	cases := []struct {
		name string
		errs map[string]error
		want string
	}{
		{name: "a Job removed after it finished counts as done",
			errs: map[string]error{"migrate": gone("jobs", "migrate")}},
		{name: "a Job past its backoff limit is a reason, not a cluster error",
			errs: map[string]error{"migrate": errors.New("job is failed: ns/migrate")},
			want: "job migrate failed: job is failed: ns/migrate"},
		{name: "any other object that is gone is missing",
			errs: map[string]error{"vmselect": gone("deployments", "vmselect")},
			want: "deployment vmselect is missing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason, err := firstNotReady(context.Background(), &notReady{errs: c.errs}, resources, wantedKinds(nil))
			require.NoError(t, err)
			assert.Equal(t, c.want, reason)
		})
	}
	_, err := firstNotReady(context.Background(), &notReady{errs: map[string]error{"vmselect": errors.New("dial tcp: i/o timeout")}},
		resources, wantedKinds(nil))
	assert.EqualError(t, err, "dial tcp: i/o timeout", "reading a workload that fails is still an error")
}

func TestResourceKind(t *testing.T) {
	assert.Equal(t, "Pod", resourceKind(releaseObject("Pod", "vm-0")))

	withoutMapping := &resource.Info{Name: "vm-0", Object: &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
	}}}
	assert.Equal(t, "Pod", resourceKind(withoutMapping))
	assert.Empty(t, resourceKind(&resource.Info{Name: "vm-0"}))
}
