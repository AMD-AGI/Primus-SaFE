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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

// manifestService is a Service of a release manifest, unstructured as helm builds it.
func manifestService(name string, annotations map[string]string, ports ...corev1.ServicePort) *resource.Info {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Annotations: annotations},
		Spec: corev1.ServiceSpec{Ports: ports}}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(svc)
	if err != nil {
		panic(err)
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetAPIVersion("v1")
	u.SetKind("Service")
	return &resource.Info{Name: name, Namespace: "ns", Object: u,
		Mapping: &meta.RESTMapping{GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "Service"}}}
}

// healthCalls records the health calls made, and fails those of the named Services.
type healthCalls struct {
	made []string
	fail map[string]error
}

func (h *healthCalls) call(_ context.Context, namespace, service, scheme, port, path string) error {
	h.made = append(h.made, scheme+"://"+namespace+"/"+service+":"+port+path)
	return h.fail[service]
}

func TestCheckObjects(t *testing.T) {
	withPath := func(path string) map[string]string { return map[string]string{v1.AddonHealthPathAnnotation: path} }
	http := corev1.ServicePort{Name: "http", Port: 8481}
	healthy := healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}
	cases := []struct {
		name      string
		resources []*resource.Info
		checker   *notReady
		fail      map[string]error
		want      healthResult
		calls     []string
	}{{
		name:      "workloads ready",
		resources: []*resource.Info{releaseObject("Deployment", "vm"), releaseObject("StatefulSet", "vm-storage"), releaseObject("ConfigMap", "cfg")},
		want:      healthy,
	}, {
		name:      "a workload not ready",
		resources: []*resource.Info{releaseObject("Deployment", "vm"), releaseObject("StatefulSet", "vm-storage")},
		checker:   &notReady{names: map[string]bool{"vm-storage": true}},
		want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady,
			message: "statefulset vm-storage is not ready"},
	}, {
		name: "health checks of the manifest's Services",
		resources: []*resource.Info{
			releaseObject("Deployment", "vm"),
			manifestService("vmselect", withPath("/health"), http, corev1.ServicePort{Name: "metrics", Port: 9090}),
			manifestService("vminsert", map[string]string{v1.AddonHealthPathAnnotation: "/ready", v1.AddonHealthPortAnnotation: "8480"}, http),
			manifestService("vmstorage", nil, http),
			manifestService("unnamed", withPath("/health"), corev1.ServicePort{Port: 8482}),
		},
		want:  healthy,
		calls: []string{"http://ns/vmselect:http/health", "http://ns/vminsert:8480/ready", "http://ns/unnamed:8482/health"},
	}, {
		name:      "a failing health check",
		resources: []*resource.Info{releaseObject("Deployment", "vm"), manifestService("vmselect", withPath("/health"), http)},
		fail:      map[string]error{"vmselect": errors.New("the server is currently unable to handle the request")},
		want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed,
			message: "service vmselect, port http, /health: the server is currently unable to handle the request"},
		calls: []string{"http://ns/vmselect:http/health"},
	}, {
		name:      "a health check alone",
		resources: []*resource.Info{manifestService("gateway", withPath("/healthz"), http)},
		want:      healthy,
		calls:     []string{"http://ns/gateway:http/healthz"},
	}, {
		name: "a health check over https",
		resources: []*resource.Info{manifestService("opensearch",
			map[string]string{v1.AddonHealthPathAnnotation: "/_cluster/health", v1.AddonHealthSchemeAnnotation: "https"}, http)},
		want:  healthy,
		calls: []string{"https://ns/opensearch:http/_cluster/health"},
	}, {
		name: "an https health check failing",
		resources: []*resource.Info{manifestService("opensearch",
			map[string]string{v1.AddonHealthPathAnnotation: "/_cluster/health", v1.AddonHealthSchemeAnnotation: "https"}, http)},
		fail: map[string]error{"opensearch": errors.New("503")},
		want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed,
			message: "service opensearch, port http, https /_cluster/health: 503"},
		calls: []string{"https://ns/opensearch:http/_cluster/health"},
	}, {
		name: "an unknown scheme",
		resources: []*resource.Info{manifestService("vmselect",
			map[string]string{v1.AddonHealthPathAnnotation: "/health", v1.AddonHealthSchemeAnnotation: "grpc"}, http)},
		want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed,
			message: `service vmselect: primus-safe.addon.health-scheme must be http or https, not "grpc"`},
	}, {
		name:      "a health path without a port",
		resources: []*resource.Info{manifestService("headless", withPath("/health"))},
		want: healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed,
			message: "service headless declares a health path but has no port"},
	}, {
		name:      "nothing to probe",
		resources: []*resource.Info{releaseObject("ConfigMap", "cfg"), manifestService("vmstorage", nil, http)},
		want: healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonNoWorkloads,
			message: "the release has no Pod, workload or Service with a health check"},
	}, {
		name:      "the cluster cannot be read",
		resources: []*resource.Info{releaseObject("Deployment", "vm"), manifestService("vmselect", withPath("/health"), http)},
		checker:   &notReady{err: errors.New("dial tcp: i/o timeout")},
		want:      healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonClusterUnreachable, message: "dial tcp: i/o timeout"},
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			checker := c.checker
			if checker == nil {
				checker = &notReady{}
			}
			calls := &healthCalls{fail: c.fail}
			assert.Equal(t, c.want, checkObjects(context.Background(), checker, c.resources, calls.call))
			assert.Equal(t, c.calls, calls.made)
		})
	}
}

func TestServiceOf(t *testing.T) {
	typed := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "vm"}}
	got, err := serviceOf(&resource.Info{Name: "vm", Object: typed})
	require.NoError(t, err)
	assert.Same(t, typed, got)

	_, err = serviceOf(&resource.Info{Name: "vm", Object: &corev1.ConfigMap{}})
	assert.ErrorContains(t, err, "unexpected object")

	broken := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"ports": "80"}}}
	res := checkObjects(context.Background(), &notReady{}, []*resource.Info{{Name: "vm", Object: broken,
		Mapping: &meta.RESTMapping{GroupVersionKind: schema.GroupVersionKind{Kind: "Service"}}}}, (&healthCalls{}).call)
	assert.Equal(t, v1.AddonHealthyReasonHealthCheckFailed, res.reason, "a Service the probe cannot read fails its check")
}

func TestCheckReleaseWithoutTheClusterClients(t *testing.T) {
	got := newDataPlaneProber().checkRelease(context.Background(), &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c9"}}, "ns", "vm")
	assert.Equal(t, metav1.ConditionUnknown, got.status)
	assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, got.reason)
}

type proxyResponse struct{ err error }

func (r proxyResponse) DoRaw(context.Context) ([]byte, error) { return []byte("ok"), r.err }
func (r proxyResponse) Stream(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("ok")), r.err
}

func TestProxyGetHealth(t *testing.T) {
	fake := kubefake.NewSimpleClientset()
	var got k8stesting.ProxyGetAction
	fake.PrependProxyReactor("services", func(a k8stesting.Action) (bool, rest.ResponseWrapper, error) {
		got = a.(k8stesting.ProxyGetAction)
		if got.GetPath() == "/broken" {
			return true, proxyResponse{err: errors.New("503")}, nil
		}
		return true, proxyResponse{}, nil
	})
	require.NoError(t, proxyGetHealth(context.Background(), fake, "ns", "vm", "https", "http", "/healthz"))
	assert.Equal(t, "ns", got.GetNamespace())
	assert.Equal(t, "vm", got.GetName())
	assert.Equal(t, "http", got.GetPort())
	assert.Equal(t, "https", got.GetScheme())
	assert.Equal(t, "/healthz", got.GetPath())
	assert.EqualError(t, proxyGetHealth(context.Background(), fake, "ns", "vm", "http", "http", "/broken"), "503")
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

// healthTestAddon is an Addon helm has deployed at its current spec, in the given phase.
func healthTestAddon(name string, phase v1.AddonPhaseType) *v1.Addon {
	template := &corev1.ObjectReference{Name: "dp-vm.0.1.0"}
	a := &v1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}, Spec: v1.AddonSpec{
		Cluster: &corev1.ObjectReference{Name: "c1"},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "vm", Namespace: "ns",
			Template: template, Values: "replicas: 1"}},
	}}
	a.Status.Phase = phase
	a.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{Template: template.DeepCopy(), Values: "replicas: 1"}
	return a
}

func TestCheckObjectsRunningOutOfTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resources := []*resource.Info{
		manifestService("vmselect", map[string]string{v1.AddonHealthPathAnnotation: "/health"}, corev1.ServicePort{Name: "http"}),
	}
	got := checkObjects(ctx, &notReady{}, resources, func(context.Context, string, string, string, string, string) error {
		cancel()
		return context.Canceled
	})
	assert.Equal(t, metav1.ConditionUnknown, got.status, "the probe running out of time says nothing about the service")
	assert.Equal(t, v1.AddonHealthyReasonClusterUnreachable, got.reason)
	assert.Contains(t, got.message, "the probe ran out of time at service vmselect")
}

func TestProbeable(t *testing.T) {
	assert.True(t, probeable(healthTestAddon("a", v1.AddonRunning)))
	assert.False(t, probeable(healthTestAddon("a", v1.AddonError)))

	upgrading := healthTestAddon("a", v1.AddonRunning)
	upgrading.Spec.AddonSource.HelmRepository.Values = "replicas: 2"
	assert.False(t, probeable(upgrading), "the release still running is the previous spec's")
	upgrading = healthTestAddon("a", v1.AddonRunning)
	upgrading.Spec.AddonSource.HelmRepository.Template = &corev1.ObjectReference{Name: "dp-vm.0.2.0"}
	assert.False(t, probeable(upgrading))

	noTemplate := healthTestAddon("a", v1.AddonRunning)
	noTemplate.Spec.AddonSource.HelmRepository.Template = nil
	assert.True(t, probeable(noTemplate), "an Addon installed without a template is compared by values")

	noName := healthTestAddon("a", v1.AddonRunning)
	noName.Spec.Cluster = &corev1.ObjectReference{}
	assert.False(t, probeable(noName), "a cluster reference without a name is not probed")
	notDeployed := healthTestAddon("a", v1.AddonRunning)
	notDeployed.Status.AddonSourceStatus.HelmRepositoryStatus = nil
	assert.False(t, probeable(notDeployed))
}

// An Addon that leaves running, or whose spec changes, loses the health found for what was deployed before.
func TestHealthProberForgetsHealthOfAnAddonNotDeployed(t *testing.T) {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	failed := healthTestAddon("c1.dp.vm", v1.AddonError)
	failed.Generation = 2
	failed.SetHealthy(metav1.ConditionTrue, v1.AddonHealthyReasonHealthy, "")
	upgrading := healthTestAddon("c1.dp.pg", v1.AddonRunning)
	upgrading.Generation = 3
	upgrading.SetHealthy(metav1.ConditionFalse, v1.AddonHealthyReasonWorkloadsNotReady, "pod pg-0 is not ready")
	upgrading.Spec.AddonSource.HelmRepository.Values = "replicas: 2"
	unknown := healthTestAddon("c1.dp.os", v1.AddonPhaseType(""))
	unknown.SetHealthy(metav1.ConditionUnknown, v1.AddonHealthyReasonReleaseNotFound, "helm has no release")
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Addon{}).
		WithObjects(&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, failed, upgrading, unknown).Build()
	checker := &scriptedChecker{results: []healthResult{{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}}}
	recorder := record.NewFakeRecorder(10)
	p := newAddonHealthProber(cl, recorder)
	p.checker = checker

	p.probeAll(context.Background())
	condition := func(name string) *metav1.Condition {
		a := &v1.Addon{}
		require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: name}, a))
		return meta.FindStatusCondition(a.Status.Conditions, v1.AddonConditionHealthy)
	}
	for _, name := range []string{"c1.dp.vm", "c1.dp.pg"} {
		c := condition(name)
		assert.Equal(t, metav1.ConditionUnknown, c.Status, name)
		assert.Equal(t, v1.AddonHealthyReasonNotDeployed, c.Reason, name)
	}
	assert.Equal(t, v1.AddonHealthyReasonReleaseNotFound, condition("c1.dp.os").Reason, "an Unknown condition is left as it is")
	assert.Equal(t, 0, checker.calls, "nothing here is probed")
	assert.Empty(t, recorder.Events, "forgetting makes no event")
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
