//go:build e2e

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package addonsuite

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	// The three-level suite: c depends on b, which depends on a.
	coreSuite     = "core"
	coreNamespace = "e2e-core"
	coreLabel     = "e2e.primus-safe/core"

	brokenSuite     = "broken"
	brokenNamespace = "e2e-broken"

	storeSuite     = "store"
	storeNamespace = "e2e-store"
	storeLabel     = "e2e.primus-safe/store"
	// releaseInstanceLabel is the label the suite deletes a release's volume claims by.
	releaseInstanceLabel = "app.kubernetes.io/instance"
)

var coreDependsOn = map[string][]string{"a": nil, "b": {"a"}, "c": {"b"}}

func TestAddonSuite(t *testing.T) {
	addons := startRecorder(t, &v1.AddonList{})
	suites := startRecorder(t, &v1.AddonSuiteList{})

	installed := t.Run("A1 a cluster added to a suite gets every service in dependency order", func(t *testing.T) {
		testInstall(t, addons, suites)
	})
	t.Run("A2 an upgrade changes one release and goes cluster by cluster, and stops where a service fails", func(t *testing.T) {
		if !installed {
			t.Skip("the suite A1 installs is not there")
		}
		testUpgrade(t, addons, suites)
	})
	t.Run("A2 a service helm fails is reported and holds back what depends on it", testHelmFailure)
	t.Run("A12 uninstalling keeps the data, unless the suite is asked to purge it", testDataKept)
}

func testInstall(t *testing.T, addons, suites *recorder) {
	dumpOnFailure(t, coreSuite)
	dp1, dp2 := planes[0], planes[1]

	// The in-process webhook is the one the apiserver calls: the schema accepts a dependency cycle, the webhook
	// refuses it. The apiserver can take a moment to pick up a new webhook configuration.
	eventually(t, time.Minute, "the webhook to refuse a dependency cycle", func() (bool, string) {
		cycle := &v1.AddonSuite{
			ObjectMeta: metav1.ObjectMeta{Name: "cycle"},
			Spec: v1.AddonSuiteSpec{
				Clusters: v1.SuiteClusterSelector{Names: []string{dp1.name}},
				Services: []v1.SuiteService{service("a", "0.1.0", "b"), service("b", "0.1.0", "a")},
			},
		}
		err := mgmt.Create(ctx, cycle)
		if err == nil {
			_ = mgmt.Delete(ctx, cycle)
			return false, "the suite was accepted"
		}
		return strings.Contains(err.Error(), "cycle"), err.Error()
	})

	labelCluster(t, dp1.name, coreLabel, "true")
	addonsFrom, suitesFrom := addons.mark(), suites.mark()
	require.NoError(t, mgmt.Create(ctx, &v1.AddonSuite{
		ObjectMeta: metav1.ObjectMeta{Name: coreSuite},
		Spec: v1.AddonSuiteSpec{
			Clusters:  v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{coreLabel: "true"}}},
			Namespace: coreNamespace,
			// Listed against their order: the order comes from dependsOn alone.
			Services: []v1.SuiteService{service("c", "0.1.0", "b"), service("b", "0.1.0", "a"), service("a", "0.1.0")},
			Rollout:  &v1.SuiteRollout{Order: []string{dp1.name, dp2.name}},
		},
	}))
	versions := map[string]string{"a": "0.1.0", "b": "0.1.0", "c": "0.1.0"}
	eventually(t, 3*time.Minute, "suite core to be ready on "+dp1.name, func() (bool, string) {
		return suiteSettled(getSuite(t, coreSuite), []string{dp1.name}, versions)
	})
	suite := getSuite(t, coreSuite)
	require.Equal(t, "AllClustersReady", readyCondition(suite).Reason)
	require.Len(t, suite.Status.Clusters, 1, "only %s is selected", dp1.name)
	require.ElementsMatch(t, []v1.SuiteTemplateStatus{
		{Service: "a", AddonTemplate: v1.SuiteAddonTemplateName(coreSuite, "a", "0.1.0"), Version: "0.1.0"},
		{Service: "b", AddonTemplate: v1.SuiteAddonTemplateName(coreSuite, "b", "0.1.0"), Version: "0.1.0"},
		{Service: "c", AddonTemplate: v1.SuiteAddonTemplateName(coreSuite, "c", "0.1.0"), Version: "0.1.0"},
	}, suite.Status.Templates)
	checkInstalledInOrder(t, addons.since(addonsFrom), suites.since(suitesFrom), dp1)
	for svc := range versions {
		require.Zero(t, helmRevision(t, dp2, coreNamespace, svc), "%s is installed on %s, which is not selected", svc, dp2.name)
	}

	// A new cluster: labelling it is all it takes.
	addonsFrom, suitesFrom = addons.mark(), suites.mark()
	labelCluster(t, dp2.name, coreLabel, "true")
	eventually(t, 3*time.Minute, "suite core to be ready on both clusters", func() (bool, string) {
		return suiteSettled(getSuite(t, coreSuite), []string{dp1.name, dp2.name}, versions)
	})
	checkInstalledInOrder(t, addons.since(addonsFrom), suites.since(suitesFrom), dp2)
	for svc := range versions {
		require.Equal(t, 1, helmRevision(t, dp1, coreNamespace, svc), "installing %s touched %s on %s", dp2.name, svc, dp1.name)
	}
}

// checkInstalledInOrder checks that the core suite created the Addons of a cluster as a, b, c, each once the
// one it depends on was running, held the later ones as blocked meanwhile, and that helm deployed each release once.
func checkInstalledInOrder(t *testing.T, addonEvents, suiteEvents []recorded, p *dataPlane) {
	t.Helper()
	require.Equal(t, []string{"a", "b", "c"}, creationOrder(t, addonEvents, coreSuite, p.name, coreDependsOn))
	require.True(t, sawService(suiteEvents, coreSuite, p.name, "b", v1.SuiteServiceBlocked, "waiting for a"),
		"the status never showed b on %s waiting for a", p.name)
	require.True(t, sawService(suiteEvents, coreSuite, p.name, "c", v1.SuiteServiceBlocked, "waiting for b"),
		"the status never showed c on %s waiting for b", p.name)
	var deployed []time.Time
	for _, svc := range []string{"a", "b", "c"} {
		rel := latestRelease(t, p, coreNamespace, svc)
		require.Equal(t, 1, rel.Version, "%s on %s", svc, p.name)
		require.Equal(t, release.StatusDeployed, rel.Info.Status, "%s on %s", svc, p.name)
		deployed = append(deployed, rel.Info.FirstDeployed.Time)
	}
	require.False(t, deployed[1].Before(deployed[0]) || deployed[2].Before(deployed[1]),
		"helm deployed a, b, c on %s at %v", p.name, deployed)
}

func testUpgrade(t *testing.T, addons, suites *recorder) {
	dumpOnFailure(t, coreSuite)
	dp1, dp2 := planes[0], planes[1]
	both := []string{dp1.name, dp2.name}
	setB := func(version string, wait *v1.SuiteWait) {
		updateSuite(t, coreSuite, func(s *v1.AddonSuite) {
			b := s.Spec.Service("b")
			b.Chart.Version, b.Wait = version, wait
		})
	}
	revisions := func() map[string]map[string]int {
		out := map[string]map[string]int{}
		for _, p := range planes {
			out[p.name] = map[string]int{}
			for _, svc := range []string{"a", "b", "c"} {
				out[p.name][svc] = helmRevision(t, p, coreNamespace, svc)
			}
		}
		return out
	}
	// checkRevisions checks that, from before, only b moved, by the given number of revisions on each cluster.
	checkRevisions := func(before map[string]map[string]int, bMoved map[string]int) {
		t.Helper()
		now := revisions()
		for _, p := range planes {
			require.Equal(t, before[p.name]["a"], now[p.name]["a"], "the release of a on %s changed", p.name)
			require.Equal(t, before[p.name]["c"], now[p.name]["c"], "the release of c on %s changed", p.name)
			require.Equal(t, before[p.name]["b"]+bMoved[p.name], now[p.name]["b"], "the release of b on %s", p.name)
		}
	}
	upgraded := map[string]string{"a": "0.1.0", "b": "0.2.0", "c": "0.1.0"}
	v020 := v1.SuiteAddonTemplateName(coreSuite, "b", "0.2.0")

	// Upgrade b. Its release alone moves, on dp1 and only then on dp2.
	before := revisions()
	addonsFrom, suitesFrom := addons.mark(), suites.mark()
	setB("0.2.0", nil)
	eventually(t, 3*time.Minute, "b to be upgraded on both clusters", func() (bool, string) {
		return suiteSettled(getSuite(t, coreSuite), both, upgraded)
	})
	checkRevisions(before, map[string]int{dp1.name: 1, dp2.name: 1})
	for _, p := range planes {
		rel := latestRelease(t, p, coreNamespace, "b")
		require.Equal(t, "0.2.0", rel.Chart.Metadata.Version, "b on %s", p.name)
		require.Equal(t, release.StatusDeployed, rel.Info.Status, "b on %s", p.name)
	}
	events := addons.since(addonsFrom)
	dp1Done := firstAddonEvent(events, func(a *v1.Addon) bool { return suiteAddon(a, coreSuite, dp1.name, "b") && deployedFrom(a, v020) })
	dp2Started := firstAddonEvent(events, func(a *v1.Addon) bool {
		return suiteAddon(a, coreSuite, dp2.name, "b") && specTemplate(a) == v020
	})
	require.True(t, dp1Done >= 0 && dp2Started > dp1Done,
		"b on %s was pointed at 0.2.0 (event %d) before helm deployed it on %s (event %d)", dp2.name, dp2Started, dp1.name, dp1Done)
	require.True(t, sawService(suites.since(suitesFrom), coreSuite, dp2.name, "b", v1.SuiteServicePending,
		"the upgrade waits for cluster "+dp1.name), "the status never showed the upgrade of b on %s waiting for %s", dp2.name, dp1.name)

	// Upgrade b to a version that never becomes ready. It fails on dp1, and the rollout stops there.
	before = revisions()
	setB("0.3.0", &v1.SuiteWait{Timeout: &metav1.Duration{Duration: 30 * time.Second}})
	eventually(t, 3*time.Minute, "b to fail on "+dp1.name, func() (bool, string) {
		suite := getSuite(t, coreSuite)
		b := suiteService(suite, dp1.name, "b")
		if suite.Status.ObservedGeneration != suite.Generation || b == nil || b.Phase != v1.SuiteServiceFailed {
			return false, fmt.Sprintf("b on %s is %+v", dp1.name, b)
		}
		return true, ""
	})
	suite := getSuite(t, coreSuite)
	b1 := suiteService(suite, dp1.name, "b")
	t.Logf("b on %s failed: %s", dp1.name, b1.Message)
	require.Equal(t, v1.SuiteServiceTimeout, b1.Reason)
	require.Contains(t, b1.Message, "not ready after 30s")
	require.Equal(t, v1.SuiteClusterFailed, suiteCluster(suite, dp1.name).Phase)
	require.Equal(t, "b: "+b1.Message, suiteCluster(suite, dp1.name).Message)
	ready := readyCondition(suite)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, "NotReady", ready.Reason)
	require.Equal(t, dp1.name+": b: "+b1.Message, ready.Message)
	b2 := suiteService(suite, dp2.name, "b")
	require.Equal(t, v1.SuiteServicePending, b2.Phase)
	require.Equal(t, "the upgrade waits for cluster "+dp1.name, b2.Message)
	require.Equal(t, "0.2.0", b2.Version)
	for _, svc := range []string{"a", "c"} {
		require.Equal(t, v1.SuiteServiceReady, suiteService(suite, dp1.name, svc).Phase, "%s on %s", svc, dp1.name)
	}
	consistently(t, 20*time.Second, "the rollout must stay stopped at "+dp1.name, func() (bool, string) {
		addon := &v1.Addon{}
		if err := mgmt.Get(ctx, client.ObjectKey{Name: v1.SuiteAddonName(dp2.name, coreSuite, "b")}, addon); err != nil {
			return false, err.Error()
		}
		if specTemplate(addon) != v020 {
			return false, fmt.Sprintf("b on %s was pointed at %s", dp2.name, specTemplate(addon))
		}
		return true, ""
	})
	// helm deployed 0.3.0 on dp1; the suite's wait is what failed it. dp2 never saw it.
	checkRevisions(before, map[string]int{dp1.name: 1, dp2.name: 0})
	history := helmHistory(t, dp1, coreNamespace, "b")
	require.Equal(t, "0.3.0", history[len(history)-1].Chart.Metadata.Version)
	require.Equal(t, release.StatusDeployed, history[len(history)-1].Info.Status)
	require.Equal(t, release.StatusSuperseded, history[len(history)-2].Info.Status)
	require.Equal(t, "0.2.0", latestRelease(t, dp2, coreNamespace, "b").Chart.Metadata.Version)

	// Going back to 0.2.0 recovers dp1; dp2 is already there.
	before = revisions()
	setB("0.2.0", nil)
	eventually(t, 3*time.Minute, "b to recover on both clusters", func() (bool, string) {
		return suiteSettled(getSuite(t, coreSuite), both, upgraded)
	})
	checkRevisions(before, map[string]int{dp1.name: 1, dp2.name: 0})
}

func testHelmFailure(t *testing.T) {
	dumpOnFailure(t, brokenSuite)
	dp1 := planes[0]
	require.NoError(t, mgmt.Create(ctx, &v1.AddonSuite{
		ObjectMeta: metav1.ObjectMeta{Name: brokenSuite},
		Spec: v1.AddonSuiteSpec{
			Clusters:  v1.SuiteClusterSelector{Names: []string{dp1.name}},
			Namespace: brokenNamespace,
			Services:  []v1.SuiteService{service("x", "0.1.0"), service("y", "0.1.0", "x")},
		},
	}))
	eventually(t, 2*time.Minute, "x to fail on "+dp1.name, func() (bool, string) {
		x := suiteService(getSuite(t, brokenSuite), dp1.name, "x")
		if x == nil || x.Phase != v1.SuiteServiceFailed {
			return false, fmt.Sprintf("x is %+v", x)
		}
		return true, ""
	})
	suite := getSuite(t, brokenSuite)
	x := suiteService(suite, dp1.name, "x")
	t.Logf("x on %s failed: %s", dp1.name, x.Message)
	require.Equal(t, v1.SuiteServiceHelmFailed, x.Reason)
	require.Contains(t, x.Message, "helm reports the release as")
	require.Contains(t, x.Message, "x-Not-A-Valid-Name")
	y := suiteService(suite, dp1.name, "y")
	require.Equal(t, v1.SuiteServiceBlocked, y.Phase)
	require.Equal(t, "waiting for x", y.Message)
	require.Equal(t, v1.SuiteClusterFailed, suiteCluster(suite, dp1.name).Phase)
	require.Equal(t, metav1.ConditionFalse, readyCondition(suite).Status)
	err := mgmt.Get(ctx, client.ObjectKey{Name: v1.SuiteAddonName(dp1.name, brokenSuite, "y")}, &v1.Addon{})
	require.True(t, apierrors.IsNotFound(err), "y was installed although x failed: %v", err)
	for _, rel := range helmHistory(t, dp1, brokenNamespace, "x") {
		require.NotEqual(t, release.StatusDeployed, rel.Info.Status, "helm deployed revision %d of x", rel.Version)
	}
	require.Zero(t, helmRevision(t, dp1, brokenNamespace, "y"))

	deleteSuite(t, brokenSuite)
	require.Zero(t, helmRevision(t, dp1, brokenNamespace, "x"), "deleting the suite left the release of x")
}

func testDataKept(t *testing.T) {
	dumpOnFailure(t, storeSuite)
	dp1 := planes[0]
	kube, err := kubernetes.NewForConfig(dp1.config)
	require.NoError(t, err)
	newStore := func(annotations map[string]string) *v1.AddonSuite {
		store := service("store", "0.1.0")
		store.Wait = &v1.SuiteWait{Timeout: &metav1.Duration{Duration: 3 * time.Minute}}
		return &v1.AddonSuite{
			ObjectMeta: metav1.ObjectMeta{Name: storeSuite, Annotations: annotations},
			Spec: v1.AddonSuiteSpec{
				Clusters:  v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{storeLabel: "true"}}},
				Namespace: storeNamespace,
				Services:  []v1.SuiteService{store},
			},
		}
	}
	waitReady := func(what string) {
		t.Helper()
		eventually(t, 4*time.Minute, what, func() (bool, string) {
			return suiteSettled(getSuite(t, storeSuite), []string{dp1.name}, map[string]string{"store": "0.1.0"})
		})
	}
	claims := func() map[string]corev1.PersistentVolumeClaim {
		t.Helper()
		list, err := kube.CoreV1().PersistentVolumeClaims(storeNamespace).List(ctx,
			metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=store"})
		require.NoError(t, err)
		out := map[string]corev1.PersistentVolumeClaim{}
		for _, pvc := range list.Items {
			out[pvc.Name] = pvc
		}
		return out
	}
	// uninstalled waits until the release, and with it the store's Pod, is gone from dp1.
	uninstalled := func(what string) {
		t.Helper()
		eventually(t, 3*time.Minute, what, func() (bool, string) {
			addons := &v1.AddonList{}
			require.NoError(t, mgmt.List(ctx, addons, client.MatchingLabels{v1.AddonSuiteLabel: storeSuite}))
			if len(addons.Items) > 0 {
				return false, fmt.Sprintf("Addon %s is %s", addons.Items[0].Name, addons.Items[0].Status.Phase)
			}
			if rev := helmRevision(t, dp1, storeNamespace, "store"); rev != 0 {
				return false, fmt.Sprintf("helm still has revision %d of store", rev)
			}
			pods, err := kube.CoreV1().Pods(storeNamespace).List(ctx, metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=store"})
			require.NoError(t, err)
			if len(pods.Items) > 0 {
				return false, "pod " + pods.Items[0].Name + " is still there"
			}
			return true, ""
		})
	}
	var kept map[string]corev1.PersistentVolumeClaim
	// checkKept checks that the claims are the ones first installed, still bound to the same volumes.
	checkKept := func(when string) {
		t.Helper()
		now := claims()
		require.Len(t, now, len(kept), "%s: claims %v", when, now)
		for name, was := range kept {
			pvc, ok := now[name]
			require.True(t, ok, "%s: claim %s is gone", when, name)
			require.Equal(t, was.UID, pvc.UID, "%s: claim %s was made again", when, name)
			require.Equal(t, corev1.ClaimBound, pvc.Status.Phase, "%s: claim %s", when, name)
			require.Equal(t, was.Spec.VolumeName, pvc.Spec.VolumeName, "%s: claim %s", when, name)
			pv, err := kube.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
			require.NoError(t, err, "%s: the volume of claim %s", when, name)
			require.Equal(t, corev1.VolumeBound, pv.Status.Phase, "%s: volume %s", when, pv.Name)
		}
	}

	// The webhook checks the cleanup annotation names services of the suite.
	err = mgmt.Create(ctx, newStore(map[string]string{v1.AddonSuitePurgeDataAnnotation: dp1.name + "/nosuch"}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "nosuch is not a service of the suite")

	labelCluster(t, dp1.name, storeLabel, "true")
	require.NoError(t, mgmt.Create(ctx, newStore(nil)))
	waitReady("the store to be installed")
	kept = claims()
	require.ElementsMatch(t, []string{"data-store-0", "store-kept"}, keys(kept))
	for name, pvc := range kept {
		require.Equal(t, corev1.ClaimBound, pvc.Status.Phase, "claim %s", name)
	}

	// The cluster leaves the selector: the store is uninstalled, its data stays.
	labelCluster(t, dp1.name, storeLabel, "")
	uninstalled("the store to be uninstalled once " + dp1.name + " left the selector")
	checkKept("after " + dp1.name + " left the selector")
	// It comes back: the store is installed again, on the same volumes.
	labelCluster(t, dp1.name, storeLabel, "true")
	waitReady("the store to be installed again")
	checkKept("after " + dp1.name + " came back")

	// The suite is deleted: the data stays.
	deleteSuite(t, storeSuite)
	uninstalled("the store to be uninstalled with its suite")
	checkKept("after the suite was deleted")

	// With the cleanup annotation, deleting the suite deletes the claims, and the provisioner the volumes.
	require.NoError(t, mgmt.Create(ctx, newStore(map[string]string{v1.AddonSuitePurgeDataAnnotation: dp1.name + "/store"})))
	waitReady("the store to be installed with the cleanup annotation")
	checkKept("after the suite was created again")
	deleteSuite(t, storeSuite)
	uninstalled("the store to be uninstalled with its purging suite")
	eventually(t, 3*time.Minute, "the claims and their volumes to be deleted", func() (bool, string) {
		if left := claims(); len(left) > 0 {
			return false, fmt.Sprintf("claims %v are left", keys(left))
		}
		for name, pvc := range kept {
			_, err := kube.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
			if !apierrors.IsNotFound(err) {
				return false, fmt.Sprintf("volume %s of claim %s is still there (%v)", pvc.Spec.VolumeName, name, err)
			}
		}
		return true, ""
	})
	labelCluster(t, dp1.name, storeLabel, "")
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
