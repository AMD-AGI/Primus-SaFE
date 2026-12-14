/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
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

// dataplaneTrainingServer answers the training routes of workload w1: two sources, and the log
// points over pages of two.
func dataplaneTrainingServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case dataplaneTrainingPrefix + "w1/training/metrics":
			fmt.Fprint(w, `{"workload_uid":"u1","sources":[`+
				`{"source":"log","points":3,"first_iteration":1,"last_iteration":3,"first_recorded_at":"2026-12-09T06:00:00Z","last_recorded_at":"2026-12-09T06:02:00Z","metrics":["lm_loss","tflops"]},`+
				`{"source":"tensorflow","points":1,"first_iteration":1,"last_iteration":1,"first_recorded_at":"2026-12-09T06:00:00Z","last_recorded_at":"2026-12-09T06:00:00Z","metrics":["learning/loss","tflops"]}],`+
				`"server_time":"2026-12-09T07:00:00Z"}`)
		case dataplaneTrainingPrefix + "w1/training/points":
			queries = append(queries, r.URL.RawQuery)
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
	assert.Equal(t, "w1", key, "dataplane-api resolves the SaFE workload id itself")

	points, metrics, source, err := fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "", "")
	require.NoError(t, err)
	assert.Equal(t, "log", source, "the source of the loss metric")
	assert.Equal(t, []string{"lm_loss", "tflops"}, metrics)
	assert.Len(t, points, 4)
	assert.Equal(t, int32(1), points[0].Iteration)
	assert.Equal(t, time.Date(2026, 12, 9, 6, 2, 0, 0, time.UTC).UnixMilli(), points[3].Timestamp)
	require.Len(t, *queries, 2)
	assert.Contains(t, (*queries)[0], "source=log")
	assert.Contains(t, (*queries)[1], "continue=next")

	points, _, _, err = fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "tflops", "")
	require.NoError(t, err)
	assert.Len(t, points, 1)

	summary, _, err := fetchLatestLossSummary(ctx, "c1", key, "1", "2")
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.Equal(t, 2.3, summary.Value)
	assert.Equal(t, "lm_loss", summary.MetricName)
}

func TestPosttrainChartFromAnUnknownWorkload(t *testing.T) {
	plane, _ := dataplaneTrainingServer(t)
	withTrainingClusters(t, nil, map[string]*httptest.Server{"c1": plane})
	_, _, _, err := fetchLensTrainingPerformanceData(context.Background(), "c1", "w9", "1", "2", "", "")
	assert.True(t, dataplaneclient.IsNotFound(err), "%v", err)
	_, _, _, err = fetchLensTrainingPerformanceData(context.Background(), "c9", "w9", "1", "2", "", "")
	assert.Error(t, err)
	_, err = resolveLensWorkloadUID(context.Background(), " ", "", "c1", "")
	assert.ErrorContains(t, err, "workload id is empty")
	_, err = resolveLensWorkloadUID(context.Background(), "w1", "", "c9", "")
	assert.Error(t, err)
}

// fakeTrainingClient serves a training reader from memory.
type fakeTrainingClient struct {
	metrics *dataplaneclient.TrainingMetrics
	pages   int
	err     error
	calls   int
}

func (f *fakeTrainingClient) GetTrainingMetrics(context.Context, string) (*dataplaneclient.TrainingMetrics, error) {
	return f.metrics, f.err
}

func (f *fakeTrainingClient) ListTrainingPoints(_ context.Context, _ string, opts dataplaneclient.TrainingPointsOptions) (*dataplaneclient.TrainingPoints, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	page := &dataplaneclient.TrainingPoints{Continue: "more"}
	for i := 0; i < opts.Limit; i++ {
		page.Items = append(page.Items, dataplaneclient.TrainingPoint{Source: "log", Iteration: i, Metrics: map[string]float64{"loss": 1}})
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

	points, err := r.points(context.Background(), "w1", "", "", "")
	require.NoError(t, err)
	assert.Len(t, points, maxDataplaneTrainingPoints)
	assert.Equal(t, maxDataplaneTrainingPoints/dataplaneclient.MaxTrainingPoints, f.calls)

	failing := dataplaneTrainingReader{dp: &fakeTrainingClient{err: errors.New("down")}}
	_, err = failing.availableMetrics(context.Background(), "w1", "")
	assert.ErrorContains(t, err, "down")
	_, err = failing.points(context.Background(), "w1", "", "", "")
	assert.ErrorContains(t, err, "down")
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

	points, metrics, source, err := fetchLensTrainingPerformanceData(ctx, "c1", key, "1", "2", "", "log")
	require.NoError(t, err)
	assert.Equal(t, "log", source)
	assert.Equal(t, []string{"loss"}, metrics)
	require.Len(t, points, 1)
	assert.Equal(t, 2.5, points[0].Value)
}
