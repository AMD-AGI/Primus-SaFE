/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestDeletingAnAddonWithKeepReleaseLeavesTheRelease(t *testing.T) {
	for name, keep := range map[string]bool{"keep-release": true, "plain delete": false} {
		t.Run(name, func(t *testing.T) {
			cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
			addon := helmAddon("c1-lws", "lws")
			addon.Spec.Cluster = &corev1.ObjectReference{Name: "c1"}
			if keep {
				addon.Annotations = map[string]string{v1.AddonKeepReleaseAnnotation: v1.TrueStr}
			}
			now := metav1.Now()
			addon.DeletionTimestamp = &now
			addon.Finalizers = []string{v1.AddonFinalizer}
			addon.Status.Phase = v1.AddonDeleting
			r := newHelmAddonController(t, cluster, addon)
			cfg := newMemActionConfig(t, "lws", 1)
			patches := patchAddonHelm(r, cfg)
			defer patches.Reset()

			require.NoError(t, r.guaranteeHelmAddon(context.Background(), addon))
			require.Equal(t, v1.AddonPhaseType(v1.AddonDeleted), addon.Status.Phase)
			_, err := cfg.Releases.Get("lws", 1)
			if keep {
				require.NoError(t, err, "the release must stay for the Addon taking it over")
			} else {
				require.Error(t, err, "a plain delete uninstalls the release")
			}
		})
	}
}

// A suite's Addon on a release that is already deployed records it and leaves it as it is until the suite changes the
// chart version or the values, whatever values the release was deployed with.
func TestAnAddonTakesOverADeployedReleaseWithoutRunningHelm(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "c1.platform.lws", Labels: map[string]string{v1.AddonSuiteLabel: "platform", v1.AddonServiceLabel: "lws"}},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{Name: "c1"},
			AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
				ReleaseName: "lws", Namespace: "default", Values: "image:\n  tag: v0.8.0\n",
				Template: &corev1.ObjectReference{Name: "platform-lws.v0.8.0"},
			}},
		},
	}
	r := newHelmAddonController(t, cluster, addon)
	cfg := newMemActionConfig(t, "lws", 1)
	deployed, err := cfg.Releases.Get("lws", 1)
	require.NoError(t, err)
	deployed.Config = map[string]interface{}{"image": map[string]interface{}{"repository": "mirror/lws"}}
	require.NoError(t, cfg.Releases.Update(deployed))
	patches := patchAddonHelmWithChart(r, cfg, createTestChart(t))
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

func TestClusterReleasesSkipsOtherClustersAndBadSelectors(t *testing.T) {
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
		&v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "bad-selector"}, Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "platform", Operator: "Bogus", Values: []string{"true"}}}}},
			Services: []v1.SuiteService{vm}}},
		&v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "platform"}, Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"platform": "true"}}},
			Services: []v1.SuiteService{lws}}},
	}
	r := newPlaneReconciler(t, objs...)
	held, err := clusterReleases(context.Background(), r.Client, cluster)
	require.NoError(t, err)
	require.Equal(t, map[string]string{v1.SuiteRelease("c1", "lws-system", "lws"): "Addon c1-lws"}, held,
		"only this cluster's Addon holds a release; it keeps it over a suite that would install the same one")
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
		_, err = clusterReleases(context.Background(), cl, cluster)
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
