/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

// probeFixture is a dataPlaneProber whose admin and reader clients are fakes.
type probeFixture struct {
	prober  *dataPlaneProber
	cluster *v1.Cluster
	factory *commonclient.ClientFactory
	admin   *kubefake.Clientset
	reader  *kubefake.Clientset
	now     time.Time
	tokens  int
	health  []string
	healthy error
}

func newProbeFixture(t *testing.T, objs ...runtime.Object) *probeFixture {
	f := &probeFixture{
		cluster: &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}},
		admin:   kubefake.NewSimpleClientset(),
		reader:  kubefake.NewSimpleClientset(objs...),
		now:     time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
	}
	f.admin.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "token" {
			return false, nil, nil
		}
		f.tokens++
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{
			Token: "token", ExpirationTimestamp: metav1.NewTime(f.now.Add(time.Hour))}}, nil
	})
	p := newDataPlaneProber()
	p.now = func() time.Time { return f.now }
	p.newReader = func(cfg *rest.Config) (kubernetes.Interface, dynamic.Interface, error) {
		require.Equal(t, "token", cfg.BearerToken)
		require.Equal(t, proberRequestTimeout, cfg.Timeout)
		return f.reader, dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList"}), nil
	}
	p.callHealth = func(_ context.Context, _ kubernetes.Interface, namespace, service, port, path string) error {
		f.health = append(f.health, namespace+"/"+service+":"+port+path)
		return f.healthy
	}
	p.clients = commonutils.NewObjectManager()
	f.factory = commonclient.NewClientFactoryWithOnlyClient(context.Background(), f.cluster.Name, f.admin)
	p.clients.AddOrReplace(f.cluster.Name, f.factory)
	f.prober = p
	return f
}

func readyDeployment(name string) *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{ObjectMeta: releaseMeta(name), Spec: appsv1.DeploymentSpec{Replicas: &one},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, AvailableReplicas: 1}}
}

func releaseService(name string, annotations map[string]string, ports ...corev1.ServicePort) *corev1.Service {
	meta := releaseMeta(name)
	meta.Annotations = annotations
	return &corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{Ports: ports}}
}

func TestCheckRelease(t *testing.T) {
	healthPath := map[string]string{v1.AddonHealthPathAnnotation: "/healthz"}
	cases := []struct {
		name       string
		objs       []runtime.Object
		healthErr  error
		want       healthResult
		wantHealth []string
	}{
		{name: "ready, no health check", objs: []runtime.Object{readyPod("vm-0", true), readyDeployment("vm"),
			releaseService("vm", nil, corev1.ServicePort{Name: "http", Port: 8481})},
			want: healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}},
		{name: "a pod not ready", objs: []runtime.Object{readyPod("vm-0", false), readyDeployment("vm")},
			want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady, message: "pod vm-0 is not ready"}},
		{name: "health check on the first port", objs: []runtime.Object{readyPod("vm-0", true),
			releaseService("vm", healthPath, corev1.ServicePort{Name: "http", Port: 8481}, corev1.ServicePort{Name: "metrics", Port: 9100})},
			want: healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}, wantHealth: []string{"ns/vm:http/healthz"}},
		{name: "health check fails on the annotated port", objs: []runtime.Object{readyPod("vm-0", true),
			releaseService("vm", map[string]string{v1.AddonHealthPathAnnotation: "/ready", v1.AddonHealthPortAnnotation: "9100"},
				corev1.ServicePort{Name: "http", Port: 8481})},
			healthErr: errors.New("the server is currently unable to handle the request"),
			want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed,
				message: "service vm, port 9100, /ready: the server is currently unable to handle the request"},
			wantHealth: []string{"ns/vm:9100/ready"}},
		{name: "a health check alone is something to probe", objs: []runtime.Object{
			releaseService("vm", healthPath, corev1.ServicePort{Port: 8481})},
			want: healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}, wantHealth: []string{"ns/vm:8481/healthz"}},
		{name: "nothing labeled", objs: []runtime.Object{releaseService("vm", nil)},
			want: healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonNoWorkloads,
				message: "no Pod, workload or health check is labeled app.kubernetes.io/instance=vm in ns"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newProbeFixture(t, c.objs...)
			f.healthy = c.healthErr
			assert.Equal(t, c.want, f.prober.checkRelease(context.Background(), f.cluster, "ns", "vm"))
			assert.Equal(t, c.wantHealth, f.health)
		})
	}
}

func TestSuiteReadinessReadsAsTheProberAccount(t *testing.T) {
	ctx := context.Background()
	f := newProbeFixture(t, readyPod("vm-0", false))
	ok, reason, err := f.prober.probe(ctx, f.cluster, "ns", "vm", nil)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, "pod vm-0 is not ready", reason)
	assert.Equal(t, 1, f.tokens, "read through the prober account")

	f = newProbeFixture(t, readyPod("vm-0", true))
	ok, _, err = f.prober.probe(ctx, f.cluster, "ns", "vm", []v1.SuiteWaitTarget{v1.SuiteWaitPods, v1.SuiteWaitWorkloads, v1.SuiteWaitCRDs})
	require.NoError(t, err)
	assert.True(t, ok)

	f.reader.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("dial tcp: i/o timeout")
	})
	_, _, err = f.prober.probe(ctx, f.cluster, "ns", "vm", nil)
	assert.EqualError(t, err, "dial tcp: i/o timeout")

	_, _, err = newDataPlaneProber().probe(ctx, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c9"}}, "ns", "vm", nil)
	assert.Error(t, err)
}

func TestCheckReleaseWorkloadsNotReady(t *testing.T) {
	two := int32(2)
	cases := map[string]struct {
		obj  runtime.Object
		want string
	}{
		"deployment": {obj: &appsv1.Deployment{ObjectMeta: releaseMeta("vm"), Spec: appsv1.DeploymentSpec{Replicas: &two},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 2, AvailableReplicas: 1}},
			want: "deployment vm has 1 of 2 replicas available"},
		"statefulset": {obj: &appsv1.StatefulSet{ObjectMeta: releaseMeta("vm"), Spec: appsv1.StatefulSetSpec{Replicas: &two},
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdatedReplicas: 2, ReadyReplicas: 1}},
			want: "statefulset vm has 1 of 2 replicas ready"},
		"daemonset": {obj: &appsv1.DaemonSet{ObjectMeta: releaseMeta("vm"),
			Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 3, UpdatedNumberScheduled: 3, NumberAvailable: 2}},
			want: "daemonset vm has 2 of 3 pods available"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newProbeFixture(t, c.obj)
			got := f.prober.checkRelease(context.Background(), f.cluster, "ns", "vm")
			assert.Equal(t, healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady, message: c.want}, got)
		})
	}
}

func TestCheckReleaseListErrors(t *testing.T) {
	for _, resource := range []string{"pods", "deployments", "statefulsets", "daemonsets", "services"} {
		t.Run(resource, func(t *testing.T) {
			f := newProbeFixture(t)
			f.reader.PrependReactor("list", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("dial tcp: i/o timeout")
			})
			got := f.prober.checkRelease(context.Background(), f.cluster, "ns", "vm")
			assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, got.reason)
		})
	}
}

func TestCheckReleaseClusterUnreachable(t *testing.T) {
	f := newProbeFixture(t)
	f.reader.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("dial tcp: i/o timeout")
	})
	got := f.prober.checkRelease(context.Background(), f.cluster, "ns", "vm")
	assert.Equal(t, healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonClusterUnreachable,
		message: "dial tcp: i/o timeout"}, got)

	f = newProbeFixture(t)
	f.admin.PrependReactor("create", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	got = f.prober.checkRelease(context.Background(), f.cluster, "ns", "vm")
	assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, got.reason)
	assert.Contains(t, got.message, "set up the read-only prober account: forbidden")
}

func TestReaderSetsUpTheAccountAndRenewsItsToken(t *testing.T) {
	f := newProbeFixture(t)
	ctx := context.Background()
	_, err := f.prober.readerFor(ctx, f.cluster)
	require.NoError(t, err)

	_, err = f.admin.CoreV1().ServiceAccounts(proberNamespace).Get(ctx, proberAccount, metav1.GetOptions{})
	require.NoError(t, err)
	role, err := f.admin.RbacV1().ClusterRoles().Get(ctx, proberAccount, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, proberRules, role.Rules)
	for _, rule := range role.Rules {
		for _, verb := range rule.Verbs {
			assert.Contains(t, []string{"get", "list"}, verb, "read-only")
		}
		if strings.Contains(strings.Join(rule.Resources, ","), "services/proxy") {
			assert.Equal(t, []string{"get"}, rule.Verbs)
		}
	}
	binding, err := f.admin.RbacV1().ClusterRoleBindings().Get(ctx, proberAccount, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, proberAccount, binding.RoleRef.Name)
	assert.Equal(t, 1, f.tokens)

	f.now = f.now.Add(40 * time.Minute)
	_, err = f.prober.readerFor(ctx, f.cluster)
	require.NoError(t, err)
	assert.Equal(t, 1, f.tokens, "the token is reused while it has more than 10 minutes left")

	f.now = f.now.Add(15 * time.Minute)
	_, err = f.prober.readerFor(ctx, f.cluster)
	require.NoError(t, err)
	assert.Equal(t, 2, f.tokens, "renewed 10 minutes before it expires")

	// ClusterReconciler rebuilds the cluster's factory, for new credentials or endpoints.
	f.prober.clients.AddOrReplace(f.cluster.Name, commonclient.NewClientFactoryWithOnlyClient(ctx, f.cluster.Name, f.admin))
	_, err = f.prober.readerFor(ctx, f.cluster)
	require.NoError(t, err)
	assert.Equal(t, 3, f.tokens, "a new factory gives a new reader")
}

func TestEnsureProberAccessRepairsDrift(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: proberAccount},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: proberAccount},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}},
	)
	require.NoError(t, ensureProberAccess(ctx, kube))
	require.NoError(t, ensureProberAccess(ctx, kube), "idempotent")

	role, err := kube.RbacV1().ClusterRoles().Get(ctx, proberAccount, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, proberRules, role.Rules)
	binding, err := kube.RbacV1().ClusterRoleBindings().Get(ctx, proberAccount, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, proberAccount, binding.RoleRef.Name)
	assert.Equal(t, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: proberAccount, Namespace: proberNamespace}}, binding.Subjects)
}

func TestEnsureProberAccessReportsErrors(t *testing.T) {
	cases := []struct{ verb, resource string }{
		{"create", "serviceaccounts"},
		{"get", "clusterroles"},
		{"create", "clusterroles"},
		{"get", "clusterrolebindings"},
		{"create", "clusterrolebindings"},
	}
	for _, c := range cases {
		t.Run(c.verb+" "+c.resource, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset()
			kube.PrependReactor(c.verb, c.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("refused")
			})
			assert.EqualError(t, ensureProberAccess(context.Background(), kube), "refused")
		})
	}

	drifted := func() *kubefake.Clientset {
		return kubefake.NewSimpleClientset(
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: proberAccount}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: proberAccount},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"}})
	}
	for _, c := range []struct{ verb, resource string }{{"update", "clusterroles"}, {"delete", "clusterrolebindings"}} {
		t.Run(c.verb+" "+c.resource, func(t *testing.T) {
			kube := drifted()
			kube.PrependReactor(c.verb, c.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("refused")
			})
			assert.EqualError(t, ensureProberAccess(context.Background(), kube), "refused")
		})
	}
}

func TestReaderReportsErrors(t *testing.T) {
	ctx := context.Background()

	f := newProbeFixture(t)
	f.admin.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return a.GetSubresource() == "token", nil, errors.New("token refused")
	})
	_, err := f.prober.readerFor(ctx, f.cluster)
	assert.ErrorContains(t, err, "request a token for the read-only prober account: token refused")

	f = newProbeFixture(t)
	f.prober.newReader = func(*rest.Config) (kubernetes.Interface, dynamic.Interface, error) {
		return nil, nil, errors.New("bad config")
	}
	_, err = f.prober.readerFor(ctx, f.cluster)
	assert.EqualError(t, err, "bad config")

	// A token without an expiry is renewed after proberTokenTTL.
	f = newProbeFixture(t)
	f.admin.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "token" {
			return false, nil, nil
		}
		f.tokens++
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: "token"}}, nil
	})
	r, err := f.prober.readerFor(ctx, f.cluster)
	require.NoError(t, err)
	assert.Equal(t, f.now.Add(proberTokenTTL), r.expires)

	// A cluster ClusterReconciler keeps no factory for gives no client.
	_, err = newDataPlaneProber().readerFor(ctx, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c9"}})
	assert.ErrorContains(t, err, "the client of cluster c9 is not found")
}

// proxyResponse answers a proxied GET in a fake clientset.
type proxyResponse struct{ err error }

func (r proxyResponse) DoRaw(context.Context) ([]byte, error) { return []byte("ok"), r.err }
func (r proxyResponse) Stream(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("ok")), r.err
}

func TestDefaultReaderAndHealthCall(t *testing.T) {
	p := newDataPlaneProber()
	kube, dyn, err := p.newReader(&rest.Config{Host: "https://c1.example", BearerToken: "token"})
	require.NoError(t, err)
	assert.NotNil(t, kube)
	assert.NotNil(t, dyn)

	fake := kubefake.NewSimpleClientset()
	var got k8stesting.ProxyGetAction
	fake.PrependProxyReactor("services", func(a k8stesting.Action) (bool, rest.ResponseWrapper, error) {
		got = a.(k8stesting.ProxyGetAction)
		if got.GetPath() == "/broken" {
			return true, proxyResponse{err: errors.New("503")}, nil
		}
		return true, proxyResponse{}, nil
	})
	require.NoError(t, p.callHealth(context.Background(), fake, "ns", "vm", "http", "/healthz"))
	assert.Equal(t, "ns", got.GetNamespace())
	assert.Equal(t, "vm", got.GetName())
	assert.Equal(t, "http", got.GetPort())
	assert.Equal(t, "http", got.GetScheme())
	assert.EqualError(t, p.callHealth(context.Background(), fake, "ns", "vm", "http", "/broken"), "503")
}

func TestHealthPortWithoutPorts(t *testing.T) {
	assert.Equal(t, "", healthPort(&corev1.Service{}))
}

// scriptedChecker returns its results in turn, the last one again once they run out.
type scriptedChecker struct {
	sync.Mutex
	results []healthResult
	calls   int
}

func (c *scriptedChecker) checkRelease(context.Context, *v1.Cluster, string, string) healthResult {
	c.Lock()
	defer c.Unlock()
	r := c.results[min(c.calls, len(c.results)-1)]
	c.calls++
	return r
}

func (c *scriptedChecker) then(results ...healthResult) {
	c.Lock()
	defer c.Unlock()
	c.results, c.calls = results, 0
}

func healthTestAddon(name string, phase v1.AddonPhaseType) *v1.Addon {
	a := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}, Spec: v1.AddonSpec{
		Cluster:     &corev1.ObjectReference{Name: "c1"},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "vm", Namespace: "ns"}},
	}}
	a.Status.Phase = phase
	return a
}

func TestHealthProberSettlesAndReports(t *testing.T) {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	running := healthTestAddon("c1.dp.vm", v1.AddonRunning)
	installing := healthTestAddon("c1.dp.pg", v1.AddonPhaseType("pending-install"))
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).
		WithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, running, installing).Build()
	checker := &scriptedChecker{}
	recorder := record.NewFakeRecorder(20)
	p := newAddonHealthProber(cl, recorder)
	p.checker = checker
	ctx := context.Background()

	healthy := healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}
	down := healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady, message: "pod vm-0 is not ready"}
	lost := healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonClusterUnreachable, message: "dial tcp: i/o timeout"}
	empty := healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonNoWorkloads, message: "nothing"}

	condition := func() *metav1.Condition {
		a := &v1.Addon{}
		require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: running.Name}, a))
		return meta.FindStatusCondition(a.Status.Conditions, v1.AddonConditionHealthy)
	}
	gauge := func() float64 { return testutil.ToFloat64(rmmetrics.AddonHealthy.WithLabelValues(running.Name, "c1")) }
	events := func() []string {
		var out []string
		for {
			select {
			case e := <-recorder.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	checker.then(healthy)
	p.probeAll(ctx)
	assert.Equal(t, metav1.ConditionTrue, condition().Status)
	assert.Equal(t, 1.0, gauge())
	assert.Equal(t, []string{"Normal Healthy the services of the release are ready"}, events())
	assert.Equal(t, 1, checker.calls, "the Addon helm has not deployed yet is not probed")

	checker.then(down)
	p.probeAll(ctx)
	p.probeAll(ctx)
	assert.Equal(t, metav1.ConditionTrue, condition().Status, "two failures are not enough")
	assert.Empty(t, events())
	p.probeAll(ctx)
	c := condition()
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, v1.AddonHealthyReasonWorkloadsNotReady, c.Reason)
	assert.Equal(t, "pod vm-0 is not ready", c.Message)
	assert.Equal(t, 0.0, gauge())
	assert.Equal(t, []string{"Warning WorkloadsNotReady pod vm-0 is not ready"}, events())

	checker.then(healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady, message: "pod vm-1 is not ready"})
	for i := 0; i < addonProbeFailures; i++ {
		p.probeAll(ctx)
	}
	assert.Equal(t, "pod vm-1 is not ready", condition().Message, "a new message is kept")
	assert.Empty(t, events(), "but makes no event while status and reason stay")

	checker.then(healthy)
	p.probeAll(ctx)
	assert.Equal(t, metav1.ConditionTrue, condition().Status, "one success is enough")
	assert.Len(t, events(), 1)

	checker.then(lost)
	for i := 0; i < addonProbeFailures; i++ {
		p.probeAll(ctx)
	}
	assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, condition().Reason)
	assert.Equal(t, -1.0, gauge())

	checker.then(empty)
	p.probeAll(ctx)
	assert.Equal(t, v1.AddonHealthyReasonNoWorkloads, condition().Reason, "nothing to probe is reported at once")

	a := &v1.Addon{}
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: running.Name}, a))
	a.Status.Phase = v1.AddonPhaseType("pending-upgrade")
	require.NoError(t, cl.Status().Update(ctx, a))
	p.probeAll(ctx)
	assert.Equal(t, 0, testutil.CollectAndCount(rmmetrics.AddonHealthy, "safe_addon_healthy"),
		"the metric goes when the Addon is no longer probed")
}

func TestHealthProberWithoutItsCluster(t *testing.T) {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	addon := healthTestAddon("c1.dp.vm", v1.AddonRunning)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).WithObjects(addon).Build()
	checker := &scriptedChecker{results: []healthResult{{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}}}
	p := newAddonHealthProber(cl, nil)
	p.checker = checker
	for i := 0; i < addonProbeFailures; i++ {
		p.probeAll(context.Background())
	}
	got := &v1.Addon{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: addon.Name}, got))
	c := meta.FindStatusCondition(got.Status.Conditions, v1.AddonConditionHealthy)
	require.NotNil(t, c)
	assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, c.Reason)
	assert.Contains(t, c.Message, "read Cluster c1")
	assert.Equal(t, 0, checker.calls, "nothing is probed without the Cluster")
	p.forgetExcept(&v1.AddonList{}, nil)
}

func TestHealthProberLeavesAConflictToTheNextRound(t *testing.T) {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	addon := healthTestAddon("c1.dp.vm", v1.AddonRunning)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).
		WithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, addon).Build()
	p := newAddonHealthProber(cl, nil)
	stale := addon.DeepCopy()
	stale.ResourceVersion = "1"
	p.write(context.Background(), stale, healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy})
	got := &v1.Addon{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: addon.Name}, got))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, v1.AddonConditionHealthy))
	p.forgetExcept(&v1.AddonList{}, nil)
}

func TestHealthProberStartStopsWithItsContext(t *testing.T) {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
	p := newAddonHealthProber(cl, nil)
	p.interval = time.Millisecond
	assert.True(t, p.NeedLeaderElection())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	assert.NoError(t, p.Start(ctx))
}

func TestHealthProberListError(t *testing.T) {
	p := newAddonHealthProber(ctrlfake.NewClientBuilder().Build(), nil)
	p.probeAll(context.Background())
}
