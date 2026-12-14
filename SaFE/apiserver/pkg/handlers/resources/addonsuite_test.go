/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// call runs a handler as the given user, with the name in the path, a query and a JSON body.
func call(t *testing.T, handler gin.HandlerFunc, user *v1.User, method, name, query string, params gin.Params, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	c.Request = httptest.NewRequest(method, "/?"+query, reader)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, name)
	c.Params = params
	handler(c)
	return rsp
}

func addonOn(name, cluster string, labels map[string]string) *v1.Addon {
	a := newHelmAddon(name)
	a.Labels = labels
	a.Spec.Cluster = &corev1.ObjectReference{Name: cluster}
	return a
}

func suiteAddonOn(cluster, suite, service string) *v1.Addon {
	return addonOn(v1.SuiteAddonName(cluster, suite, service), cluster,
		map[string]string{v1.AddonSuiteLabel: suite, v1.AddonServiceLabel: service})
}

func TestListAddonOfOneClusterAndSuite(t *testing.T) {
	healthy := suiteAddonOn("c1", "dataplane", "victoriametrics")
	healthy.Generation = 2
	meta.SetStatusCondition(&healthy.Status.Conditions, metav1.Condition{Type: v1.AddonConditionHealthy, Status: metav1.ConditionTrue,
		Reason: v1.AddonHealthyReasonHealthy, ObservedGeneration: 2, LastTransitionTime: metav1.NewTime(time.Date(2026, 12, 8, 2, 5, 20, 0, time.UTC))})
	stale := suiteAddonOn("c1", "dataplane", "postgres")
	stale.Generation = 3
	meta.SetStatusCondition(&stale.Status.Conditions, metav1.Condition{Type: v1.AddonConditionHealthy, Status: metav1.ConditionTrue,
		Reason: v1.AddonHealthyReasonHealthy, ObservedGeneration: 2})
	h, user := newAdminHandlerWithObjects(healthy, stale, addonOn("c1-gpu-operator", "c1", nil), addonOn("c2-gpu-operator", "c2", nil))

	rsp := call(t, h.ListAddon, user, http.MethodGet, "c1", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	var list view.ListAddonResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &list))
	names := []string{}
	for _, item := range list.Items {
		names = append(names, item.Name)
	}
	assert.Equal(t, []string{"c1-gpu-operator", "c1.dataplane.postgres", "c1.dataplane.victoriametrics"}, names,
		"only the Addons of the cluster in the path")

	vm := list.Items[2]
	assert.Equal(t, "dataplane", vm.Suite)
	assert.Equal(t, "victoriametrics", vm.Service)
	require.NotNil(t, vm.Health)
	assert.Equal(t, view.AddonHealth{Status: "True", Reason: "Healthy", LastTransitionTime: timeutil.FormatRFC3339(time.Date(2026, 12, 8, 2, 5, 20, 0, time.UTC).Local())}, *vm.Health)
	require.NotNil(t, list.Items[1].Health)
	assert.Equal(t, "Unknown", list.Items[1].Health.Status, "a probe of an earlier generation is not current")
	assert.Empty(t, list.Items[0].Suite)
	assert.Nil(t, list.Items[0].Health, "no health before the first probe")

	rsp = call(t, h.ListAddon, user, http.MethodGet, "c1", "suite=dataplane", nil, nil)
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &list))
	assert.Equal(t, 2, list.TotalCount)
}

func TestGetAddonOfAnotherCluster(t *testing.T) {
	h, user := newAdminHandlerWithObjects(addonOn("c2-gpu-operator", "c2", nil))
	params := gin.Params{{Key: common.AddonName, Value: "c2-gpu-operator"}}
	assert.Equal(t, http.StatusNotFound, call(t, h.GetAddon, user, http.MethodGet, "c1", "", params, nil).Code)
	assert.Equal(t, http.StatusOK, call(t, h.GetAddon, user, http.MethodGet, "c2", "", params, nil).Code)
}

func TestSuiteAddonCannotBeChangedDirectly(t *testing.T) {
	h, user := newAdminHandlerWithObjects(suiteAddonOn("c1", "dataplane", "victoriametrics"))
	params := gin.Params{{Key: common.AddonName, Value: "c1.dataplane.victoriametrics"}}
	desc := "mine now"

	rsp := call(t, h.PatchAddon, user, http.MethodPatch, "c1", "", params, view.PatchAddonRequest{Description: &desc})
	assert.Equal(t, http.StatusForbidden, rsp.Code)
	assert.Contains(t, rsp.Body.String(), "Primus.00003")
	assert.Contains(t, rsp.Body.String(), "managed by AddonSuite dataplane; change it through the suite")

	rsp = call(t, h.DeleteAddon, user, http.MethodDelete, "c1", "", params, nil)
	assert.Equal(t, http.StatusForbidden, rsp.Code)
	assert.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "c1.dataplane.victoriametrics"}, &v1.Addon{}), "still there")

	h, user = newAdminHandlerWithObjects(addonOn("c1-gpu-operator", "c1", nil))
	params = gin.Params{{Key: common.AddonName, Value: "c1-gpu-operator"}}
	rsp = call(t, h.DeleteAddon, user, http.MethodDelete, "c1", "", params, nil)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(h.Get(t.Context(), client.ObjectKey{Name: "c1-gpu-operator"}, &v1.Addon{})),
		"an Addon no suite generated is deleted as before")
}

// Every user reads suites through the chart's default role; only a system administrator retries.
func TestAddonSuiteForEveryUser(t *testing.T) {
	member := sandboxEnvUser("member", []v1.UserRole{v1.DefaultRole}, nil, nil)
	admin := sandboxEnvUser("sys-admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil)
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append(chartRoles(t), member, admin, testSuiteObject("dataplane"))...).Build()
	h := &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}}

	assert.Equal(t, http.StatusOK, call(t, h.ListAddonSuite, member, http.MethodGet, "", "", nil, nil).Code)
	assert.Equal(t, http.StatusOK, call(t, h.GetAddonSuite, member, http.MethodGet, "dataplane", "", nil, nil).Code)
	retry := view.RetryAddonSuiteRequest{Cluster: "ccs300"}
	assert.Equal(t, http.StatusForbidden, call(t, h.RetryAddonSuite, member, http.MethodPost, "dataplane", "", nil, retry).Code)
	assert.Equal(t, http.StatusForbidden, call(t, h.RetryAddonSuite, member, http.MethodPost, "missing", "", nil, retry).Code,
		"the answer does not tell which suites exist")
	assert.Equal(t, http.StatusOK, call(t, h.RetryAddonSuite, admin, http.MethodPost, "dataplane", "", nil, retry).Code)
}

func TestChangeAddonOfAnotherCluster(t *testing.T) {
	h, user := newAdminHandlerWithObjects(addonOn("c2-gpu-operator", "c2", nil))
	params := gin.Params{{Key: common.AddonName, Value: "c2-gpu-operator"}}
	desc := "mine now"
	assert.Equal(t, http.StatusNotFound,
		call(t, h.PatchAddon, user, http.MethodPatch, "c1", "", params, view.PatchAddonRequest{Description: &desc}).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.DeleteAddon, user, http.MethodDelete, "c1", "", params, nil).Code)
	stored := &v1.Addon{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "c2-gpu-operator"}, stored), "still there")
	assert.Empty(t, v1.GetDescription(stored))
}

func TestHealthWithoutObservedGeneration(t *testing.T) {
	addon := addonOn("c1-gpu-operator", "c1", nil)
	addon.Generation = 1
	meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{Type: v1.AddonConditionHealthy,
		Status: metav1.ConditionTrue, Reason: v1.AddonHealthyReasonHealthy})
	got := cvtToAddonResponseBody(addon)
	require.NotNil(t, got.Health)
	assert.Equal(t, "True", got.Health.Status, "no recorded generation is not a stale one")
}

func TestListAddonOfAnInvalidSuite(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	rsp := call(t, h.ListAddon, user, http.MethodGet, "c1", "suite=a%20b", nil, nil)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
}

var testSuiteTime = metav1.NewTime(time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC))

func testSuiteObject(name string) *v1.AddonSuite {
	off := false
	ready := true
	now := testSuiteTime
	suite := &v1.AddonSuite{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: now},
		Spec: v1.AddonSuiteSpec{
			Clusters: v1.SuiteClusterSelector{Names: []string{"ccs300", "global", "test-1"}},
			Services: []v1.SuiteService{
				{Name: "postgres", Chart: v1.SuiteChart{URL: "oci://r/postgres", Version: "0.1.0"}},
				{Name: "telemetry-gateway", Chart: v1.SuiteChart{URL: "oci://r/tg", Version: "0.1.0"}, DependsOn: []string{"postgres"}},
				{Name: "opensearch", Namespace: "opensearch-system", Chart: v1.SuiteChart{URL: "oci://r/os", Version: "0.1.0"}, Enabled: &off},
			},
		},
		Status: v1.AddonSuiteStatus{
			Clusters: []v1.SuiteClusterStatus{
				{Name: "ccs300", Phase: v1.SuiteClusterFailed, Message: "postgres: helm reports the release as failed", Services: []v1.SuiteServiceStatus{
					{Name: "postgres", Phase: v1.SuiteServiceFailed, Addon: "ccs300.dataplane.postgres", Version: "0.1.0",
						Message: "helm reports the release as failed", FinishedAt: &now},
					{Name: "telemetry-gateway", Phase: v1.SuiteServiceBlocked, Message: "waiting for postgres"},
				}},
				{Name: "global", Phase: v1.SuiteClusterReady, Services: []v1.SuiteServiceStatus{
					{Name: "postgres", Phase: v1.SuiteServiceReady, Addon: "global.dataplane.postgres", Healthy: &ready, StartedAt: &now, FinishedAt: &now},
				}},
				{Name: "test-1", Phase: v1.SuiteClusterReady},
			},
			Conditions: []metav1.Condition{{Type: v1.AddonSuiteConditionReady, Status: metav1.ConditionFalse, Reason: "NotReady",
				Message: "ccs300: postgres: helm reports the release as failed", LastTransitionTime: now}},
		},
	}
	return suite
}

func TestListAddonSuite(t *testing.T) {
	other := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Names: []string{"e1"}}, Services: []v1.SuiteService{{Name: "puller"}}}}
	h, user := newAdminHandlerWithObjects(testSuiteObject("dataplane"), other)

	var list view.ListAddonSuiteResponse
	rsp := call(t, h.ListAddonSuite, user, http.MethodGet, "", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &list))
	require.Equal(t, 2, list.TotalCount)
	dp := list.Items[0]
	assert.Equal(t, view.AddonSuiteItem{Name: "dataplane", Namespace: "primus-safe-dataplane", Ready: false,
		Services: []string{"postgres", "telemetry-gateway", "opensearch"}, ClusterCount: 3,
		ClusterPhases: map[string]int{"Failed": 1, "Ready": 2}, CreationTime: timeutil.FormatRFC3339(testSuiteTime.Local())}, dp)
	assert.Equal(t, "edge", list.Items[1].Name, "named in its spec before the controller reports on it")

	rsp = call(t, h.ListAddonSuite, user, http.MethodGet, "", "cluster=global", nil, nil)
	list = view.ListAddonSuiteResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &list))
	require.Equal(t, 1, list.TotalCount, "only the suites that select the cluster")
	assert.Equal(t, map[string]int{"Ready": 1}, list.Items[0].ClusterPhases, "counted for that cluster alone")
}

func TestGetAddonSuite(t *testing.T) {
	suite := testSuiteObject("dataplane")
	suite.Annotations = map[string]string{v1.AddonSuiteRetryAnnotation: "ccs300"}
	suite.Status.Clusters[0].Services[0].Reason = v1.SuiteServiceHelmFailed
	h, user := newAdminHandlerWithObjects(suite)

	rsp := call(t, h.GetAddonSuite, user, http.MethodGet, "dataplane", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.AddonSuiteResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, []string{"ccs300", "global", "test-1"}, got.ClusterSelector.Names)
	require.Len(t, got.Services, 3)
	assert.Equal(t, view.AddonSuiteService{Name: "postgres", Namespace: "primus-safe-dataplane",
		Chart: view.AddonSuiteChart{URL: "oci://r/postgres", Version: "0.1.0"}, DependsOn: []string{}, Enabled: true}, got.Services[0])
	assert.Equal(t, "opensearch-system", got.Services[2].Namespace, "a service in a namespace of its own")
	assert.False(t, got.Services[2].Enabled)
	require.Len(t, got.Clusters, 3)
	assert.True(t, got.Clusters[0].RetryPending)
	assert.False(t, got.Clusters[1].RetryPending)
	assert.Equal(t, view.AddonSuiteServiceProgress{Name: "postgres", Phase: "Failed", Addon: "ccs300.dataplane.postgres",
		Version: "0.1.0", Reason: "HelmFailed", Message: "helm reports the release as failed", FinishedAt: timeutil.FormatRFC3339(testSuiteTime.Local())}, got.Clusters[0].Services[0])
	require.NotNil(t, got.Clusters[1].Services[0].Healthy)
	assert.Equal(t, "NotReady", got.Conditions[0].Reason)

	rsp = call(t, h.GetAddonSuite, user, http.MethodGet, "dataplane", "cluster=global", nil, nil)
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	require.Len(t, got.Clusters, 1)
	assert.Equal(t, "global", got.Clusters[0].Name)

	assert.Equal(t, http.StatusNotFound, call(t, h.GetAddonSuite, user, http.MethodGet, "missing", "", nil, nil).Code)
}

func TestRetryAddonSuite(t *testing.T) {
	cases := []struct {
		name    string
		pending string
		paused  bool
		reason  v1.SuiteServiceReason
		phase   v1.SuiteClusterPhase
		suite   string
		cluster string
		want    int
	}{
		{name: "a cluster not ready, which keeps its failed service", suite: "dataplane", cluster: "ccs300",
			reason: v1.SuiteServiceTimeout, phase: v1.SuiteClusterPending, want: http.StatusConflict},
		{name: "no cluster", suite: "dataplane", want: http.StatusBadRequest},
		{name: "a paused suite", suite: "dataplane", cluster: "ccs300", paused: true, want: http.StatusConflict},
		{name: "a cluster the suite does not select", suite: "dataplane", cluster: "c9", want: http.StatusBadRequest},
		{name: "no suite", suite: "missing", cluster: "ccs300", want: http.StatusNotFound},
		{name: "no failed service on the cluster", suite: "dataplane", cluster: "global", want: http.StatusConflict},
		{name: "a retry already waiting", suite: "dataplane", cluster: "ccs300", pending: "ccs300", want: http.StatusConflict},
		{name: "a helm failure, which clears by itself", suite: "dataplane", cluster: "ccs300", reason: v1.SuiteServiceHelmFailed, want: http.StatusConflict},
		{name: "a name conflict, which clears by itself", suite: "dataplane", cluster: "ccs300", reason: v1.SuiteServiceNameConflict, want: http.StatusConflict},
		{name: "a service that timed out", suite: "dataplane", cluster: "ccs300", reason: v1.SuiteServiceTimeout, want: http.StatusOK},
		{name: "a failure recorded without a reason", suite: "dataplane", cluster: "ccs300", want: http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			suite := testSuiteObject("dataplane")
			if c.pending != "" {
				suite.Annotations = map[string]string{v1.AddonSuiteRetryAnnotation: c.pending}
			}
			suite.Spec.Paused = c.paused
			suite.Status.Clusters[0].Services[0].Reason = c.reason
			if c.phase != "" {
				suite.Status.Clusters[0].Phase = c.phase
			}
			h, user := newAdminHandlerWithObjects(suite)
			rsp := call(t, h.RetryAddonSuite, user, http.MethodPost, c.suite, "", nil, view.RetryAddonSuiteRequest{Cluster: c.cluster})
			assert.Equal(t, c.want, rsp.Code, rsp.Body.String())
			if c.want != http.StatusOK {
				return
			}
			got := &v1.AddonSuite{}
			require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "dataplane"}, got))
			assert.Equal(t, "ccs300", got.Annotations[v1.AddonSuiteRetryAnnotation])
		})
	}
}

// A retry for another cluster that lands between the read and the patch is not overwritten.
func TestRetryAddonSuiteRacingAnotherRetry(t *testing.T) {
	admin := sandboxEnvUser("sys-admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil)
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	var patched string
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append(chartRoles(t), admin, testSuiteObject("dataplane"))...).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			require.NoError(t, err)
			patched = string(data)
			other := &v1.AddonSuite{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), other))
			v1.SetAnnotation(other, v1.AddonSuiteRetryAnnotation, "global")
			require.NoError(t, c.Update(ctx, other))
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	h := &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}}

	rsp := call(t, h.RetryAddonSuite, admin, http.MethodPost, "dataplane", "", nil, view.RetryAddonSuiteRequest{Cluster: "ccs300"})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	assert.Contains(t, patched, `"resourceVersion"`)
	got := &v1.AddonSuite{}
	require.NoError(t, cli.Get(t.Context(), client.ObjectKey{Name: "dataplane"}, got))
	assert.Equal(t, "global", got.Annotations[v1.AddonSuiteRetryAnnotation], "the other retry is kept")
}

// A suite that selects clusters by label is listed for a matching cluster before it reports there.
func TestListAddonSuiteSelectedByLabels(t *testing.T) {
	bySelector := &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: "prod"}, Spec: v1.AddonSuiteSpec{
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}},
		Services: []v1.SuiteService{{Name: "puller"}}}}
	c1 := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Labels: map[string]string{"env": "prod"}}}
	c2 := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2", Labels: map[string]string{"env": "dev"}}}
	h, user := newAdminHandlerWithObjects(bySelector, c1, c2)

	for cluster, want := range map[string]int{"c1": 1, "c2": 0, "c9": 0} {
		rsp := call(t, h.ListAddonSuite, user, http.MethodGet, "", "cluster="+cluster, nil, nil)
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		list := view.ListAddonSuiteResponse{}
		require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &list))
		assert.Equal(t, want, list.TotalCount, cluster)
	}
}
