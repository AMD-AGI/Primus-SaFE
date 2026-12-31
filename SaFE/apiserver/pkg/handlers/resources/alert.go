/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	nmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// alertReadTimeout keeps reading every cluster's alerts within the 10 seconds the console waits, and
// alertClusterTimeout bounds one cluster's reads, all its pages, so clusters that do not answer cannot hold the
// slots of the others until the end.
var (
	alertReadTimeout    = 8 * time.Second
	alertClusterTimeout = 5 * time.Second
)

const (
	// defaultRetryAfter is the wait a busy data plane is reported with when it gives none.
	defaultRetryAfter = apiutils.DataplaneDefaultRetryAfter
	// alertDefaultRange and alertMaxRange bound since and until.
	alertDefaultRange = 7 * 24 * time.Hour
	alertMaxRange     = 30 * 24 * time.Hour
	// alertPageSize and alertMaxPages bound what one cluster's alerts are read in.
	alertPageSize = 500
	alertMaxPages = 10
	// alertConcurrency bounds the clusters read at once.
	alertConcurrency = 8
	// alertDetailFirings bounds the firings of one alert read for its detail.
	alertDetailFirings    = 100
	alertDetailDeliveries = 50
	// dataplaneAPIStore names dataplane-api itself, or a cluster that cannot be reached, as the store that failed.
	dataplaneAPIStore = apiutils.DataplaneStoreAPI
)

var alertFingerprintPrefix = regexp.MustCompile(`^[0-9a-f]{16}$`)

// alertReader reads a cluster's alerts from its dataplane-api.
type alertReader interface {
	ListAlerts(ctx context.Context, opts dataplaneclient.ListAlertsOptions) (*dataplaneclient.AlertList, error)
}

// newAlertReader is the dataplane-api client of a cluster, through its service proxy.
var newAlertReader = func(h *Handler, cluster string) (alertReader, error) {
	factory, err := commonutils.GetK8sClientFactory(h.clientManager, cluster)
	if err != nil {
		return nil, err
	}
	return dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(), dataplaneclient.Options{Caller: dataplaneclient.CallerAPIServer})
}

// ListAlert lists the alerts of the data planes the user may see.
func (h *Handler) ListAlert(c *gin.Context) { handle(c, h.listAlert) }

// GetAlert returns one alert, with its firings and deliveries.
func (h *Handler) GetAlert(c *gin.Context) { handle(c, h.getAlert) }

// SummarizeAlert counts the alerts the user may see by state and severity.
func (h *Handler) SummarizeAlert(c *gin.Context) { handle(c, h.summarizeAlert) }

// alertQuery is what a list of alerts selects.
type alertQuery struct {
	clusters   []string
	state      string
	severities map[string]bool
	silenced   *bool
	silence    string
	node       string
	workloadID string
	workspace  string
	rule       string
	start, end time.Time
}

// parseAlertQuery reads the filters of a list or summary, and its range: the last alertDefaultRange by default, at
// most alertMaxRange.
func parseAlertQuery(c *gin.Context) (*alertQuery, error) {
	q := &alertQuery{state: c.Query("state"), silence: c.Query("silence"), node: c.Query("node"),
		workloadID: c.Query("workloadId"), workspace: c.Query("workspace"), rule: c.Query("rule")}
	if cluster := c.Query("cluster"); cluster != "" {
		q.clusters = []string{cluster}
	}
	if q.state != "" && q.state != v1.AlertStateFiring && q.state != v1.AlertStateResolved {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("state %q is not firing or resolved", q.state))
	}
	if s := c.Query("severity"); s != "" {
		q.severities = map[string]bool{}
		for _, v := range strings.Split(s, ",") {
			q.severities[strings.TrimSpace(v)] = true
		}
	}
	if s := c.Query("silenced"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("silenced %q is not a bool", s))
		}
		q.silenced = &b
	}
	var err error
	if q.start, q.end, err = parseAlertRange(c, alertDefaultRange); err != nil {
		return nil, err
	}
	return q, nil
}

// parseAlertRange reads since and until: until defaults to now and since to fallback before until; they may be at
// most alertMaxRange apart.
func parseAlertRange(c *gin.Context, fallback time.Duration) (start, end time.Time, err error) {
	end = alertCenterNow().UTC()
	if s := c.Query("until"); s != "" {
		if end, err = parseTime("until", s); err != nil {
			return start, end, err
		}
	}
	start = end.Add(-fallback)
	if s := c.Query("since"); s != "" {
		if start, err = parseTime("since", s); err != nil {
			return start, end, err
		}
	}
	if end.Before(start) {
		return start, end, commonerrors.NewBadRequest("until is before since")
	}
	if end.Sub(start) > alertMaxRange {
		return start, end, commonerrors.NewBadRequest(fmt.Sprintf("since and until are more than %d days apart", int(alertMaxRange.Hours()/24)))
	}
	return start, end, nil
}

// alertViewer is what a user may see: everything for a system administrator; for a member, the alerts of the
// workloads of the member's workspaces and of the nodes that belong to them now, on the clusters of those workspaces
// and nodes.
type alertViewer struct {
	admin bool
	// own is the user who sees the alerts of their own workloads only, and empty for others.
	own        string
	workspaces map[string]bool
	clusters   map[string]bool
}

// alertViewer is the request user's view. A member's clusters are those of the member's workspaces and of the nodes
// in them; nothing else is read for the member.
func (h *Handler) alertViewer(c *gin.Context) (*alertViewer, error) {
	ctx := c.Request.Context()
	user, err := h.accessController.GetRequestUser(ctx, c.GetString(common.UserId))
	if err != nil {
		return nil, err
	}
	if user.IsRestricted() {
		return nil, commonerrors.NewForbidden("the user is restricted")
	}
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() {
		return &alertViewer{admin: true}, nil
	}
	own, err := h.accessController.OwnWorkloadsOnly(c)
	if err != nil {
		return nil, err
	}
	v := &alertViewer{own: own, workspaces: map[string]bool{}, clusters: map[string]bool{}}
	for _, ws := range append(commonuser.GetWorkspace(user), commonuser.GetManagedWorkspace(user)...) {
		v.workspaces[ws] = true
	}
	if len(v.workspaces) == 0 {
		return v, nil
	}
	names := make([]string, 0, len(v.workspaces))
	for ws := range v.workspaces {
		names = append(names, ws)
		workspace := &v1.Workspace{}
		if err := h.Get(ctx, client.ObjectKey{Name: ws}, workspace); err == nil && workspace.Spec.Cluster != "" {
			v.clusters[workspace.Spec.Cluster] = true
		} else if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	req, err := labels.NewRequirement(v1.WorkspaceIdLabel, selection.In, names)
	if err != nil {
		return nil, err
	}
	nodes := &v1.NodeList{}
	if err := h.List(ctx, nodes, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*req)}); err != nil {
		return nil, err
	}
	for i := range nodes.Items {
		if cluster := v1.GetLabel(&nodes.Items[i], v1.ClusterIdLabel); cluster != "" {
			v.clusters[cluster] = true
		}
	}
	return v, nil
}

// empty reports whether the viewer can see nothing, so nothing needs reading.
func (v *alertViewer) empty() bool { return !v.admin && len(v.workspaces) == 0 }

// sees reports whether the viewer may see an alert: an administrator every one, a member those whose subject, a
// workload or a node, belongs to one of the member's workspaces, or is one. A member who reads their own workloads only sees the
// alerts of these, and none of a node: its text can name the Pods of others.
func (v *alertViewer) sees(item *view.AlertItem) bool {
	if v.admin {
		return true
	}
	if v.own != "" && (item.Subject.Kind != v1.AlertSubjectWorkload || item.Subject.Owner != v.own) {
		return false
	}
	switch item.Subject.Kind {
	case v1.AlertSubjectWorkload, v1.AlertSubjectNode, v1.AlertSubjectWorkspace:
		return item.Subject.Workspace != "" && v.workspaces[item.Subject.Workspace]
	default:
		return false
	}
}

// nodeWorkspaces are the workspaces of the nodes, by cluster and the Kubernetes node name an alert names, which can
// differ from the Node object's name.
func (h *Handler) nodeWorkspaces(ctx context.Context) (map[string]map[string]string, error) {
	nodes := &v1.NodeList{}
	if err := h.List(ctx, nodes); err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	named := map[string]map[string]bool{}
	put := func(cluster, name, ws string) {
		if ws == "" {
			return
		}
		if out[cluster] == nil {
			out[cluster] = map[string]string{}
		}
		out[cluster][name] = ws
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		cluster, name := v1.GetLabel(n, v1.ClusterIdLabel), n.GetK8sNodeName()
		if cluster == "" || name == "" {
			continue
		}
		if named[cluster] == nil {
			named[cluster] = map[string]bool{}
		}
		named[cluster][name] = true
		put(cluster, name, v1.GetLabel(n, v1.WorkspaceIdLabel))
	}
	// The object's name only when the Kubernetes name is not known, and no node of the cluster, in a workspace or
	// not, has it as its Kubernetes name.
	for i := range nodes.Items {
		n := &nodes.Items[i]
		cluster := v1.GetLabel(n, v1.ClusterIdLabel)
		if cluster == "" || n.GetK8sNodeName() != "" || named[cluster][n.Name] {
			continue
		}
		put(cluster, n.Name, v1.GetLabel(n, v1.WorkspaceIdLabel))
	}
	return out, nil
}

// alertRecord is an alert with the labels its silences are matched against.
type alertRecord struct {
	item   view.AlertItem
	labels map[string]string
}

// safeWorkload is a SaFE workload as an alert's subject names it.
type safeWorkload struct {
	id, kind, workspace, owner string
}

// safeWorkloads are the SaFE workloads of the uids: from the database, which outlives the Workloads, and from the
// live Workloads for those the database does not give, as when it is off or a read of it fails.
func (h *Handler) safeWorkloads(ctx context.Context, uids []string) map[string]safeWorkload {
	out := map[string]safeWorkload{}
	if len(uids) == 0 {
		return out
	}
	if h.dbClient != nil && commonconfig.IsDBEnable() {
		tags := dbclient.GetWorkloadFieldTags()
		for start := 0; start < len(uids); start += alertPageSize {
			batch := uids[start:min(start+alertPageSize, len(uids))]
			rows, err := h.dbClient.SelectWorkloads(ctx, sqrl.Eq{dbclient.GetFieldTag(tags, "WorkloadUId"): batch}, nil, len(batch), 0)
			if err != nil {
				klog.ErrorS(err, "failed to select the workloads of alerts; the live Workloads name them", "count", len(batch))
				break
			}
			for _, row := range rows {
				var gvk struct {
					Kind string `json:"kind"`
				}
				_ = json.Unmarshal([]byte(row.GVK), &gvk)
				out[dbutils.ParseNullString(row.WorkloadUId)] = safeWorkload{id: row.WorkloadId, kind: gvk.Kind, workspace: row.Workspace,
					owner: dbutils.ParseNullString(row.UserId)}
			}
		}
	}
	if len(out) == len(uids) {
		return out
	}
	live := &v1.WorkloadList{}
	if err := h.List(ctx, live); err != nil {
		klog.ErrorS(err, "failed to list the workloads of alerts")
		return out
	}
	for i := range live.Items {
		w := &live.Items[i]
		if uid := string(w.UID); slices.Contains(uids, uid) {
			if _, ok := out[uid]; !ok {
				out[uid] = safeWorkload{id: w.Name, kind: w.Spec.Kind, workspace: w.Spec.Workspace, owner: v1.GetUserId(w)}
			}
		}
	}
	return out
}

// workloadRef finds a SaFE workload by its id: its uid and workspace, from the live Workload, else its database row;
// empty when it is not known.
func (h *Handler) workloadRef(ctx context.Context, id string) (uid, workspace string, err error) {
	workload := &v1.Workload{}
	err = h.Get(ctx, client.ObjectKey{Name: id}, workload)
	if err == nil {
		return string(workload.UID), workload.Spec.Workspace, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", "", err
	}
	if h.dbClient == nil || !commonconfig.IsDBEnable() {
		return "", "", nil
	}
	tags := dbclient.GetWorkloadFieldTags()
	rows, err := h.dbClient.SelectWorkloads(ctx, sqrl.Eq{dbclient.GetFieldTag(tags, "WorkloadId"): id}, nil, 1, 0)
	if err != nil || len(rows) == 0 {
		return "", "", err
	}
	return dbutils.ParseNullString(rows[0].WorkloadUId), rows[0].Workspace, nil
}

// alertClusters are the clusters to read: the one asked for, or every cluster that is not being deleted.
func (h *Handler) alertClusters(ctx context.Context, q *alertQuery) ([]string, error) {
	if len(q.clusters) > 0 {
		return q.clusters, nil
	}
	clusters := &v1.ClusterList{}
	if err := h.List(ctx, clusters); err != nil {
		return nil, err
	}
	var out []string
	for i := range clusters.Items {
		if clusters.Items[i].DeletionTimestamp.IsZero() {
			out = append(out, clusters.Items[i].Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// unavailableCluster says why a cluster's alerts could not be read: its dataplane-api is busy, a store of it does
// not answer, or it cannot be reached. A busy data plane that gives no wait is reported with defaultRetryAfter.
func unavailableCluster(cluster string, err error) view.UnavailableCluster {
	u := view.UnavailableCluster{Cluster: cluster}
	u.ErrorCode, u.Store, u.RetryAfter = apiutils.DataplaneUnavailable(err)
	return u
}

// readClusterAlerts reads the newest firing of every alert of a cluster that opts select, up to alertMaxPages pages,
// and reports whether it read only part of them: there were more pages, or a later page failed or ran out of time,
// in which case the pages read are kept. A dataplane-api older than the latest option answers every firing: only the
// newest of each fingerprint is kept, counted with the others.
func (h *Handler) readClusterAlerts(ctx context.Context, cluster string, opts dataplaneclient.ListAlertsOptions) ([]dataplaneclient.Alert, bool, error) {
	reader, err := newAlertReader(h, cluster)
	if err != nil {
		return nil, false, err
	}
	var out []dataplaneclient.Alert
	index := map[string]int{}
	add := func(items []dataplaneclient.Alert) {
		for _, a := range items {
			if i, ok := index[a.Fingerprint]; ok && a.Fingerprint != "" {
				out[i].Firings = max(out[i].Firings, 1) + max(a.Firings, 1)
				continue
			}
			index[a.Fingerprint] = len(out)
			out = append(out, a)
		}
	}
	for range alertMaxPages {
		page, err := reader.ListAlerts(ctx, opts)
		if err != nil {
			if len(out) > 0 {
				// The pages read are the newest alerts: kept, and the cluster marked as read in part.
				klog.Warningf("cluster %s: a page of alerts after the first %d: %v; those are listed", cluster, len(out), err)
				return out, true, nil
			}
			return nil, false, err
		}
		add(page.Items)
		if page.Continue == "" {
			return out, false, nil
		}
		opts.Continue = page.Continue
	}
	klog.Warningf("cluster %s has more than %d alerts in the range; the newest are listed", cluster, len(out))
	return out, true, nil
}

// collected is what collectAlerts read: the alerts, the clusters that could not be read, and those with more alerts
// in the range than were read.
type collected struct {
	records     []alertRecord
	unavailable []view.UnavailableCluster
	truncated   []string
}

// collectAlerts reads the alerts of every cluster q selects that v has something in, at once, and returns those v may
// see and q's filters keep, newest first. A viewer who can see nothing, or a workload outside the viewer's
// workspaces, reads nothing.
func (h *Handler) collectAlerts(ctx context.Context, q *alertQuery, v *alertViewer) (*collected, error) {
	res := &collected{unavailable: []view.UnavailableCluster{}}
	if v.empty() {
		return res, nil
	}
	clusters, err := h.alertClusters(ctx, q)
	if err != nil {
		return nil, err
	}
	if !v.admin {
		clusters = slices.DeleteFunc(clusters, func(c string) bool { return !v.clusters[c] })
	}
	opts := dataplaneclient.ListAlertsOptions{Latest: true, Status: q.state, AlertName: q.rule, Node: q.node, Start: q.start,
		End: q.end, Limit: alertPageSize}
	if len(q.severities) == 1 {
		for s := range q.severities {
			opts.Severity = s
		}
	}
	if q.workloadID != "" {
		uid, workspace, err := h.workloadRef(ctx, q.workloadID)
		if err != nil {
			return nil, err
		}
		if uid == "" || !v.admin && !v.workspaces[workspace] {
			return res, nil
		}
		opts.Workload = uid
	}
	readCtx, cancel := context.WithTimeout(ctx, alertReadTimeout)
	defer cancel()
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		raw    = map[string][]dataplaneclient.Alert{}
		limits = make(chan struct{}, alertConcurrency)
	)
	for _, cluster := range clusters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var alerts []dataplaneclient.Alert
			var more bool
			err := readCtx.Err()
			select {
			case limits <- struct{}{}:
				clusterCtx, cancel := context.WithTimeout(readCtx, alertClusterTimeout)
				alerts, more, err = h.readClusterAlerts(clusterCtx, cluster, opts)
				cancel()
				<-limits
			case <-readCtx.Done():
				err = readCtx.Err()
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				klog.Warningf("read the alerts of cluster %s: %v", cluster, err)
				res.unavailable = append(res.unavailable, unavailableCluster(cluster, err))
				return
			}
			raw[cluster] = alerts
			if more {
				res.truncated = append(res.truncated, cluster)
			}
		}()
	}
	wg.Wait()
	sort.Slice(res.unavailable, func(i, j int) bool { return res.unavailable[i].Cluster < res.unavailable[j].Cluster })
	sort.Strings(res.truncated)

	var uids []string
	seen := map[string]bool{}
	for _, alerts := range raw {
		for _, a := range alerts {
			if a.WorkloadID != "" && !seen[a.WorkloadID] {
				seen[a.WorkloadID] = true
				uids = append(uids, a.WorkloadID)
			}
		}
	}
	names, err := h.alertNames(ctx, uids)
	if err != nil {
		return nil, err
	}
	for cluster, alerts := range raw {
		for _, a := range alerts {
			if isFaultSignal(&a) {
				continue
			}
			r := alertRecordOf(cluster, a, names)
			if q.keeps(&r.item) && v.sees(&r.item) {
				res.records = append(res.records, r)
			}
		}
	}
	sort.Slice(res.records, func(i, j int) bool {
		a, b := res.records[i].item, res.records[j].item
		if a.StartsAt != b.StartsAt {
			return a.StartsAt > b.StartsAt
		}
		return a.ID < b.ID
	})
	return res, nil
}

// alertNames is what names the subjects of alerts and marks their silences: the SaFE workloads of the uids, the
// workspaces of the nodes, and the silences in effect now.
type alertNames struct {
	workloads map[string]safeWorkload
	nodes     map[string]map[string]string
	silences  []v1.AlertSilence
}

func (h *Handler) alertNames(ctx context.Context, uids []string) (*alertNames, error) {
	nodes, err := h.nodeWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	silences, err := h.activeSilences(ctx)
	if err != nil {
		return nil, err
	}
	return &alertNames{workloads: h.safeWorkloads(ctx, uids), nodes: nodes, silences: silences}, nil
}

// keeps applies the filters dataplane-api does not.
func (q *alertQuery) keeps(item *view.AlertItem) bool {
	if len(q.severities) > 1 && !q.severities[item.Severity] {
		return false
	}
	if q.workspace != "" && item.Subject.Workspace != q.workspace {
		return false
	}
	if q.silenced != nil && item.Silenced != *q.silenced {
		return false
	}
	if q.silence != "" {
		for _, s := range item.Silences {
			if s == q.silence {
				return true
			}
		}
		return false
	}
	return true
}

// activeSilences are the silences in effect now.
func (h *Handler) activeSilences(ctx context.Context) ([]v1.AlertSilence, error) {
	list := &v1.AlertSilenceList{}
	if err := h.List(ctx, list); err != nil {
		return nil, err
	}
	now := metav1.NewTime(alertCenterNow())
	var out []v1.AlertSilence
	for i := range list.Items {
		if list.Items[i].Active(now) {
			out = append(out, list.Items[i])
		}
	}
	return out, nil
}

// alertRecordOf is an alert as the alert center shows it: a workload alert named by its SaFE workload, a node alert
// with its node's workspace, one that names neither but a workspace by that, and the silences that hold it.
func alertRecordOf(cluster string, a dataplaneclient.Alert, names *alertNames) alertRecord {
	fp := a.Fingerprint
	if len(fp) > 16 {
		fp = fp[:16]
	}
	item := view.AlertItem{ID: cluster + "." + fp, Cluster: cluster, Fingerprint: fp, Rule: a.AlertName, Name: a.AlertName,
		Severity: a.Severity, State: a.Status, Silences: []string{}, Summary: a.Annotations["summary"],
		StartsAt: formatTime(a.FiredAt), LastSeenAt: formatTime(a.LastSeen), Count: max(a.Firings, 1)}
	if item.Summary == "" {
		item.Summary = a.Message
	}
	if a.ResolvedAt != nil {
		ends := formatTime(*a.ResolvedAt)
		item.EndsAt = &ends
	}
	switch {
	case a.WorkloadID != "":
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectWorkload, Name: a.WorkloadID, Cluster: cluster}
		if w, ok := names.workloads[a.WorkloadID]; ok {
			item.Subject.Name, item.Subject.WorkloadID, item.Subject.WorkloadKind, item.Subject.Workspace = w.id, w.id, w.kind, w.workspace
			item.Subject.Owner = w.owner
		}
	case a.NodeName != "":
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectNode, Name: a.NodeName, Cluster: cluster,
			Workspace: names.nodes[cluster][a.NodeName]}
	case a.Labels["workspace"] != "":
		ws := a.Labels["workspace"]
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectWorkspace, Name: ws, Cluster: cluster, Workspace: ws}
	default:
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectCluster, Name: cluster, Cluster: cluster}
	}
	set := alerting.SilenceLabels(cluster, a.AlertName, a.Severity, a.Labels)
	for i := range names.silences {
		if alerting.SilenceMatches(names.silences[i].Spec.Matchers, set) {
			item.Silences = append(item.Silences, names.silences[i].Name)
		}
	}
	item.Silenced = len(item.Silences) > 0
	return alertRecord{item: item, labels: set}
}

// listAlert pages the alerts the user may see, newest first, with the clusters that could not be read and those
// with more alerts in the range than were read.
func (h *Handler) listAlert(c *gin.Context) (interface{}, error) {
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	q, err := parseAlertQuery(c)
	if err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	res, err := h.collectAlerts(c.Request.Context(), q, v)
	if err != nil {
		return nil, err
	}
	start, end := pageOf(len(res.records), limit, offset)
	resp := view.ListAlertResponse{TotalCount: len(res.records), Items: []view.AlertItem{}, UnavailableClusters: res.unavailable,
		TruncatedClusters: res.truncated}
	for _, r := range res.records[start:end] {
		resp.Items = append(resp.Items, r.item)
	}
	return resp, nil
}

// summarizeAlert counts the alerts the user may see by state and severity, and the silenced ones.
func (h *Handler) summarizeAlert(c *gin.Context) (interface{}, error) {
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	q, err := parseAlertQuery(c)
	if err != nil {
		return nil, err
	}
	res, err := h.collectAlerts(c.Request.Context(), q, v)
	if err != nil {
		return nil, err
	}
	resp := view.AlertSummaryResponse{UnavailableClusters: res.unavailable, TruncatedClusters: res.truncated}
	resp.Firing, resp.Resolved = severityCounts(), severityCounts()
	for _, r := range res.records {
		if r.item.State == v1.AlertStateFiring {
			resp.Firing[summarySeverity(r.item.Severity)]++
		} else {
			resp.Resolved[summarySeverity(r.item.Severity)]++
		}
		if r.item.Silenced {
			resp.Silenced++
		}
	}
	return resp, nil
}

// otherSeverity counts the alerts of a severity that is not critical, warning or info.
const otherSeverity = "other"

// severityCounts are the keys of a summary, all at zero: the known severities and otherSeverity.
func severityCounts() map[string]int {
	return map[string]int{string(v1.AlertSeverityCritical): 0, string(v1.AlertSeverityWarning): 0, string(v1.AlertSeverityInfo): 0,
		otherSeverity: 0}
}

// summarySeverity is the key an alert is counted under: its severity in lower case when known, else otherSeverity.
func summarySeverity(s string) string {
	switch l := strings.ToLower(s); v1.AlertSeverity(l) {
	case v1.AlertSeverityCritical, v1.AlertSeverityWarning, v1.AlertSeverityInfo:
		return l
	}
	return otherSeverity
}

// detailError answers a detail whose data plane did not answer it: not found for dataplane-api's answer about the
// request itself (apiutils.IsDataplaneRefusal), 499 for a caller that went away, else 429 when the data plane is busy
// and 503 when it or a store of it does not answer, as for a cluster without dataplane-api or one older than the
// route. The cause is logged, and the answer says only that the cluster cannot be read.
func detailError(id, cluster string, err error) error {
	if errors.Is(err, context.Canceled) {
		return apiutils.ClientClosedRequest()
	}
	klog.Warningf("read alert %s from cluster %s: %v", id, cluster, err)
	if apiutils.IsDataplaneRefusal(err) {
		return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("alert %s is not found", id))
	}
	return apiutils.DataplaneUnavailableError(err, fmt.Sprintf("the alerts of cluster %s cannot be read now", cluster))
}

// getAlert reads the firings of one alert within since and until, by its cluster and fingerprint prefix, at most
// alertDetailFirings of them, with two events each; its count is the firings in that range, as a list over it counts
// them. Without a range it reads the widest a list allows, alertMaxRange, so the id an item or a delivery record
// links to is found whatever the list's range was. An
// alert the user may not see is not found, and so is an alert of a cluster that does not exist or that a member has
// nothing in, before any data plane is asked, so neither tells what exists.
func (h *Handler) getAlert(c *gin.Context) (interface{}, error) {
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	id := c.GetString(common.Name)
	notFound := commonerrors.NewNotFoundWithMessage(fmt.Sprintf("alert %s is not found", id))
	cut := strings.LastIndex(id, ".")
	if cut <= 0 || !alertFingerprintPrefix.MatchString(id[cut+1:]) {
		return nil, notFound
	}
	cluster, fp := id[:cut], id[cut+1:]
	ctx := c.Request.Context()
	if !v.admin && !v.clusters[cluster] {
		return nil, notFound
	}
	if err := h.Get(ctx, client.ObjectKey{Name: cluster}, &v1.Cluster{}); apierrors.IsNotFound(err) {
		return nil, notFound
	} else if err != nil {
		return nil, err
	}
	// Without a range, the widest a list allows: a link from a list or a delivery record carries the id only.
	start, end, err := parseAlertRange(c, alertMaxRange)
	if err != nil {
		return nil, err
	}
	readCtx, cancel := context.WithTimeout(ctx, alertReadTimeout)
	defer cancel()
	opts := dataplaneclient.ListAlertsOptions{Fingerprint: fp, Start: start, End: end, Limit: alertDetailFirings}
	reader, err := newAlertReader(h, cluster)
	var list *dataplaneclient.AlertList
	if err == nil {
		list, err = reader.ListAlerts(readCtx, opts)
	}
	if err != nil {
		return nil, detailError(id, cluster, err)
	}
	if len(list.Items) == 0 || isFaultSignal(&list.Items[0]) {
		return nil, notFound
	}
	newest := list.Items[0]
	count := len(list.Items)
	if list.Continue != "" {
		opts.Latest, opts.Limit = true, 1
		if latest, err := reader.ListAlerts(readCtx, opts); err == nil && len(latest.Items) > 0 && latest.Items[0].Firings > count {
			count = latest.Items[0].Firings
		}
	}
	var uids []string
	if newest.WorkloadID != "" {
		uids = []string{newest.WorkloadID}
	}
	names, err := h.alertNames(ctx, uids)
	if err != nil {
		return nil, err
	}
	r := alertRecordOf(cluster, newest, names)
	if !v.sees(&r.item) {
		return nil, notFound
	}
	r.item.Count = count
	detail := view.AlertDetail{AlertItem: r.item, Labels: newest.Labels, Annotations: newest.Annotations,
		Events: []view.AlertEvent{}, Deliveries: []view.NotificationDeliveryItem{}}
	for _, a := range list.Items {
		if a.ResolvedAt != nil {
			detail.Events = append(detail.Events, view.AlertEvent{State: v1.AlertStateResolved, Time: formatTime(*a.ResolvedAt)})
		}
		detail.Events = append(detail.Events, view.AlertEvent{State: v1.AlertStateFiring, Time: formatTime(a.FiredAt)})
	}
	// The deliveries name the channels and their failures, which are for administrators, as the delivery list is.
	if v.admin && h.dbClient != nil {
		records, _, err := h.dbClient.ListDeliveries(ctx, nmodel.TopicAlert, dbclient.DeliveryFilter{Name: id, Limit: alertDetailDeliveries})
		if err != nil {
			klog.ErrorS(err, "failed to list the deliveries of an alert", "alert", id)
		}
		for _, n := range records {
			detail.Deliveries = append(detail.Deliveries, cvtToDeliveryItem(n))
		}
	}
	return detail, nil
}
