/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/agiledragon/gomonkey/v2"
	testifyassert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	helmtime "helm.sh/helm/v3/pkg/time"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func newAddonController(t *testing.T, objs ...client.Object) *AddonController {
	t.Helper()
	scheme, err := genMockScheme()
	assert.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Addon{}).
		WithObjects(objs...).
		Build()
	return &AddonController{Client: cl}
}

func TestAddonTemplateReconcileEarlyReturns(t *testing.T) {
	scheme, err := genMockScheme()
	assert.NoError(t, err)
	tmplEmptyURL := &v1.AddonTemplate{ObjectMeta: metav1.ObjectMeta{Name: "t-empty"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1.AddonTemplate{}).WithObjects(tmplEmptyURL).Build()
	r := &AddonTemplateController{Client: cl}
	ctx := context.Background()

	// not found -> no error
	_, err = r.Reconcile(ctx, ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "missing"}})
	assert.NoError(t, err)

	// empty URL -> short-circuit
	_, err = r.Reconcile(ctx, ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "t-empty"}})
	assert.NoError(t, err)
}

func TestReplaceValuesNested(t *testing.T) {
	values := map[string]interface{}{
		"a": "override",
		"nested": map[string]interface{}{
			"x": 1,
		},
	}
	base := map[string]interface{}{
		"a": "base",
		"b": "added",
		"nested": map[string]interface{}{
			"x": 99,
			"y": 2,
		},
	}
	out := replaceValues(values, base)
	assert.Equal(t, "override", out["a"])
	assert.Equal(t, "added", out["b"])
	nested := out["nested"].(map[string]interface{})
	assert.Equal(t, 1, nested["x"])
	assert.Equal(t, 2, nested["y"])
}

func TestIsTemplateVersionEqualCases(t *testing.T) {
	// no template -> equal
	a1 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{}}}}
	assert.True(t, isTemplateVersionEqual(a1))

	// template set but no recorded template in status -> not equal
	a2 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
		Template: &corev1.ObjectReference{Name: "tmpl.0.1.5"},
	}}}}
	a2.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Version: 1}
	assert.False(t, isTemplateVersionEqual(a2))

	// names match -> equal
	a3 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
		Template: &corev1.ObjectReference{Name: "tmpl.0.1.5"},
	}}}}
	a3.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Version: 1,
		Template: &corev1.ObjectReference{Name: "tmpl.0.1.5"},
	}
	assert.True(t, isTemplateVersionEqual(a3))
}

func TestIsChartVersionEqualCases(t *testing.T) {
	// template-based -> always equal (chart version not used)
	a1 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
		Template: &corev1.ObjectReference{Name: "t"},
	}}}}
	a1.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Version: 1}
	assert.True(t, isChartVersionEqual(a1))

	// chart version matches
	a2 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
		ChartVersion: "1.2.3",
	}}}}
	a2.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Version: 1, ChartVersion: "1.2.3"}
	assert.True(t, isChartVersionEqual(a2))

	// chart version differs
	a3 := &v1.Addon{Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
		ChartVersion: "1.2.4",
	}}}}
	a3.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Version: 1, ChartVersion: "1.2.3"}
	assert.False(t, isChartVersionEqual(a3))
}

func TestRollbackValuesFull(t *testing.T) {
	base := map[string]interface{}{
		"a": "base-a",
		"nested": map[string]interface{}{
			"x": "base-x",
		},
	}
	out := rollbackValues("a: override\nnested:\n  x: override-x\n", base)
	assert.Contains(t, out, "base-a")
	// non-map yaml fails to unmarshal into a map and returns empty
	assert.Equal(t, "", rollbackValues("- a\n- b\n", base))
}

func TestHelmStatusNoRepository(t *testing.T) {
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "a-norepo"}}
	r := newAddonController(t, addon)
	assert.NoError(t, r.helmStatus(context.Background(), addon))
}

func TestUpdateAddonHelmStatusFull(t *testing.T) {
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "a-helm"},
		Spec: v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
			ReleaseName: "rel",
			Values:      "k: v",
		}}},
	}
	r := newAddonController(t, addon)
	resp := &release.Release{
		Version: 3,
		Info: &release.Info{
			FirstDeployed: helmtime.Now(),
			LastDeployed:  helmtime.Now(),
			Description:   "ok",
			Notes:         "notes",
			Status:        release.StatusPendingInstall,
		},
	}
	assert.NoError(t, r.updateAddonHelmStatus(context.Background(), addon, resp))
	assert.NotNil(t, addon.Status.AddonSourceStatus.HelmRepositoryStatus)
	assert.Equal(t, 3, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version)

	resp.Info.Description = `Release "rel" failed: Secret "db" is invalid: data[password]: Invalid value: "s3cret": too short`
	assert.NoError(t, r.updateAddonHelmStatus(context.Background(), addon, resp))
	assert.Equal(t, `Release "rel" failed: Secret "db" is invalid: data[password]: Invalid value: <redacted>: too short`,
		addon.Status.AddonSourceStatus.HelmRepositoryStatus.Description)
}

func TestPatchErrorStatus(t *testing.T) {
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "a1"}}
	r := newAddonController(t, addon)
	err := r.patchErrorStatus(context.Background(), addon, errors.New("boom"))
	assert.Error(t, err)
	assert.Equal(t, v1.AddonPhaseType(v1.AddonError), addon.Status.Phase)
	stored := &v1.Addon{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "a1"}, stored))
	require.NotNil(t, stored.Status.AddonSourceStatus.HelmRepositoryStatus)
	assert.Equal(t, "boom", stored.Status.AddonSourceStatus.HelmRepositoryStatus.Description, "helm's error is kept")
	assert.False(t, helmReleaseRecorded(stored), "an error alone is not a release: the next attempt installs again")

	_ = r.patchErrorStatus(context.Background(), addon, errors.New(strings.Repeat("x", 3*maxHelmErrorLength)))
	assert.Len(t, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Description, maxHelmErrorLength+len("..."))
}

func TestHelmErrorSummary(t *testing.T) {
	assert.Equal(t, `Secret "db" is invalid: data[password]: Invalid value: <redacted>: a valid config key must consist of alphanumeric characters`,
		helmErrorSummary(`Secret "db" is invalid: data[password]: Invalid value: "s3cr\"et": a valid config key must consist of alphanumeric characters`))
	assert.Equal(t, `spec.replicas: Invalid value: <redacted>: must be greater than or equal to 0`,
		helmErrorSummary(`spec.replicas: Invalid value: -1: must be greater than or equal to 0`))
	assert.Equal(t, `spec.type: Unsupported value: <redacted>: supported values: "ClusterIP"`,
		helmErrorSummary(`spec.type: Unsupported value: "Bogus": supported values: "ClusterIP"`))
	assert.Equal(t, "template: vm/templates/a.yaml:3:5: executing at <.Values.x>: nil pointer", helmErrorSummary("template: vm/templates/a.yaml:3:5: executing at <.Values.x>: nil pointer"))

	long := strings.Repeat("x", maxHelmErrorLength-1) + "é" + "tail"
	got := helmErrorSummary(long)
	assert.True(t, utf8.ValidString(got), "a character spanning the cut is not split")
	assert.Equal(t, strings.Repeat("x", maxHelmErrorLength-1)+"...", got)
}

// Deleting an Addon whose first install failed removes the release helm kept for that install, and nothing else.
func TestHelmUninstallAfterAFailedFirstInstall(t *testing.T) {
	newRelease := func(version int, status release.Status) *release.Release {
		return &release.Release{Name: "rel1", Namespace: "default", Version: version,
			Info:  &release.Info{Status: status, FirstDeployed: helmtime.Now(), LastDeployed: helmtime.Now()},
			Chart: &chart.Chart{Metadata: &chart.Metadata{Name: "rel1", Version: "1.0.0"}}, Config: map[string]interface{}{}}
	}
	cases := []struct {
		name    string
		release *release.Release
		removed bool
	}{
		{name: "a failed first install", release: newRelease(1, release.StatusFailed), removed: true},
		{name: "a first install still pending", release: newRelease(1, release.StatusPendingInstall), removed: true},
		{name: "another release of the name", release: newRelease(3, release.StatusDeployed)},
		{name: "no release", release: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addon := helmAddon("a1", "rel1")
			addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Description: "helm chart install timed out"}
			r := newHelmAddonController(t, addon)
			store := storage.Init(driver.NewMemory())
			cfg := &action.Configuration{Releases: store, KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard},
				Capabilities: chartutil.DefaultCapabilities, Log: func(string, ...interface{}) {}}
			if c.release != nil {
				require.NoError(t, store.Create(c.release))
			}
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()

			require.NoError(t, r.helmUninstall(context.Background(), addon))
			_, err := store.Last("rel1")
			if c.release == nil || c.removed {
				assert.Error(t, err, "no release is left")
			} else {
				assert.NoError(t, err, "a release of another install is left alone")
				assert.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
			}
		})
	}

	never := helmAddon("a2", "rel2")
	never.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	r := newHelmAddonController(t, never)
	require.NoError(t, r.helmUninstall(context.Background(), never), "an Addon helm never ran for needs no cluster")
	assert.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), never.Status.Phase)
}

func TestHelmReleaseRecorded(t *testing.T) {
	addon := &v1.Addon{}
	assert.False(t, helmReleaseRecorded(addon))
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Description: "boom"}
	assert.False(t, helmReleaseRecorded(addon))
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version = 1
	assert.True(t, helmReleaseRecorded(addon))
}

func TestGetClusterMissing(t *testing.T) {
	r := newAddonController(t)
	_, err := r.getCluster(context.Background(), &corev1.ObjectReference{Name: "missing"})
	assert.Error(t, err)
}

func TestRegisterRobustEndpointNonRobust(t *testing.T) {
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "regular-addon"}}
	r := newAddonController(t)
	// Non-robust addon -> no-op, no panic.
	r.registerRobustEndpointIfApplicable(context.Background(), addon)
}

func TestRegisterRobustEndpointNoCluster(t *testing.T) {
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "primus-robust-x"}}
	r := newAddonController(t)
	// Robust prefix but no cluster ref -> no-op.
	r.registerRobustEndpointIfApplicable(context.Background(), addon)
}

func TestRegisterRobustEndpointSetsAnnotation(t *testing.T) {
	cluster := testCluster("c1")
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "primus-robust-x"},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{Name: "c1"},
			AddonSource: v1.AddonSource{
				HelmRepository: &v1.HelmRepository{Namespace: "primus-robust"},
			},
		},
	}
	r := newAddonController(t, cluster)
	r.registerRobustEndpointIfApplicable(context.Background(), addon)
	updated := &v1.Cluster{}
	assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: "c1"}, updated))
	assert.Equal(t, "http://robust-api.primus-robust.svc:8085", updated.Annotations[annotationRobustEndpoint])
}

// A cluster kept off robust-api stays so while the primus-robust addon runs, and gets no robust-api
// data source.
func TestRegisterRobustEndpointLeavesAClusterKeptOffRobust(t *testing.T) {
	cluster := testCluster("c1")
	cluster.Annotations = map[string]string{annotationRobustEndpoint: "none"}
	r := newAddonController(t, cluster)
	r.grafanaSyncer = newFakeGrafanaSyncer()
	r.registerRobustEndpointIfApplicable(context.Background(), &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "primus-robust-x"},
		Spec:       v1.AddonSpec{Cluster: &corev1.ObjectReference{Name: "c1"}},
	})
	updated := &v1.Cluster{}
	assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: "c1"}, updated))
	assert.Equal(t, "none", updated.Annotations[annotationRobustEndpoint])
	list, err := r.grafanaSyncer.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").List(context.Background(), metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Empty(t, list.Items)
}

func TestCleanupRobustGrafanaDatasourcesNoSyncer(t *testing.T) {
	r := newAddonController(t)
	// No grafana syncer -> no-op.
	r.cleanupRobustGrafanaDatasources(context.Background(), &v1.Addon{})
}

func TestParseHelmValues(t *testing.T) {
	empty, err := parseHelmValues("")
	assert.NoError(t, err)
	assert.Empty(t, empty)

	vals, err := parseHelmValues("replicas: 3\nimage:\n  tag: v1")
	assert.NoError(t, err)
	assert.Contains(t, vals, "replicas")
	assert.Contains(t, vals, "image")
}

func TestGuaranteeHelmAddonNoHelm(t *testing.T) {
	r := newAddonController(t)
	// No HelmRepository -> nil.
	assert.NoError(t, r.guaranteeHelmAddon(context.Background(), &v1.Addon{}))
}

func TestGetHelmDirect(t *testing.T) {
	r := newAddonController(t)
	addon := &v1.Addon{
		Spec: v1.AddonSpec{
			AddonSource: v1.AddonSource{
				HelmRepository: &v1.HelmRepository{
					URL:          "https://charts.example.com",
					ChartVersion: "1.0",
					Values:       "k: v",
				},
			},
		},
	}
	name, url, version, values, err := r.getHelm(context.Background(), addon)
	assert.NoError(t, err)
	assert.Equal(t, "https://charts.example.com", name)
	assert.Equal(t, "", url)
	assert.Equal(t, "1.0", version)
	assert.Equal(t, "k: v", values)
}

func TestGetHelmFromTemplateOCI(t *testing.T) {
	template := &v1.AddonTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "t1"},
		Spec:       v1.AddonTemplateSpec{URL: "oci://registry/chart", Version: "2.0", HelmDefaultValues: "d: 1"},
	}
	r := newAddonController(t, template)
	addon := &v1.Addon{
		Spec: v1.AddonSpec{
			AddonSource: v1.AddonSource{
				HelmRepository: &v1.HelmRepository{
					Template: &corev1.ObjectReference{Name: "t1"},
				},
			},
		},
	}
	name, _, version, values, err := r.getHelm(context.Background(), addon)
	assert.NoError(t, err)
	assert.Equal(t, "oci://registry/chart", name)
	assert.Equal(t, "2.0", version)
	assert.Equal(t, "d: 1", values)
}

// --- merged from addon_helm_test.go ---

func newMemActionConfig(t *testing.T, releaseName string, version int) *action.Configuration {
	t.Helper()
	store := storage.Init(driver.NewMemory())
	cfg := &action.Configuration{
		Releases:     store,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	rel := &release.Release{
		Name:      releaseName,
		Namespace: "default",
		Version:   version,
		Info: &release.Info{
			Status:        release.StatusDeployed,
			FirstDeployed: helmtime.Now(),
			LastDeployed:  helmtime.Now(),
			Description:   "Install complete",
		},
		Chart:  &chart.Chart{Metadata: &chart.Metadata{Name: releaseName, Version: "1.0.0"}},
		Config: map[string]interface{}{},
	}
	if err := store.Create(rel); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newHelmAddonController(t *testing.T, objs ...client.Object) *AddonController {
	t.Helper()
	scheme, err := genMockScheme()
	testifyassert.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Addon{}).
		WithObjects(objs...).
		Build()
	return &AddonController{Client: cl}
}

func helmAddon(name, releaseName string) *v1.Addon {
	return &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.AddonSpec{
			AddonSource: v1.AddonSource{
				HelmRepository: &v1.HelmRepository{
					ReleaseName: releaseName,
					Namespace:   "default",
				},
			},
		},
		Status: v1.AddonStatus{
			AddonSourceStatus: v1.AddonSourceStatus{
				HelmRepositoryStatus: &v1.HelmRepositoryStatus{Version: 1},
			},
		},
	}
}

func patchAddonHelm(r *AddonController, cfg *action.Configuration) *gomonkey.Patches {
	p := gomonkey.NewPatches()
	p.ApplyPrivateMethod(r, "getActionConfig",
		func(_ context.Context, _ *v1.Addon) (*action.Configuration, *cli.EnvSettings, error) {
			return cfg, cli.New(), nil
		})
	p.ApplyPrivateMethod(r, "configureHelmClient",
		func(_ context.Context, _ *action.Configuration, _ *cli.EnvSettings, _ *v1.Addon) error {
			return nil
		})
	return p
}

func TestHelmStatusViaMemory(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()

	err := r.helmStatus(context.Background(), addon)
	testifyassert.NoError(t, err)
	assert.Equal(t, v1.AddonPhaseType(v1.AddonRunning), addon.Status.Phase)
}

func TestHelmStatusNotFoundResets(t *testing.T) {
	addon := helmAddon("a1", "missing-rel")
	r := newHelmAddonController(t, addon)
	// Empty store -> status returns not found -> resets addon status.
	cfg := &action.Configuration{
		Releases:     storage.Init(driver.NewMemory()),
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	// Helm's release-not-found is not a k8s NotFound, so it surfaces as an error.
	err := r.helmStatus(context.Background(), addon)
	testifyassert.Error(t, err)
}

func TestHelmStatusReleaseGoneMarksHealthUnknown(t *testing.T) {
	addon := helmAddon("a1", "gone-rel")
	addon.Generation = 3
	addon.Status.Phase = v1.AddonRunning
	addon.SetHealthy(metav1.ConditionTrue, v1.AddonHealthyReasonHealthy, "")
	r := newHelmAddonController(t, addon)
	cfg := &action.Configuration{
		Releases:     storage.Init(driver.NewMemory()),
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(&action.Status{}), "Run", func(_ *action.Status, name string) (*release.Release, error) {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
	})

	current := &v1.Addon{}
	assert.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "a1"}, current))
	assert.NoError(t, r.helmStatus(context.Background(), current))

	stored := &v1.Addon{}
	assert.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "a1"}, stored))
	assert.Equal(t, v1.AddonPhaseType(""), stored.Status.Phase)
	_, known := stored.IsHealthy()
	assert.False(t, known, "the probe result from before the release was removed is not reported")
	assert.Equal(t, v1.AddonHealthyReasonReleaseNotFound, meta.FindStatusCondition(stored.Status.Conditions, v1.AddonConditionHealthy).Reason)
}

func TestMarkReleaseNotFoundKeepsNoStaleHealth(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	addon.Generation = 2
	addon.Status.Phase = v1.AddonRunning
	addon.SetHealthy(metav1.ConditionTrue, v1.AddonHealthyReasonHealthy, "")
	addon.Status.Conditions = append(addon.Status.Conditions, metav1.Condition{Type: "Other", Status: metav1.ConditionTrue})

	markReleaseNotFound(addon)

	assert.Equal(t, v1.AddonPhaseType(""), addon.Status.Phase)
	assert.Nil(t, addon.Status.AddonSourceStatus.HelmRepositoryStatus)
	healthy, known := addon.IsHealthy()
	assert.False(t, healthy)
	assert.False(t, known, "a release that is gone has no current health")
	assert.Len(t, addon.Status.Conditions, 2, "other conditions are kept")
	for _, c := range addon.Status.Conditions {
		if c.Type == v1.AddonConditionHealthy {
			assert.Equal(t, v1.AddonHealthyReasonReleaseNotFound, c.Reason)
			assert.Equal(t, int64(2), c.ObservedGeneration)
		}
	}
}

func TestGuaranteeHelmAddonInstall(t *testing.T) {
	addon := helmAddon("a1", "rel-gi")
	addon.Spec.Cluster = nil
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	addon.Finalizers = []string{v1.AddonFinalizer}
	r := newHelmAddonController(t, addon)
	store := storage.Init(driver.NewMemory())
	cfg := &action.Configuration{
		Releases:     store,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	chartPath := createTestChart(t)
	patches := patchAddonHelmWithChart(r, cfg, chartPath)
	defer patches.Reset()
	// HelmRepositoryStatus nil + finalizer present -> helmInstall path.
	err := r.guaranteeHelmAddon(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func TestHelmUninstallViaMemory(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()

	err := r.helmUninstall(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func TestReleasingAdoptedClusterKeepsRelease(t *testing.T) {
	cluster := releasingAdoptedCluster("c1")
	addon := helmAddon("c1-a1", "rel1")
	addon.Spec.Cluster = &corev1.ObjectReference{Name: "c1"}
	now := metav1.Now()
	addon.DeletionTimestamp = &now
	addon.Finalizers = []string{v1.AddonFinalizer}
	addon.Status.Phase = v1.AddonDeleting
	r := newHelmAddonController(t, cluster, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()

	testifyassert.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	_, err := cfg.Releases.Get("rel1", 1)
	testifyassert.NoError(t, err)
	assert.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
}

const ownershipConflictErr = "Unable to continue with install: ServiceAccount \"fluent-operator\" in namespace " +
	"\"primus-robust\" exists and cannot be imported into the current release: invalid ownership metadata"

func TestInstallConflictMarksAdoptedAddonPreinstalled(t *testing.T) {
	addon := helmAddon("ccs300-primus-robust", "primus-robust")
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	r := newHelmAddonController(t, addon)
	testifyassert.NoError(t, r.handleInstallError(context.Background(), addon, true, nil, fmt.Errorf(ownershipConflictErr)))
	got := &v1.Addon{}
	testifyassert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: addon.Name}, got))
	assert.Equal(t, v1.TrueStr, v1.GetAnnotation(got, v1.AddonPreinstalledAnnotation))
	assert.Equal(t, v1.AddonPhaseType(v1.AddonRunning), got.Status.Phase)
	testifyassert.Nil(t, got.Status.AddonSourceStatus.HelmRepositoryStatus)
}

func TestInstallConflictFailsOnManagedCluster(t *testing.T) {
	addon := helmAddon("c1-primus-robust", "primus-robust")
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	r := newHelmAddonController(t, addon)
	testifyassert.Error(t, r.handleInstallError(context.Background(), addon, false, nil, fmt.Errorf(ownershipConflictErr)))
	assert.Equal(t, v1.AddonPhaseType(v1.AddonError), addon.Status.Phase)
	assert.Equal(t, "", v1.GetAnnotation(addon, v1.AddonPreinstalledAnnotation))
}

func TestGuaranteeHelmAddonSkipsPreinstalled(t *testing.T) {
	addon := helmAddon("ccs300-primus-robust", "primus-robust")
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	addon.Status.Phase = v1.AddonRunning
	addon.Finalizers = []string{v1.AddonFinalizer}
	addon.Spec.AddonSource.HelmRepository.Template = &corev1.ObjectReference{Name: "missing-template"}
	v1.SetAnnotation(addon, v1.AddonPreinstalledAnnotation, v1.TrueStr)
	r := newHelmAddonController(t, addon)
	testifyassert.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	assert.Equal(t, v1.AddonPhaseType(v1.AddonRunning), addon.Status.Phase)
}

func TestHelmUninstallNoStatus(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	r := newHelmAddonController(t, addon)
	// No helm status -> marks deleted, returns nil without action config.
	err := r.helmUninstall(context.Background(), addon)
	testifyassert.NoError(t, err)
	assert.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
}

func TestHelmRollbackNoPreviousVersion(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	// No PreviousVersion -> falls back to helmStatus.
	err := r.helmRollback(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func newMemActionConfigWithHistory(t *testing.T, releaseName string) *action.Configuration {
	t.Helper()
	store := storage.Init(driver.NewMemory())
	cfg := &action.Configuration{
		Releases:     store,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	ch := &chart.Chart{Metadata: &chart.Metadata{Name: releaseName, Version: "1.0.0"}}
	// Version 1 superseded, version 2 currently deployed.
	v1rel := &release.Release{
		Name: releaseName, Namespace: "default", Version: 1,
		Info:  &release.Info{Status: release.StatusSuperseded, FirstDeployed: helmtime.Now(), LastDeployed: helmtime.Now()},
		Chart: ch, Config: map[string]interface{}{},
	}
	v2rel := &release.Release{
		Name: releaseName, Namespace: "default", Version: 2,
		Info:  &release.Info{Status: release.StatusDeployed, FirstDeployed: helmtime.Now(), LastDeployed: helmtime.Now()},
		Chart: ch, Config: map[string]interface{}{},
	}
	if err := store.Create(v1rel); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(v2rel); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestHelmRollbackToPreviousVersion(t *testing.T) {
	addon := helmAddon("a1", "rel-rb")
	prev := 1
	addon.Spec.AddonSource.HelmRepository.PreviousVersion = &prev
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfigWithHistory(t, "rel-rb")
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	err := r.helmRollback(context.Background(), addon)
	testifyassert.NoError(t, err)
	assert.Equal(t, 1, addon.Status.AddonSourceStatus.HelmRepositoryStatus.PreviousVersion)
}

func TestHelmRollbackAlreadyAtPrevious(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	prev := 1
	addon.Spec.AddonSource.HelmRepository.PreviousVersion = &prev
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.PreviousVersion = 1
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	// status.PreviousVersion already equals spec -> helmStatus path.
	err := r.helmRollback(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func TestHandleIgnoredUpgrade(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	// No previous version mismatch -> helmStatus path.
	err := r.handleIgnoredUpgrade(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func TestAddonReconcileNotFound(t *testing.T) {
	r := newHelmAddonController(t)
	res, err := r.Reconcile(context.Background(), reconcileRequest("missing"))
	testifyassert.NoError(t, err)
	assert.Equal(t, int64(0), res.RequeueAfter.Nanoseconds())
}

func TestAddonReconcileNoHelm(t *testing.T) {
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "a1"}}
	r := newHelmAddonController(t, addon)
	// No HelmRepository -> guaranteeHelmAddon returns nil.
	_, err := r.Reconcile(context.Background(), reconcileRequest("a1"))
	testifyassert.NoError(t, err)
}

func createTestChart(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	chartName := "testchart"
	if _, err := chartutil.Create(chartName, dir); err != nil {
		t.Fatal(err)
	}
	return dir + "/" + chartName
}

func patchAddonHelmWithChart(r *AddonController, cfg *action.Configuration, chartPath string) *gomonkey.Patches {
	p := patchAddonHelm(r, cfg)
	p.ApplyPrivateMethod(r, "getHelm",
		func(_ context.Context, _ *v1.Addon) (string, string, string, string, error) {
			return chartPath, "", "", "", nil
		})
	return p
}

func TestHelmInstallViaMemory(t *testing.T) {
	addon := helmAddon("a1", "rel-install")
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	r := newHelmAddonController(t, addon)

	store := storage.Init(driver.NewMemory())
	cfg := &action.Configuration{
		Releases:     store,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
	chartPath := createTestChart(t)
	patches := patchAddonHelmWithChart(r, cfg, chartPath)
	defer patches.Reset()

	err := r.helmInstall(context.Background(), addon, false)
	testifyassert.NoError(t, err)
}

func TestHelmUpgradeViaMemory(t *testing.T) {
	addon := helmAddon("a1", "rel-upg")
	// Force upgrade (not ignored) by setting differing values.
	addon.Spec.AddonSource.HelmRepository.Values = "replicas: 2"
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Values = "replicas: 1"
	r := newHelmAddonController(t, addon)

	cfg := newMemActionConfig(t, "rel-upg", 1)
	chartPath := createTestChart(t)
	patches := patchAddonHelmWithChart(r, cfg, chartPath)
	defer patches.Reset()

	err := r.helmUpgrade(context.Background(), addon)
	testifyassert.NoError(t, err)
}

func TestHelmUpgradeOfASuiteAddonResetsValues(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   int
	}{
		{name: "a suite Addon drops the previous values", labels: map[string]string{v1.AddonSuiteLabel: "dataplane"}, want: 0},
		{name: "another Addon keeps helm's carry-over", want: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addon := helmAddon("a1", "rel-vals")
			addon.Labels = c.labels
			addon.Spec.AddonSource.HelmRepository.Values = "{}\n"
			addon.Status.AddonSourceStatus.HelmRepositoryStatus.Values = "replicas: 3"
			r := newHelmAddonController(t, addon)

			cfg := newMemActionConfig(t, "rel-vals", 1)
			prev, err := cfg.Releases.Get("rel-vals", 1)
			require.NoError(t, err)
			prev.Config = map[string]interface{}{"replicas": 3}
			require.NoError(t, cfg.Releases.Update(prev))
			chartPath := createTestChart(t)
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()
			patches.ApplyPrivateMethod(r, "getHelm",
				func(_ context.Context, _ *v1.Addon) (string, string, string, string, error) {
					return chartPath, "", "", "{}\n", nil
				})

			require.NoError(t, r.helmUpgrade(context.Background(), addon))
			last, err := cfg.Releases.Last("rel-vals")
			require.NoError(t, err)
			testifyassert.Equal(t, 2, last.Version)
			testifyassert.Len(t, last.Config, c.want)
		})
	}
}

func TestGuaranteeHelmAddonDelete(t *testing.T) {
	addon := helmAddon("a1", "rel1")
	now := metav1.Now()
	addon.DeletionTimestamp = &now
	addon.Finalizers = []string{v1.AddonFinalizer}
	addon.Status.Phase = v1.AddonDeleting
	r := newHelmAddonController(t, addon)
	cfg := newMemActionConfig(t, "rel1", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()
	// Deleting phase -> uninstall + mark deleted.
	err := r.guaranteeHelmAddon(context.Background(), addon)
	testifyassert.NoError(t, err)
}
