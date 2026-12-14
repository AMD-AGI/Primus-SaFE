/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// An earlier error of the Addon that was not a helm install it ran, such as a chart that could not be downloaded,
// does not make a foreign failed release its own.
func TestAnEarlierErrorDoesNotMakeAForeignFailedReleaseTheAddonsOwn(t *testing.T) {
	addon := takeoverAddon()
	addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Description: "helm install helm chart download: timeout"}
	r := newHelmAddonController(t, testCluster("c1"), addon)
	cfg := newMemActionConfig(t, "lws", 1)
	setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: testChartMetadata}
		rel.Info.Status = release.StatusFailed
	})
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
	defer patches.Reset()

	for i := 0; i < 2; i++ {
		require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "exists in state failed; it is not taken over")
	}
	require.Equal(t, 0, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version)
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 1, last.Version, "the foreign release is not upgraded")
}

// A helm install that fails before it checks the release name, such as on a cluster it cannot reach, returns no
// release; that is no failed install of the Addon, so a foreign failed release of the name stays foreign.
func TestAnInstallThatNeverCheckedTheNameDoesNotMakeAForeignReleaseTheAddonsOwn(t *testing.T) {
	addon := takeoverAddon()
	r := newHelmAddonController(t, testCluster("c1"), addon)
	cfg := newMemActionConfig(t, "lws", 1)
	setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: testChartMetadata}
		rel.Info.Status = release.StatusFailed
	})
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
	defer patches.Reset()

	unreachable := gomonkey.ApplyMethodReturn(&action.Install{}, "RunWithContext",
		(*release.Release)(nil), errors.New("Kubernetes cluster unreachable"))
	require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "Kubernetes cluster unreachable")
	unreachable.Reset()
	require.NotEqual(t, releaseInstallFailed, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status)

	for i := 0; i < 2; i++ {
		require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "exists in state failed; it is not taken over")
	}
	require.Equal(t, 0, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version)
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 1, last.Version, "the foreign release is neither recorded nor upgraded")
}

// A helm install that runs and fails replaces the not-taken-over mark of an earlier refusal, so what it leaves is the
// Addon's: recorded and upgraded, or removed when the Addon is deleted.
func TestTheAddonsOwnFailedInstallReplacesTheNotTakenOverMark(t *testing.T) {
	failedOwnInstall := func(t *testing.T) (*AddonController, *v1.Addon, *action.Configuration, *gomonkey.Patches) {
		addon := takeoverAddon()
		addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Status: releaseNotTakenOver}
		r := newHelmAddonController(t, testCluster("c1"), addon)
		require.ErrorContains(t, r.handleInstallError(context.Background(), addon, false, &release.Release{Name: "lws", Version: 1}, errors.New("timed out")), "timed out")
		require.Equal(t, releaseInstallFailed, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status)
		cfg := newMemActionConfig(t, "lws", 1)
		setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
			rel.Chart = &chart.Chart{Metadata: testChartMetadata}
			rel.Info.Status = release.StatusFailed
		})
		return r, addon, cfg, patchAddonHelmWithChart(r, cfg, createTestChart(t))
	}
	t.Run("recorded and upgraded", func(t *testing.T) {
		r, addon, cfg, patches := failedOwnInstall(t)
		defer patches.Reset()
		require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
		require.Equal(t, 1, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version)
		require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
		last, err := cfg.Releases.Last("lws")
		require.NoError(t, err)
		require.Equal(t, 2, last.Version)
	})
	t.Run("removed with the Addon", func(t *testing.T) {
		r, addon, cfg, patches := failedOwnInstall(t)
		defer patches.Reset()
		require.NoError(t, r.Delete(context.Background(), addon))
		require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(addon), addon))
		for i := 0; i < 2; i++ {
			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
		}
		_, err := cfg.Releases.Get("lws", 1)
		require.Error(t, err, "the Addon's own failed install is not left behind")
	})
}

// The takeover of another chart version records the release before upgrading it, so an upgrade that fails is tried
// again as an upgrade of the Addon's release instead of the release being refused as a foreign failed one.
func TestAFailedTakeoverUpgradeIsRetriedAsAnUpgrade(t *testing.T) {
	addon := takeoverAddon()
	r := newHelmAddonController(t, testCluster("c1"), addon)
	cfg := newMemActionConfig(t, "lws", 1)
	setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: &chart.Metadata{Name: "testchart", Version: "0.0.9"}}
	})
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
	defer patches.Reset()

	failing := gomonkey.ApplyPrivateMethod(r, "executeUpgrade",
		func(_ context.Context, _ *v1.Addon, _ *action.Upgrade, _, _ string) error {
			return errors.New("upgrade failed")
		})
	require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "upgrade failed")
	failing.Reset()
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	require.Equal(t, 1, hs.Version, "the release is the Addon's from the takeover on")
	require.Nil(t, hs.Template, "it does not run the Addon's template yet")

	require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 2, last.Version)
	require.Equal(t, "0.1.0", last.Chart.Metadata.Version)
	require.Equal(t, "platform-lws.v0.8.0", addon.Status.AddonSourceStatus.HelmRepositoryStatus.Template.Name)
}

func TestATakeoverUpgradeWaitsUntilTheReleaseIsRecorded(t *testing.T) {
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
	setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
		rel.Chart = &chart.Chart{Metadata: &chart.Metadata{Name: "testchart", Version: "0.0.9"}}
	})
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
	defer patches.Reset()

	require.ErrorContains(t, r.guaranteeHelmAddon(context.Background(), addon), "the status cannot be written")
	last, err := cfg.Releases.Last("lws")
	require.NoError(t, err)
	require.Equal(t, 1, last.Version, "no upgrade before the Addon owns the release")
}

// An Addon outside a suite records a release of its name as it always did: no refusal and no upgrade, which on an
// adopted cluster would act on a release the customer runs.
func TestAnAddonOutsideASuiteRecordsAReleaseAsBefore(t *testing.T) {
	for _, status := range []release.Status{release.StatusPendingInstall, release.StatusDeployed} {
		addon := takeoverAddon()
		addon.Labels = nil
		r := newHelmAddonController(t, testCluster("c1"), addon)
		cfg := newMemActionConfig(t, "lws", 1)
		setRelease(t, cfg.Releases, 1, func(rel *release.Release) {
			rel.Chart = &chart.Chart{Metadata: &chart.Metadata{Name: "lws", Version: "9.9.9"}}
			rel.Info.Status = status
		})
		patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
		require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon), status)
		patches.Reset()
		require.Equal(t, 1, addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version, status)
		last, err := cfg.Releases.Last("lws")
		require.NoError(t, err)
		require.Equal(t, 1, last.Version, "%s: helm does not run", status)
	}
}

// deletingSuite is lwsSuite being deleted.
func deletingSuite() *v1.AddonSuite {
	s := lwsSuite()
	now := metav1.Now()
	s.DeletionTimestamp, s.Finalizers = &now, []string{"test"}
	return s
}

// A suite's Addon carrying keep-release that its own suite deletes, because the service goes or the suite is being
// deleted, uninstalls its release: nobody is left to take it over.
func TestDeletingASuitesAddonWithKeepReleaseUninstallsWhenOnlyItsSuiteHeldIt(t *testing.T) {
	for name, suite := range map[string]*v1.AddonSuite{"its suite": lwsSuite(), "its suite being deleted": deletingSuite()} {
		t.Run(name, func(t *testing.T) {
			addon := deletedAddon(true)
			addon.Labels = map[string]string{v1.AddonSuiteLabel: "platform", v1.AddonServiceLabel: "lws"}
			r := newHelmAddonController(t, testCluster("c1"), addon, suite)
			cfg := newMemActionConfig(t, "lws", 1)
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()
			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			_, err := cfg.Releases.Get("lws", 1)
			require.Error(t, err, "the release is uninstalled, not orphaned")
		})
	}
}

func TestClusterReleasesLeavesOutSuitesBeingDeletedAndTheExceptedSuite(t *testing.T) {
	cluster := testCluster("c1")
	r := newPlaneReconciler(t, cluster, deletingSuite())
	held, err := clusterReleases(context.Background(), r.Client, cluster, releaseHolders{strict: true})
	require.NoError(t, err)
	require.Empty(t, held, "a suite being deleted installs nothing")

	r = newPlaneReconciler(t, cluster, lwsSuite())
	held, err = clusterReleases(context.Background(), r.Client, cluster, releaseHolders{exceptSuite: "platform"})
	require.NoError(t, err)
	require.Empty(t, held)
	held, err = clusterReleases(context.Background(), r.Client, cluster, releaseHolders{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{v1.SuiteRelease("c1", "default", "lws"): "AddonSuite platform"}, held)
}

// One suite with an invalid selector does not stop the default Addons of every cluster; only a deletion, where a
// wrong guess would uninstall a release, fails on it.
func TestAnInvalidSuiteSelectorIsLeftOutOfTheDefaultAddons(t *testing.T) {
	template := &v1.AddonTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "lws.0.8.0", Labels: map[string]string{v1.AddonDefaultLabel: ""}},
		Spec:       v1.AddonTemplateSpec{Type: v1.AddonTemplateHelm, HelmDefaultNamespace: "lws-system"},
	}
	bad := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "bad-selector"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "platform", Operator: "Bogus", Values: []string{"true"}}}}},
		Services: []v1.SuiteService{{Name: "victoriametrics"}}}}
	cluster := testCluster("c1")
	r := newPlaneReconciler(t, template, cluster, bad)
	_, err := r.guaranteeDefaultAddon(context.Background(), cluster)
	require.NoError(t, err)
	require.False(t, apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKey{Name: "c1-lws"}, &v1.Addon{})),
		"the default Addon is created despite the unrelated suite")
	held, err := clusterReleases(context.Background(), r.Client, cluster, releaseHolders{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{v1.SuiteRelease("c1", "lws-system", "lws"): "Addon c1-lws"}, held)
}
