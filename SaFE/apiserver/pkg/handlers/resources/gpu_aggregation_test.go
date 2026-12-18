/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlruntimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

type fakeGPUStatsReader struct {
	dimensions []string
	opts       []dataplaneclient.HourlyStatsOptions
	err        error
}

func (f *fakeGPUStatsReader) GetGPUHourlyStats(_ context.Context, dimension string, opts dataplaneclient.HourlyStatsOptions) (*dataplaneclient.HourlyStatsResponse, error) {
	f.dimensions, f.opts = append(f.dimensions, dimension), append(f.opts, opts)
	if f.err != nil {
		return nil, f.err
	}
	avg := 42.5
	return &dataplaneclient.HourlyStatsResponse{Data: dataplaneclient.HourlyStatsPage{Page: 1, PageSize: 50, Total: 1,
		Data: []dataplaneclient.HourlyStatsRow{{DimensionValue: "w-1", StatHour: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), AvgUtilization: &avg}}}}, nil
}

// newGPUChartHandler is a handler over two workspaces of ccs300, ws-a and ws-b, with a workload in each, and its
// callers: a system administrator, a read-only one, and a member of ws-a.
func newGPUChartHandler(t *testing.T) (*Handler, *fakeGPUStatsReader, map[string]*v1.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	user := func(name string, roles ...v1.UserRole) *v1.User {
		u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.UserIdLabel: name}},
			Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: roles}}
		commonuser.AssignWorkspace(u, "ws-a")
		return u
	}
	role := func(name string, rules ...v1.PolicyRule) *v1.Role {
		return &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}
	}
	users := map[string]*v1.User{"admin": user("admin", v1.SystemAdminRole), "reader": user("reader", v1.SystemAdminReadonlyRole),
		"member": user("member", v1.DefaultRole)}
	workspace := func(name string) *v1.Workspace {
		return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Cluster: "ccs300"}}
	}
	workload := func(name, ws string) *v1.Workload {
		return &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkloadSpec{Workspace: ws}}
	}
	cli := ctrlruntimefake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		role(string(v1.DefaultRole), v1.PolicyRule{GrantedUsers: []string{"workspace-user"}, Resources: []string{"workspace"},
			Verbs: []v1.RoleVerb{v1.GetVerb, v1.ListVerb}}),
		role(string(v1.SystemAdminRole), v1.PolicyRule{GrantedUsers: []string{authority.GrantedAllUser},
			Resources: []string{authority.AllResource}, Verbs: []v1.RoleVerb{v1.AllVerb}}),
		role(string(v1.SystemAdminReadonlyRole), v1.PolicyRule{GrantedUsers: []string{authority.GrantedAllUser},
			Resources: []string{authority.AllResource}, Verbs: []v1.RoleVerb{v1.GetVerb, v1.ListVerb}}),
		users["admin"], users["reader"], users["member"], workspace("ws-a"), workspace("ws-b"),
		workload("wl-a", "ws-a"), workload("wl-b", "ws-b"),
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "crusoe"}},
	).Build()
	h := &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}}
	reader := &fakeGPUStatsReader{}
	saved := newGPUStatsReader
	newGPUStatsReader = func(*Handler, string) (gpuStatsReader, error) { return reader, nil }
	t.Cleanup(func() { newGPUStatsReader = saved })
	return h, reader, users
}

func gpuStats(t *testing.T, h *Handler, user *v1.User, cluster, dimension, query string) (int, map[string]any) {
	t.Helper()
	rsp := call(t, h.GetGPUHourlyStats, user, http.MethodGet, cluster, query, gin.Params{{Key: gpuDimensionParam, Value: dimension}}, nil)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body), rsp.Body.String())
	return rsp.Code, body
}

const gpuDay = "start_time=2026-12-16T10:00:00Z&end_time=2026-12-17T10:00:00Z"

// The chart's read is passed to the cluster's data plane with lens-compat's parameters, and its answer comes back as
// dataplane-api gave it.
func TestGPUHourlyStats(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	code, body := gpuStats(t, h, users["member"], "ccs300", "workload",
		gpuDay+"&namespace=ws-a&workload_name=wl-a&order_by=time&order_direction=desc&page=2&page_size=24")
	require.Equal(t, http.StatusOK, code, body)
	row := body["data"].(map[string]any)["data"].([]any)[0].(map[string]any)
	assert.Equal(t, []any{42.5, "2026-12-17T09:00:00Z"}, []any{row["avg_utilization"], row["stat_hour"]})
	assert.Equal(t, []string{"workload"}, reader.dimensions)
	assert.Equal(t, dataplaneclient.HourlyStatsOptions{Namespace: "ws-a", WorkloadName: "wl-a", OrderBy: "time", OrderDirection: "desc",
		Page: 2, PageSize: 24, Start: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)},
		reader.opts[0])

	for name, query := range map[string]string{
		"no start":       "end_time=2026-12-17T10:00:00Z",
		"not RFC 3339":   "start_time=2026-12-16%2010:00:00&end_time=2026-12-17T10:00:00Z",
		"end before":     "start_time=2026-12-17T10:00:00Z&end_time=2026-12-16T10:00:00Z",
		"page not a int": gpuDay + "&page=x",
	} {
		code, _ = gpuStats(t, h, users["admin"], "ccs300", "cluster", query)
		assert.Equal(t, http.StatusBadRequest, code, name)
	}
	code, _ = gpuStats(t, h, users["admin"], "ccs300", "label", gpuDay)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = gpuStats(t, h, users["admin"], "gone", "cluster", gpuDay)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Len(t, reader.opts, 1, "a refused read reaches no data plane")
}

// Administrators read every dimension; anyone else reads the workloads, the workspace and the namespace of a
// workspace of the cluster they may read, and only workloads in it.
func TestGPUHourlyStatsAccess(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	for _, dimension := range []string{"cluster", "node", "workspace", "namespace", "workload"} {
		for _, who := range []string{"admin", "reader"} {
			code, body := gpuStats(t, h, users[who], "ccs300", dimension, gpuDay)
			assert.Equal(t, http.StatusOK, code, "%s %s %v", who, dimension, body)
		}
	}
	member := users["member"]
	for query, want := range map[string]int{
		"workload?namespace=ws-a":                 http.StatusOK,
		"workspace?workspace=ws-a":                http.StatusOK,
		"workspace?namespace=ws-a":                http.StatusOK,
		"namespace?namespace=ws-a":                http.StatusOK,
		"workload?namespace=ws-b":                 http.StatusForbidden,
		"workspace?workspace=ws-b&namespace=ws-a": http.StatusForbidden,
		"workload?":                       http.StatusForbidden,
		"cluster?":                        http.StatusForbidden,
		"node?node=gpu-1":                 http.StatusForbidden,
		"namespace?namespace=kube-system": http.StatusNotFound,
		"workload?namespace=ws-a&workload_name=wl-b":   http.StatusNotFound,
		"workload?namespace=ws-a&workload_name=uid-of": http.StatusNotFound,
	} {
		dimension, rest, _ := strings.Cut(query, "?")
		code, body := gpuStats(t, h, member, "ccs300", dimension, gpuDay+"&"+rest)
		assert.Equal(t, want, code, "%s %v", query, body)
	}
	code, _ := gpuStats(t, h, member, "crusoe", "workload", gpuDay+"&namespace=ws-a")
	assert.Equal(t, http.StatusNotFound, code, "ws-a is not in crusoe")
	assert.Len(t, reader.opts, 10+4, "the refused reads reach no data plane")
}

// A data plane that cannot answer is told apart from one with no data: 429 Primus.00053 with the wait when it is
// busy, 503 Primus.00052 with the store that failed.
func TestGPUHourlyStatsUnavailable(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	read := func() (*http.Response, map[string]any) {
		rsp := call(t, h.GetGPUHourlyStats, users["admin"], http.MethodGet, "ccs300", gpuDay, gin.Params{{Key: gpuDimensionParam, Value: "cluster"}}, nil)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body), rsp.Body.String())
		return rsp.Result(), body
	}
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests, Code: "busy", RetryAfter: 3 * time.Second}
	rsp, body := read()
	assert.Equal(t, http.StatusTooManyRequests, rsp.StatusCode)
	assert.Equal(t, "3", rsp.Header.Get("Retry-After"))
	assert.Equal(t, []any{"Primus.00053", 3.0}, []any{body["errorCode"], body["retryAfter"]})
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests}
	_, body = read()
	assert.Equal(t, 5.0, body["retryAfter"])

	reader.err = &dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable, Code: "store_unavailable", Store: "postgres"}
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, []any{"Primus.00052", "postgres"}, []any{body["errorCode"], body["store"]})
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusBadGateway}
	_, body = read()
	assert.Equal(t, []any{"Primus.00052", "dataplane-api"}, []any{body["errorCode"], body["store"]})
	reader.err = errors.New("dial tcp: connection refused")
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, "dataplane-api", body["store"])

	reader.err = &dataplaneclient.Error{StatusCode: http.StatusBadRequest, Code: "invalid_argument", Message: "page 9 skips too many rows"}
	rsp, _ = read()
	assert.Equal(t, http.StatusBadRequest, rsp.StatusCode)
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no dimension"}
	rsp, _ = read()
	assert.Equal(t, http.StatusNotFound, rsp.StatusCode)

	// The kube-apiserver's service proxy answers 404, with no code, on a cluster without dataplane-api.
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusNotFound, Message: `services "dataplane-api" not found`}
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, []any{"Primus.00052", "dataplane-api"}, []any{body["errorCode"], body["store"]})

	newGPUStatsReader = func(*Handler, string) (gpuStatsReader, error) { return nil, errors.New("no client for ccs300") }
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, []any{"Primus.00052", "dataplane-api"}, []any{body["errorCode"], body["store"]})
}
