/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

type fakeSuiteProber struct {
	notReady map[string]string // cluster/release -> reason
	calls    int
	purged   []string // cluster/namespace/release, in call order
	purgeErr error
	// addonsAtPurge lists the Addons that existed when each purge ran.
	addonsAtPurge [][]string
	list          func() []string
}

func (p *fakeSuiteProber) deleteVolumeClaims(_ context.Context, cluster *v1.Cluster, namespace, release string) error {
	if p.purgeErr != nil {
		return p.purgeErr
	}
	p.purged = append(p.purged, cluster.Name+"/"+namespace+"/"+release)
	if p.list != nil {
		p.addonsAtPurge = append(p.addonsAtPurge, p.list())
	}
	return nil
}

func (p *fakeSuiteProber) probe(_ context.Context, cluster *v1.Cluster, _, release string, _ []v1.SuiteWaitTarget) (bool, string, error) {
	p.calls++
	if reason, ok := p.notReady[cluster.Name+"/"+release]; ok {
		return false, reason, nil
	}
	return true, "", nil
}

type suiteTest struct {
	t      *testing.T
	r      *AddonSuiteController
	prober *fakeSuiteProber
	now    time.Time
}

func newSuiteTest(t *testing.T, objs ...client.Object) *suiteTest {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1.AddonSuite{}, &v1.Addon{}, &v1.AddonTemplate{}).
		WithObjects(objs...).Build()
	st := &suiteTest{t: t, prober: &fakeSuiteProber{notReady: map[string]string{}},
		now: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)}
	st.r = &AddonSuiteController{Client: cl, apiReader: cl, scheme: scheme, prober: st.prober, now: func() time.Time { return st.now }}
	return st
}

func suiteCluster(name string) *v1.Cluster {
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"dataplane": "true"}}}
	c.Status.ControlPlaneStatus.Phase = v1.ReadyPhase
	return c
}

func testSuite(clusters ...string) *v1.AddonSuite {
	return &v1.AddonSuite{
		ObjectMeta: metav1.ObjectMeta{Name: "dataplane", Generation: 1},
		Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Names: clusters},
			Params:   map[string]string{"retention": "30"},
			Services: []v1.SuiteService{
				{Name: "postgres", Chart: v1.SuiteChart{URL: "oci://r/postgres", Version: "1.0.0"}},
				{Name: "victoriametrics", Chart: v1.SuiteChart{URL: "oci://r/vm", Version: "1.0.0"},
					Values: "retention: {{ .params.retention }}d\ncluster: {{ .cluster.name }}\n"},
				{Name: "telemetry-gateway", Chart: v1.SuiteChart{URL: "oci://r/tg", Version: "1.0.0"},
					DependsOn: []string{"postgres", "victoriametrics"}},
				{Name: "rdma-exporter", Chart: v1.SuiteChart{URL: "oci://r/rdma", Version: "1.0.0"},
					DependsOn: []string{"telemetry-gateway"}},
			},
		},
	}
}

func (st *suiteTest) reconcile() ctrlruntime.Result {
	st.t.Helper()
	res, err := st.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "dataplane"}})
	require.NoError(st.t, err)
	return res
}

func (st *suiteTest) suite() *v1.AddonSuite {
	st.t.Helper()
	s := &v1.AddonSuite{}
	require.NoError(st.t, st.r.Get(context.Background(), types.NamespacedName{Name: "dataplane"}, s))
	return s
}

func (st *suiteTest) update(mutate func(s *v1.AddonSuite)) {
	st.t.Helper()
	s := st.suite()
	mutate(s)
	s.Generation++
	require.NoError(st.t, st.r.Update(context.Background(), s))
}

func (st *suiteTest) addon(name string) *v1.Addon {
	st.t.Helper()
	a := &v1.Addon{}
	err := st.r.Get(context.Background(), types.NamespacedName{Name: name}, a)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(st.t, err)
	return a
}

func (st *suiteTest) addonNames() []string {
	st.t.Helper()
	list := &v1.AddonList{}
	require.NoError(st.t, st.r.List(context.Background(), list))
	var names []string
	for _, a := range list.Items {
		names = append(names, a.Name)
	}
	return names
}

func (st *suiteTest) templateNames() []string {
	st.t.Helper()
	list := &v1.AddonTemplateList{}
	require.NoError(st.t, st.r.List(context.Background(), list))
	var names []string
	for _, a := range list.Items {
		names = append(names, a.Name)
	}
	return names
}

// deploy plays the Addon controller: helm deployed the Addon's current template and values.
func (st *suiteTest) deploy(name string) {
	st.t.Helper()
	a := st.addon(name)
	require.NotNil(st.t, a, name)
	h := a.Spec.AddonSource.HelmRepository
	a.Status.Phase = v1.AddonRunning
	version := 1
	if hs := a.Status.AddonSourceStatus.HelmRepositoryStatus; hs != nil && hs.Version > 0 {
		version = hs.Version + 1
	}
	a.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{
		Status: v1.AddonDeployed, Template: h.Template.DeepCopy(), Values: h.Values, Version: version,
	}
	require.NoError(st.t, st.r.Status().Update(context.Background(), a))
}

func (st *suiteTest) setAddonStatus(name string, mutate func(a *v1.Addon)) {
	st.t.Helper()
	a := st.addon(name)
	require.NotNil(st.t, a, name)
	mutate(a)
	require.NoError(st.t, st.r.Status().Update(context.Background(), a))
}

// installAll reconciles and deploys every Addon until the suite is ready.
func (st *suiteTest) installAll() {
	st.t.Helper()
	for i := 0; i < 20; i++ {
		st.reconcile()
		if meta.IsStatusConditionTrue(st.suite().Status.Conditions, v1.AddonSuiteConditionReady) {
			return
		}
		list := &v1.AddonList{}
		require.NoError(st.t, st.r.List(context.Background(), list))
		for _, a := range list.Items {
			if !addonDeployed(&a, a.Spec.AddonSource.HelmRepository.Template.Name, a.Spec.AddonSource.HelmRepository.Values) {
				st.deploy(a.Name)
			}
		}
	}
	st.t.Fatalf("suite did not become ready: %+v", st.suite().Status)
}

// settle reconciles and deploys the Addons until a pass creates nothing new, without expecting every cluster to
// be ready: a suite that selects a cluster that is away never is.
func (st *suiteTest) settle() {
	st.t.Helper()
	for i := 0; i < 20; i++ {
		st.reconcile()
		list := &v1.AddonList{}
		require.NoError(st.t, st.r.List(context.Background(), list))
		pending := false
		for _, a := range list.Items {
			if !addonDeployed(&a, a.Spec.AddonSource.HelmRepository.Template.Name, a.Spec.AddonSource.HelmRepository.Values) {
				st.deploy(a.Name)
				pending = true
			}
		}
		if !pending {
			return
		}
	}
	st.t.Fatalf("the suite did not settle: %+v", st.suite().Status)
}

func clusterStatus(s *v1.AddonSuite, cluster string) *v1.SuiteClusterStatus {
	for i := range s.Status.Clusters {
		if s.Status.Clusters[i].Name == cluster {
			return &s.Status.Clusters[i]
		}
	}
	return nil
}

func serviceStatus(s *v1.AddonSuite, cluster, service string) *v1.SuiteServiceStatus {
	cs := clusterStatus(s, cluster)
	if cs == nil {
		return nil
	}
	for i := range cs.Services {
		if cs.Services[i].Name == service {
			return &cs.Services[i]
		}
	}
	return nil
}

func TestSuiteInstallsInDependencyOrder(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), testSuite("c1", "c2"))
	st.reconcile() // finalizer
	assert.Contains(t, st.suite().Finalizers, v1.AddonSuiteFinalizer)

	st.reconcile()
	assert.ElementsMatch(t, []string{
		"dataplane-postgres.1.0.0", "dataplane-victoriametrics.1.0.0", "dataplane-telemetry-gateway.1.0.0", "dataplane-rdma-exporter.1.0.0",
	}, st.templateNames())
	assert.ElementsMatch(t, []string{"c1.dataplane.postgres", "c1.dataplane.victoriametrics", "c2.dataplane.postgres", "c2.dataplane.victoriametrics"}, st.addonNames())

	vm := st.addon("c1.dataplane.victoriametrics")
	assert.Equal(t, "dataplane", vm.Labels[v1.AddonSuiteLabel])
	assert.Equal(t, "false", vm.Labels[v1.AddonAutoUpgradeLabel])
	assert.Equal(t, "victoriametrics", vm.Spec.AddonSource.HelmRepository.ReleaseName)
	assert.Equal(t, v1.DefaultDataplaneNamespace, vm.Spec.AddonSource.HelmRepository.Namespace)
	assert.Equal(t, "dataplane-victoriametrics.1.0.0", vm.Spec.AddonSource.HelmRepository.Template.Name)
	assert.Equal(t, "cluster: c1\nretention: 30d\n", vm.Spec.AddonSource.HelmRepository.Values)
	assert.Equal(t, "c1", vm.Spec.Cluster.Name)
	require.Len(t, vm.OwnerReferences, 1)
	assert.Equal(t, "dataplane", vm.OwnerReferences[0].Name)

	s := st.suite()
	assert.Equal(t, v1.SuiteServiceInstalling, serviceStatus(s, "c1", "postgres").Phase)
	tg := serviceStatus(s, "c1", "telemetry-gateway")
	assert.Equal(t, v1.SuiteServiceBlocked, tg.Phase)
	assert.Equal(t, "waiting for postgres", tg.Message)
	assert.Equal(t, v1.SuiteClusterInstalling, clusterStatus(s, "c1").Phase)
	assert.False(t, meta.IsStatusConditionTrue(s.Status.Conditions, v1.AddonSuiteConditionReady))

	// Deployed but its Pods are not ready yet: still installing, and its dependents wait.
	st.prober.notReady["c1/postgres"] = "pod postgres-0 is not ready"
	for _, a := range []string{"c1.dataplane.postgres", "c1.dataplane.victoriametrics", "c2.dataplane.postgres", "c2.dataplane.victoriametrics"} {
		st.deploy(a)
	}
	st.reconcile()
	assert.Nil(t, st.addon("c1.dataplane.telemetry-gateway"))
	assert.NotNil(t, st.addon("c2.dataplane.telemetry-gateway"))
	assert.Equal(t, "pod postgres-0 is not ready", serviceStatus(st.suite(), "c1", "postgres").Message)

	delete(st.prober.notReady, "c1/postgres")
	st.installAll()
	s = st.suite()
	for _, c := range []string{"c1", "c2"} {
		assert.Equal(t, v1.SuiteClusterReady, clusterStatus(s, c).Phase)
	}
	assert.Equal(t, int64(1), s.Status.ObservedGeneration)
	require.Len(t, s.Status.Templates, 4)
	assert.Equal(t, ctrlruntime.Result{RequeueAfter: suiteRequeueSettled}, st.reconcile())
}

func TestSuiteMaxParallel(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = nil
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		suite.Spec.Services = append(suite.Spec.Services, v1.SuiteService{Name: n, Chart: v1.SuiteChart{URL: "oci://r/" + n, Version: "1.0.0"}})
	}
	suite.Spec.Rollout = &v1.SuiteRollout{MaxParallelServices: 2}
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	assert.ElementsMatch(t, []string{"c1.dataplane.a", "c1.dataplane.b"}, st.addonNames())
	assert.Equal(t, "waiting for a free slot (2 services at a time)", serviceStatus(st.suite(), "c1", "c").Message)

	st.deploy("c1.dataplane.a")
	st.reconcile()
	assert.ElementsMatch(t, []string{"c1.dataplane.a", "c1.dataplane.b", "c1.dataplane.c"}, st.addonNames())
}

func TestSuiteUpgradesOneClusterAtATime(t *testing.T) {
	suite := testSuite("c1", "c2")
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c2"}}
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), suite)
	st.installAll()

	st.update(func(s *v1.AddonSuite) { s.Spec.Services[1].Chart.Version = "1.1.0" })
	st.reconcile()
	assert.Equal(t, "dataplane-victoriametrics.1.1.0", st.addon("c2.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name)
	assert.Equal(t, "dataplane-victoriametrics.1.0.0", st.addon("c1.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name)
	s := st.suite()
	assert.Equal(t, "1.0.0", serviceStatus(s, "c2", "victoriametrics").Version, "the version helm deployed, until it deploys the new one")
	assert.Equal(t, v1.SuiteClusterUpgrading, clusterStatus(s, "c2").Phase)
	assert.Equal(t, "the upgrade waits for cluster c2", serviceStatus(s, "c1", "victoriametrics").Message)
	assert.Contains(t, st.templateNames(), "dataplane-victoriametrics.1.0.0", "the old template is still in use")

	st.deploy("c2.dataplane.victoriametrics")
	st.reconcile()
	assert.Equal(t, "dataplane-victoriametrics.1.1.0", st.addon("c1.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name)

	st.deploy("c1.dataplane.victoriametrics")
	st.reconcile()
	assert.True(t, meta.IsStatusConditionTrue(st.suite().Status.Conditions, v1.AddonSuiteConditionReady))
	assert.NotContains(t, st.templateNames(), "dataplane-victoriametrics.1.0.0")
	assert.Equal(t, "1.1.0", serviceStatus(st.suite(), "c1", "victoriametrics").Version)
}

// staleSuiteClient reads the suite as it was before the controller's last status write, as the informer cache can
// right after that write. The rest is read as it is.
type staleSuiteClient struct {
	client.Client
	stale *v1.AddonSuite
}

func (c *staleSuiteClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if s, ok := obj.(*v1.AddonSuite); ok {
		c.stale.DeepCopyInto(s)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestSuiteDecidesFromTheStatusItLastWrote(t *testing.T) {
	suite := testSuite("c1", "c2")
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c1", "c2"}}
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), suite)
	st.installAll()
	st.update(func(s *v1.AddonSuite) { s.Spec.Services[1].Chart.Version = "1.1.0" })
	stale := st.suite()
	st.reconcile()
	require.Equal(t, v1.SuiteServiceInstalling, serviceStatus(st.suite(), "c1", "victoriametrics").Phase)

	// The cache has the Addon the upgrade on c1 changed, but not the status that says the upgrade runs: there the
	// service is still ready at the old version.
	fresh := st.r.Client
	st.r.Client = &staleSuiteClient{Client: fresh, stale: stale}
	st.reconcile()
	st.r.Client = fresh
	vm := serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceInstalling, vm.Phase, "the upgrade on c1 was taken for ready: %+v", vm)
	assert.Equal(t, "dataplane-victoriametrics.1.0.0", st.addon("c2.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name,
		"the upgrade went on to c2 before c1 was done")
}

func TestSuiteFollowsTheAddonControllersRetries(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.reconcile()
	st.reconcile()
	st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) { a.Status.Phase = v1.AddonError })
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceFailed, pg.Phase)
	assert.Equal(t, v1.SuiteServiceHelmFailed, pg.Reason)
	assert.Equal(t, "helm reports the release as error; the Addon controller retries it: the cause is in the "+
		"resource-manager log of Addon c1.dataplane.postgres", pg.Message)

	st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) {
		a.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{
			Description: "helm chart install failed: timed out waiting for the condition"}
	})
	st.reconcile()
	assert.Equal(t, "helm reports the release as error; the Addon controller retries it: helm chart install failed: "+
		"timed out waiting for the condition", serviceStatus(st.suite(), "c1", "postgres").Message, "helm's error, as the Addon controller recorded it")
	assert.Equal(t, v1.SuiteClusterFailed, clusterStatus(st.suite(), "c1").Phase)
	assert.Empty(t, st.addon("c1.dataplane.postgres").Annotations, "the suite does not touch the Addon")

	// Long after, the Addon controller's own retry succeeds: the wait for readiness starts then.
	st.now = st.now.Add(time.Hour)
	st.deploy("c1.dataplane.postgres")
	st.prober.notReady["c1/postgres"] = "pod pg-0 is not ready"
	st.reconcile()
	pg = serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceInstalling, pg.Phase, "not failed at once for a timeout it has not had")
	assert.True(t, st.now.Equal(pg.StartedAt.Time), "%v", pg.StartedAt)

	delete(st.prober.notReady, "c1/postgres")
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceReady, serviceStatus(st.suite(), "c1", "postgres").Phase)
}

func TestSuiteRetryByHandWaitsAgain(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.reconcile()
	st.reconcile()
	st.deploy("c1.dataplane.postgres")
	st.prober.notReady["c1/postgres"] = "pod pg-0 is not ready"
	st.reconcile()
	st.now = st.now.Add(suiteDefaultWaitTimeout + time.Second)
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceFailed, serviceStatus(st.suite(), "c1", "postgres").Phase)
	st.now = st.now.Add(time.Minute)
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceFailed, serviceStatus(st.suite(), "c1", "postgres").Phase, "a timed-out service stays failed")

	st.update(func(s *v1.AddonSuite) { v1.SetAnnotation(s, v1.AddonSuiteRetryAnnotation, "c1") })
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceInstalling, pg.Phase)
	assert.True(t, st.now.Equal(pg.StartedAt.Time), "the timeout counts from the retry")
	assert.False(t, v1.HasAnnotation(st.suite(), v1.AddonSuiteRetryAnnotation), "the retry annotation is consumed")
}

func TestSuiteReadyServiceIsDegradedNotTimedOut(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()

	// A day later the Addon's status is reset, as when helm briefly cannot find the release.
	st.now = st.now.Add(24 * time.Hour)
	st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) { a.Status = v1.AddonStatus{} })
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceReady, pg.Phase)
	require.NotNil(t, pg.Healthy)
	assert.False(t, *pg.Healthy)
	assert.Equal(t, v1.SuiteClusterDegraded, clusterStatus(st.suite(), "c1").Phase)

	st.deploy("c1.dataplane.postgres")
	st.reconcile()
	assert.Equal(t, v1.SuiteClusterReady, clusterStatus(st.suite(), "c1").Phase)
}

func TestSuiteWaitRestartsWhenTheClusterComesBack(t *testing.T) {
	cluster := suiteCluster("c1")
	st := newSuiteTest(t, cluster, testSuite("c1"))
	st.reconcile()
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceInstalling, serviceStatus(st.suite(), "c1", "postgres").Phase)

	c := &v1.Cluster{}
	require.NoError(t, st.r.Get(context.Background(), types.NamespacedName{Name: "c1"}, c))
	c.Status.ControlPlaneStatus.Phase = ""
	require.NoError(t, st.r.Update(context.Background(), c))
	st.reconcile()
	st.now = st.now.Add(time.Hour)
	c.Status.ControlPlaneStatus.Phase = v1.ReadyPhase
	require.NoError(t, st.r.Update(context.Background(), c))
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceInstalling, pg.Phase, "the hour the cluster was away does not count")
	assert.True(t, st.now.Equal(pg.StartedAt.Time), "%v", pg.StartedAt)
}

func TestSuiteRemovesTheAddonsOfAClusterThatIsGone(t *testing.T) {
	suite := testSuite("c1", "c2")
	suite.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres"}
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), suite)
	st.installAll()

	require.NoError(t, st.r.Delete(context.Background(), &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}))
	for i := 0; i < 5; i++ {
		st.reconcile()
	}
	for _, name := range st.addonNames() {
		assert.False(t, strings.HasPrefix(name, "c1."), "%s is left on a cluster that is gone", name)
	}
	assert.Len(t, st.addonNames(), 4, "the Addons of c2 stay")
	assert.Equal(t, "the cluster does not exist", clusterStatus(st.suite(), "c1").Message)
	assert.Empty(t, st.prober.purged, "there is no cluster left to purge data on")
}

func TestSuiteReportsATemplateWithAnotherURL(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()

	st.update(func(s *v1.AddonSuite) { s.Spec.Services[0].Chart.URL = "oci://r/postgres-fork" })
	st.reconcile()
	ready := meta.FindStatusCondition(st.suite().Status.Conditions, v1.AddonSuiteConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, "TemplateConflict", ready.Reason)
	assert.Contains(t, ready.Message, "a new chart url needs a new version")
	tmpl := &v1.AddonTemplate{}
	require.NoError(t, st.r.Get(context.Background(), types.NamespacedName{Name: "dataplane-postgres.1.0.0"}, tmpl))
	assert.Equal(t, "oci://r/postgres", tmpl.Spec.URL, "the template is not patched in place")
}

func TestSuiteRequeuesAfterAddingItsFinalizer(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	assert.True(t, st.reconcile().Requeue)
	assert.Contains(t, st.suite().Finalizers, v1.AddonSuiteFinalizer)
}

func TestSuiteLeavesAClusterBeingDeletedOrReleased(t *testing.T) {
	suite := testSuite("c1")
	suite.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres"}
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()

	c := &v1.Cluster{}
	require.NoError(t, st.r.Get(context.Background(), types.NamespacedName{Name: "c1"}, c))
	c.Finalizers = []string{"test"}
	require.NoError(t, st.r.Update(context.Background(), c))
	require.NoError(t, st.r.Delete(context.Background(), c))
	// Uninstalling goes in reverse dependency order; postgres comes last.
	for i := 0; i < 5; i++ {
		st.reconcile()
	}
	assert.Empty(t, st.addonNames(), "the suite uninstalls and does not recreate the Addons")
	assert.Empty(t, st.prober.purged, "a cluster being deleted or released keeps its data")
}

func TestSuiteKeepsATemplateAHandMadeAddonUses(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()
	handMade := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c2-pg"}, Spec: v1.AddonSpec{
		Cluster: &corev1.ObjectReference{Name: "c2"},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "pg",
			Template: &corev1.ObjectReference{Name: "dataplane-postgres.1.0.0"}}},
	}}
	require.NoError(t, st.r.Create(context.Background(), handMade))

	st.update(func(s *v1.AddonSuite) { s.Spec.Services[0].Chart.Version = "1.1.0" })
	st.installAll()
	st.reconcile()
	assert.Contains(t, st.templateNames(), "dataplane-postgres.1.0.0", "the hand-made Addon still uses it")
	assert.Contains(t, st.templateNames(), "dataplane-postgres.1.1.0")
}

func TestSuiteTimesOut(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.reconcile()
	st.reconcile()
	st.now = st.now.Add(suiteDefaultWaitTimeout + time.Second)
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceFailed, pg.Phase)
	assert.Equal(t, v1.SuiteServiceTimeout, pg.Reason)
	assert.True(t, strings.HasPrefix(pg.Message, "not ready after 15m0s: waiting for helm"), pg.Message)
}

func TestSuiteFailsValuesThatDoNotRender(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:2]
	suite.Spec.Services[1].Values = "retention: {{ .params.missing }}\n"
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	vm := serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceFailed, vm.Phase)
	assert.Equal(t, v1.SuiteServiceInvalidValues, vm.Reason)
	assert.Empty(t, vm.Version, "nothing deployed yet")
	assert.Nil(t, st.addon("c1.dataplane.victoriametrics"))
	assert.Empty(t, serviceStatus(st.suite(), "c1", "postgres").Reason, "no reason without a failure")
}

// A service that failed for another reason than a timeout waits afresh once the cause is gone.
func TestSuiteValuesFailureDoesNotTurnIntoATimeout(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:2]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	require.Equal(t, v1.SuiteServiceInstalling, serviceStatus(st.suite(), "c1", "victoriametrics").Phase)

	st.update(func(s *v1.AddonSuite) { s.Spec.Params = nil })
	st.reconcile()
	vm := serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceInvalidValues, vm.Reason)
	assert.Nil(t, vm.StartedAt, "a values failure keeps no wait")

	st.now = st.now.Add(suiteDefaultWaitTimeout + time.Minute)
	st.update(func(s *v1.AddonSuite) { s.Spec.Params = map[string]string{"retention": "30"} })
	st.reconcile()
	vm = serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceInstalling, vm.Phase, "not failed at once for a timeout it has not had")
	assert.True(t, st.now.Equal(vm.StartedAt.Time), "%v", vm.StartedAt)
}

// While helm reports the release failed, the version last seen deployed stands.
func TestSuiteKeepsTheDeployedVersionWhileHelmFails(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()
	require.Equal(t, "1.0.0", serviceStatus(st.suite(), "c1", "postgres").Version)

	st.update(func(s *v1.AddonSuite) { s.Spec.Services[0].Chart.Version = "1.1.0" })
	st.reconcile()
	st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) {
		a.Status.Phase = v1.AddonPhaseType(v1.AddonFailed)
		a.Status.AddonSourceStatus.HelmRepositoryStatus.Status = v1.AddonFailed
		a.Status.AddonSourceStatus.HelmRepositoryStatus.Template = a.Spec.AddonSource.HelmRepository.Template.DeepCopy()
	})
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceHelmFailed, pg.Reason)
	assert.Equal(t, "1.0.0", pg.Version, "not the version helm failed to deploy")
}

func TestDeployedVersion(t *testing.T) {
	deployed := func(template string) *v1.Addon {
		a := &v1.Addon{}
		a.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Status: v1.AddonDeployed,
			Template: &corev1.ObjectReference{Name: template}}
		return a
	}
	assert.Equal(t, "1.2.0", deployedVersion(deployed("dataplane-victoriametrics.1.2.0"), "dataplane", "victoriametrics"))
	assert.Equal(t, "0.1.0-rc.1", deployedVersion(deployed("dataplane-vm.0.1.0-rc.1"), "dataplane", "vm"))
	assert.Empty(t, deployedVersion(deployed("other-victoriametrics.1.2.0"), "dataplane", "victoriametrics"))
	failed := deployed("dataplane-victoriametrics.1.3.0")
	failed.Status.AddonSourceStatus.HelmRepositoryStatus.Status = v1.AddonFailed
	assert.Empty(t, deployedVersion(failed, "dataplane", "victoriametrics"), "the template of a release helm did not deploy")
	assert.Empty(t, deployedVersion(&v1.Addon{}, "dataplane", "victoriametrics"))
	assert.Empty(t, deployedVersion(nil, "dataplane", "victoriametrics"))
}

func TestSuiteUsesTheHealthyCondition(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	st.deploy("c1.dataplane.postgres")
	setHealthy := func(status metav1.ConditionStatus) {
		st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) {
			meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: v1.AddonConditionHealthy, Status: status, Reason: "Probe", Message: "db down"})
		})
	}
	setHealthy(metav1.ConditionFalse)
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceInstalling, pg.Phase)
	assert.Equal(t, "the Addon reports Healthy=False: db down", pg.Message)
	assert.Equal(t, 0, st.prober.calls, "the data plane is not read when the Addon reports health")

	setHealthy(metav1.ConditionTrue)
	st.reconcile()
	pg = serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceReady, pg.Phase)
	require.NotNil(t, pg.Healthy)
	assert.True(t, *pg.Healthy)

	setHealthy(metav1.ConditionFalse)
	st.reconcile()
	s := st.suite()
	pg = serviceStatus(s, "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceReady, pg.Phase, "a ready service that turns unhealthy is not reinstalled")
	assert.False(t, *pg.Healthy)
	assert.Equal(t, v1.SuiteClusterDegraded, clusterStatus(s, "c1").Phase)
	assert.False(t, meta.IsStatusConditionTrue(s.Status.Conditions, v1.AddonSuiteConditionReady))
}

// The health probe checks the default targets only, so a service that waits for others is judged by them.
func TestSuiteWaitsForItsOwnTargetsDespiteTheHealthyCondition(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Services = suite.Spec.Services[:1]
	suite.Spec.Services[0].Wait = &v1.SuiteWait{For: []v1.SuiteWaitTarget{v1.SuiteWaitCRDs}}
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	st.deploy("c1.dataplane.postgres")
	setHealthy := func(status metav1.ConditionStatus) {
		st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) {
			meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: v1.AddonConditionHealthy, Status: status, Reason: "Probe"})
		})
	}

	setHealthy(metav1.ConditionTrue)
	st.prober.notReady["c1/postgres"] = "customresourcedefinition pgclusters.example.com is not ready"
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceInstalling, pg.Phase, "a healthy Addon is not ready before its CRDs are")
	assert.Equal(t, "customresourcedefinition pgclusters.example.com is not ready", pg.Message)

	setHealthy(metav1.ConditionFalse)
	delete(st.prober.notReady, "c1/postgres")
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceReady, serviceStatus(st.suite(), "c1", "postgres").Phase,
		"an unhealthy workload the service does not wait for does not hold it")
}

func TestWaitsByDefault(t *testing.T) {
	assert.True(t, waitsByDefault(nil))
	assert.True(t, waitsByDefault([]v1.SuiteWaitTarget{v1.SuiteWaitWorkloads, v1.SuiteWaitPods}))
	assert.False(t, waitsByDefault([]v1.SuiteWaitTarget{v1.SuiteWaitPods}))
	assert.False(t, waitsByDefault([]v1.SuiteWaitTarget{v1.SuiteWaitPods, v1.SuiteWaitWorkloads, v1.SuiteWaitCRDs}))
}

func TestSuiteUninstallsInReverseOrder(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.installAll()
	require.NoError(t, st.r.Delete(context.Background(), st.suite()))

	st.reconcile()
	assert.ElementsMatch(t, []string{"c1.dataplane.postgres", "c1.dataplane.victoriametrics", "c1.dataplane.telemetry-gateway"}, st.addonNames())
	st.reconcile()
	assert.ElementsMatch(t, []string{"c1.dataplane.postgres", "c1.dataplane.victoriametrics"}, st.addonNames())
	st.reconcile()
	assert.Empty(t, st.addonNames())
	st.reconcile()
	err := st.r.Get(context.Background(), types.NamespacedName{Name: "dataplane"}, &v1.AddonSuite{})
	assert.True(t, apierrors.IsNotFound(err), "the finalizer is removed once nothing is left")
}

func TestSuiteKeepsDataWhenUninstalling(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.installAll()
	require.NoError(t, st.r.Delete(context.Background(), st.suite()))
	for i := 0; i < 4; i++ {
		st.reconcile()
	}
	assert.Empty(t, st.addonNames())
	assert.Empty(t, st.prober.purged, "volume claims are kept unless the suite asks")
}

func TestSuitePurgesDataItIsAskedTo(t *testing.T) {
	suite := testSuite("c1")
	suite.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres, c2/victoriametrics"}
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.prober.list = st.addonNames
	st.installAll()
	require.NoError(t, st.r.Delete(context.Background(), st.suite()))
	for i := 0; i < 4; i++ {
		st.reconcile()
	}
	assert.Empty(t, st.addonNames())
	assert.Equal(t, []string{"c1/primus-safe-dataplane/postgres"}, st.prober.purged)
	require.Len(t, st.prober.addonsAtPurge, 1)
	assert.Contains(t, st.prober.addonsAtPurge[0], "c1.dataplane.postgres", "the claims go before the Addon")
}

func TestSuiteKeepsTheAddonWhenPurgingFails(t *testing.T) {
	suite := testSuite("c1")
	suite.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres"}
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.installAll()
	st.prober.purgeErr = errors.New("cluster unreachable")
	require.NoError(t, st.r.Delete(context.Background(), st.suite()))
	for i := 0; i < 3; i++ {
		_, _ = st.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "dataplane"}})
	}
	assert.Equal(t, []string{"c1.dataplane.postgres"}, st.addonNames(), "postgres stays so that the purge is retried")
	st.prober.purgeErr = nil
	st.reconcile()
	assert.Empty(t, st.addonNames())
	assert.Equal(t, []string{"c1/primus-safe-dataplane/postgres"}, st.prober.purged)
}

func TestSuiteServiceDisabledOnACluster(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), testSuite("c1", "c2"))
	st.installAll()

	off := false
	st.update(func(s *v1.AddonSuite) {
		s.Spec.ClusterOverrides = []v1.SuiteClusterOverride{{Cluster: "c2",
			Services: []v1.SuiteServiceOverride{{Name: "rdma-exporter", Enabled: &off}}}}
	})
	st.reconcile()
	assert.Nil(t, st.addon("c2.dataplane.rdma-exporter"))
	assert.NotNil(t, st.addon("c1.dataplane.rdma-exporter"))
	st.reconcile()
	assert.Equal(t, v1.SuiteServiceDisabled, serviceStatus(st.suite(), "c2", "rdma-exporter").Phase)
	assert.Equal(t, v1.SuiteClusterReady, clusterStatus(st.suite(), "c2").Phase)

	st.update(func(s *v1.AddonSuite) { s.Spec.Clusters.Names = []string{"c1"}; s.Spec.ClusterOverrides = nil })
	st.reconcile()
	cs := clusterStatus(st.suite(), "c2")
	require.NotNil(t, cs)
	assert.Equal(t, v1.SuiteClusterUninstalling, cs.Phase)
	assert.Nil(t, st.addon("c2.dataplane.telemetry-gateway"), "telemetry-gateway goes first: nothing on c2 depends on it any more")
	assert.NotNil(t, st.addon("c2.dataplane.postgres"))
	st.reconcile()
	st.reconcile()
	assert.Nil(t, clusterStatus(st.suite(), "c2"))
	assert.ElementsMatch(t, []string{"c1.dataplane.postgres", "c1.dataplane.victoriametrics", "c1.dataplane.telemetry-gateway", "c1.dataplane.rdma-exporter"}, st.addonNames())
}

func TestSuiteDoesNotTakeOverAForeignAddon(t *testing.T) {
	foreign := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "c1.dataplane.postgres"}}
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"), foreign)
	st.reconcile()
	st.reconcile()
	pg := serviceStatus(st.suite(), "c1", "postgres")
	assert.Equal(t, v1.SuiteServiceFailed, pg.Phase)
	assert.Equal(t, "Addon c1.dataplane.postgres already exists and does not belong to this suite", pg.Message)
	assert.Equal(t, v1.SuiteServiceNameConflict, pg.Reason)
	assert.Empty(t, st.addon("c1.dataplane.postgres").Labels)
}

func releaseAddon(name, cluster, namespace, release string, labels map[string]string) *v1.Addon {
	return &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: v1.AddonSpec{
		Cluster:     &corev1.ObjectReference{Name: cluster},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: release, Namespace: namespace}},
	}}
}

func TestSuiteDoesNotInstallOverAReleaseAnotherAddonDrives(t *testing.T) {
	ns := v1.DefaultDataplaneNamespace
	holder := releaseAddon("c1.other.victoriametrics", "c1", ns, "victoriametrics", map[string]string{v1.AddonSuiteLabel: "other"})
	elsewhere := releaseAddon("c2-postgres", "c2", ns, "postgres", nil)
	otherNamespace := releaseAddon("c1-postgres", "c1", "", "postgres", nil)
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"), holder, elsewhere, otherNamespace)
	st.reconcile()
	st.reconcile()
	vm := serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceFailed, vm.Phase)
	assert.Equal(t, "helm release primus-safe-dataplane/victoriametrics is driven by Addon c1.other.victoriametrics; the suite does not install over it", vm.Message)
	assert.Equal(t, v1.SuiteServiceReleaseConflict, vm.Reason)
	assert.NotContains(t, st.addonNames(), "c1.dataplane.victoriametrics")
	assert.Contains(t, st.addonNames(), "c1.dataplane.postgres", "the same release on another cluster or in another namespace is free")

	require.NoError(t, st.r.Delete(context.Background(), holder))
	st.reconcile()
	assert.Contains(t, st.addonNames(), "c1.dataplane.victoriametrics", "installed once the release is free")
}

func TestSuiteUpgradesPastAClusterThatIsAway(t *testing.T) {
	// c1 is listed first in the rollout but does not exist, c2 is offline: neither may hold the upgrade of c3,
	// which would otherwise wait for as long as they are away.
	offline := suiteCluster("c2")
	offline.Status.ControlPlaneStatus.Phase = ""
	suite := testSuite("c1", "c2", "c3")
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c1", "c2", "c3"}}
	st := newSuiteTest(t, offline, suiteCluster("c3"), suite)
	st.settle()
	st.update(func(s *v1.AddonSuite) { s.Spec.Services[1].Chart.Version = "1.1.0" })
	st.reconcile()

	s := st.suite()
	assert.Equal(t, "the cluster does not exist", clusterStatus(s, "c1").Message)
	assert.Equal(t, "the cluster is not ready", clusterStatus(s, "c2").Message)
	assert.Equal(t, "dataplane-victoriametrics.1.1.0",
		st.addon("c3.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name,
		"c3 is upgraded although the clusters before it are away")
}

func TestSuiteDeleteDoesNotWaitForAClusterThatIsGone(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.installAll()
	require.NotEmpty(t, st.addonNames())

	// The cluster goes while the suite is being uninstalled. Its Addons are deleted but keep their finalizer
	// until the Addon controller runs; the suite must let go all the same.
	cluster := &v1.Cluster{}
	require.NoError(t, st.r.Get(context.Background(), types.NamespacedName{Name: "c1"}, cluster))
	require.NoError(t, st.r.Delete(context.Background(), cluster))
	suite := st.suite()
	suite.Finalizers = []string{v1.AddonSuiteFinalizer}
	require.NoError(t, st.r.Update(context.Background(), suite))
	require.NoError(t, st.r.Delete(context.Background(), suite))

	res, err := st.r.delete(context.Background(), st.suite())
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter, "the suite does not wait for Addons of a cluster that no longer exists")
}

func TestSuiteClusterNotReadyOrMissing(t *testing.T) {
	notReady := suiteCluster("c1")
	notReady.Status.ControlPlaneStatus.Phase = ""
	st := newSuiteTest(t, notReady, testSuite("c1", "c9"))
	st.reconcile()
	st.reconcile()
	assert.Empty(t, st.addonNames())
	s := st.suite()
	assert.Equal(t, "the cluster is not ready", clusterStatus(s, "c1").Message)
	assert.Equal(t, "the cluster does not exist", clusterStatus(s, "c9").Message)
}

func TestSelectClustersBySelectorInRolloutOrder(t *testing.T) {
	suite := testSuite()
	suite.Spec.Clusters = v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"dataplane": "true"}}}
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c3", "c1"}}
	other := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c0"}}
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), suiteCluster("c3"), suiteCluster("c4"), other, suite)
	clusters, missing, err := st.r.selectClusters(context.Background(), suite)
	require.NoError(t, err)
	assert.Empty(t, missing)
	var names []string
	for _, c := range clusters {
		names = append(names, c.Name)
	}
	assert.Equal(t, []string{"c3", "c1", "c2", "c4"}, names)
}

func TestSuitePausedDoesNothing(t *testing.T) {
	suite := testSuite("c1")
	suite.Spec.Paused = true
	st := newSuiteTest(t, suiteCluster("c1"), suite)
	st.reconcile()
	st.reconcile()
	assert.Empty(t, st.addonNames())
	assert.Empty(t, st.templateNames())
}

func TestRenderSuiteValues(t *testing.T) {
	spec := testSuite("c1").Spec
	spec.ClusterOverrides = []v1.SuiteClusterOverride{{
		Cluster: "c1", Params: map[string]string{"retention": "7"},
		Services: []v1.SuiteServiceOverride{{Name: "victoriametrics", Values: "extra:\n  a: 1\ncluster: override\n"}},
	}}
	vm := spec.Service("victoriametrics")
	got, err := renderSuiteValues(&spec, vm, "c1")
	require.NoError(t, err)
	assert.Equal(t, "cluster: override\nextra:\n  a: 1\nretention: 7d\n", got)

	got, err = renderSuiteValues(&spec, vm, "c2")
	require.NoError(t, err)
	assert.Equal(t, "cluster: c2\nretention: 30d\n", got)

	// No values render as "{}", not "": the Addon controller takes an empty value as "unchanged" and would
	// leave the values of the previous version deployed.
	got, err = renderSuiteValues(&spec, spec.Service("postgres"), "c1")
	require.NoError(t, err)
	assert.Equal(t, "{}\n", got)

	vm.Values = "size: {{ .params.size }}"
	_, err = renderSuiteValues(&spec, vm, "c1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "values of victoriametrics")

	// Merged as helm merges values: maps key by key, lists replaced, and a null in the override removes the key.
	vm.Values = "a:\n  b: 1\n  c: 2\nl: [1, 2]\ngone: x\n"
	spec.ClusterOverrides[0].Services[0].Values = "a:\n  c: 3\nl: [9]\ngone: null\n"
	got, err = renderSuiteValues(&spec, vm, "c1")
	require.NoError(t, err)
	assert.Equal(t, "a:\n  b: 1\n  c: 3\nl:\n- 9\n", got)
}

func TestRenderSuiteValuesQuotesParams(t *testing.T) {
	spec := testSuite("c1").Spec
	// A param is a plain string: pasted as it is, "# prod" would be a YAML comment and the colon would
	// change the structure. sprig's quote keeps it one value.
	spec.Params = map[string]string{"endpoint": "http://x:8080 # prod"}
	vm := spec.Service("victoriametrics")
	vm.Values = "url: {{ .params.endpoint | quote }}\n"
	got, err := renderSuiteValues(&spec, vm, "c1")
	require.NoError(t, err)
	assert.Equal(t, "url: 'http://x:8080 # prod'\n", got)

	// helm removes env and expandenv, and so does the suite: they would copy resource-manager's environment into
	// the values of an Addon.
	vm.Values = "password: {{ env \"DB_PASSWORD\" }}\n"
	_, err = renderSuiteValues(&spec, vm, "c2")
	assert.ErrorContains(t, err, `function "env" not defined`)

	vm.Values = "name: {{ .cluster.name | upper }}\n"
	got, err = renderSuiteValues(&spec, vm, "c1")
	require.NoError(t, err)
	assert.Equal(t, "name: C1\n", got)
}
