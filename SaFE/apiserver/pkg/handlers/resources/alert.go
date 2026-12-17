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
	"net/http"
	"regexp"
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

const (
	// alertReadTimeout keeps reading every cluster's alerts within the 10 seconds the console waits.
	alertReadTimeout = 8 * time.Second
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
	dataplaneAPIStore = "dataplane-api"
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
	now := alertCenterNow().UTC()
	q.start, q.end = now.Add(-alertDefaultRange), now
	var err error
	if s := c.Query("until"); s != "" {
		if q.end, err = parseTime("until", s); err != nil {
			return nil, err
		}
		q.start = q.end.Add(-alertDefaultRange)
	}
	if s := c.Query("since"); s != "" {
		if q.start, err = parseTime("since", s); err != nil {
			return nil, err
		}
	}
	if q.end.Before(q.start) {
		return nil, commonerrors.NewBadRequest("until is before since")
	}
	if q.end.Sub(q.start) > alertMaxRange {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("since and until are more than %d days apart", int(alertMaxRange.Hours()/24)))
	}
	return q, nil
}

// alertViewer is what a user may see: everything for a system administrator; for a member, the alerts of the
// workloads of the member's workspaces and of the nodes that belong to them now, by cluster.
type alertViewer struct {
	admin      bool
	workspaces map[string]bool
	nodes      map[string]map[string]bool
}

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
	v := &alertViewer{workspaces: map[string]bool{}, nodes: map[string]map[string]bool{}}
	for _, ws := range append(commonuser.GetWorkspace(user), commonuser.GetManagedWorkspace(user)...) {
		v.workspaces[ws] = true
	}
	if len(v.workspaces) == 0 {
		return v, nil
	}
	names := make([]string, 0, len(v.workspaces))
	for ws := range v.workspaces {
		names = append(names, ws)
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
		cluster := v1.GetLabel(&nodes.Items[i], v1.ClusterIdLabel)
		if v.nodes[cluster] == nil {
			v.nodes[cluster] = map[string]bool{}
		}
		v.nodes[cluster][nodes.Items[i].Name] = true
	}
	return v, nil
}

func (v *alertViewer) sees(item *view.AlertItem) bool {
	if v.admin {
		return true
	}
	switch item.Subject.Kind {
	case v1.AlertSubjectWorkload:
		return item.Subject.Workspace != "" && v.workspaces[item.Subject.Workspace]
	case v1.AlertSubjectNode:
		return v.nodes[item.Cluster][item.Subject.Name]
	default:
		return false
	}
}

// alertRecord is an alert with the labels its silences are matched against.
type alertRecord struct {
	item   view.AlertItem
	labels map[string]string
}

// safeWorkload is a SaFE workload as an alert's subject names it.
type safeWorkload struct {
	id, kind, workspace string
}

// safeWorkloads are the SaFE workloads of the uids, from the database, which outlives the Workloads.
func (h *Handler) safeWorkloads(ctx context.Context, uids []string) map[string]safeWorkload {
	out := map[string]safeWorkload{}
	if len(uids) == 0 || h.dbClient == nil || !commonconfig.IsDBEnable() {
		return out
	}
	tags := dbclient.GetWorkloadFieldTags()
	for start := 0; start < len(uids); start += alertPageSize {
		batch := uids[start:min(start+alertPageSize, len(uids))]
		rows, err := h.dbClient.SelectWorkloads(ctx, sqrl.Eq{dbclient.GetFieldTag(tags, "WorkloadUId"): batch}, nil, len(batch), 0)
		if err != nil {
			klog.ErrorS(err, "failed to select the workloads of alerts", "count", len(batch))
			return out
		}
		for _, row := range rows {
			var gvk struct {
				Kind string `json:"kind"`
			}
			_ = json.Unmarshal([]byte(row.GVK), &gvk)
			out[dbutils.ParseNullString(row.WorkloadUId)] = safeWorkload{id: row.WorkloadId, kind: gvk.Kind, workspace: row.Workspace}
		}
	}
	return out
}

// workloadUID is the uid of a SaFE workload by its id: the live Workload's, else its database row's; "" when it is
// not known.
func (h *Handler) workloadUID(ctx context.Context, id string) (string, error) {
	workload := &v1.Workload{}
	err := h.Get(ctx, client.ObjectKey{Name: id}, workload)
	if err == nil {
		return string(workload.UID), nil
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	if h.dbClient == nil || !commonconfig.IsDBEnable() {
		return "", nil
	}
	tags := dbclient.GetWorkloadFieldTags()
	rows, err := h.dbClient.SelectWorkloads(ctx, sqrl.Eq{dbclient.GetFieldTag(tags, "WorkloadId"): id}, nil, 1, 0)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return dbutils.ParseNullString(rows[0].WorkloadUId), nil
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
// not answer, or it cannot be reached.
func unavailableCluster(cluster string, err error) view.UnavailableCluster {
	u := view.UnavailableCluster{Cluster: cluster, ErrorCode: commonerrors.DataplaneUnavailable, Store: dataplaneAPIStore}
	var e *dataplaneclient.Error
	if errors.As(err, &e) {
		switch {
		case e.StatusCode == http.StatusTooManyRequests:
			u.ErrorCode, u.Store, u.RetryAfter = commonerrors.DataplaneBusy, "", int(e.RetryAfter/time.Second)
		case e.Store != "":
			u.Store = e.Store
		}
	}
	return u
}

// readClusterAlerts reads the newest firing of every alert of a cluster that q selects, up to alertMaxPages pages.
func (h *Handler) readClusterAlerts(ctx context.Context, cluster string, opts dataplaneclient.ListAlertsOptions) ([]dataplaneclient.Alert, error) {
	reader, err := newAlertReader(h, cluster)
	if err != nil {
		return nil, err
	}
	var out []dataplaneclient.Alert
	for range alertMaxPages {
		page, err := reader.ListAlerts(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if page.Continue == "" {
			return out, nil
		}
		opts.Continue = page.Continue
	}
	klog.Warningf("cluster %s has more than %d alerts in the range; the newest are listed", cluster, len(out))
	return out, nil
}

// collectAlerts reads the alerts of every cluster q selects, at once, and returns those v may see and q's filters
// keep, newest first, with the clusters that could not be read.
func (h *Handler) collectAlerts(ctx context.Context, q *alertQuery, v *alertViewer) ([]alertRecord, []view.UnavailableCluster, error) {
	unavailable := []view.UnavailableCluster{}
	clusters, err := h.alertClusters(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	opts := dataplaneclient.ListAlertsOptions{Latest: true, Status: q.state, AlertName: q.rule, Node: q.node, Start: q.start,
		End: q.end, Limit: alertPageSize}
	if len(q.severities) == 1 {
		for s := range q.severities {
			opts.Severity = s
		}
	}
	if q.workloadID != "" {
		uid, err := h.workloadUID(ctx, q.workloadID)
		if err != nil {
			return nil, nil, err
		}
		if uid == "" {
			return nil, unavailable, nil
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
		limits <- struct{}{}
		go func() {
			defer func() { <-limits; wg.Done() }()
			alerts, err := h.readClusterAlerts(readCtx, cluster, opts)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				klog.Warningf("read the alerts of cluster %s: %v", cluster, err)
				unavailable = append(unavailable, unavailableCluster(cluster, err))
				return
			}
			raw[cluster] = alerts
		}()
	}
	wg.Wait()
	sort.Slice(unavailable, func(i, j int) bool { return unavailable[i].Cluster < unavailable[j].Cluster })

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
	workloads := h.safeWorkloads(ctx, uids)
	silences, err := h.activeSilences(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out []alertRecord
	for cluster, alerts := range raw {
		for _, a := range alerts {
			r := alertRecordOf(cluster, a, workloads, silences)
			if q.keeps(&r.item) && v.sees(&r.item) {
				out = append(out, r)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].item.StartsAt != out[j].item.StartsAt {
			return out[i].item.StartsAt > out[j].item.StartsAt
		}
		return out[i].item.ID < out[j].item.ID
	})
	return out, unavailable, nil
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

// alertRecordOf is an alert as the alert center shows it.
func alertRecordOf(cluster string, a dataplaneclient.Alert, workloads map[string]safeWorkload, silences []v1.AlertSilence) alertRecord {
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
		if w, ok := workloads[a.WorkloadID]; ok {
			item.Subject.Name, item.Subject.WorkloadID, item.Subject.WorkloadKind, item.Subject.Workspace = w.id, w.id, w.kind, w.workspace
		}
	case a.NodeName != "":
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectNode, Name: a.NodeName, Cluster: cluster}
	default:
		item.Subject = view.AlertSubject{Kind: v1.AlertSubjectCluster, Name: cluster, Cluster: cluster}
	}
	set := alerting.SilenceLabels(cluster, a.AlertName, a.Severity, a.Labels)
	for i := range silences {
		if alerting.SilenceMatches(silences[i].Spec.Matchers, set) {
			item.Silences = append(item.Silences, silences[i].Name)
		}
	}
	item.Silenced = len(item.Silences) > 0
	return alertRecord{item: item, labels: set}
}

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
	records, unavailable, err := h.collectAlerts(c.Request.Context(), q, v)
	if err != nil {
		return nil, err
	}
	start, end := pageOf(len(records), limit, offset)
	resp := view.ListAlertResponse{TotalCount: len(records), Items: []view.AlertItem{}, UnavailableClusters: unavailable}
	for _, r := range records[start:end] {
		resp.Items = append(resp.Items, r.item)
	}
	return resp, nil
}

func (h *Handler) summarizeAlert(c *gin.Context) (interface{}, error) {
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	q, err := parseAlertQuery(c)
	if err != nil {
		return nil, err
	}
	records, unavailable, err := h.collectAlerts(c.Request.Context(), q, v)
	if err != nil {
		return nil, err
	}
	resp := view.AlertSummaryResponse{UnavailableClusters: unavailable}
	resp.Firing, resp.Resolved = severityCounts(), severityCounts()
	for _, r := range records {
		if r.item.State == v1.AlertStateFiring {
			resp.Firing[r.item.Severity]++
		} else {
			resp.Resolved[r.item.Severity]++
		}
		if r.item.Silenced {
			resp.Silenced++
		}
	}
	return resp, nil
}

func severityCounts() map[string]int {
	return map[string]int{string(v1.AlertSeverityCritical): 0, string(v1.AlertSeverityWarning): 0, string(v1.AlertSeverityInfo): 0}
}

// getAlert reads every firing of one alert, by its cluster and fingerprint prefix. An alert the user may not see is
// not found, so its existence is not told.
func (h *Handler) getAlert(c *gin.Context) (interface{}, error) {
	v, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	id := c.GetString(common.Name)
	cut := strings.LastIndex(id, ".")
	if cut <= 0 || !alertFingerprintPrefix.MatchString(id[cut+1:]) {
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("alert %s is not found", id))
	}
	cluster, fp := id[:cut], id[cut+1:]
	ctx := c.Request.Context()
	readCtx, cancel := context.WithTimeout(ctx, alertReadTimeout)
	defer cancel()
	reader, err := newAlertReader(h, cluster)
	var list *dataplaneclient.AlertList
	if err == nil {
		list, err = reader.ListAlerts(readCtx, dataplaneclient.ListAlertsOptions{Fingerprint: fp, Limit: alertDetailFirings})
	}
	if err != nil {
		u := unavailableCluster(cluster, err)
		status := http.StatusServiceUnavailable
		if u.ErrorCode == commonerrors.DataplaneBusy {
			status = http.StatusTooManyRequests
		}
		return nil, &apiutils.PrimusApiError{HttpCode: status, ErrorCode: u.ErrorCode, Store: u.Store, RetryAfter: u.RetryAfter,
			ErrorMessage: fmt.Sprintf("the alerts of cluster %s cannot be read: %v", cluster, err)}
	}
	if len(list.Items) == 0 {
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("alert %s is not found", id))
	}
	newest := list.Items[0]
	var uids []string
	if newest.WorkloadID != "" {
		uids = []string{newest.WorkloadID}
	}
	silences, err := h.activeSilences(ctx)
	if err != nil {
		return nil, err
	}
	r := alertRecordOf(cluster, newest, h.safeWorkloads(ctx, uids), silences)
	if !v.sees(&r.item) {
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("alert %s is not found", id))
	}
	r.item.Count = len(list.Items)
	detail := view.AlertDetail{AlertItem: r.item, Labels: newest.Labels, Annotations: newest.Annotations,
		Events: []view.AlertEvent{}, Deliveries: []view.NotificationDeliveryItem{}}
	for _, a := range list.Items {
		if a.ResolvedAt != nil {
			detail.Events = append(detail.Events, view.AlertEvent{State: v1.AlertStateResolved, Time: formatTime(*a.ResolvedAt)})
		}
		detail.Events = append(detail.Events, view.AlertEvent{State: v1.AlertStateFiring, Time: formatTime(a.FiredAt)})
	}
	if len(detail.Events) > alertDetailFirings {
		detail.Events = detail.Events[:alertDetailFirings]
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
