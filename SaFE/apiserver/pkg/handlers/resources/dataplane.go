/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// dataplanePathParam is the wildcard of the dataplane route: the path under /dataplane/v1.
const dataplanePathParam = "path"

// maxDataplaneBody bounds the body of a POST passed to dataplane-api.
const maxDataplaneBody = 1 << 20

var (
	// dataplanePostPaths are the reads dataplane-api takes as POST.
	dataplanePostPaths = regexp.MustCompile(
		`^/(logs/search|prometheus/api/v1/(query|query_range|series|labels|label/[a-zA-Z_][a-zA-Z0-9_]*/values))$`)
	// dataplaneWorkloadList and dataplaneWorkloadGet are the answers whose workload stop is filled.
	dataplaneWorkloadList = regexp.MustCompile(`^/workloads/?$`)
	dataplaneWorkloadGet  = regexp.MustCompile(`^/workloads/[^/]+/?$`)
)

// ProxyDataplane passes a read of a cluster's dataplane-api through to system administrators and
// to the Debug Agent's users (dataplane.debug_agent.users). A workload whose stop dataplane-api
// leaves null gets the stop SaFE recorded on the Workload.
func (h *Handler) ProxyDataplane(c *gin.Context) {
	handle(c, h.proxyDataplane)
}

// proxyDataplane sends the request to the cluster's dataplane-api through its service proxy and
// returns the answer, with dataplane-api's status and error body on a failure. A Debug Agent user
// is sent as the debug-agent caller, so dataplane-api's quota and timeouts for it apply, and is
// limited to dataplane.debug_agent.rate requests a second per cluster on each apiserver replica: a
// request over it gets 429 rate_limited with Retry-After. Only a request that would be sent takes a
// token: a refused request does not, and a cluster that does not exist gets 404 not_found first, so
// the buckets are those of real clusters. A cluster that cannot be reached gets 502
// cluster_unreachable.
func (h *Handler) proxyDataplane(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	userID, cluster := c.GetString(common.UserId), c.GetString(common.Name)
	if cluster == "" {
		cluster = c.Param(common.Name)
	}
	caller := dataplaneclient.CallerAPIServer
	switch {
	case isDebugAgentUser(userID):
		caller = dataplaneclient.CallerDebugAgent
	case h.isRequestSystemAdmin(ctx, userID):
	default:
		return nil, commonerrors.NewForbidden("only system administrators and the Debug Agent can read the data plane")
	}
	path := c.Param(dataplanePathParam)
	if err := checkDataplaneRequest(c.Request.Method, path); err != nil {
		return nil, err
	}
	var body []byte
	if c.Request.Method == http.MethodPost {
		data, err := io.ReadAll(io.LimitReader(c.Request.Body, maxDataplaneBody+1))
		if err != nil {
			return nil, commonerrors.NewBadRequest("failed to read the request body")
		}
		if len(data) > maxDataplaneBody {
			return nil, commonerrors.NewBadRequest("the request body is too large")
		}
		body = data
	}
	if err := h.Get(ctx, client.ObjectKey{Name: cluster}, &v1.Cluster{}); apierrors.IsNotFound(err) {
		return dataplaneOwnError(c, http.StatusNotFound, dataplaneCodeNotFound, "cluster "+strconv.Quote(cluster)+" does not exist", 0), nil
	} else if err != nil {
		return nil, err
	}
	if caller == dataplaneclient.CallerDebugAgent {
		wait := debugAgentLimits.reserve(userID, cluster, rate.Limit(commonconfig.GetDataplaneDebugAgentRate()),
			commonconfig.GetDataplaneDebugAgentBurst(), time.Now())
		if wait > 0 {
			return dataplaneOwnError(c, http.StatusTooManyRequests, dataplaneCodeRateLimited,
				"more than "+strconv.FormatFloat(commonconfig.GetDataplaneDebugAgentRate(), 'f', -1, 64)+
					" requests a second to cluster "+cluster+" on this apiserver replica", wait), nil
		}
	}

	factory, err := commonutils.GetK8sClientFactory(h.clientManager, cluster)
	if err != nil {
		return dataplaneOwnError(c, http.StatusBadGateway, dataplaneCodeClusterUnreachable, err.Error(), 0), nil
	}
	cli, err := dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(), dataplaneclient.Options{Caller: caller})
	if err != nil {
		return dataplaneOwnError(c, http.StatusBadGateway, dataplaneCodeClusterUnreachable, err.Error(), 0), nil
	}
	data, err := cli.Do(ctx, c.Request.Method, path, c.Request.URL.Query(), body, c.GetHeader("Content-Type"))
	if err != nil {
		var dpErr *dataplaneclient.Error
		if !errors.As(err, &dpErr) {
			return dataplaneOwnError(c, http.StatusBadGateway, dataplaneCodeClusterUnreachable, err.Error(), 0), nil
		}
		return dataplaneErrorBody(c, dpErr), nil
	}
	if c.Request.Method == http.MethodGet {
		switch {
		case dataplaneWorkloadList.MatchString(path):
			data = h.fillDataplaneStops(ctx, data, true)
		case dataplaneWorkloadGet.MatchString(path):
			data = h.fillDataplaneStops(ctx, data, false)
		}
	}
	return data, nil
}

// checkDataplaneRequest admits the reads passed to dataplane-api: a GET of a path that stays under
// /dataplane/v1, or a POST of one of the reads dataplane-api takes as POST.
func checkDataplaneRequest(method, path string) error {
	if !dataplaneclient.ValidPath(path) {
		return commonerrors.NewBadRequest("invalid data plane path " + strconv.Quote(path))
	}
	switch method {
	case http.MethodGet:
		return nil
	case http.MethodPost:
		if !dataplanePostPaths.MatchString(path) {
			return commonerrors.NewBadRequest("POST is not allowed on " + path)
		}
		return nil
	default:
		return commonerrors.NewBadRequest(method + " is not allowed")
	}
}

// dataplaneErrorBody sets the status of a failed dataplane-api call and returns its error body: the
// answer's own body when it has one, such as a Prometheus error, else one in dataplane-api's form.
func dataplaneErrorBody(c *gin.Context, e *dataplaneclient.Error) []byte {
	if e.RetryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(int(e.RetryAfter/time.Second)))
	}
	c.Status(e.StatusCode)
	if len(e.Body) > 0 {
		return e.Body
	}
	out := map[string]any{"error": map[string]string{"code": e.Code, "message": e.Message, "store": e.Store}}
	if !e.ServerTime.IsZero() {
		out["server_time"] = e.ServerTime
	}
	data, _ := json.Marshal(out)
	return data
}

// fillDataplaneStops sets the null stop of each SaFE workload in a workload answer of dataplane-api
// from the Workload's own record, when that record is of the same run: a resumed workload keeps its
// id under a new uid, so a row whose safe_uid differs from the record's uid is left alone. The
// answer is returned unchanged when it cannot be read.
func (h *Handler) fillDataplaneStops(ctx context.Context, data []byte, list bool) []byte {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var answer map[string]any
	if err := dec.Decode(&answer); err != nil {
		klog.ErrorS(err, "failed to read the workload answer of dataplane-api")
		return data
	}
	var items []map[string]any
	if list {
		raw, _ := answer["items"].([]any)
		for _, it := range raw {
			if m, ok := it.(map[string]any); ok {
				items = append(items, m)
			}
		}
	} else {
		items = []map[string]any{answer}
	}
	var ids []string
	seen := map[string]bool{}
	for _, it := range items {
		if id, _ := it["id"].(string); id != "" && it["stop"] == nil && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return data
	}
	stops := h.recordedStops(ctx, ids)
	if len(stops) == 0 {
		return data
	}
	filled := false
	for _, it := range items {
		id, _ := it["id"].(string)
		if id == "" || it["stop"] != nil {
			continue
		}
		rec, ok := stops[id]
		if safeUID, _ := it["safe_uid"].(string); !ok || (safeUID != "" && safeUID != rec.uid) {
			continue
		}
		it["stop"] = rec.stop
		filled = true
	}
	if !filled {
		return data
	}
	out, err := json.Marshal(answer)
	if err != nil {
		klog.ErrorS(err, "failed to write the workload answer of dataplane-api")
		return data
	}
	return out
}

// recordedStop is the stop SaFE recorded for a workload and the uid of the run it was recorded on.
type recordedStop struct {
	uid  string
	stop *dataplaneclient.Stop
}

// recordedStops returns the stop SaFE recorded for each workload id that has one: from the live
// Workload, else from its database row, which outlives the Workload.
func (h *Handler) recordedStops(ctx context.Context, ids []string) map[string]recordedStop {
	stops := make(map[string]recordedStop, len(ids))
	var gone []string
	for _, id := range ids {
		workload := &v1.Workload{}
		err := h.Get(ctx, client.ObjectKey{Name: id}, workload)
		switch {
		case err == nil:
			if stop := commonworkload.StopFromWorkload(workload); stop != nil {
				stops[id] = recordedStop{uid: string(workload.UID), stop: stop}
			}
		case apierrors.IsNotFound(err):
			gone = append(gone, id)
		default:
			klog.ErrorS(err, "failed to get the workload to fill its stop", "workload", id)
		}
	}
	if len(gone) == 0 || !commonconfig.IsDBEnable() || h.dbClient == nil {
		return stops
	}
	dbTags := dbclient.GetWorkloadFieldTags()
	rows, err := h.dbClient.SelectWorkloads(ctx,
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "WorkloadId"): gone}, nil, len(gone), 0)
	if err != nil {
		klog.ErrorS(err, "failed to select the workloads to fill their stop", "count", len(gone))
		return stops
	}
	for _, row := range rows {
		if stop := stopFromDBWorkload(row); stop != nil {
			stops[row.WorkloadId] = recordedStop{uid: dbutils.ParseNullString(row.WorkloadUId), stop: stop}
		}
	}
	return stops
}

// stopFromDBWorkload returns the stop recorded in a workload's database row.
func stopFromDBWorkload(row *dbclient.Workload) *dataplaneclient.Stop {
	if row == nil {
		return nil
	}
	var conditions []metav1.Condition
	if str := dbutils.ParseNullString(row.Conditions); str != "" {
		if err := json.Unmarshal([]byte(str), &conditions); err != nil {
			klog.ErrorS(err, "failed to read the conditions of a workload", "workload", row.WorkloadId)
		}
	}
	var endTime *time.Time
	if row.EndTime.Valid {
		endTime = &row.EndTime.Time
	}
	return commonworkload.StopFromRecord(dbutils.ParseNullString(row.StopReason),
		dbutils.ParseNullString(row.StoppedBy), conditions, endTime)
}
