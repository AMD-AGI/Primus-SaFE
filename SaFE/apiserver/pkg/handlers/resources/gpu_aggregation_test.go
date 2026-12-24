/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// The uids of the fixture's workloads: wl-a of ws-a, wl-b of ws-b, and the workload of ws-a whose id is wl-b's uid.
const (
	wlAUID    = "0b6f2c1e-3a4d-4e5f-8a9b-1c2d3e4f5a6b"
	wlBUID    = "7d8e9f0a-1b2c-4d3e-9f4a-5b6c7d8e9f0a"
	wlTwinUID = "c3d4e5f6-a7b8-4c9d-8e0f-1a2b3c4d5e6f"
)

// fakeGPUStatsReader answers one page of one row, or err, or what read answers, and records what it was asked.
type fakeGPUStatsReader struct {
	dimensions []string
	opts       []dataplaneclient.HourlyStatsOptions
	err        error
	read       func(ctx context.Context) error
}

// GetGPUHourlyStats records the read and answers it.
func (f *fakeGPUStatsReader) GetGPUHourlyStats(ctx context.Context, dimension string, opts dataplaneclient.HourlyStatsOptions) (*dataplaneclient.HourlyStatsResponse, error) {
	f.dimensions, f.opts = append(f.dimensions, dimension), append(f.opts, opts)
	if f.read != nil {
		if err := f.read(ctx); err != nil {
			return nil, err
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	avg := 42.5
	return &dataplaneclient.HourlyStatsResponse{Data: dataplaneclient.HourlyStatsPage{Page: 1, PageSize: 50, Total: 1,
		Data: []dataplaneclient.HourlyStatsRow{{DimensionValue: "w-1", StatHour: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), AvgUtilization: &avg}}}}, nil
}

// newGPUChartHandler is a handler over two workspaces of ccs300, ws-a and ws-b, with a workload in each and a
// workload of ws-a whose id is the uid of ws-b's, and its callers: a system administrator, a read-only one, and a
// member of ws-a.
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
	workload := func(name, ws, uid string) *v1.Workload {
		return &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Spec: v1.WorkloadSpec{Workspace: ws}}
	}
	cli := ctrlruntimefake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		role(string(v1.DefaultRole), v1.PolicyRule{GrantedUsers: []string{"workspace-user"}, Resources: []string{"workspace", "workload"},
			Verbs: []v1.RoleVerb{v1.GetVerb, v1.ListVerb}}),
		role(string(v1.SystemAdminRole), v1.PolicyRule{GrantedUsers: []string{authority.GrantedAllUser},
			Resources: []string{authority.AllResource}, Verbs: []v1.RoleVerb{v1.AllVerb}}),
		role(string(v1.SystemAdminReadonlyRole), v1.PolicyRule{GrantedUsers: []string{authority.GrantedAllUser},
			Resources: []string{authority.AllResource}, Verbs: []v1.RoleVerb{v1.GetVerb, v1.ListVerb}}),
		users["admin"], users["reader"], users["member"], workspace("ws-a"), workspace("ws-b"),
		workload("wl-a", "ws-a", wlAUID), workload("wl-b", "ws-b", wlBUID), workload(wlBUID, "ws-a", wlTwinUID),
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ccs300"}}, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "crusoe"}},
	).Build()
	h := &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}}
	reader := &fakeGPUStatsReader{}
	saved := newGPUStatsReader
	newGPUStatsReader = func(*Handler, string) (gpuStatsReader, error) { return reader, nil }
	t.Cleanup(func() { newGPUStatsReader = saved })
	return h, reader, users
}

// gpuStats reads the hourly statistics of a dimension of a cluster as user.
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
		reader.opts[0], "a member's workload is sent by its id, as an administrator's is, so every run of it is read")

	for name, query := range map[string]string{
		"no start":       "end_time=2026-12-17T10:00:00Z",
		"not RFC 3339":   "start_time=2026-12-16%2010:00:00&end_time=2026-12-17T10:00:00Z",
		"zero start":     "start_time=0001-01-01T00:00:00Z&end_time=2026-12-17T10:00:00Z",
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
		"workload?":                                    http.StatusForbidden,
		"cluster?":                                     http.StatusForbidden,
		"node?node=gpu-1":                              http.StatusForbidden,
		"cluster?namespace=ws-a":                       http.StatusForbidden,
		"node?namespace=ws-a&node=gpu-1":               http.StatusForbidden,
		"namespace?namespace=kube-system":              http.StatusNotFound,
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

// An isolated user reads the statistics of the workspace as a member does, and of workloads only their own, by name.
func TestGPUHourlyStatsOfAnIsolatedUser(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	agent := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "agent", Labels: map[string]string{v1.UserIdLabel: "agent"}},
		Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.IsolatedUserRole}}}
	commonuser.AssignWorkspace(agent, "ws-a")
	require.NoError(t, h.Create(t.Context(), agent))
	require.NoError(t, h.Create(t.Context(), &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: string(v1.IsolatedUserRole)}, Rules: []v1.PolicyRule{{
		GrantedUsers: []string{"workspace-user"}, Resources: []string{"workspace"}, Verbs: []v1.RoleVerb{v1.GetVerb, v1.ListVerb}}}}))
	require.NoError(t, h.Create(t.Context(), &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl-own", UID: "own-uid",
		Labels: map[string]string{v1.UserIdLabel: "agent"}}, Spec: v1.WorkloadSpec{Workspace: "ws-a"}}))
	for query, want := range map[string]int{
		"workload?namespace=ws-a&workload_name=wl-own": http.StatusOK,
		"workspace?workspace=ws-a":                     http.StatusOK,
		"namespace?namespace=ws-a":                     http.StatusOK,
		"workload?namespace=ws-a&workload_name=wl-a":   http.StatusForbidden,
		"workload?namespace=ws-a":                      http.StatusForbidden,
	} {
		dimension, rest, _ := strings.Cut(query, "?")
		code, body := gpuStats(t, h, agent, "ccs300", dimension, gpuDay+"&"+rest)
		assert.Equal(t, want, code, "%s %v", query, body)
	}
	assert.Len(t, reader.opts, 3, "the refused reads reach no data plane")
	code, _ := gpuStats(t, h, users["member"], "ccs300", "workload", gpuDay+"&namespace=ws-a&workload_name=wl-own")
	assert.Equal(t, http.StatusOK, code, "another member")
}

// A member's workload whose id is the uid of another workspace's workload is read by its own uid, so a data plane
// that matches workload_name as a uid without the namespace does not answer the other workload's rows. An
// administrator's workload_name is sent as given.
func TestGPUHourlyStatsWorkloadNamedByAnotherUID(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	code, body := gpuStats(t, h, users["member"], "ccs300", "workload", gpuDay+"&namespace=ws-a&workload_name="+wlBUID)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, wlTwinUID, reader.opts[0].WorkloadName)
	code, body = gpuStats(t, h, users["admin"], "ccs300", "workload", gpuDay+"&workload_name="+wlBUID)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, wlBUID, reader.opts[1].WorkloadName)
}

// With the database on, a workload is the live one, else its database row: an ended workload of the workspace is
// read by its id, one of another workspace is not found, and a live workload without a row yet is read. A
// uid-shaped id without a recorded uid is refused.
func TestGPUHourlyStatsWorkloadInTheDatabase(t *testing.T) {
	h, reader, users := newGPUChartHandler(t)
	db := mockdb.NewMockInterface(gomock.NewController(t))
	h.dbClient = db
	enableDB(t)
	const endedUID, uidShapedID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", "1f2e3d4c-5b6a-4978-8695-a4b3c2d1e0f9"
	db.EXPECT().SelectWorkloads(gomock.Any(), gomock.Any(), gomock.Nil(), 1, 0).DoAndReturn(
		func(_ context.Context, q sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.Workload, error) {
			switch q.(sqrl.Eq)["workload_id"] {
			case "wl-ended":
				return []*dbclient.Workload{{WorkloadId: "wl-ended", Workspace: "ws-a", WorkloadUId: sql.NullString{String: endedUID, Valid: true}}}, nil
			case "wl-other":
				return []*dbclient.Workload{{WorkloadId: "wl-other", Workspace: "ws-b", WorkloadUId: sql.NullString{String: wlBUID, Valid: true}}}, nil
			case "wl-no-uid":
				return []*dbclient.Workload{{WorkloadId: "wl-no-uid", Workspace: "ws-a"}}, nil
			case uidShapedID:
				return []*dbclient.Workload{{WorkloadId: uidShapedID, Workspace: "ws-a"}}, nil
			}
			return nil, nil
		}).AnyTimes()
	for name, want := range map[string]struct {
		code int
		sent string
	}{
		"wl-ended":  {http.StatusOK, "wl-ended"},
		"wl-a":      {http.StatusOK, "wl-a"},
		"wl-no-uid": {http.StatusOK, "wl-no-uid"},
		"wl-other":  {http.StatusNotFound, ""},
		"wl-gone":   {http.StatusNotFound, ""},
		uidShapedID: {http.StatusForbidden, ""},
	} {
		reader.opts = nil
		code, body := gpuStats(t, h, users["member"], "ccs300", "workload", gpuDay+"&namespace=ws-a&workload_name="+name)
		assert.Equal(t, want.code, code, "%s %v", name, body)
		if want.sent == "" {
			assert.Empty(t, reader.opts, name)
		} else if assert.Len(t, reader.opts, 1, name) {
			assert.Equal(t, want.sent, reader.opts[0].WorkloadName, name)
		}
	}
}

// A data plane that cannot answer is told apart from one with no data: 429 Primus.00053 with the wait when it is
// busy, 503 Primus.00052 with the store that failed. The answer says only that the cluster cannot be read.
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

	reader.err = &dataplaneclient.Error{StatusCode: http.StatusBadRequest, Code: "invalid_argument", Message: "page 9 skips too many rows"}
	rsp, body = read()
	assert.Equal(t, http.StatusBadRequest, rsp.StatusCode)
	assert.Contains(t, body["errorMessage"], "page 9 skips too many rows")
	// A 400 without dataplane-api's code is not its refusal of the request, as a proxy's.
	reader.err = &dataplaneclient.Error{StatusCode: http.StatusBadRequest, Message: "bad request"}
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, []any{"Primus.00052", "dataplane-api"}, []any{body["errorCode"], body["store"]})

	for name, err := range map[string]error{
		// A dataplane-api older than the route, and the kube-apiserver's service proxy on a cluster without one.
		"no route":        &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no route GET /dataplane/v1/gpu-aggregation"},
		"no dataplane":    &dataplaneclient.Error{StatusCode: http.StatusNotFound, Message: `services "dataplane-api" not found`},
		"proxy forbidden": &dataplaneclient.Error{StatusCode: http.StatusForbidden, Message: `User "system:serviceaccount:primus-safe:apiserver" cannot get services/proxy`},
		"unreachable":     errors.New("Get https://10.0.0.1:6443/api/v1/namespaces/primus-robust/services/dataplane-api:http/proxy: dial tcp: connection refused"),
	} {
		reader.err = err
		rsp, body = read()
		assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode, name)
		assert.Equal(t, []any{"Primus.00052", "dataplane-api", "the data plane of cluster ccs300 cannot be read now"},
			[]any{body["errorCode"], body["store"], body["errorMessage"]}, name)
	}

	newGPUStatsReader = func(*Handler, string) (gpuStatsReader, error) { return nil, errors.New("no client for ccs300") }
	rsp, body = read()
	assert.Equal(t, http.StatusServiceUnavailable, rsp.StatusCode)
	assert.Equal(t, []any{"Primus.00052", "dataplane-api", "the data plane of cluster ccs300 cannot be read now"},
		[]any{body["errorCode"], body["store"], body["errorMessage"]})
}

// The read is bounded by gpuStatsReadTimeout, within the console's 10 seconds, and a data plane that does not answer
// within it is 503 Primus.00052; a caller that goes away is answered 499, not as a data plane that cannot be read.
func TestGPUHourlyStatsTimeout(t *testing.T) {
	h, reader, _ := newGPUChartHandler(t)
	read := func(ctx context.Context) *httptest.ResponseRecorder {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodGet, "/?"+gpuDay, nil).WithContext(ctx)
		c.Set(common.UserId, "admin")
		c.Set(common.Name, "ccs300")
		c.Params = gin.Params{{Key: gpuDimensionParam, Value: "cluster"}}
		h.GetGPUHourlyStats(c)
		return rsp
	}
	var deadline time.Duration
	reader.read = func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); ok {
			deadline = time.Until(d)
		}
		return nil
	}
	require.Equal(t, http.StatusOK, read(context.Background()).Code)
	assert.True(t, deadline > 0 && deadline <= 8*time.Second, "deadline in %s", deadline)

	saved := gpuStatsReadTimeout
	gpuStatsReadTimeout = 20 * time.Millisecond
	t.Cleanup(func() { gpuStatsReadTimeout = saved })
	reader.read = func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("Get dataplane-api: %w", ctx.Err())
	}
	rsp := read(context.Background())
	assert.Equal(t, http.StatusServiceUnavailable, rsp.Code)
	assert.Contains(t, rsp.Body.String(), "Primus.00052")

	gpuStatsReadTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	reader.read = func(readCtx context.Context) error {
		cancel()
		<-readCtx.Done()
		return fmt.Errorf("Get dataplane-api: %w", readCtx.Err())
	}
	rsp = read(ctx)
	assert.Equal(t, apiutils.StatusClientClosedRequest, rsp.Code)
	assert.NotContains(t, rsp.Body.String(), "Primus.00052")
}
