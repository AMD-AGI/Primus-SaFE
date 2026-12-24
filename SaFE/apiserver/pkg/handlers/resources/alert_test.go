/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/golang/mock/gomock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// fakeAlertReader answers like dataplane-api over its alerts, pageSize at a time, and records what it was asked.
type fakeAlertReader struct {
	alerts   []dataplaneclient.Alert
	err      error
	pageSize int
	opts     []dataplaneclient.ListAlertsOptions
}

func (f *fakeAlertReader) ListAlerts(_ context.Context, opts dataplaneclient.ListAlertsOptions) (*dataplaneclient.AlertList, error) {
	f.opts = append(f.opts, opts)
	if f.err != nil {
		return nil, f.err
	}
	var hits []dataplaneclient.Alert
	for _, a := range f.alerts {
		if (opts.Workload == "" || a.WorkloadID == opts.Workload) && (opts.Node == "" || a.NodeName == opts.Node) &&
			(opts.Severity == "" || a.Severity == opts.Severity) && (opts.Status == "" || a.Status == opts.Status) &&
			(opts.AlertName == "" || a.AlertName == opts.AlertName) && strings.HasPrefix(a.Fingerprint, opts.Fingerprint) {
			hits = append(hits, a)
		}
	}
	start, _ := strconv.Atoi(opts.Continue)
	end := len(hits)
	if f.pageSize > 0 {
		end = min(start+f.pageSize, len(hits))
	}
	list := &dataplaneclient.AlertList{Items: hits[start:end]}
	if end < len(hits) {
		list.Continue = strconv.Itoa(end)
	}
	return list, nil
}

// useAlertReaders makes readers the clusters' dataplane-apis; a cluster without one cannot be reached.
func useAlertReaders(t *testing.T, readers map[string]*fakeAlertReader) {
	saved := newAlertReader
	newAlertReader = func(_ *Handler, cluster string) (alertReader, error) {
		if r, ok := readers[cluster]; ok {
			return r, nil
		}
		return nil, errors.New("cluster " + cluster + " has no client")
	}
	t.Cleanup(func() { newAlertReader = saved })
}

func enableDB(t *testing.T) {
	viper.Set("db.enable", true)
	t.Cleanup(func() { viper.Set("db.enable", nil) })
}

func fp(c string) string { return strings.Repeat(c, 64) }

func at(hour, minute int) time.Time { return time.Date(2026, 12, 20, hour, minute, 0, 0, time.UTC) }

// The alerts of the fixture, newest first: a node alert of crusoe, a silenced node alert, a resolved alert of a SaFE
// workload and a cluster alert of ccs300, and an alert of a workload the database does not know.
var (
	gpuHang = dataplaneclient.Alert{Fingerprint: fp("a"), AlertName: "gpu-hang", Severity: "critical", Status: "firing",
		NodeName: "gpu-1", Labels: map[string]string{"node": "gpu-1"}, Annotations: map[string]string{"summary": "GPU hang on gpu-1"},
		FiredAt: at(11, 0), LastSeen: at(11, 55), Firings: 3}
	oom = dataplaneclient.Alert{Fingerprint: fp("b"), AlertName: "oom", Severity: "warning", Status: "resolved",
		WorkloadID: "uid-train", Message: "OOMKilled", FiredAt: at(10, 0), ResolvedAt: ptr.To(at(10, 30)), LastSeen: at(10, 20)}
	diskFull = dataplaneclient.Alert{Fingerprint: fp("c"), AlertName: "disk-full", Severity: "info", Status: "firing",
		FiredAt: at(9, 0), LastSeen: at(11, 0)}
	rdmaDown = dataplaneclient.Alert{Fingerprint: fp("d"), AlertName: "rdma-down", Severity: "warning", Status: "firing",
		NodeName: "gpu-9", Labels: map[string]string{"node": "gpu-9"}, FiredAt: at(11, 30), LastSeen: at(11, 50)}
	podHang = dataplaneclient.Alert{Fingerprint: fp("e"), AlertName: "pod-hang", Severity: "critical", Status: "firing",
		WorkloadID: "uid-gone", FiredAt: at(8, 0), LastSeen: at(8, 0)}
)

func alertReaders() map[string]*fakeAlertReader {
	return map[string]*fakeAlertReader{
		"ccs300": {alerts: []dataplaneclient.Alert{gpuHang, oom, diskFull}},
		"crusoe": {alerts: []dataplaneclient.Alert{rdmaDown, podHang}, pageSize: 1},
		"busy":   {err: &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests, RetryAfter: 30 * time.Second}},
		"broken": {err: &dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable, Store: "opensearch"}},
	}
}

func cluster(name string) *v1.Cluster { return &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}} }

func silence(name, node string, starts, ends time.Time) *v1.AlertSilence {
	return &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.AlertSilenceSpec{
		Matchers: []v1.AlertMatcher{{Name: "node", Value: node}}, StartsAt: metav1.NewTime(starts), EndsAt: metav1.NewTime(ends)}}
}

func workspaceNode(name, cluster, workspace string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.ClusterIdLabel: cluster, v1.WorkspaceIdLabel: workspace}}}
}

func alertObjects() []client.Object {
	deleting := cluster("deleting")
	deleting.DeletionTimestamp, deleting.Finalizers = ptr.To(metav1.NewTime(at(1, 0))), []string{"test"}
	return []client.Object{cluster("ccs300"), cluster("crusoe"), cluster("busy"), cluster("broken"), cluster("unreachable"), deleting,
		silence("maint", "gpu-1", at(0, 0), at(23, 0)), silence("later", "gpu-9", at(13, 0), at(14, 0)),
		&v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train-1", UID: types.UID("uid-train")}},
		workspaceNode("gpu-9", "crusoe", "ws-b"), workspaceNode("gpu-1", "ccs300", "ws-x")}
}

// workloadRows answers the database's reads of workloads: train-1 by its uid, and train-old, gone from the cluster,
// by its id.
func workloadRows(db *mockdb.MockInterface) {
	db.EXPECT().SelectWorkloads(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any(), 0).DoAndReturn(
		func(_ context.Context, q sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.Workload, error) {
			eq := q.(sqrl.Eq)
			if id, ok := eq["workload_id"]; ok {
				if id == "train-old" {
					return []*dbclient.Workload{{WorkloadId: "train-old", WorkloadUId: sql.NullString{String: "uid-gone", Valid: true}}}, nil
				}
				return nil, nil
			}
			return []*dbclient.Workload{{WorkloadId: "train-1", Workspace: "ws-a", GVK: `{"group":"kubeflow.org","kind":"PyTorchJob"}`,
				WorkloadUId: sql.NullString{String: "uid-train", Valid: true}}}, nil
		}).AnyTimes()
}

// memberRoles are the chart's roles of the users who are no administrators.
func memberRoles(t *testing.T) []client.Object {
	return slices.DeleteFunc(authtest.ChartRoles(t), func(role client.Object) bool {
		return role.GetName() == string(v1.SystemAdminRole) || role.GetName() == string(v1.SystemAdminReadonlyRole)
	})
}

func newAlertHandler(t *testing.T, objs ...client.Object) (*Handler, *v1.User, *mockdb.MockInterface, map[string]*fakeAlertReader) {
	db := mockdb.NewMockInterface(gomock.NewController(t))
	enableDB(t)
	h, admin, _ := newAlertCenterHandler(t, db, append(alertObjects(), objs...)...)
	readers := alertReaders()
	useAlertReaders(t, readers)
	return h, admin, db, readers
}

func ids(items []view.AlertItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

var unavailableClusters = []view.UnavailableCluster{
	{Cluster: "broken", ErrorCode: commonerrors.DataplaneUnavailable, Store: "opensearch"},
	{Cluster: "busy", ErrorCode: commonerrors.DataplaneBusy, RetryAfter: 30},
	{Cluster: "unreachable", ErrorCode: commonerrors.DataplaneUnavailable, Store: "dataplane-api"},
}

// The alerts of every cluster are read at once, page by page, named by their SaFE subjects and silences, and listed
// newest first with the clusters that could not be read.
func TestListAlert(t *testing.T) {
	h, admin, db, readers := newAlertHandler(t)
	workloadRows(db)
	rsp := call(t, h.ListAlert, admin, http.MethodGet, "", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.ListAlertResponse](t, rsp.Body.Bytes())
	assert.Equal(t, 5, got.TotalCount)
	assert.Equal(t, []string{"crusoe.dddddddddddddddd", "ccs300.aaaaaaaaaaaaaaaa", "ccs300.bbbbbbbbbbbbbbbb", "ccs300.cccccccccccccccc",
		"crusoe.eeeeeeeeeeeeeeee"}, ids(got.Items))
	assert.Equal(t, unavailableClusters, got.UnavailableClusters)

	assert.Equal(t, view.AlertItem{ID: "ccs300.aaaaaaaaaaaaaaaa", Cluster: "ccs300", Fingerprint: "aaaaaaaaaaaaaaaa", Rule: "gpu-hang",
		Name: "gpu-hang", Severity: "critical", State: "firing", Silenced: true, Silences: []string{"maint"},
		Subject: view.AlertSubject{Kind: v1.AlertSubjectNode, Name: "gpu-1", Cluster: "ccs300", Workspace: "ws-x"}, Summary: "GPU hang on gpu-1",
		StartsAt: "2026-12-20T11:00:00", LastSeenAt: "2026-12-20T11:55:00", Count: 3}, got.Items[1])
	assert.Equal(t, view.AlertItem{ID: "ccs300.bbbbbbbbbbbbbbbb", Cluster: "ccs300", Fingerprint: "bbbbbbbbbbbbbbbb", Rule: "oom",
		Name: "oom", Severity: "warning", State: "resolved", Silences: []string{}, Subject: view.AlertSubject{Kind: v1.AlertSubjectWorkload,
			Name: "train-1", Cluster: "ccs300", WorkloadID: "train-1", WorkloadKind: "PyTorchJob", Workspace: "ws-a"},
		Summary: "OOMKilled", StartsAt: "2026-12-20T10:00:00", LastSeenAt: "2026-12-20T10:20:00", EndsAt: ptr.To("2026-12-20T10:30:00"),
		Count: 1}, got.Items[2])
	assert.Equal(t, view.AlertSubject{Kind: v1.AlertSubjectCluster, Name: "ccs300", Cluster: "ccs300"}, got.Items[3].Subject)
	assert.Equal(t, view.AlertSubject{Kind: v1.AlertSubjectWorkload, Name: "uid-gone", Cluster: "crusoe"}, got.Items[4].Subject,
		"a workload the database does not know is named by its uid")
	assert.False(t, got.Items[0].Silenced, "a silence that has not started silences nothing")

	require.Len(t, readers["crusoe"].opts, 2, "the pages are followed")
	assert.Equal(t, dataplaneclient.ListAlertsOptions{Latest: true, Start: alertNow.Add(-7 * 24 * time.Hour), End: alertNow, Limit: 500},
		readers["crusoe"].opts[0])
	assert.Equal(t, "1", readers["crusoe"].opts[1].Continue)

	page := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "limit=2&offset=1", nil, nil).Body.Bytes())
	assert.Equal(t, 5, page.TotalCount)
	assert.Equal(t, []string{"ccs300.aaaaaaaaaaaaaaaa", "ccs300.bbbbbbbbbbbbbbbb"}, ids(page.Items))
}

func TestListAlertFilters(t *testing.T) {
	h, admin, db, readers := newAlertHandler(t)
	workloadRows(db)
	list := func(query string) []string {
		t.Helper()
		rsp := call(t, h.ListAlert, admin, http.MethodGet, "", query, nil, nil)
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		return ids(decodeAs[view.ListAlertResponse](t, rsp.Body.Bytes()).Items)
	}
	assert.Equal(t, []string{"ccs300.aaaaaaaaaaaaaaaa", "ccs300.cccccccccccccccc"}, list("cluster=ccs300&severity=critical,%20info"))
	assert.Empty(t, readers["crusoe"].opts, "only the cluster asked for is read")
	assert.Empty(t, readers["ccs300"].opts[0].Severity, "several severities are filtered here")
	assert.Equal(t, []string{"crusoe.dddddddddddddddd", "ccs300.bbbbbbbbbbbbbbbb"}, list("severity=warning"))
	assert.Equal(t, "warning", readers["ccs300"].opts[1].Severity)
	assert.Equal(t, []string{"ccs300.aaaaaaaaaaaaaaaa"}, list("silenced=true"))
	assert.Len(t, list("silenced=false"), 4)
	assert.Equal(t, []string{"ccs300.aaaaaaaaaaaaaaaa"}, list("silence=maint"))
	assert.Empty(t, list("silence=later"))
	assert.Equal(t, []string{"ccs300.bbbbbbbbbbbbbbbb"}, list("workspace=ws-a"))
	assert.Equal(t, []string{"ccs300.bbbbbbbbbbbbbbbb"}, list("state=resolved"))
	assert.Equal(t, []string{"crusoe.dddddddddddddddd"}, list("node=gpu-9"))
	assert.Equal(t, []string{"ccs300.bbbbbbbbbbbbbbbb"}, list("rule=oom"))

	assert.Equal(t, []string{"ccs300.bbbbbbbbbbbbbbbb"}, list("workloadId=train-1"))
	assert.Equal(t, "uid-train", readers["ccs300"].opts[len(readers["ccs300"].opts)-1].Workload, "a SaFE workload is asked for by its uid")
	assert.Equal(t, []string{"crusoe.eeeeeeeeeeeeeeee"}, list("workloadId=train-old"))
	asked := len(readers["ccs300"].opts)
	rsp := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "workloadId=nobody", nil, nil).Body.Bytes())
	assert.Equal(t, view.ListAlertResponse{Items: []view.AlertItem{}, UnavailableClusters: []view.UnavailableCluster{}}, rsp)
	assert.Len(t, readers["ccs300"].opts, asked, "a workload no one knows has no alerts to read")

	list("until=2026-12-19T00:00:00")
	last := readers["ccs300"].opts[len(readers["ccs300"].opts)-1]
	assert.Equal(t, []time.Time{time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)},
		[]time.Time{last.Start, last.End})
	list("since=2026-12-01T00:00:00Z")
	last = readers["ccs300"].opts[len(readers["ccs300"].opts)-1]
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), last.Start)

	for _, q := range []string{"state=pending", "silenced=maybe", "since=yesterday", "until=x", "since=2026-12-20T00:00:00&until=2026-12-19T00:00:00",
		"since=2026-11-01T00:00:00", "limit=0"} {
		assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlert, admin, http.MethodGet, "", q, nil, nil).Code, q)
	}
}

// A member sees the alerts of the workloads of the member's workspaces and of the nodes in them, and the silences
// acting on those; a cluster's own alerts are for administrators.
func TestAlertsOfAMember(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-a"}, common.UserManagedWorkspaces: {"ws-b"}}
	lonely := member()
	lonely.Name, lonely.Labels[v1.UserIdLabel] = "lonely", "lonely"
	restricted := member()
	restricted.Name, restricted.Labels[v1.UserIdLabel], restricted.Spec.RestrictedType = "restricted", "restricted", 1
	h, admin, db, readers := newAlertHandler(t, m, lonely, restricted, silence("rdma-maint", "gpu-9", at(0, 0), at(23, 0)),
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}, Spec: v1.WorkspaceSpec{Cluster: "ccs300"}})
	workloadRows(db)

	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.dddddddddddddddd", "ccs300.bbbbbbbbbbbbbbbb"}, ids(got.Items))
	assert.Empty(t, got.UnavailableClusters, "a member is told only of the clusters of the member's workspaces and nodes")
	assert.Empty(t, readers["busy"].opts, "nor are the others read")
	before := len(readers["ccs300"].opts)
	assert.Empty(t, decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, lonely, http.MethodGet, "", "", nil, nil).Body.Bytes()).Items)
	assert.Len(t, readers["ccs300"].opts, before, "a user of no workspace reads nothing")
	assert.Empty(t, decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, lonely, http.MethodGet, "", "", nil, nil).Body.Bytes()).Items)
	assert.Equal(t, http.StatusForbidden, call(t, h.ListAlert, restricted, http.MethodGet, "", "", nil, nil).Code)

	silences := decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	require.Equal(t, 2, silences.TotalCount, "a silence that has not started is listed with the alerts it will act on")
	assert.ElementsMatch(t, []string{"rdma-maint", "later"}, []string{silences.Items[0].Name, silences.Items[1].Name})
	all := decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, 3, all.TotalCount)
	assert.Equal(t, http.StatusForbidden, call(t, h.ListAlertSilence, restricted, http.MethodGet, "", "", nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, call(t, h.CreateAlertSilence, m, http.MethodPost, "", "", nil, nil).Code)

	rsp := call(t, h.GetAlert, m, http.MethodGet, "crusoe.dddddddddddddddd", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	assert.Equal(t, []view.NotificationDeliveryItem{}, decodeAs[view.AlertDetail](t, rsp.Body.Bytes()).Deliveries,
		"a member's detail has no deliveries, which are not read")
	assert.Equal(t, http.StatusNotFound, call(t, h.GetAlert, m, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa", "", nil, nil).Code,
		"an alert the member may not see is not found")
}

// An isolated user sees the alerts of their own workloads, and neither those of another member's workload nor those of the
// nodes of the workspace, in the list, the summary, the detail and the silences.
func TestAlertsOfAnIsolatedUser(t *testing.T) {
	for owner, want := range map[string][]string{"member": {"ccs300.bbbbbbbbbbbbbbbb"}, "somebody-else": {}} {
		m := member()
		m.Name, m.Labels[v1.UserIdLabel] = "member", "member"
		m.Spec.Roles = []v1.UserRole{v1.IsolatedUserRole}
		m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-a", "ws-b"}}
		h, _, db, _ := newAlertHandler(t, m, silence("rdma-maint", "gpu-9", at(0, 0), at(23, 0)),
			&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}, Spec: v1.WorkspaceSpec{Cluster: "ccs300"}})
		db.EXPECT().SelectWorkloads(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any(), 0).Return([]*dbclient.Workload{{
			WorkloadId: "train-1", Workspace: "ws-a", GVK: `{"kind":"PyTorchJob"}`, UserId: sql.NullString{String: owner, Valid: true},
			WorkloadUId: sql.NullString{String: "uid-train", Valid: true}}}, nil).AnyTimes()

		body := call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body
		assert.NotContains(t, body.String(), owner, "the owner is not in the answer")
		assert.Equal(t, want, ids(decodeAs[view.ListAlertResponse](t, body.Bytes()).Items))
		summary := decodeAs[view.AlertSummaryResponse](t, call(t, h.SummarizeAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
		assert.Zero(t, summary.Firing["warning"], "the node alert")
		assert.Equal(t, http.StatusNotFound, call(t, h.GetAlert, m, http.MethodGet, "crusoe.dddddddddddddddd", "", nil, nil).Code)
		wantCode := http.StatusNotFound
		if len(want) > 0 {
			wantCode = http.StatusOK
		}
		assert.Equal(t, wantCode, call(t, h.GetAlert, m, http.MethodGet, "ccs300.bbbbbbbbbbbbbbbb", "", nil, nil).Code)
		assert.Zero(t, decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, m, http.MethodGet, "", "", nil, nil).Body.Bytes()).TotalCount)
	}
}

// An isolated user who manages a workspace sees every alert of it, and in another workspace those of their own workloads.
func TestAlertsOfAnIsolatedManager(t *testing.T) {
	m := member()
	m.Spec.Roles = []v1.UserRole{v1.IsolatedUserRole}
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-a", "ws-b"}, common.UserManagedWorkspaces: {"ws-b"}}
	h, _, db, _ := newAlertHandler(t, m, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}, Spec: v1.WorkspaceSpec{Cluster: "ccs300"}})
	db.EXPECT().SelectWorkloads(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any(), 0).Return([]*dbclient.Workload{{
		WorkloadId: "train-1", Workspace: "ws-a", GVK: `{"kind":"PyTorchJob"}`, UserId: sql.NullString{String: "somebody-else", Valid: true},
		WorkloadUId: sql.NullString{String: "uid-train", Valid: true}}}, nil).AnyTimes()
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.dddddddddddddddd"}, ids(got.Items), "the node of ws-b, not the workload of ws-a")
}

func TestSummarizeAlert(t *testing.T) {
	h, admin, db, _ := newAlertHandler(t)
	workloadRows(db)
	rsp := call(t, h.SummarizeAlert, admin, http.MethodGet, "", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, view.AlertSummaryResponse{Firing: map[string]int{"critical": 2, "warning": 1, "info": 1, "other": 0},
		Resolved: map[string]int{"critical": 0, "warning": 1, "info": 0, "other": 0}, Silenced: 1, UnavailableClusters: unavailableClusters},
		decodeAs[view.AlertSummaryResponse](t, rsp.Body.Bytes()))
	assert.Equal(t, http.StatusBadRequest, call(t, h.SummarizeAlert, admin, http.MethodGet, "", "state=x", nil, nil).Code)
}

// hangingReader answers only once its context ends, as a data plane that does not answer.
type hangingReader struct{}

func (hangingReader) ListAlerts(ctx context.Context, _ dataplaneclient.ListAlertsOptions) (*dataplaneclient.AlertList, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A node alert names the Kubernetes node, which a Node object can be named otherwise: the node's workspace is found
// by the Kubernetes name, so its member sees the alert, and the workspace filter keeps it.
func TestAlertNodesByTheirKubernetesName(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-n"}}
	byAddress := workspaceNode("node-object-7", "crusoe", "ws-n")
	byAddress.Status.MachineStatus.HostName = "gpu-7"
	h, admin, db, readers := newAlertHandler(t, m, byAddress)
	workloadRows(db)
	readers["crusoe"].alerts = append(readers["crusoe"].alerts, dataplaneclient.Alert{Fingerprint: fp("7"), AlertName: "ecc",
		Severity: "warning", Status: "firing", NodeName: "gpu-7", FiredAt: at(11, 40), LastSeen: at(11, 45)})
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.7777777777777777"}, ids(got.Items))
	assert.Equal(t, "ws-n", got.Items[0].Subject.Workspace)
	filtered := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "workspace=ws-b", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.dddddddddddddddd"}, ids(filtered.Items), "the workspace filter keeps the alerts of its nodes")
}

// The reads of the clusters are bounded each: clusters that do not answer hold their slots only until their own
// deadline, so one that answers, queued behind them, is still read. A cluster with more alerts than are read is
// marked, and an older dataplane-api that answers every firing gives one item per alert, counted.
func TestCollectAlertsBounds(t *testing.T) {
	savedRead, savedCluster := alertReadTimeout, alertClusterTimeout
	alertReadTimeout, alertClusterTimeout = 2*time.Second, 200*time.Millisecond
	t.Cleanup(func() { alertReadTimeout, alertClusterTimeout = savedRead, savedCluster })
	var objs []client.Object
	for i := range alertConcurrency + 1 {
		objs = append(objs, cluster(fmt.Sprintf("hang-%d", i)))
	}
	h, admin, db, readers := newAlertHandler(t, append(objs, cluster("zz-healthy"))...)
	workloadRows(db)
	saved := newAlertReader
	newAlertReader = func(h *Handler, c string) (alertReader, error) {
		if strings.HasPrefix(c, "hang-") {
			return hangingReader{}, nil
		}
		return saved(h, c)
	}
	many := make([]dataplaneclient.Alert, 0, alertMaxPages+1)
	for i := range alertMaxPages + 1 {
		many = append(many, dataplaneclient.Alert{Fingerprint: fmt.Sprintf("%064x", i+1), AlertName: "x", Status: "firing",
			FiredAt: at(1, i)})
	}
	readers["zz-healthy"] = &fakeAlertReader{alerts: many, pageSize: 1}
	older := gpuHang
	older.FiredAt, older.Firings = at(10, 0), 0
	newest := gpuHang
	newest.Firings = 0
	readers["ccs300"].alerts = []dataplaneclient.Alert{newest, older}

	start := time.Now()
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Less(t, time.Since(start), alertReadTimeout, "the hanging clusters held the read to its end")
	assert.Equal(t, []string{"zz-healthy"}, got.TruncatedClusters)
	healthy := 0
	for _, item := range got.Items {
		if item.Cluster == "zz-healthy" {
			healthy++
		}
		if item.ID == "ccs300.aaaaaaaaaaaaaaaa" {
			assert.Equal(t, 2, item.Count, "an older dataplane-api's firings of one alert are counted on one item")
		}
	}
	assert.Equal(t, alertMaxPages, healthy, "the healthy cluster behind the hanging ones is read")
	hanging := 0
	for _, u := range got.UnavailableClusters {
		if strings.HasPrefix(u.Cluster, "hang-") {
			hanging++
		}
	}
	assert.Equal(t, alertConcurrency+1, hanging)
}

// A summary counts a severity in any case under its own key and an unknown one under other; a member asking for a
// workload of another workspace learns nothing, as for one that does not exist.
func TestSummaryKeysAndWorkloadsOfOtherWorkspaces(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-b"}}
	h, admin, db, readers := newAlertHandler(t, m)
	workloadRows(db)
	readers["ccs300"].alerts = []dataplaneclient.Alert{
		{Fingerprint: fp("1"), AlertName: "a", Severity: "Critical", Status: "firing", FiredAt: at(1, 0)},
		{Fingerprint: fp("2"), AlertName: "b", Severity: "page", Status: "firing", FiredAt: at(2, 0)},
	}
	sum := decodeAs[view.AlertSummaryResponse](t, call(t, h.SummarizeAlert, admin, http.MethodGet, "", "cluster=ccs300", nil, nil).Body.Bytes())
	assert.Equal(t, map[string]int{"critical": 1, "warning": 0, "info": 0, "other": 1}, sum.Firing)

	for _, id := range []string{"train-1", "nobody"} {
		rsp := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "workloadId="+id, nil, nil).Body.Bytes())
		assert.Equal(t, view.ListAlertResponse{Items: []view.AlertItem{}, UnavailableClusters: []view.UnavailableCluster{}}, rsp, id)
	}
}

// Without the database, a workload alert is named, with its workspace, from the live Workload.
func TestAlertWorkloadsFromTheLiveObjects(t *testing.T) {
	live := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "live-1", UID: types.UID("uid-live")}, Spec: v1.WorkloadSpec{Workspace: "ws-l"}}
	live.Spec.Kind = "PyTorchJob"
	h, admin, _, readers := newAlertHandler(t, live)
	h.dbClient = nil
	readers["ccs300"].alerts = []dataplaneclient.Alert{{Fingerprint: fp("9"), AlertName: "oom", Status: "firing", WorkloadID: "uid-live",
		FiredAt: at(1, 0)}}
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "cluster=ccs300", nil, nil).Body.Bytes())
	require.Len(t, got.Items, 1)
	assert.Equal(t, view.AlertSubject{Kind: v1.AlertSubjectWorkload, Name: "live-1", Cluster: "ccs300", WorkloadID: "live-1",
		WorkloadKind: "PyTorchJob", Workspace: "ws-l"}, got.Items[0].Subject)
}

// A detail of a cluster that does not exist, or that a member has nothing in, is not found before any data plane is
// asked. dataplane-api's answer about the request is not found too; a busy data plane is 429 with Retry-After, also
// when it gives none, and one that does not answer, has no dataplane-api or one older than the route is 503; neither
// answer carries the cause.
func TestGetAlertErrors(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-b"}}
	h, admin, db, readers := newAlertHandler(t, m, cluster("bad-request"), cluster("busy-silent"), cluster("down"),
		cluster("no-dataplane"), cluster("old-dataplane"), cluster("gone-caller"))
	workloadRows(db)
	readers["bad-request"] = &fakeAlertReader{err: &dataplaneclient.Error{StatusCode: http.StatusBadRequest, Code: "invalid_argument", Message: "bad fingerprint"}}
	readers["busy-silent"] = &fakeAlertReader{err: &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests}}
	readers["down"] = &fakeAlertReader{err: errors.New("dial tcp: proxy http://10-secret-proxy refused")}
	readers["no-dataplane"] = &fakeAlertReader{err: &dataplaneclient.Error{StatusCode: http.StatusNotFound, Message: `services "dataplane-api" not found`}}
	readers["old-dataplane"] = &fakeAlertReader{err: &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no route GET /dataplane/v1/alerts"}}
	readers["gone-caller"] = &fakeAlertReader{err: fmt.Errorf("read: %w", context.Canceled)}
	for id, want := range map[string]int{"nowhere.aaaaaaaaaaaaaaaa": http.StatusNotFound, "bad-request.aaaaaaaaaaaaaaaa": http.StatusNotFound,
		"busy-silent.aaaaaaaaaaaaaaaa": http.StatusTooManyRequests, "down.aaaaaaaaaaaaaaaa": http.StatusServiceUnavailable,
		"no-dataplane.aaaaaaaaaaaaaaaa": http.StatusServiceUnavailable, "old-dataplane.aaaaaaaaaaaaaaaa": http.StatusServiceUnavailable,
		"gone-caller.aaaaaaaaaaaaaaaa": 499} {
		rsp := call(t, h.GetAlert, admin, http.MethodGet, id, "", nil, nil)
		assert.Equal(t, want, rsp.Code, id)
		assert.NotContains(t, rsp.Body.String(), "secret-proxy", id)
		assert.NotContains(t, rsp.Body.String(), "bad fingerprint", id)
		if want == http.StatusTooManyRequests {
			assert.Equal(t, strconv.Itoa(defaultRetryAfter), rsp.Header().Get("Retry-After"))
		}
	}
	asked := len(readers["ccs300"].opts)
	assert.Equal(t, http.StatusNotFound, call(t, h.GetAlert, m, http.MethodGet, "ccs300.bbbbbbbbbbbbbbbb", "", nil, nil).Code)
	assert.Len(t, readers["ccs300"].opts, asked, "a member's detail of a cluster the member has nothing in asks no data plane")
}

// A detail counts the firings in the list's range, also beyond the firings it reads, and has two events per firing
// read.
func TestGetAlertCountsTheRange(t *testing.T) {
	h, admin, db, readers := newAlertHandler(t)
	workloadRows(db)
	firings := make([]dataplaneclient.Alert, 0, alertDetailFirings+20)
	for i := range alertDetailFirings + 20 {
		a := gpuHang
		a.FiredAt, a.ResolvedAt, a.Firings = at(11, 0).Add(-time.Duration(i)*time.Hour), ptr.To(at(11, 0).Add(-time.Duration(i)*time.Hour+time.Minute)), alertDetailFirings+20
		firings = append(firings, a)
	}
	readers["ccs300"] = &fakeAlertReader{alerts: firings, pageSize: alertDetailFirings}
	db.EXPECT().ListDeliveries(gomock.Any(), "alert", gomock.Any()).Return(nil, int64(0), nil).AnyTimes()
	got := decodeAs[view.AlertDetail](t, call(t, h.GetAlert, admin, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa", "", nil, nil).Body.Bytes())
	assert.Equal(t, alertDetailFirings+20, got.Count)
	assert.Len(t, got.Events, 2*alertDetailFirings)
	first := readers["ccs300"].opts[0]
	assert.Equal(t, []time.Time{alertNow.Add(-alertMaxRange), alertNow}, []time.Time{first.Start, first.End},
		"without a range, the widest a list allows")
	assert.True(t, readers["ccs300"].opts[1].Latest)

	got = decodeAs[view.AlertDetail](t, call(t, h.GetAlert, admin, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa",
		"since=2026-12-01T00:00:00Z&until=2026-12-02T00:00:00Z&state=nonsense", nil, nil).Body.Bytes())
	last := readers["ccs300"].opts[len(readers["ccs300"].opts)-2]
	assert.Equal(t, []time.Time{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
		[]time.Time{last.Start, last.End}, "the range given; a list filter such as state does not fail the detail")
	assert.Equal(t, http.StatusBadRequest, call(t, h.GetAlert, admin, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa", "since=never", nil, nil).Code)
}

// failingAfterReader answers its first pages, then fails, as a cluster that runs out of time part way.
type failingAfterReader struct {
	fakeAlertReader
	pages int
}

func (f *failingAfterReader) ListAlerts(ctx context.Context, opts dataplaneclient.ListAlertsOptions) (*dataplaneclient.AlertList, error) {
	if f.pages == 0 {
		return nil, context.DeadlineExceeded
	}
	f.pages--
	return f.fakeAlertReader.ListAlerts(ctx, opts)
}

// A cluster whose later page fails keeps the pages read, the newest alerts, and is marked as read in part; a member's
// silence list carries the same marker. One whose first page fails is unavailable.
func TestAClusterReadInPartKeepsItsPages(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-b"}}
	h, admin, db, readers := newAlertHandler(t, m)
	workloadRows(db)
	partial := &failingAfterReader{fakeAlertReader: *readers["crusoe"], pages: 1}
	saved := newAlertReader
	newAlertReader = func(h *Handler, c string) (alertReader, error) {
		if c == "crusoe" {
			return partial, nil
		}
		return saved(h, c)
	}
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "cluster=crusoe", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.dddddddddddddddd"}, ids(got.Items), "the first page")
	assert.Equal(t, []string{"crusoe"}, got.TruncatedClusters)
	assert.Empty(t, got.UnavailableClusters)

	partial.pages = 1
	silences := decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe"}, silences.TruncatedClusters)

	partial.pages = 0
	got = decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, admin, http.MethodGet, "", "cluster=crusoe", nil, nil).Body.Bytes())
	assert.Empty(t, got.Items)
	require.Len(t, got.UnavailableClusters, 1)
}

// A Node object named as another node's Kubernetes name does not give its workspace that node's alerts: the object's
// name counts only when the Kubernetes name is not known.
func TestAlertNodeNamesDoNotCross(t *testing.T) {
	m := member()
	m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-n"}}
	crossed := workspaceNode("gpu-elsewhere", "crusoe", "ws-n")
	crossed.Status.MachineStatus.HostName = "gpu-mine"
	free := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-object-free", Labels: map[string]string{v1.ClusterIdLabel: "crusoe"}}}
	free.Status.MachineStatus.HostName = "gpu-elsewhere"
	h, _, db, readers := newAlertHandler(t, m, crossed, free)
	workloadRows(db)
	readers["crusoe"].alerts = []dataplaneclient.Alert{
		{Fingerprint: fp("1"), AlertName: "a", Status: "firing", NodeName: "gpu-mine", FiredAt: at(1, 0)},
		{Fingerprint: fp("2"), AlertName: "b", Status: "firing", NodeName: "gpu-elsewhere", FiredAt: at(2, 0)},
	}
	got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"crusoe.1111111111111111"}, ids(got.Items))
}

// A Node object without a Kubernetes name, named as another node's Kubernetes name, does not take that node's alerts,
// whether the other node is in another workspace or in none, and in either list order.
func TestAlertNodeObjectNameYieldsToAKubernetesName(t *testing.T) {
	for _, other := range []string{"ws-other", ""} {
		// The list is in name order, so the named node's object name puts it before or after the other.
		for _, namedObject := range []string{"a-node", "z-node"} {
			t.Run(fmt.Sprintf("other workspace %q, named node %s", other, namedObject), func(t *testing.T) {
				m := member()
				m.Spec.Resources = map[string][]string{common.UserWorkspaces: {"ws-n"}}
				unnamed := workspaceNode("gpu-x", "crusoe", "ws-n")
				named := workspaceNode(namedObject, "crusoe", other)
				named.Status.MachineStatus.HostName = "gpu-x"
				h, _, db, readers := newAlertHandler(t, m, unnamed, named)
				workloadRows(db)
				readers["crusoe"].alerts = []dataplaneclient.Alert{
					{Fingerprint: fp("1"), AlertName: "a", Status: "firing", NodeName: "gpu-x", FiredAt: at(1, 0)},
				}
				got := decodeAs[view.ListAlertResponse](t, call(t, h.ListAlert, m, http.MethodGet, "", "", nil, nil).Body.Bytes())
				assert.Empty(t, got.Items)
			})
		}
	}
}

// The detail of an alert is every firing of it, newest first, with where it was sent.
func TestGetAlert(t *testing.T) {
	h, admin, db, readers := newAlertHandler(t)
	workloadRows(db)
	earlier := gpuHang
	earlier.FiredAt, earlier.ResolvedAt, earlier.Labels = at(9, 30), ptr.To(at(9, 45)), map[string]string{"node": "gpu-1", "old": "yes"}
	readers["ccs300"].alerts = []dataplaneclient.Alert{gpuHang, earlier, oom}
	sent := at(11, 0).Add(5 * time.Second)
	db.EXPECT().ListDeliveries(gomock.Any(), "alert", dbclient.DeliveryFilter{Name: "ccs300.aaaaaaaaaaaaaaaa", Limit: 50}).Return(
		[]*dbmodel.Notification{{ID: 7, Name: "ccs300.aaaaaaaaaaaaaaaa", Kind: "alert", Channel: "teams-infra", Status: "sent",
			SentAt: sent, CreatedAt: sent, Data: dbmodel.ExtType{"state": "firing"}}}, int64(1), nil)

	rsp := call(t, h.GetAlert, admin, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.AlertDetail](t, rsp.Body.Bytes())
	assert.Equal(t, "aaaaaaaaaaaaaaaa", readers["ccs300"].opts[0].Fingerprint)
	assert.Equal(t, 100, readers["ccs300"].opts[0].Limit)
	assert.Equal(t, 2, got.Count)
	assert.Equal(t, []string{"maint"}, got.Silences)
	assert.Equal(t, map[string]string{"node": "gpu-1"}, got.Labels, "the labels are the newest firing's")
	assert.Equal(t, map[string]string{"summary": "GPU hang on gpu-1"}, got.Annotations)
	assert.Equal(t, []view.AlertEvent{{State: "firing", Time: "2026-12-20T11:00:00"}, {State: "resolved", Time: "2026-12-20T09:45:00"},
		{State: "firing", Time: "2026-12-20T09:30:00"}}, got.Events)
	assert.Equal(t, []view.NotificationDeliveryItem{{ID: "7", AlertID: "ccs300.aaaaaaaaaaaaaaaa", Kind: "alert", Channel: "teams-infra",
		State: "firing", Status: "sent", Time: "2026-12-20T11:00:05"}}, got.Deliveries)

	db.EXPECT().ListDeliveries(gomock.Any(), "alert", gomock.Any()).Return(nil, int64(0), errors.New("down"))
	got = decodeAs[view.AlertDetail](t, call(t, h.GetAlert, admin, http.MethodGet, "ccs300.bbbbbbbbbbbbbbbb", "", nil, nil).Body.Bytes())
	assert.Equal(t, []view.AlertEvent{{State: "resolved", Time: "2026-12-20T10:30:00"}, {State: "firing", Time: "2026-12-20T10:00:00"}}, got.Events)
	assert.Equal(t, []view.NotificationDeliveryItem{}, got.Deliveries, "the deliveries are left out when they cannot be read")
	h.dbClient = nil
	got = decodeAs[view.AlertDetail](t, call(t, h.GetAlert, admin, http.MethodGet, "ccs300.aaaaaaaaaaaaaaaa", "", nil, nil).Body.Bytes())
	assert.Equal(t, []view.NotificationDeliveryItem{}, got.Deliveries)

	for _, id := range []string{"ccs300", ".aaaaaaaaaaaaaaaa", "ccs300.AAAAAAAAAAAAAAAA", "ccs300.aaaa", "ccs300." + fp("a"), "ccs300.ffffffffffffffff"} {
		assert.Equal(t, http.StatusNotFound, call(t, h.GetAlert, admin, http.MethodGet, id, "", nil, nil).Code, id)
	}

	rsp = call(t, h.GetAlert, admin, http.MethodGet, "busy.aaaaaaaaaaaaaaaa", "", nil, nil)
	assert.Equal(t, http.StatusTooManyRequests, rsp.Code)
	body := decodeAs[map[string]interface{}](t, rsp.Body.Bytes())
	assert.Equal(t, []interface{}{commonerrors.DataplaneBusy, float64(30)}, []interface{}{body["errorCode"], body["retryAfter"]})
	for cluster, store := range map[string]string{"broken": "opensearch", "unreachable": "dataplane-api"} {
		rsp = call(t, h.GetAlert, admin, http.MethodGet, cluster+".aaaaaaaaaaaaaaaa", "", nil, nil)
		assert.Equal(t, http.StatusServiceUnavailable, rsp.Code, cluster)
		body = decodeAs[map[string]interface{}](t, rsp.Body.Bytes())
		assert.Equal(t, []interface{}{commonerrors.DataplaneUnavailable, store}, []interface{}{body["errorCode"], body["store"]}, cluster)
	}
}
