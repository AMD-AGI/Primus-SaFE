/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/cicdlog"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/concurrent"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// GetWorkloadLog retrieves logs for a workload from OpenSearch
func (h *Handler) GetWorkloadLog(c *gin.Context) {
	handle(c, h.getWorkloadLog)
}

// GetArcControllerLog retrieves logs for Actions Runner Controller of github cicd
func (h *Handler) GetCICDArcLog(c *gin.Context) {
	handle(c, h.getCICDArcLog)
}

// GetServiceLog retrieves service logs from the logging backend.
func (h *Handler) GetServiceLog(c *gin.Context) {
	handle(c, h.getServiceLog)
}

// GetWorkloadEvent retrieves events for a workload from OpenSearch
func (h *Handler) GetWorkloadEvent(c *gin.Context) {
	handle(c, h.getWorkloadEvent)
}

// GetWorkloadLogContext retrieves contextual log information for a workload.
func (h *Handler) GetWorkloadLogContext(c *gin.Context) {
	handle(c, h.getWorkloadLogContext)
}

// DownloadWorkloadLog handles the request to download workload logs.
// It creates a DumpLog job, waits for completion, and redirects to the S3 presigned URL.
// Using HTTP 303 (See Other) redirect ensures clients use GET method for the S3 URL,
// which is required for S3 presigned download URLs.
// Benefits of redirect approach:
// - Avoids loading the entire file into API server memory
// - Allows direct client-to-S3 transfer for better performance
// - Reduces API server load
// Note: Clients should use "curl -L" to follow the redirect automatically.
func (h *Handler) DownloadWorkloadLog(c *gin.Context) {
	resp, err := h.downloadWorkloadLog(c)
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	// Ensure HTTPS for external access (S3 internal URL may use HTTP)
	downloadURL := strings.Replace(resp.DownloadURL, "http://", "https://", 1)
	// Redirect to S3 presigned URL for direct download
	// Use 303 See Other to ensure client uses GET method for S3 URL
	c.Redirect(http.StatusSeeOther, downloadURL)
}

// getWorkloadLog retrieves logs for a specific workload from OpenSearch.
// It will check whether the user has permission to access the logs.
// Returns the search results or an error if any step fails.
func (h *Handler) getWorkloadLog(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	workload, err := h.getAndAuthWorkload(c)
	if err != nil {
		return nil, err
	}
	clusterId := v1.GetClusterId(workload)
	query, err := parseWorkloadLogQuery(c, workload)
	if err != nil {
		return nil, err
	}
	opensearchClient, err := searchClientOf(clusterId, "the workload's logs")
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := opensearchClient.SearchByTimeRange(query.SinceTime, query.UntilTime,
		"", "/_search", buildSearchBody(query, workload.Name))
	apimetrics.ObserveDependency("opensearch", start, &err)
	if err != nil {
		return nil, logReadError(clusterId, opensearchClient, "the workload's logs", err)
	}
	return commonsearch.NormalizeLogResponseMessage(resp), nil
}

// logReadError is the answer to a failed log search of a cluster: through its dataplane-api, DataplaneReadError's
// 429 Primus.00053 or 503 Primus.00052, so the console tells an unavailable data plane from an empty log; through
// robust-api, the error as it is.
func logReadError(cluster string, c *commonsearch.SearchClient, what string, err error) error {
	if err == nil || !c.ThroughDataplane() {
		return err
	}
	return apiutils.DataplaneReadError(cluster, what, err)
}

// searchClientOf is the search client of a cluster. One whose dataplane-api no client reaches, once robust
// discovery has synced, is answered as a data plane that cannot be read, 503 Primus.00052 with store dataplane-api,
// as Post Train answers it; before discovery has synced there is no client yet.
func searchClientOf(cluster, what string) (*commonsearch.SearchClient, error) {
	c, err := commonsearch.LookupOpensearchClient(cluster)
	if c != nil {
		return c, nil
	}
	var none *commonsearch.NoDataplaneClientError
	if errors.As(err, &none) {
		return nil, apiutils.DataplaneReadError(cluster, what, err)
	}
	return nil, commonerrors.NewInternalError("There is no OpenSearch in cluster " + cluster)
}

func (h *Handler) getCICDArcLog(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	workload, err := h.getAndAuthWorkload(c)
	if err != nil {
		return nil, err
	}

	queries, err := parseCICDArcLogQuery(c, workload)
	if err != nil {
		klog.ErrorS(err, "failed to parse log query")
		return nil, err
	}
	return h.searchCICDLog(c.Request.Context(), queries, workload)
}

// getServiceLog retrieves logs for a specific service from OpenSearch.
// Only system-adminer has permission to access the logs.
// Returns the search results or an error if any step fails.
func (h *Handler) getServiceLog(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	if err := h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, true); err != nil {
		return nil, err
	}
	query, err := parseServiceLogQuery(c)
	if err != nil {
		return nil, err
	}
	opensearchClient := commonsearch.GetOpensearchClient("")
	if opensearchClient == nil {
		return nil, commonerrors.NewInternalError("There is no OpenSearch in cluster " + "")
	}
	start := time.Now()
	resp, err := opensearchClient.SearchByTimeRange(query.SinceTime, query.UntilTime,
		"", "/_search", buildSearchBody(query, ""))
	apimetrics.ObserveDependency("opensearch", start, &err)
	if err != nil {
		return nil, err
	}
	return commonsearch.NormalizeLogResponseMessage(resp), nil
}

// getWorkloadEvent retrieves events for a specific workload from OpenSearch.
func (h *Handler) getWorkloadEvent(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	workload, err := h.getAndAuthWorkload(c)
	if err != nil {
		return nil, err
	}

	clusterId := v1.GetClusterId(workload)
	query, err := parseEventLogQuery(c, workload)
	if err != nil {
		return nil, err
	}
	if err = h.limitEvents(c, workload, query); err != nil {
		return nil, err
	}
	opensearchClient, err := searchClientOf(clusterId, "the workload's events")
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := opensearchClient.SearchByTimeRange(query.SinceTime, query.UntilTime,
		"k8s-event-", "/_search", buildSearchBody(query, workload.Name))
	apimetrics.ObserveDependency("opensearch", start, &err)
	if err != nil {
		return nil, logReadError(clusterId, opensearchClient, "the workload's events", err)
	}
	return resp, nil
}

// limitEvents limits the query of the events of a workload, which finds them by the start of the name, to those of the
// workload's own object and Pods for a user who may read their own workloads of the workspace only: the name of another
// user's Pod or Service can start with the id too.
func (h *Handler) limitEvents(c *gin.Context, workload *v1.Workload, query *view.ListLogRequest) error {
	scope, err := h.accessController.WorkloadScope(c)
	if err != nil || scope.OwnOnly(workload.Spec.Workspace) == "" {
		return err
	}
	workload = workload.DeepCopy()
	pods, err := h.podNamesOfWorkload(c.Request.Context(), workload)
	if err != nil {
		return err
	}
	objects := eventObjects(workload)
	if len(pods) > 0 {
		objects = append(objects, eventObject{common.PodKind, pods})
	}
	var clauses []map[string]any
	for _, o := range objects {
		clauses = append(clauses, map[string]any{"bool": map[string]any{"filter": []map[string]any{
			{"term": map[string]any{"involvedObject.kind.keyword": o.kind}},
			{"terms": map[string]any{"involvedObject.name.keyword": o.names}}}}})
	}
	query.Filters = append(query.Filters, commonsearch.OpenSearchField{
		"bool": map[string]any{"should": clauses, "minimum_should_match": 1}})
	return nil
}

// eventObject is the objects of one kind that a workload has on its cluster.
type eventObject struct {
	kind  string
	names []string
}

// eventObjects returns the objects the job-manager creates for a workload on its cluster.
func eventObjects(workload *v1.Workload) []eventObject {
	switch {
	case commonworkload.IsAuthoring(workload):
		return []eventObject{{common.PytorchJobKind, []string{workload.Name}}}
	case commonworkload.IsTorchFT(workload):
		// The lighthouse is group 0, and the replica groups follow.
		objects := []eventObject{{common.DeploymentKind, []string{workload.Name + "-0"}}}
		var workers []string
		groups, _ := commonworkload.GetReplicaCount(workload, common.ReplicaCount)
		for i := 1; i <= groups; i++ {
			workers = append(workers, workload.Name+"-"+strconv.Itoa(i))
		}
		if len(workers) > 0 {
			objects = append(objects, eventObject{common.PytorchJobKind, workers})
		}
		return objects
	case commonworkload.IsAtom(workload) || commonworkload.IsSGLangRouter(workload):
		var names []string
		for _, role := range []string{common.AtomRolePrefill, common.AtomRoleDecode, common.AtomRoleRouter} {
			names = append(names, commonworkload.AtomRoleObjectName(workload.Name, role))
		}
		return []eventObject{{common.DeploymentKind, names}}
	}
	var objects []eventObject
	for _, gvk := range commonworkload.GetWorkloadGVK(workload) {
		objects = append(objects, eventObject{gvk.Kind, []string{workload.Name}})
	}
	return objects
}

// podNamesOfWorkload returns the names of the Pods recorded for the current run of a workload. It takes the environment
// of a workload that was read without it from the record.
func (h *Handler) podNamesOfWorkload(ctx context.Context, workload *v1.Workload) ([]string, error) {
	pods := workload.Status.Pods
	if commonconfig.IsDBEnable() {
		record, err := h.dbClient.GetWorkload(ctx, workload.Name)
		if err != nil {
			return nil, err
		}
		if str := dbutils.ParseNullString(record.Env); str != "" && workload.Spec.Env == nil {
			if err = json.Unmarshal([]byte(str), &workload.Spec.Env); err != nil {
				return nil, err
			}
		}
		rows, err := h.dbClient.ListWorkloadPods(ctx, workload.Name, dbutils.ParseNullString(record.WorkloadUId))
		if err != nil {
			return nil, err
		}
		if pods = dbclient.WorkloadPodsToV1(rows); len(pods) == 0 {
			// A workload from before the table has its Pods in the column.
			if str := dbutils.ParseNullString(record.Pods); str != "" {
				if err = json.Unmarshal([]byte(str), &pods); err != nil {
					return nil, err
				}
			}
		}
	}
	names := make([]string, 0, len(pods))
	for i := range pods {
		names = append(names, pods[i].PodId)
	}
	return names, nil
}

// getWorkloadLogContext retrieves contextual logs for a specific workload from OpenSearch.
// It will check whether the user has permission to access the logs.
// Returns the contextual search results or an error if any step fails.
func (h *Handler) getWorkloadLogContext(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	workload, err := h.getAndAuthWorkload(c)
	if err != nil {
		return nil, err
	}
	queries, err := parseContextQuery(c, workload)
	if err != nil {
		return nil, err
	}
	return h.searchContextLog(queries, workload)
}

// getAndAuthWorkload retrieves the workload by name and checks user access permission.
func (h *Handler) getAndAuthWorkload(c *gin.Context) (*v1.Workload, error) {
	name := c.GetString(common.Name)
	if name == "" {
		return nil, commonerrors.NewBadRequest("the workloadId is empty")
	}
	workload, err := h.getWorkloadForAuth(c.Request.Context(), name)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    c.Request.Context(),
		Resource:   workload,
		Verb:       v1.GetVerb,
		Workspaces: []string{workload.Spec.Workspace},
		UserId:     c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	return workload, nil
}

// searchContextLog performs concurrent OpenSearch queries to retrieve contextual logs for a workload.
// It executes two parallel searches (before and after the target log) using the provided queries
// Returns the combined search results or an error if any search fails.
func (h *Handler) searchContextLog(queries []view.ListContextLogRequest,
	workload *v1.Workload) (*commonsearch.OpenSearchLogResponse, error) {
	startTime := time.Now().UTC()
	count := len(queries)
	ch := make(chan view.ListContextLogRequest, count)
	defer close(ch)
	for i := range queries {
		ch <- queries[i]
	}

	clusterId := v1.GetClusterId(workload)
	opensearchClient, err := searchClientOf(clusterId, "the workload's logs")
	if err != nil {
		return nil, err
	}
	response := make([]commonsearch.OpenSearchLogResponse, count)
	_, err = concurrent.Exec(count, func() error {
		wrapper := <-ch
		query := wrapper.Query
		start := time.Now()
		resp, err := opensearchClient.SearchByTimeRange(query.SinceTime, query.UntilTime,
			"", "/_search", buildSearchBody(query, workload.Name))
		apimetrics.ObserveDependency("opensearch", start, &err)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(resp, &response[wrapper.Id]); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, logReadError(clusterId, opensearchClient, "the workload's logs", err)
	}

	result := &commonsearch.OpenSearchLogResponse{}
	if err = addContextDoc(result, queries[0], &response[0], true); err != nil {
		return nil, err
	}
	if err = addContextDoc(result, queries[1], &response[1], false); err != nil {
		return nil, err
	}
	result.Took = time.Since(startTime).Milliseconds()
	result.NormalizeMessages()
	return result, nil
}

// searchCICDLog searches the logs of a CI/CD workload's runner controller; through the cluster's dataplane-api, a
// failure is answered as logReadError answers it.
func (h *Handler) searchCICDLog(ctx context.Context, queries []view.ListLogRequest, workload *v1.Workload) ([]commonsearch.OpenSearchLogResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	scope := cicdlog.ScopeFromWorkload(workload)
	const what = "the CI/CD runner's logs"
	searchClient, err := searchClientOf(scope.Cluster, what)
	if err != nil {
		return nil, err
	}
	resp, err := cicdlog.SearchARCControllerLogs(ctx, scope, cicdlog.SearchOptions{
		Queries: queries,
		Observe: func(start time.Time, err *error) { apimetrics.ObserveDependency("opensearch", start, err) },
		Client:  searchClient,
	})
	if err != nil {
		return nil, logReadError(scope.Cluster, searchClient, what, err)
	}
	return resp, nil
}

func buildSearchBody(query *view.ListLogRequest, workloadId string) []byte {
	return cicdlog.BuildSearchBody(query, workloadId)
}

func parseWorkloadLogQuery(c *gin.Context, workload *v1.Workload) (*view.ListLogRequest, error) {
	startTime := getLogQueryStartTime(workload)
	query, err := parseLogQuery(c.Request, startTime, workload.EndTime())
	if err != nil {
		klog.ErrorS(err, "failed to parse log query")
		return nil, err
	}
	query.UseK8sLabel = true
	query.TermFilters = map[string]string{
		v1.WorkloadIdLabel: workload.Name,
	}
	if query.DispatchCount > 0 {
		query.TermFilters[v1.WorkloadDispatchCntLabel] = strconv.Itoa(query.DispatchCount)
	}
	return query, nil
}

func parseServiceLogQuery(c *gin.Context) (*view.ListLogRequest, error) {
	name := c.GetString(common.Name)
	if name == "" {
		return nil, commonerrors.NewBadRequest("the service name is empty")
	}

	query, err := parseLogQuery(c.Request, time.Time{}, time.Time{})
	if err != nil {
		return nil, err
	}
	query.UseK8sLabel = true
	query.TermFilters = map[string]string{
		"app": name,
	}
	return query, nil
}

func parseEventLogQuery(c *gin.Context, workload *v1.Workload) (*view.ListLogRequest, error) {
	query, err := parseLogQuery(c.Request, workload.CreationTimestamp.Time, workload.EndTime())
	if err != nil {
		klog.ErrorS(err, "failed to parse log query")
		return nil, err
	}
	query.DisableOutput = true
	query.TermFilters = map[string]string{
		"involvedObject.namespace": workload.Spec.Workspace,
	}
	query.PrefixFilters = map[string]string{
		"involvedObject.name": workload.Name,
	}
	// node or pod filtering is not supported
	query.NodeNames = ""
	query.PodNames = ""
	return query, nil
}

func parseCICDArcLogQuery(c *gin.Context, workload *v1.Workload) ([]view.ListLogRequest, error) {
	query, err := parseLogQuery(c.Request, workload.CreationTimestamp.Time, workload.EndTime())
	if err != nil {
		klog.ErrorS(err, "failed to parse log query")
		return nil, err
	}
	return cicdlog.ARCControllerQueries(cicdlog.ScopeFromWorkload(workload), *query)
}

// parseContextQuery parses the context log query parameters for a workload.
// It creates two queries - one for logs after the specified time (ascending order)
// and one for logs before the specified time (descending order, limited by workload creation time).
// This allows retrieving contextual logs around a specific log entry.
// Returns a slice of ListContextLogRequest containing both queries or an error if parsing fails.
func parseContextQuery(c *gin.Context, workload *v1.Workload) ([]view.ListContextLogRequest, error) {
	docId := c.Param(view.DocId)
	if docId == "" {
		return nil, commonerrors.NewBadRequest("the docId parameter is empty")
	}
	query, err := parseWorkloadLogQuery(c, workload)
	if err != nil {
		klog.ErrorS(err, "failed to parse workload log query")
		return nil, err
	}
	// "since" is a required field for context queries.
	if query.Since == "" {
		return nil, commonerrors.NewBadRequest("the since parameter is empty")
	}

	limit := query.Limit
	result := make([]view.ListContextLogRequest, 0, 2)
	// Query with a higher limit to ensure the specified logId is among the results
	query.Limit += 100
	// context search should disable keywords search
	query.Offset = 0
	query.Keywords = nil

	query2 := new(view.ListLogRequest)
	*query2 = *query
	query.Order = dbclient.ASC
	result = append(result, view.ListContextLogRequest{
		Query: query,
		Id:    0,
		Limit: limit,
		DocId: docId,
	})

	query2.Order = dbclient.DESC
	query2.UntilTime = query.SinceTime
	query2.SinceTime = workload.CreationTimestamp.Time
	result = append(result, view.ListContextLogRequest{
		Query: query2,
		Id:    1,
		Limit: limit,
		DocId: docId,
	})
	return result, nil
}

// parseLogQuery parses and validates the log query parameters from an HTTP request.
// It handles pagination, sorting order, time range validation, and ensures all parameters
// are within acceptable limits. For time range, it applies default values and constraints
// based on the provided beginTime and endTime parameters.
// Returns a validated ListLogRequest object or an error if validation fails.
func parseLogQuery(req *http.Request, beginTime, endTime time.Time) (*view.ListLogRequest, error) {
	query := &view.ListLogRequest{}
	_, err := apiutils.ParseRequestBody(req, &query.ListLogInput)
	if err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}

	if query.Offset < 0 || query.Limit < 0 {
		return nil, commonerrors.NewBadRequest("invalid query offset or limit")
	}
	if query.Offset >= commonsearch.MaxDocsPerQuery {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf(
			"the maximum offset of log requested cannot exceed %d", commonsearch.MaxDocsPerQuery))
	}
	if query.Limit == 0 {
		query.Limit = 100
	}
	if query.Limit+query.Offset > commonsearch.MaxDocsPerQuery {
		query.Limit = commonsearch.MaxDocsPerQuery - query.Offset
	}

	if query.Order == "" {
		query.Order = dbclient.ASC
	} else if query.Order != dbclient.ASC && query.Order != dbclient.DESC {
		return nil, commonerrors.NewBadRequest(
			fmt.Sprintf("the order parameter only supports %s and %s", dbclient.ASC, dbclient.DESC))
	}

	if query.Since != "" {
		if query.SinceTime, err = timeutil.CvtStrToRFC3339Milli(query.Since); err != nil {
			return nil, err
		}
	}
	if query.Until != "" {
		if query.UntilTime, err = timeutil.CvtStrToRFC3339Milli(query.Until); err != nil {
			return nil, err
		}
	}

	if endTime.IsZero() {
		endTime = time.Now().UTC()
	}
	if query.UntilTime.IsZero() || query.UntilTime.After(endTime) {
		query.UntilTime = endTime
	}
	if query.SinceTime.IsZero() {
		if beginTime.IsZero() {
			query.SinceTime = query.UntilTime.Add(-time.Hour * 168).UTC()
		} else {
			query.SinceTime = beginTime
		}
	} else if !beginTime.IsZero() && query.SinceTime.Before(beginTime) {
		query.SinceTime = beginTime
	}
	if query.SinceTime.After(query.UntilTime) {
		return nil, commonerrors.NewBadRequest("the since time is later than until time")
	}
	return query, nil
}

// addContextDoc processes and adds contextual log documents to the search response.
// It finds the specified document ID in the response, then extracts logs before or after
// that document (based on isAsc flag) up to the specified limit. Each log entry is assigned
// a line number for context (positive for forward context, negative for backward context).
// The function updates the result response with the extracted documents and total count.
func addContextDoc(result *commonsearch.OpenSearchLogResponse,
	query view.ListContextLogRequest, response *commonsearch.OpenSearchLogResponse, isAsc bool) error {
	id := -1
	for i := range response.Hits.Hits {
		if response.Hits.Hits[i].Id == query.DocId {
			id = i + 1
			break
		}
	}
	if id == -1 {
		return commonerrors.NewInternalError(fmt.Sprintf("the docId %s is not found", query.DocId))
	}

	count := 0
	for ; id < len(response.Hits.Hits) && count < query.Limit; id++ {
		doc := &response.Hits.Hits[id]
		msg := doc.EffectiveMessage()
		if msg == "" {
			continue
		}
		if doc.Source.Message == "" {
			doc.Source.Message = msg
		}
		count++
		if isAsc {
			doc.Source.Line = count
		} else {
			doc.Source.Line = -count
		}
		result.Hits.Hits = append(result.Hits.Hits, *doc)
	}
	result.Hits.Total.Value += count
	return nil
}

// getLogQueryStartTime returns the lower time bound of a workload's log queries: one hour
// before its first dispatch, which creates its pods. A workload that keeps only the
// conditions of later dispatches is bounded by its creation time, and one with no dispatch
// condition by one hour before its start time. The bound is not earlier than the creation.
func getLogQueryStartTime(workload *v1.Workload) time.Time {
	created := workload.CreationTimestamp.Time
	from, dispatched := firstDispatchTime(workload)
	if from.IsZero() && !dispatched && workload.Status.StartTime != nil {
		from = workload.Status.StartTime.Time
	}
	if from.IsZero() {
		return created
	}
	if from = from.Add(-time.Hour); from.Before(created) {
		return created
	}
	return from
}

// firstDispatchTime returns the time of the AdminDispatched condition of the workload's first
// dispatch, or the zero time when that condition is not kept. The second result tells
// whether the workload has an AdminDispatched condition of any dispatch.
func firstDispatchTime(workload *v1.Workload) (time.Time, bool) {
	firstReason := commonworkload.GenerateDispatchReason(1)
	dispatched := false
	for _, cond := range workload.Status.Conditions {
		if cond.Type != string(v1.AdminDispatched) {
			continue
		}
		dispatched = true
		if cond.Reason == firstReason {
			return cond.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, dispatched
}

// downloadWorkloadLog implements the logic for getting workload log download URL.
// It creates a DumpLog job, waits for completion, and returns the S3 presigned URL.
func (h *Handler) downloadWorkloadLog(c *gin.Context) (*view.DownloadWorkloadLogResponse, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("the logging function is not enabled")
	}
	if !commonconfig.IsS3Enable() {
		return nil, commonerrors.NewInternalError("the S3 function is not enabled")
	}

	req := &view.DownloadWorkloadLogRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	// Set default values
	if req.TimeoutSecond <= 0 {
		req.TimeoutSecond = 900 // 15 minutes
	}

	ctx := c.Request.Context()
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	// Step 1: Verify workload exists and authorize
	workload, err := h.getWorkloadForAuth(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   workload,
		Verb:       v1.GetVerb,
		Workspaces: []string{workload.Spec.Workspace},
		User:       requestUser,
	}); err != nil {
		return nil, err
	}

	// Step 2: Create DumpLog job
	job, err := h.createDumpLogJobInternal(ctx, workload, requestUser, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create dumplog job: %w", err)
	}
	klog.Infof("DumpLog job created: %s for workload: %s", job.Name, workload.Name)

	// Step 3: Wait for job completion and get presigned URL
	downloadURL, err := h.waitForDumpLogJobCompletion(ctx, job.Name, req.TimeoutSecond)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for dumplog job completion: %w", err)
	}
	klog.Infof("DumpLog job completed, download URL generated for workload: %s", workload.Name)

	return &view.DownloadWorkloadLogResponse{DownloadURL: downloadURL}, nil
}

// dumpLogJobId returns the id of the job that dumps the logs of a workload for a download. It ends in a hash of what
// tells the run of the workload from every other, so that no two share a job, whatever their ids: one created again, or
// by another user under the id of a deleted one, has its own.
func dumpLogJobId(workload *v1.Workload) string {
	run := fmt.Sprintf("%s/%s/%s/%d", workload.Spec.Workspace, workload.Name, workload.UID, workload.CreationTimestamp.Unix())
	hash := fmt.Sprintf("-%x", sha256.Sum256([]byte(run)))[:17]
	jobId := "down-" + workload.Name
	if room := commonutils.MaxNameLength - len(hash); len(jobId) > room {
		jobId = strings.TrimRight(jobId[:room], "-.")
	}
	return jobId + hash
}

// createDumpLogJobInternal creates a DumpLog OpsJob for the specified workload, or returns the one it has.
func (h *Handler) createDumpLogJobInternal(ctx context.Context,
	workload *v1.Workload, requestUser *v1.User, req *view.DownloadWorkloadLogRequest) (*v1.OpsJob, error) {
	jobId := dumpLogJobId(workload)
	job := &v1.OpsJob{}
	if h.Get(ctx, client.ObjectKey{Name: jobId}, job) == nil {
		return job, nil
	}
	// Build the OpsJob
	job = &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: jobId,
			Labels: map[string]string{
				v1.DisplayNameLabel: commonutils.GetBaseFromName(workload.Name),
				v1.WorkspaceIdLabel: workload.Spec.Workspace,
				v1.UserIdLabel:      requestUser.Name,
			},
		},
		Spec: v1.OpsJobSpec{
			Type: v1.OpsJobDumpLogType,
			Inputs: []v1.Parameter{
				{Name: v1.ParameterWorkload, Value: workload.Name},
			},
			TimeoutSecond: req.TimeoutSecond,
		},
	}
	if err := h.Create(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}

// waitForDumpLogJobCompletion polls the job status until it completes or times out.
// Returns the S3 endpoint URL on success.
func (h *Handler) waitForDumpLogJobCompletion(ctx context.Context, jobName string, timeoutSecond int) (string, error) {
	timeout := time.Duration(timeoutSecond) * time.Second
	pollInterval := 5 * time.Second
	deadline := time.Now().Add(timeout)

	for {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout waiting for dumplog job completion after %d seconds", timeoutSecond)
		}

		job := &v1.OpsJob{}
		if err := h.Get(ctx, client.ObjectKey{Name: jobName}, job); err != nil {
			time.Sleep(pollInterval)
			continue
		}

		switch job.Status.Phase {
		case v1.OpsJobSucceeded:
			for _, p := range job.Status.Outputs {
				if p.Name == v1.ParameterEndpoint {
					return p.Value, nil
				}
			}
			return "", fmt.Errorf("job succeeded but no endpoint found in outputs")
		case v1.OpsJobFailed:
			message := "unknown error"
			// Get error message from conditions
			for _, cond := range job.Status.Conditions {
				if cond.Status == metav1.ConditionFalse && cond.Message != "" {
					message = cond.Message
					break
				}
			}
			return "", fmt.Errorf("dumplog job failed: %s", message)
		}

		// Job still running, wait and poll again
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
			// continue polling
		}
	}
}
