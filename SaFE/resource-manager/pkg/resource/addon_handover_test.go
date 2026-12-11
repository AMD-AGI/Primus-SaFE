/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// lwsSuite installs lws into the namespace of the test Addons' releases on c1.
func lwsSuite() *v1.AddonSuite {
	return &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "platform"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Names: []string{"c1"}}, Namespace: "default",
		Services: []v1.SuiteService{{Name: "lws", Chart: v1.SuiteChart{URL: "oci://r/lws", Version: "v0.8.0"}}}}}
}

// deletedAddon is an Addon on c1 whose deletion the controller has started.
func deletedAddon(keep bool) *v1.Addon {
	addon := helmAddon("c1-lws", "lws")
	addon.Spec.Cluster = &corev1.ObjectReference{Name: "c1"}
	if keep {
		addon.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
	}
	now := metav1.Now()
	addon.DeletionTimestamp = &now
	addon.Finalizers = []string{v1.AddonFinalizer}
	addon.Status.Phase = v1.AddonDeleting
	return addon
}

func TestDeletingAnAddonWithKeepReleaseLeavesTheReleaseForWhoTakesItOver(t *testing.T) {
	taker := releaseAddon("c1-lws-new", "c1", "default", "lws", nil)
	cases := []struct {
		name   string
		keep   bool
		others []client.Object
		stays  bool
		event  bool
	}{
		{name: "a suite takes it over", keep: true, others: []client.Object{lwsSuite()}, stays: true},
		{name: "another Addon takes it over", keep: true, others: []client.Object{taker}, stays: true},
		{name: "nobody takes it over", keep: true, event: true},
		{name: "plain delete with a suite waiting", others: []client.Object{lwsSuite()}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addon := deletedAddon(c.keep)
			r := newHelmAddonController(t, append([]client.Object{testCluster("c1"), addon}, c.others...)...)
			events := record.NewFakeRecorder(4)
			r.recorder = events
			cfg := newMemActionConfig(t, "lws", 1)
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()

			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			require.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
			_, err := cfg.Releases.Get("lws", 1)
			if c.stays {
				require.NoError(t, err, "the release must stay for the one taking it over")
			} else {
				require.Error(t, err, "the release is uninstalled")
			}
			if c.event {
				require.Len(t, events.Events, 1)
				require.Contains(t, <-events.Events, "KeepReleaseIgnored")
			} else {
				require.Empty(t, events.Events)
			}
		})
	}
}

func TestDeletingAnAddonCleansGrafanaDatasourcesUnlessItHandsTheReleaseOver(t *testing.T) {
	cases := []struct {
		name    string
		cluster bool
		keep    bool
		cleaned bool
	}{
		{name: "handed over to a suite", cluster: true, keep: true},
		{name: "cluster gone, even with keep-release", keep: true, cleaned: true},
		{name: "plain delete", cluster: true, cleaned: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addon := deletedAddon(c.keep)
			objs := []client.Object{addon, lwsSuite()}
			if c.cluster {
				objs = append(objs, testCluster("c1"))
			}
			r := newHelmAddonController(t, objs...)
			cfg := newMemActionConfig(t, "lws", 1)
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()
			cleaned := false
			patches.ApplyPrivateMethod(r, "cleanupRobustGrafanaDatasources", func(_ context.Context, _ *v1.Addon) {
				cleaned = true
			})

			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			require.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
			require.Equal(t, c.cleaned, cleaned)
		})
	}
}

// takeoverAddon is a suite's Addon on c1 that has not installed anything yet.
func takeoverAddon() *v1.Addon {
	return &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "c1.platform.lws", Finalizers: []string{v1.AddonFinalizer},
			Labels: map[string]string{v1.AddonSuiteLabel: "platform", v1.AddonServiceLabel: "lws"}},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{Name: "c1"},
			AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
				ReleaseName: "lws", Namespace: "default", Values: "image:\n  tag: v0.8.0\n",
				Template: &corev1.ObjectReference{Name: "platform-lws.v0.8.0"},
			}},
		},
	}
}

// setRelease changes the stored revision of the release lws.
func setRelease(t *testing.T, cfg interface {
	Get(string, int) (*release.Release, error)
	Update(*release.Release) error
}, version int, mutate func(rel *release.Release)) *release.Release {
	t.Helper()
	rel, err := cfg.Get("lws", version)
	require.NoError(t, err)
	mutate(rel)
	require.NoError(t, cfg.Update(rel))
	return rel
}

// The test chart of createTestChart.
var testChartMetadata = &chart.Metadata{Name: "testchart", Version: "0.1.0"}

// patchAddonHelmWithValues is patchAddonHelmWithChart, with helm given the Addon's values.
func patchAddonHelmWithValues(r *AddonController, cfg *action.Configuration, chartPath string) *gomonkey.Patches {
	p := patchAddonHelm(r, cfg)
	p.ApplyPrivateMethod(r, "getHelm",
		func(_ *AddonController, _ context.Context, addon *v1.Addon) (string, string, string, string, error) {
			return chartPath, "", "", addon.Spec.AddonSource.HelmRepository.Values, nil
		})
	return p
}

// A suite's Addon on a release that is already deployed with the suite's chart and values records it and leaves it as
// it is until the suite changes the chart version or the values.
func TestAnAddonTakesOverADeployedReleaseWithoutRunningHelm(t *testing.T) {
	addon := takeoverAddon()
	r := newHelmAddonController(t, testCluster("c1"), addon)
	cfg := newMemActionConfig(t, "lws", 1)
	deployed := setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: testChartMetadata}
		rel.Config = map[string]interface{}{"image": map[string]interface{}{"tag": "v0.8.0"}}
	})
	patches := patchAddonHelmWithValues(r, cfg, createTestChart(t))
	defer patches.Reset()

	for i := 0; i < 4; i++ {
		require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon), "reconcile %d", i)
	}
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	require.NotNil(t, hs)
	require.Equal(t, v1.AddonPhaseType(v1.AddonRunning), addon.Status.Phase)
	require.Equal(t, 1, hs.Version)
	require.Equal(t, "platform-lws.v0.8.0", hs.Template.Name)
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 1, last.Version, "helm must not run on a takeover")
	require.Equal(t, deployed.Config, last.Config)

	// The first change of the suite's values is a real upgrade.
	addon.Spec.AddonSource.HelmRepository.Values = "image:\n  tag: v0.8.1\n"
	require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	last, err = cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 2, last.Version)
}

// A deployed release of another chart, of another version of the chart, or with other values, is upgraded to the
// Addon's at once rather than recorded as if it ran the Addon's template and values.
func TestATakeoverOfAnotherChartOrVersionUpgradesTheRelease(t *testing.T) {
	suiteValues := map[string]interface{}{"image": map[string]interface{}{"tag": "v0.8.0"}}
	for name, running := range map[string]struct {
		chart  *chart.Metadata
		values map[string]interface{}
	}{
		"another version": {&chart.Metadata{Name: "testchart", Version: "0.0.9"}, suiteValues},
		"another chart":   {&chart.Metadata{Name: "lws", Version: "0.1.0"}, suiteValues},
		"other values":    {testChartMetadata, map[string]interface{}{"image": map[string]interface{}{"repository": "mirror/lws"}}},
		"no values":       {testChartMetadata, nil},
	} {
		t.Run(name, func(t *testing.T) {
			addon := takeoverAddon()
			r := newHelmAddonController(t, testCluster("c1"), addon)
			cfg := newMemActionConfig(t, "lws", 1)
			setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
				rel.Chart, rel.Config = &chart.Chart{Metadata: running.chart}, running.values
			})
			patches := patchAddonHelmWithValues(r, cfg, createTestChart(t))
			defer patches.Reset()

			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			last, err := cfg.Releases.Last("lws")
			require.NoError(t, err)
			require.Equal(t, 2, last.Version, "the release is upgraded on the takeover")
			require.Equal(t, "testchart", last.Chart.Metadata.Name)
			require.Equal(t, "0.1.0", last.Chart.Metadata.Version)
			require.Equal(t, suiteValues, last.Config, "the release runs the Addon's values")
			hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
			require.Equal(t, 2, hs.Version)
			require.Equal(t, "platform-lws.v0.8.0", hs.Template.Name, "recorded once the release runs the template")
		})
	}
}

// A release that is not deployed is not taken over: the Addon reports why and records no version, so it neither
// upgrades the release nor uninstalls it when deleted.
func TestANonDeployedReleaseIsNotTakenOver(t *testing.T) {
	for _, tc := range []struct {
		status  release.Status
		version int
	}{
		{release.StatusPendingInstall, 1},
		{release.StatusPendingUpgrade, 2},
		{release.StatusFailed, 1},
		{release.StatusFailed, 3},
	} {
		t.Run(fmt.Sprintf("%s revision %d", tc.status, tc.version), func(t *testing.T) {
			addon := takeoverAddon()
			r := newHelmAddonController(t, testCluster("c1"), addon)
			cfg := newMemActionConfig(t, "lws", tc.version)
			setRelease(t, cfg.Releases, tc.version, func(rel *release.Release) {
				rel.Chart = &chart.Chart{Metadata: testChartMetadata}
				rel.Info.Status = tc.status
			})
			patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
			defer patches.Reset()

			for i := 0; i < 3; i++ {
				err := r.guaranteeHelmAddon(context.Background(), addon)
				require.ErrorContains(t, err, fmt.Sprintf("helm release default/lws exists in state %s; it is not taken over", tc.status))
			}
			hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
			require.Equal(t, v1.AddonPhaseType(v1.AddonError), addon.Status.Phase)
			require.Equal(t, 0, hs.Version)
			require.Nil(t, hs.Template)
			require.True(t, strings.HasSuffix(hs.Description, "it is not taken over"), hs.Description)
			last, err := cfg.Releases.Last("lws")
			require.NoError(t, err)
			require.Equal(t, tc.version, last.Version, "helm must not run on a release that is not taken over")

			require.NoError(t, r.Delete(context.Background(), addon))
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(addon), addon))
			for i := 0; i < 2; i++ {
				require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			}
			require.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
			_, err = cfg.Releases.Get("lws", tc.version)
			require.NoError(t, err, "deleting the Addon leaves a release it never took over")
		})
	}
}

func TestATakeoverReportsWhatItCannotRead(t *testing.T) {
	t.Run("release status", func(t *testing.T) {
		addon := takeoverAddon()
		r := newHelmAddonController(t, testCluster("c1"), addon)
		cfg := newMemActionConfig(t, "lws", 1)
		patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
		defer patches.Reset()
		patches.ApplyMethodReturn(&action.Status{}, "Run", (*release.Release)(nil), errors.New("the release store is gone"))

		err := r.guaranteeHelmAddon(context.Background(), addon)
		require.ErrorContains(t, err, "helm release default/lws exists, but its status cannot be read: the release store is gone")
		require.Equal(t, v1.AddonPhaseType(v1.AddonError), addon.Status.Phase)
	})
	t.Run("status patch", func(t *testing.T) {
		addon := takeoverAddon()
		scheme, err := genMockScheme()
		require.NoError(t, err)
		cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).
			WithObjects(testCluster("c1"), addon).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return errors.New("the status cannot be written")
				},
			}).Build()
		r := &AddonController{Client: cl}
		cfg := newMemActionConfig(t, "lws", 1)
		setRelease(t, cfg.Releases, 1, func(rel *release.Release) { rel.Info.Status = release.StatusPendingInstall })
		patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
		defer patches.Reset()

		require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "the status cannot be written")
	})
}

func TestDeletingAnAddonWithKeepReleaseFailsWhenItCannotTellWhoTakesItOver(t *testing.T) {
	addon := deletedAddon(true)
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).
		WithObjects(testCluster("c1"), addon).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1.AddonSuiteList); ok {
					return errors.New("the apiserver is gone")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	r := &AddonController{Client: cl}
	cfg := newMemActionConfig(t, "lws", 1)
	patches := patchAddonHelm(r, cfg)
	defer patches.Reset()

	require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "the apiserver is gone")
	_, err = cfg.Releases.Get("lws", 1)
	require.NoError(t, err, "the release stays until it is known whether someone takes it over")
}

func TestReleaseChart(t *testing.T) {
	require.Equal(t, "an unknown chart", releaseChart(&release.Release{}))
	require.Equal(t, "lws 0.8.0", releaseChart(&release.Release{Chart: &chart.Chart{Metadata: &chart.Metadata{Name: "lws", Version: "0.8.0"}}}))
}

// What the Addon's own failed first install left is still its own: it is recorded, and the next reconcile upgrades it.
func TestAnAddonsOwnFailedFirstInstallIsRecoveredByAnUpgrade(t *testing.T) {
	addon := takeoverAddon()
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Status: releaseInstallFailed, Description: "helm chart install timed out"}
	r := newHelmAddonController(t, testCluster("c1"), addon)
	cfg := newMemActionConfig(t, "lws", 1)
	setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: testChartMetadata}
		rel.Info.Status = release.StatusFailed
	})
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
	defer patches.Reset()

	require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	require.Equal(t, 1, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version)
	require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 2, last.Version)
	require.Equal(t, release.StatusDeployed, last.Info.Status)
}

// The suite controller does not install over an Addon that hands its release over until that Addon is gone: the
// webhook lets the suite in because of the annotation, and the controller is the other half.
func TestSuiteWaitsForAnAddonHandingItsReleaseOver(t *testing.T) {
	holder := releaseAddon("c1-postgres", "c1", v1.DefaultDataplaneNamespace, "postgres", nil)
	holder.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"), holder)
	st.reconcile()
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	require.Equal(t, v1.SuiteServiceReleaseConflict, pg.Reason)
	require.Equal(t, "helm release primus-safe-dataplane/postgres is driven by Addon c1-postgres; the suite does not install over it", pg.Message)
	require.Nil(t, st.addon("c1.dataplane.postgres"))

	require.NoError(t, st.r.Delete(context.Background(), holder))
	st.reconcile()
	require.NotNil(t, st.addon("c1.dataplane.postgres"), "installed once the Addon handing the release over is gone")
}

func TestSuiteServiceInItsOwnNamespace(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services[0].Namespace = "pg-system"
	holder := releaseAddon("c1-postgres", "c1", "pg-system", "postgres", nil)
	sameNameInSuiteNamespace := releaseAddon("c1-victoriametrics", "c1", "pg-system", "victoriametrics", nil)
	st := newSuiteTest(t, suiteCluster("c1"), suite, holder, sameNameInSuiteNamespace)
	st.reconcile()
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	require.Equal(t, v1.SuiteServiceReleaseConflict, pg.Reason)
	require.Equal(t, "helm release pg-system/postgres is driven by Addon c1-postgres; the suite does not install over it", pg.Message)
	vm := st.addon("c1.dataplane.victoriametrics")
	require.NotNil(t, vm, "victoriametrics stays in the suite's namespace, where its release is free")
	require.Equal(t, v1.DefaultDataplaneNamespace, vm.Spec.AddonSource.HelmRepository.Namespace)

	require.NoError(t, st.r.Delete(context.Background(), holder))
	st.reconcile()
	addon := st.addon("c1.dataplane.postgres")
	require.NotNil(t, addon)
	require.Equal(t, "pg-system", addon.Spec.AddonSource.HelmRepository.Namespace)
	template := &v1.AddonTemplate{}
	require.NoError(t, st.r.Get(context.Background(), client.ObjectKey{Name: "dataplane-postgres.1.0.0"}, template))
	require.Equal(t, "pg-system", template.Spec.HelmDefaultNamespace)
	require.NoError(t, st.r.Get(context.Background(), client.ObjectKey{Name: "dataplane-victoriametrics.1.0.0"}, template))
	require.Equal(t, v1.DefaultDataplaneNamespace, template.Spec.HelmDefaultNamespace)
}

func TestGuaranteeDefaultAddonLeavesAHandedOverReleaseAlone(t *testing.T) {
	template := &v1.AddonTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "lws.0.8.0", Labels: map[string]string{v1.AddonDefaultLabel: ""}},
		Spec:       v1.AddonTemplateSpec{Type: v1.AddonTemplateHelm, HelmDefaultNamespace: "lws-system"},
	}
	suiteAddon := func(cluster, namespace string) *v1.Addon {
		return &v1.Addon{
			ObjectMeta: metav1.ObjectMeta{Name: cluster + ".platform.lws." + namespace},
			Spec: v1.AddonSpec{
				Cluster:     &corev1.ObjectReference{Name: cluster},
				AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "lws", Namespace: namespace}},
			},
		}
	}
	// c4 is selected by a suite that has not created its Addon yet; c5 by labels; c6 by a suite that disables lws there.
	off := false
	lws := v1.SuiteService{Name: "lws", Namespace: "lws-system"}
	byName := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "platform"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Names: []string{"c4", "c6"}}, Services: []v1.SuiteService{lws},
		ClusterOverrides: []v1.SuiteClusterOverride{{Cluster: "c6", Services: []v1.SuiteServiceOverride{{Name: "lws", Enabled: &off}}}}}}
	byLabels := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "labelled"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"platform": "true"}}},
		Services: []v1.SuiteService{lws}}}
	clusters := []*v1.Cluster{testCluster("c1"), testCluster("c2"), testCluster("c3"), testCluster("c4"), testCluster("c5"), testCluster("c6")}
	clusters[4].Labels = map[string]string{"platform": "true"}
	objs := []client.Object{template, byName, byLabels, suiteAddon("c1", "lws-system"), suiteAddon("c3", "another-namespace")}
	for _, c := range clusters {
		objs = append(objs, c)
	}
	r := newPlaneReconciler(t, objs...)
	for _, cluster := range clusters {
		_, err := r.guaranteeDefaultAddon(context.Background(), cluster)
		require.NoError(t, err)
	}
	for cluster, why := range map[string]string{
		"c1": "an Addon drives the release",
		"c4": "a suite selecting the cluster by name installs the release",
		"c5": "a suite selecting the cluster by labels installs the release",
	} {
		require.True(t, apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKey{Name: cluster + "-lws"}, &v1.Addon{})),
			"no default Addon on %s: %s", cluster, why)
	}
	for cluster, why := range map[string]string{
		"c2": "nothing holds the release",
		"c3": "a release of the same name in another namespace is another release",
		"c6": "the suite disables the service there",
	} {
		require.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: cluster + "-lws"}, &v1.Addon{}),
			"a default Addon on %s: %s", cluster, why)
	}
}

func TestClusterReleasesSkipsOtherClustersAndTheExceptedAddon(t *testing.T) {
	cluster := testCluster("c1")
	cluster.Labels = map[string]string{"platform": "true"}
	lws := v1.SuiteService{Name: "lws", Namespace: "lws-system"}
	vm := v1.SuiteService{Name: "victoriametrics"}
	noCluster := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "no-cluster"},
		Spec:       v1.AddonSpec{AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "x", Namespace: "x"}}},
	}
	objs := []client.Object{
		cluster, noCluster,
		releaseAddon("c2-lws", "c2", "lws-system", "lws", nil),
		releaseAddon("c1-lws", "c1", "lws-system", "lws", nil),
		&v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"}, Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Names: []string{"c2"}}, Services: []v1.SuiteService{vm}}},
		&v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "platform"}, Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"platform": "true"}}},
			Services: []v1.SuiteService{lws}}},
	}
	r := newPlaneReconciler(t, objs...)
	held, err := clusterReleases(context.Background(), r.Client, cluster, releaseHolders{strict: true})
	require.NoError(t, err)
	release := v1.SuiteRelease("c1", "lws-system", "lws")
	require.Equal(t, map[string]string{release: "Addon c1-lws"}, held,
		"only this cluster's Addon holds a release; it keeps it over a suite that would install the same one")

	held, err = clusterReleases(context.Background(), r.Client, cluster, releaseHolders{exceptAddon: "c1-lws"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{release: "AddonSuite platform"}, held, "without the excepted Addon the suite holds it")

	now := metav1.Now()
	cluster.DeletionTimestamp = &now
	held, err = clusterReleases(context.Background(), r.Client, cluster, releaseHolders{exceptAddon: "c1-lws"})
	require.NoError(t, err)
	require.Empty(t, held, "no suite counts on a cluster being deleted, as in the suite controller")
}

func TestClusterReleasesFailsOnAnInvalidSelector(t *testing.T) {
	cluster := testCluster("c1")
	bad := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "bad-selector"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "platform", Operator: "Bogus", Values: []string{"true"}}}}},
		Services: []v1.SuiteService{{Name: "victoriametrics"}}}}
	r := newPlaneReconciler(t, cluster, bad)
	_, err := clusterReleases(context.Background(), r.Client, cluster, releaseHolders{strict: true})
	require.ErrorContains(t, err, "AddonSuite bad-selector: clusters.selector")
}

func TestClusterReleasesReportsListErrors(t *testing.T) {
	template := &v1.AddonTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "lws.0.8.0", Labels: map[string]string{v1.AddonDefaultLabel: ""}},
		Spec:       v1.AddonTemplateSpec{Type: v1.AddonTemplateHelm, HelmDefaultNamespace: "lws-system"},
	}
	cluster := testCluster("c1")
	for _, failing := range []client.ObjectList{&v1.AddonList{}, &v1.AddonSuiteList{}} {
		scheme, err := genMockScheme()
		require.NoError(t, err)
		cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(template, cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if fmt.Sprintf("%T", list) == fmt.Sprintf("%T", failing) {
						return errors.New("the apiserver is gone")
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()
		_, err = clusterReleases(context.Background(), cl, cluster, releaseHolders{})
		require.ErrorContains(t, err, "the apiserver is gone", "%T", failing)
		r := &ClusterReconciler{ClusterBaseReconciler: &ClusterBaseReconciler{Client: cl}}
		_, err = r.guaranteeDefaultAddon(context.Background(), cluster)
		require.ErrorContains(t, err, "the apiserver is gone", "a default Addon is not created when its release cannot be checked")
		require.True(t, apierrors.IsNotFound(cl.Get(context.Background(), client.ObjectKey{Name: "c1-lws"}, &v1.Addon{})))
	}
}

func TestApplyGivesASuiteAddonWithoutHelmSourceTheServiceRelease(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services[0].Namespace = "pg-system"
	addon := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1.dataplane.postgres"}}
	st := newSuiteTest(t, suiteCluster("c1"), suite, addon)
	s := &serviceStep{svc: &suite.Spec.Services[0], template: "dataplane-postgres.1.0.0", values: "a: 1\n", addon: addon, action: actionUpdate}
	require.NoError(t, st.r.apply(context.Background(), suite, suiteCluster("c1"), s))
	h := st.addon("c1.dataplane.postgres").Spec.AddonSource.HelmRepository
	require.NotNil(t, h)
	require.Equal(t, "postgres", h.ReleaseName)
	require.Equal(t, "pg-system", h.Namespace)
	require.Equal(t, "dataplane-postgres.1.0.0", h.Template.Name)
	require.Equal(t, "a: 1\n", h.Values)
}
