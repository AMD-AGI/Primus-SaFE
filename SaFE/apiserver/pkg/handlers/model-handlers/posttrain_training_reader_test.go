/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const dataplaneTrainingPrefix = "/api/v1/namespaces/primus-safe-dataplane/services/dataplane-api:http/proxy/dataplane/v1/workloads/"

// withTrainingClusters points the package at robust (its clusters registered as robust-api) and
// at a client manager with a factory per data plane server, until the test ends.
func withTrainingClusters(t *testing.T, robust map[string]string, planes map[string]*httptest.Server) {
	t.Helper()
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	for name, url := range robust {
		rc.RegisterCluster(name, url)
	}
	rc.MarkSynced()
	om := commonutils.NewObjectManager()
	for name, srv := range planes {
		om.AddOrReplace(name, commonclient.NewClientFactoryWithOnlyClient(context.Background(), name,
			kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL})))
	}
	oldRobust, oldClients := GetRobustClient(), clusterClients
	SetRobustClient(rc)
	clusterClients = func() *commonutils.ObjectManager { return om }
	t.Cleanup(func() {
		SetRobustClient(oldRobust)
		clusterClients = oldClients
	})
}

// dataplaneTrainingServer answers SaFE workload w1, the object of uid u1, and the training routes of
// u1: two sources, the log points over pages of two, and the newest first for order=desc.
func dataplaneTrainingServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case dataplaneTrainingPrefix + "w1":
			fmt.Fprint(w, `{"id":"w1","safe_uid":"s1","uid":"u1","name":"w1","stop":null,"server_time":"2026-12-09T07:00:00Z"}`)
		case dataplaneTrainingPrefix + "u1/training/metrics":
			fmt.Fprint(w, `{"workload_uid":"u1","sources":[`+
				`{"source":"log","points":3,"first_iteration":1,"last_iteration":3,"first_recorded_at":"2026-12-09T06:00:00Z","last_recorded_at":"2026-12-09T06:02:00Z","metrics":["lm_loss","tflops"]},`+
				`{"source":"tensorflow","points":1,"first_iteration":1,"last_iteration":1,"first_recorded_at":"2026-12-09T06:00:00Z","last_recorded_at":"2026-12-09T06:00:00Z","metrics":["learning/loss","tflops"]}],`+
				`"server_time":"2026-12-09T07:00:00Z"}`)
		case dataplaneTrainingPrefix + "u1/training/points":
			queries = append(queries, r.URL.RawQuery)
			if r.URL.Query().Get("order") == "desc" {
				fmt.Fprint(w, `{"workload_uid":"u1","items":[`+
					`{"source":"log","serial":0,"iteration":3,"recorded_at":"2026-12-09T06:02:00Z","metrics":{"lm_loss":2.3}},`+
					`{"source":"log","serial":0,"iteration":2,"recorded_at":"2026-12-09T06:01:00Z","metrics":{"lm_loss":2.4}}],`+
					`"continue":"older","server_time":"2026-12-09T07:00:00Z"}`)
				return
			}
			if r.URL.Query().Get("continue") == "" {
				fmt.Fprint(w, `{"workload_uid":"u1","items":[`+
					`{"source":"log","serial":0,"iteration":1,"recorded_at":"2026-12-09T06:00:00Z","metrics":{"lm_loss":2.5,"tflops":300}},`+
					`{"source":"log","serial":0,"iteration":2,"recorded_at":"2026-12-09T06:01:00Z","metrics":{"lm_loss":2.4}}],`+
					`"continue":"next","server_time":"2026-12-09T07:00:00Z"}`)
				return
			}
			fmt.Fprint(w, `{"workload_uid":"u1","items":[`+
				`{"source":"log","serial":0,"iteration":3,"recorded_at":"2026-12-09T06:02:00Z","metrics":{"lm_loss":2.3}}],`+
				`"continue":"","server_time":"2026-12-09T07:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"no workload"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestTrainingReaderForPicksRobustThenDataplane(t *testing.T) {
	plane, _ := dataplaneTrainingServer(t)
	withTrainingClusters(t, map[string]string{"old": "http://robust.invalid"}, map[string]*httptest.Server{"old": plane, "new": plane})

	_, err := trainingReaderFor(" ")
	assert.ErrorContains(t, err, "cluster is required")
	r, err := trainingReaderFor("old")
	require.NoError(t, err)
	assert.IsType(t, robustTrainingReader{}, r)
	r, err = trainingReaderFor("new")
	require.NoError(t, err)
	assert.IsType(t, dataplaneTrainingReader{}, r)
	_, err = trainingReaderFor("unknown")
	assert.ErrorContains(t, err, "no robust-api address and no client")

	// Before robust discovery's first sync, a cluster without a client is not read through dataplane-api.
	unsynced := robustclient.NewClient(robustclient.DefaultClientConfig())
	unsynced.RegisterCluster("old", "http://robust.invalid")
	SetRobustClient(unsynced)
	r, err = trainingReaderFor("old")
	require.NoError(t, err)
	assert.IsType(t, robustTrainingReader{}, r)
	_, err = trainingReaderFor("new")
	assert.ErrorContains(t, err, "not synced")

	SetRobustClient(nil)
	r, err = trainingReaderFor("old")
	require.NoError(t, err)
	assert.IsType(t, dataplaneTrainingReader{}, r, "without robust discovery every cluster reads dataplane-api")
}

func TestPosttrainChartFromDataplaneAPI(t *testing.T) {
	plane, queries := dataplaneTrainingServer(t)
	withTrainingClusters(t, nil, map[string]*httptest.Server{"c1": plane})
	ctx := context.Background()

	key, err := resolveLensWorkloadUID(ctx, "w1", "team-a", "c1", "sft")
	require.NoError(t, err)
	assert.Equal(t, "u1", key, "the uid of the object dataplane-api resolves the SaFE workload id to")

	data, err := fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "", "")
	require.NoError(t, err)
	assert.Equal(t, "log", data.source, "the source of the loss metric")
	assert.Equal(t, []string{"lm_loss", "tflops"}, data.metrics)
	assert.False(t, data.truncated)
	assert.Len(t, data.points, 4)
	assert.Equal(t, int32(1), data.points[0].Iteration)
	assert.Equal(t, time.Date(2026, 12, 9, 6, 2, 0, 0, time.UTC).UnixMilli(), data.points[3].Timestamp)
	require.Len(t, *queries, 2)
	assert.Contains(t, (*queries)[0], "source=log")
	assert.Contains(t, (*queries)[1], "continue=next")
	assert.Equal(t, 2.3, data.latestLoss(ctx, key).Value)

	// The allow-list goes down to dataplane-api.
	*queries = nil
	data, err = fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "tflops", "")
	require.NoError(t, err)
	assert.Len(t, data.points, 1)
	require.NotEmpty(t, *queries)
	assert.Contains(t, (*queries)[0], "metrics=tflops")

	// "loss" in the allow-list stands also for the run's loss metric, here lm_loss.
	*queries = nil
	data, err = fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "loss", "")
	require.NoError(t, err)
	require.NotEmpty(t, *queries)
	assert.Contains(t, (*queries)[0], "metrics=lm_loss%2Closs")
	assert.Len(t, data.points, 3, "the lm_loss points")
	assert.Equal(t, "lm_loss", data.latestLoss(ctx, key).MetricName)

	// The run summary reads one page of the newest points, of every source, and no metric names.
	*queries = nil
	summary, metrics, err := fetchLatestLossSummary(ctx, "c1", key, "1", "2")
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.Equal(t, 2.3, summary.Value)
	assert.Equal(t, "lm_loss", summary.MetricName)
	assert.Equal(t, []string{"lm_loss"}, metrics)
	require.Len(t, *queries, 1)
	assert.Contains(t, (*queries)[0], "order=desc")
	assert.Contains(t, (*queries)[0], "limit=200")
	assert.NotContains(t, (*queries)[0], "source=")
	_, _, err = fetchLatestLossSummary(ctx, "c1", key, "", "")
	assert.ErrorContains(t, err, "start and end")
	_, _, err = fetchLatestLossSummary(ctx, "c9", key, "1", "2")
	assert.Error(t, err)
}

func TestPosttrainChartFromAnUnknownWorkload(t *testing.T) {
	plane, _ := dataplaneTrainingServer(t)
	withTrainingClusters(t, nil, map[string]*httptest.Server{"c1": plane})
	_, err := fetchLensTrainingPerformanceData(context.Background(), "c1", "w9", "1", "2", "", "")
	assert.True(t, dataplaneclient.IsNotFound(err), "%v", err)
	_, err = fetchLensTrainingPerformanceData(context.Background(), "c9", "w9", "1", "2", "", "")
	assert.Error(t, err)
	_, err = fetchLensTrainingPerformanceData(context.Background(), "c1", "w9", "", "", "", "")
	assert.ErrorContains(t, err, "start and end")
	_, err = resolveLensWorkloadUID(context.Background(), " ", "", "c1", "")
	assert.ErrorContains(t, err, "workload id is empty")
	_, err = resolveLensWorkloadUID(context.Background(), "w1", "", "c9", "")
	assert.Error(t, err)
	_, err = resolveLensWorkloadUID(context.Background(), "w9", "", "c1", "")
	assert.True(t, dataplaneclient.IsNotFound(err), "an unknown SaFE workload: %v", err)
}

// fakeTrainingClient serves a training reader from memory: pages of opts.Limit points, the loss
// falling with the iteration, newest first for OrderDesc.
type fakeTrainingClient struct {
	metrics *dataplaneclient.TrainingMetrics
	pages   int
	uid     string
	err     error
	calls   int
	opts    []dataplaneclient.TrainingPointsOptions
}

func (f *fakeTrainingClient) GetWorkload(_ context.Context, key string) (*dataplaneclient.WorkloadResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &dataplaneclient.WorkloadResponse{Workload: dataplaneclient.Workload{ID: key, UID: f.uid}}, nil
}

func (f *fakeTrainingClient) GetTrainingMetrics(context.Context, string) (*dataplaneclient.TrainingMetrics, error) {
	return f.metrics, f.err
}

func (f *fakeTrainingClient) ListTrainingPoints(_ context.Context, _ string, opts dataplaneclient.TrainingPointsOptions) (*dataplaneclient.TrainingPoints, error) {
	f.calls++
	f.opts = append(f.opts, opts)
	if f.err != nil {
		return nil, f.err
	}
	page := &dataplaneclient.TrainingPoints{Continue: "more"}
	for i := 0; i < opts.Limit; i++ {
		it := (f.calls-1)*opts.Limit + i
		if opts.Order == dataplaneclient.OrderDesc {
			it = 30000 - i
		}
		page.Items = append(page.Items, dataplaneclient.TrainingPoint{Source: "log", Iteration: it,
			Metrics: map[string]float64{"loss": float64(30000 - it)}})
	}
	if f.calls >= f.pages {
		page.Continue = ""
	}
	return page, nil
}

func TestDataplaneTrainingReaderMergesSourcesAndStopsAtTheCap(t *testing.T) {
	f := &fakeTrainingClient{metrics: &dataplaneclient.TrainingMetrics{Sources: []dataplaneclient.TrainingSource{
		{Source: "log", Points: 3, Metrics: []string{"loss", "tflops"}},
		{Source: "wandb", Points: 2, Metrics: []string{"loss"}},
	}}, pages: 100}
	r := dataplaneTrainingReader{dp: f}

	rows, err := r.availableMetrics(context.Background(), "w1", "")
	require.NoError(t, err)
	assert.Equal(t, []lensAvailableMetricRow{
		{Name: "loss", DataSource: []string{"log", "wandb"}, Count: 5},
		{Name: "tflops", DataSource: []string{"log"}, Count: 3},
	}, rows)
	rows, err = r.availableMetrics(context.Background(), "w1", "WANDB")
	require.NoError(t, err)
	assert.Equal(t, []lensAvailableMetricRow{{Name: "loss", DataSource: []string{"wandb"}, Count: 2}}, rows)

	points, truncated, err := r.points(context.Background(), "w1", "", "", "", []string{"loss"})
	require.NoError(t, err)
	assert.Len(t, points, maxDataplaneTrainingPoints)
	assert.True(t, truncated, "a run of more points than the cap is reported cut")
	assert.Equal(t, 1, f.calls, "the cap is one page")
	assert.Equal(t, []string{"loss"}, f.opts[0].Metrics, "the metrics asked for go down")

	// The latest loss of a cut chart is the newest row of the chart's loss metric, asked for by name.
	data := &lensTrainingData{points: points, metrics: []string{"loss", "tflops"}, source: "log", truncated: true, reader: r}
	f.calls, f.opts = 0, nil
	loss := data.latestLoss(context.Background(), "w1")
	require.NotNil(t, loss)
	assert.Equal(t, 0.0, loss.Value, "the loss of iteration 30000, not of the last one read")
	require.Len(t, f.opts, 1)
	assert.Equal(t, dataplaneclient.TrainingPointsOptions{Source: "log", Metrics: []string{"loss"}, Limit: 1, Order: dataplaneclient.OrderDesc}, f.opts[0])

	// No loss metric, or an allow-list without it: no latest loss, and nothing read.
	f.opts = nil
	assert.Nil(t, (&lensTrainingData{metrics: []string{"tflops"}, truncated: true, reader: r}).latestLoss(context.Background(), "w1"))
	assert.Nil(t, (&lensTrainingData{metrics: []string{"loss", "tflops"}, truncated: true, reader: r,
		allowed: map[string]struct{}{"tflops": {}}}).latestLoss(context.Background(), "w1"))
	assert.Empty(t, f.opts)

	whole := dataplaneTrainingReader{dp: &fakeTrainingClient{pages: 1}}
	_, truncated, err = whole.points(context.Background(), "w1", "", "", "", nil)
	require.NoError(t, err)
	assert.False(t, truncated)

	failing := dataplaneTrainingReader{dp: &fakeTrainingClient{err: errors.New("down")}}
	_, err = failing.availableMetrics(context.Background(), "w1", "")
	assert.ErrorContains(t, err, "down")
	_, _, err = failing.points(context.Background(), "w1", "", "", "", nil)
	assert.ErrorContains(t, err, "down")
	_, _, err = failing.latest(context.Background(), "w1", "", "", nil, 1)
	assert.ErrorContains(t, err, "down")
	assert.Nil(t, (&lensTrainingData{metrics: []string{"loss"}, truncated: true, reader: failing}).latestLoss(context.Background(), "w1"))
	_, err = failing.workloadKey(context.Background(), "w1", "", "")
	assert.ErrorContains(t, err, "down")
}

// A read that failed on the cluster's dataplane-api is answered 429 or 503 with the code, not as a run without points;
// dataplane-api's answer about the request, and a read through robust-api, stay the chart's no points.
func TestPosttrainReadsTellAnUnavailableDataplane(t *testing.T) {
	busy := dataplaneTrainingReader{cluster: "c1", dp: &fakeTrainingClient{err: &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests}}}
	_, _, err := busy.points(context.Background(), "w1", "", "", "", nil)
	var apiErr *apiutils.PrimusApiError
	require.ErrorAs(t, unavailableDataplane(err), &apiErr)
	assert.Equal(t, []any{http.StatusTooManyRequests, commonerrors.DataplaneBusy}, []any{apiErr.HttpCode, apiErr.ErrorCode})

	down := dataplaneTrainingReader{cluster: "c1", dp: &fakeTrainingClient{err: &dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable,
		Code: "store_unavailable", Store: "postgres"}}}
	_, err = down.availableMetrics(context.Background(), "w1", "")
	require.ErrorAs(t, unavailableDataplane(err), &apiErr)
	assert.Equal(t, []any{http.StatusServiceUnavailable, commonerrors.DataplaneUnavailable, "postgres"}, []any{apiErr.HttpCode, apiErr.ErrorCode, apiErr.Store})
	assert.Equal(t, "the data plane of cluster c1 cannot be read now", apiErr.ErrorMessage)

	unknown := dataplaneTrainingReader{cluster: "c1", dp: &fakeTrainingClient{err: &dataplaneclient.Error{StatusCode: http.StatusNotFound,
		Code: "not_found", Message: "no workload w1"}}}
	_, err = unknown.workloadKey(context.Background(), "w1", "", "")
	assert.Error(t, err)
	assert.Nil(t, unavailableDataplane(err), "a workload dataplane-api does not know has no points")
	assert.Nil(t, unavailableDataplane(errors.New("robust-api: 502")), "a read through robust-api")

	withTrainingClusters(t, map[string]string{}, map[string]*httptest.Server{})
	_, err = trainingReaderFor("cluster-without-a-client")
	require.ErrorAs(t, unavailableDataplane(err), &apiErr, "a cluster without a robust-api address that cannot be reached: %v", err)
	assert.Equal(t, apiutils.DataplaneStoreAPI, apiErr.Store)
}

// pagedLossClient answers the newest points a page at a time: the loss is only in its third page,
// as for a run that logs eval_loss less often than its other metrics.
type pagedLossClient struct {
	fakeTrainingClient
	conts []string
	// noLoss leaves the loss out of every page.
	noLoss bool
}

func (p *pagedLossClient) ListTrainingPoints(_ context.Context, _ string, opts dataplaneclient.TrainingPointsOptions) (*dataplaneclient.TrainingPoints, error) {
	p.conts = append(p.conts, opts.Continue)
	page := len(p.conts)
	metrics := map[string]float64{"tflops": 300, "grad_norm": 1}
	if page == 3 && !p.noLoss {
		metrics = map[string]float64{"eval_loss": 0.7}
	}
	out := &dataplaneclient.TrainingPoints{Items: []dataplaneclient.TrainingPoint{{Source: "log", Iteration: 1000 - page, Metrics: metrics}}}
	if page < 4 {
		out.Continue = fmt.Sprintf("page-%d", page)
	}
	return out, nil
}

// The run list's latest loss reads the newest pages back until a row carries a loss, at most
// latestPages.
func TestNewestLossReadsBackUntilARowCarriesTheLoss(t *testing.T) {
	p := &pagedLossClient{}
	loss, names, err := newestLoss(context.Background(), dataplaneTrainingReader{dp: p}, "w1", "")
	require.NoError(t, err)
	require.NotNil(t, loss)
	assert.Equal(t, 0.7, loss.Value)
	assert.Equal(t, "eval_loss", loss.MetricName)
	assert.Equal(t, []string{"", "page-1", "page-2"}, p.conts)
	assert.Equal(t, []string{"eval_loss", "grad_norm", "tflops"}, names)

	// Without a loss in latestPages pages there is none.
	p = &pagedLossClient{noLoss: true}
	loss, _, err = newestLoss(context.Background(), dataplaneTrainingReader{dp: p}, "w1", "")
	require.NoError(t, err)
	assert.Nil(t, loss)
	assert.Len(t, p.conts, 4, "read to the last page")
}

// The dataplane reader's key for a SaFE workload is the uid dataplane-api resolves it to.
func TestDataplaneTrainingReaderKeysByTheResolvedUID(t *testing.T) {
	key, err := dataplaneTrainingReader{dp: &fakeTrainingClient{uid: "u1"}}.workloadKey(context.Background(), "w1", "", "")
	require.NoError(t, err)
	assert.Equal(t, "u1", key)
	_, err = dataplaneTrainingReader{dp: &fakeTrainingClient{}}.workloadKey(context.Background(), "w1", "", "")
	assert.ErrorContains(t, err, "no uid")
}

func TestPosttrainChartFromRobustAPI(t *testing.T) {
	robust := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/workloads":
			fmt.Fprint(w, `{"meta":{"code":2000},"data":[{"kind":"PyTorchJob","name":"w1","namespace":"team-a","uid":"u1"}]}`)
		case strings.HasSuffix(r.URL.Path, "/available"):
			fmt.Fprint(w, `{"meta":{"code":2000},"data":{"workload_id":"u1","metrics":["loss",""],"count":2}}`)
		case strings.HasSuffix(r.URL.Path, "/data"):
			fmt.Fprint(w, `{"meta":{"code":2000},"data":{"workload_id":"u1","points":[`+
				`{"source":"log","iteration":1,"metrics":{"loss":2.5},"timestamp":"2026-12-09T06:00:00Z"}],"total":1}}`)
		}
	}))
	defer robust.Close()
	withTrainingClusters(t, map[string]string{"c1": robust.URL}, nil)
	ctx := context.Background()

	key, err := resolveLensWorkloadUID(ctx, "w1", "team-a", "c1", "sft")
	require.NoError(t, err)
	assert.Equal(t, "u1", key)
	_, err = resolveLensWorkloadUID(ctx, "other", "team-a", "c1", "rl")
	assert.ErrorContains(t, err, "robust workload uid not found")

	data, err := fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "", "log")
	require.NoError(t, err)
	assert.Equal(t, "log", data.source)
	assert.Equal(t, []string{"loss"}, data.metrics)
	assert.False(t, data.truncated)
	require.Len(t, data.points, 1)
	assert.Equal(t, 2.5, data.points[0].Value)

	// robust-api has no order: the summary is from its first page, as before.
	summary, _, err := fetchLatestLossSummary(ctx, "c1", key, "1", "2")
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.Equal(t, 2.5, summary.Value)
}

// The metrics route answers, over HTTP, a data plane that cannot be read as 503 Primus.00052 with the store, at the
// workload's lookup and at its metrics, also one older than the training routes; a busy one as 429 Primus.00053 with
// the wait in the body and Retry-After; and a caller that went away as 499. A workload dataplane-api does not know is
// the chart's no points, 200.
func TestPosttrainMetricsRouteTellsAnUnavailableDataplane(t *testing.T) {
	answer := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}
	}
	found := answer(http.StatusOK, `{"id":"w1","safe_uid":"s1","uid":"u1","name":"w1","stop":null,"server_time":"2026-12-09T07:00:00Z"}`)
	noSources := answer(http.StatusOK, `{"workload_uid":"u1","sources":[],"server_time":"2026-12-09T07:00:00Z"}`)
	storeDown := answer(http.StatusServiceUnavailable, `{"error":{"code":"store_unavailable","message":"postgres is down","store":"postgres"},"server_time":"2026-12-09T07:00:00Z"}`)
	busy := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3")
		answer(http.StatusTooManyRequests, `{"error":{"code":"overloaded","message":"busy"},"server_time":"2026-12-09T07:00:00Z"}`)(w)
	}
	var workload, metrics func(http.ResponseWriter)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == dataplaneTrainingPrefix+"w1" {
			workload(w)
			return
		}
		metrics(w)
	}))
	t.Cleanup(srv.Close)
	withTrainingClusters(t, map[string]string{}, map[string]*httptest.Server{"c1": srv})
	h := newPosttrainHandler(t, &fakePosttrainStore{getView: &dbclient.PosttrainRunView{RunID: "r1", WorkloadID: "w1", Cluster: "c1",
		TrainType: "sft", StartTime: pq.NullTime{Time: time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC), Valid: true}}})
	serve := func(ctx context.Context) (*httptest.ResponseRecorder, map[string]any) {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		c.Params = gin.Params{{Key: "id", Value: "r1"}}
		h.GetPosttrainRunMetrics(c)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body), rsp.Body.String())
		return rsp, body
	}
	for name, tc := range map[string]struct {
		workload, metrics func(http.ResponseWriter)
		status            int
		body              map[string]any
	}{
		"the lookup fails": {storeDown, noSources, http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "postgres"}},
		"the metrics fail": {found, storeDown, http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "postgres"}},
		"busy":             {found, busy, http.StatusTooManyRequests, map[string]any{"errorCode": "Primus.00053", "retryAfter": 3.0}},
		"no training routes": {found, answer(http.StatusNotFound,
			`{"error":{"code":"not_found","message":"no route GET /dataplane/v1/workloads/u1/training/metrics"},"server_time":"2026-12-09T07:00:00Z"}`),
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "dataplane-api"}},
		"an unknown workload": {answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"no workload w1"},"server_time":"2026-12-09T07:00:00Z"}`),
			noSources, http.StatusOK, map[string]any{"runId": "r1"}},
	} {
		workload, metrics = tc.workload, tc.metrics
		rsp, body := serve(context.Background())
		require.Equal(t, tc.status, rsp.Code, "%s %s", name, rsp.Body.String())
		for k, v := range tc.body {
			assert.Equal(t, v, body[k], "%s %s", name, k)
		}
		if tc.status == http.StatusTooManyRequests {
			assert.Equal(t, "3", rsp.Header().Get("Retry-After"), name)
		}
	}

	workload = found
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rsp, _ := serve(ctx)
	assert.Equal(t, 499, rsp.Code, "a caller that went away")
}
