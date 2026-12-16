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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newGrafanaSyncer() *GrafanaDatasourceSyncer {
	scheme := runtime.NewScheme()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			grafanaDatasourceGVR: "GrafanaDatasourceList",
		})
	return &GrafanaDatasourceSyncer{dynClient: dc, namespace: "monitoring"}
}

func newFakeGrafanaSyncer() *GrafanaDatasourceSyncer {
	scheme := runtime.NewScheme()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		grafanaDatasourceGVR: "GrafanaDatasourceList",
	})
	return &GrafanaDatasourceSyncer{
		dynClient:  dc,
		namespace:  "monitoring",
		crdReady:   true,
		crdChecked: true,
	}
}

func TestIsNoGrafanaCRD(t *testing.T) {
	assert.False(t, isNoGrafanaCRD(nil))
	assert.True(t, isNoGrafanaCRD(errors.New("no matches for kind GrafanaDatasource")))
	assert.True(t, isNoGrafanaCRD(errors.New("the server could not find the requested resource")))
	assert.False(t, isNoGrafanaCRD(errors.New("some other error")))
}

func TestBuildDatasource(t *testing.T) {
	s := &GrafanaDatasourceSyncer{namespace: "monitoring"}
	ds := s.buildDatasource("c1-prometheus", "prometheus", "http://x", "c1", "c1", nil)
	assert.Equal(t, "GrafanaDatasource", ds.GetKind())
	assert.Equal(t, "c1-prometheus", ds.GetName())
	assert.Equal(t, "monitoring", ds.GetNamespace())
}

func TestGrafanaSyncAndRemove(t *testing.T) {
	s := newGrafanaSyncer()
	ctx := context.Background()

	assert.True(t, s.ensureCRD(ctx))
	// cached path
	assert.True(t, s.ensureCRD(ctx))

	s.SyncClusterDatasources(ctx, "c1", "http://robust.local/", "")
	got, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotNil(t, got)

	// update path (apply again)
	s.SyncClusterDatasources(ctx, "c1", "http://robust.local/", "")

	s.RemoveClusterDatasources(ctx, "c1")
	_, err = s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.Error(t, err)
}

func TestApplyDatasourceCreate(t *testing.T) {
	s := newFakeGrafanaSyncer()
	ds := s.buildDatasource("c1-prometheus", "prometheus", "http://x", "c1", "c1", nil)
	err := s.applyDatasource(context.Background(), ds)
	assert.NoError(t, err)
	got, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(context.Background(), "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "c1-prometheus", got.GetName())
}

// A uid another data source holds is left to it: the chart's vmselect-<cluster> of
// grafana.dataClusters keeps uid c1, and only the robust-api JSON data source, of its own uid, is
// written.
func TestSyncClusterDatasourcesLeavesAUidAnotherDatasourceHolds(t *testing.T) {
	s := newFakeGrafanaSyncer()
	ctx := context.Background()
	chart := s.buildDatasource("vmselect-c1", "prometheus", "http://vmselect", "c1", "c1", nil)
	_, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Create(ctx, chart, metav1.CreateOptions{})
	assert.NoError(t, err)

	s.SyncClusterDatasources(ctx, "c1", "http://robust:8085", "")
	_, err = s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.Error(t, err, "a second data source with uid c1 was written")
	_, err = s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-robust-api", metav1.GetOptions{})
	assert.NoError(t, err)

	holder, err := s.uidHolder(ctx, "", "x")
	assert.NoError(t, err)
	assert.Empty(t, holder)

	// The data sources cannot be listed: nothing is written.
	failing := newFakeGrafanaSyncer()
	failing.dynClient.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "*",
		func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("apiserver down") })
	err = failing.applyDatasource(ctx, failing.buildDatasource("c2-prometheus", "prometheus", "http://x", "c2", "c2", nil))
	assert.ErrorContains(t, err, "list the data sources")
}

// The syncer writes and deletes only its own data sources, writes only on a change, takes over the
// uid from the dataplane-api data source at once, and sees a uid in spec.uid.
func TestSyncClusterDatasourcesTouchesOnlyItsOwnAndHandsOverAtOnce(t *testing.T) {
	ctx := context.Background()
	s := newFakeGrafanaSyncer()
	fake := s.dynClient.(*dynamicfake.FakeDynamicClient)
	resource := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring")
	create := func(obj *unstructured.Unstructured) {
		_, err := resource.Create(ctx, obj, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	// The dataplane-api data source of c1 does not hold the uid against the syncer.
	dp := s.buildDatasource("c1", "prometheus", "https://apiserver", "c1", "c1", nil)
	dp.SetLabels(map[string]string{labelDatasourceSource: datasourceSourceDP, "app.kubernetes.io/managed-by": "resource-manager"})
	create(dp)
	s.SyncClusterDatasources(ctx, "c1", "http://robust:8085", "")
	_, err := resource.Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err, "the syncer waited for the dataplane-api data source to go")

	// A second sync changes nothing: no update.
	fake.ClearActions()
	s.SyncClusterDatasources(ctx, "c1", "http://robust:8085", "")
	for _, a := range fake.Actions() {
		assert.NotEqual(t, "update", a.GetVerb(), "an unchanged data source was written again")
	}
	// A moved endpoint updates it, keeping what another controller set.
	own, err := resource.Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	own.SetAnnotations(map[string]string{"other": "kept"})
	_, err = resource.Update(ctx, own, metav1.UpdateOptions{})
	assert.NoError(t, err)
	s.SyncClusterDatasources(ctx, "c1", "http://robust-2:8085", "")
	own, err = resource.Get(ctx, "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	url, _, _ := unstructured.NestedString(own.Object, "spec", "datasource", "url")
	assert.Equal(t, "http://robust-2:8085/api/v1/vm-proxy", url)
	assert.Equal(t, "kept", own.GetAnnotations()["other"])
	fake.PrependReactor("update", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("conflict")
	})
	assert.ErrorContains(t, s.applyDatasource(ctx, s.buildDatasource("c1-prometheus", "prometheus", "http://robust-3", "c1", "c1", nil)), "update c1-prometheus")

	// A data source of the same name another writer made is neither rewritten nor deleted.
	foreign := s.buildDatasource("c2-prometheus", "prometheus", "http://hand-made", "c2", "c2-hand", nil)
	foreign.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "Helm"})
	create(foreign)
	s.SyncClusterDatasources(ctx, "c2", "http://robust:8085", "")
	got, err := resource.Get(ctx, "c2-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	url, _, _ = unstructured.NestedString(got.Object, "spec", "datasource", "url")
	assert.Equal(t, "http://hand-made", url)
	s.RemoveClusterDatasources(ctx, "c2")
	_, err = resource.Get(ctx, "c2-prometheus", metav1.GetOptions{})
	assert.NoError(t, err, "another writer's data source was deleted")
	_, err = resource.Get(ctx, "c2-robust-api", metav1.GetOptions{})
	assert.Error(t, err, "the syncer's own data source of c2 stayed")

	// A uid in spec.uid holds it.
	newer := s.buildDatasource("vmselect-c3", "prometheus", "http://vmselect", "c3", "", nil)
	newer.Object["spec"].(map[string]interface{})["uid"] = "c3"
	create(newer)
	s.SyncClusterDatasources(ctx, "c3", "http://robust:8085", "")
	_, err = resource.Get(ctx, "c3-prometheus", metav1.GetOptions{})
	assert.Error(t, err)
}

func TestSyncClusterDatasources(t *testing.T) {
	s := newFakeGrafanaSyncer()
	// Should create both prometheus and json-api datasources.
	s.SyncClusterDatasources(context.Background(), "c1", "http://robust:8085", "")
	list, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").List(context.Background(), metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Len(t, list.Items, 2)
}

func TestRemoveClusterDatasources(t *testing.T) {
	s := newFakeGrafanaSyncer()
	s.SyncClusterDatasources(context.Background(), "c1", "http://robust:8085", "")
	s.RemoveClusterDatasources(context.Background(), "c1")
	list, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").List(context.Background(), metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Empty(t, list.Items)
}

// datasourceTokenSecret returns the Secret a synced datasource reads its
// service token header from, or "" when it sends none.
func datasourceTokenSecret(t *testing.T, s *GrafanaDatasourceSyncer, name string) string {
	t.Helper()
	got, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(context.Background(), name, metav1.GetOptions{})
	assert.NoError(t, err)
	header, _, _ := unstructured.NestedString(got.Object, "spec", "datasource", "jsonData", "httpHeaderName1")
	value, _, _ := unstructured.NestedString(got.Object, "spec", "datasource", "secureJsonData", "httpHeaderValue1")
	valuesFrom, _, _ := unstructured.NestedSlice(got.Object, "spec", "valuesFrom")
	if header == "" && value == "" && len(valuesFrom) == 0 {
		return ""
	}
	assert.Equal(t, "X-Robust-Service-Token", header, name)
	assert.Equal(t, "${service-token}", value, name)
	assert.Len(t, valuesFrom, 1, name)
	ref := valuesFrom[0].(map[string]interface{})
	assert.Equal(t, "secureJsonData.httpHeaderValue1", ref["targetPath"], name)
	secretName, _, _ := unstructured.NestedString(ref, "valueFrom", "secretKeyRef", "name")
	key, _, _ := unstructured.NestedString(ref, "valueFrom", "secretKeyRef", "key")
	assert.Equal(t, "service-token", key, name)
	return secretName
}

func TestSyncClusterDatasourcesServiceToken(t *testing.T) {
	cases := []struct {
		name, global, ref, want string
	}{
		{"global token", "robust-service-token", "", "robust-service-token"},
		{"no token configured", "", "", ""},
		{"cluster token in the datasource namespace", "robust-service-token", "monitoring/c1-token", "c1-token"},
		{"cluster token elsewhere is not referenced", "robust-service-token", "primus-robust/c1-token", ""},
		{"malformed cluster token", "robust-service-token", "c1-token", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeGrafanaSyncer()
			s.tokenSecret = tc.global
			s.SyncClusterDatasources(context.Background(), "c1", "http://robust:8085", tc.ref)
			assert.Equal(t, tc.want, datasourceTokenSecret(t, s, "c1-prometheus"))
			assert.Equal(t, tc.want, datasourceTokenSecret(t, s, "c1-robust-api"))
		})
	}
}

func TestSyncClusterDatasourcesKeepsPrometheusSettings(t *testing.T) {
	s := newFakeGrafanaSyncer()
	s.tokenSecret = "robust-service-token"
	s.SyncClusterDatasources(context.Background(), "c1", "http://robust:8085", "")
	got, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(context.Background(), "c1-prometheus", metav1.GetOptions{})
	assert.NoError(t, err)
	interval, _, _ := unstructured.NestedString(got.Object, "spec", "datasource", "jsonData", "timeInterval")
	assert.Equal(t, "30s", interval)
}

func TestEnsureCRDCached(t *testing.T) {
	s := &GrafanaDatasourceSyncer{crdChecked: true, crdReady: true}
	assert.True(t, s.ensureCRD(context.Background()))

	s2 := &GrafanaDatasourceSyncer{crdChecked: true, crdReady: false}
	assert.False(t, s2.ensureCRD(context.Background()))
}
