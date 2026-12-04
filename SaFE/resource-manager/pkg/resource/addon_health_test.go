/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

// probeFixture is a dataPlaneProber whose admin and reader clients are fakes.
type probeFixture struct {
	prober  *dataPlaneProber
	cluster *v1.Cluster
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
		return f.reader, nil, nil
	}
	p.callHealth = func(_ context.Context, _ kubernetes.Interface, namespace, service, port, path string) error {
		f.health = append(f.health, namespace+"/"+service+":"+port+path)
		return f.healthy
	}
	p.clients[f.cluster.Name] = &dataPlaneClients{fingerprint: clusterFingerprint(f.cluster), kube: f.admin}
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
