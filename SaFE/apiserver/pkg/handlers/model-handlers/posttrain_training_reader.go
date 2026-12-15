/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// maxDataplaneTrainingPoints bounds the training points read for one run's chart.
const maxDataplaneTrainingPoints = 20000

// latestDataplaneTrainingPoints is how many of the newest points are read for a run's latest loss.
const latestDataplaneTrainingPoints = 200

// trainingReader reads the training points training-analyzer recorded for a cluster's workloads.
type trainingReader interface {
	// workloadKey is the key the other calls take for a SaFE workload.
	workloadKey(ctx context.Context, workloadID, workspace, trainType string) (string, error)
	availableMetrics(ctx context.Context, key, dataSource string) ([]lensAvailableMetricRow, error)
	// points are the points of dataSource, or of every source when it is empty, one per metric, by
	// iteration; truncated says the run has more than were read.
	points(ctx context.Context, key, dataSource, start, end string) (points []PosttrainMetricPoint, truncated bool, err error)
	// latest are the newest points of dataSource, one per metric, enough for the latest value of each.
	latest(ctx context.Context, key, dataSource string) ([]PosttrainMetricPoint, error)
}

// dataplaneObserve runs a dataplane-api call and records its dependency latency.
func dataplaneObserve(fn func() error) error {
	start := time.Now()
	err := fn()
	apimetrics.ObserveDependency("dataplane_api", start, &err)
	return err
}

// clusterClients returns the client factories the cluster controller keeps, by cluster name.
var clusterClients = commonutils.NewObjectManagerSingleton

// trainingReaderFor returns the training reader of a cluster: robust-api while the cluster has a
// robust-api address, as its logs keep robust-api's log proxy, else its own dataplane-api.
func trainingReaderFor(cluster string) (trainingReader, error) {
	cluster = strings.TrimSpace(cluster)
	if cluster == "" {
		return nil, fmt.Errorf("cluster is required to resolve workload metrics")
	}
	if rc := GetRobustClient(); rc != nil {
		if cc := rc.ForCluster(cluster); cc != nil {
			return robustTrainingReader{cc: cc, cluster: cluster}, nil
		}
	}
	factory, err := commonutils.GetK8sClientFactory(clusterClients(), cluster)
	if err != nil {
		return nil, fmt.Errorf("cluster %q has no robust-api address and no client: %w", cluster, err)
	}
	dp, err := dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(),
		dataplaneclient.Options{Caller: dataplaneclient.CallerAPIServer})
	if err != nil {
		return nil, err
	}
	return dataplaneTrainingReader{dp: dp}, nil
}

// robustTrainingReader reads a cluster's robust-api.
type robustTrainingReader struct {
	cc      *robustclient.ClusterClient
	cluster string
}

// dataplaneTrainingClient is the part of dataplaneclient.Client the training reader uses.
type dataplaneTrainingClient interface {
	GetWorkload(ctx context.Context, key string) (*dataplaneclient.WorkloadResponse, error)
	GetTrainingMetrics(ctx context.Context, key string) (*dataplaneclient.TrainingMetrics, error)
	ListTrainingPoints(ctx context.Context, key string, opts dataplaneclient.TrainingPointsOptions) (*dataplaneclient.TrainingPoints, error)
}

// dataplaneTrainingReader reads a cluster's dataplane-api.
type dataplaneTrainingReader struct {
	dp dataplaneTrainingClient
}

// workloadKey resolves the SaFE workload id as dataplane-api does, to the newest object SaFE
// dispatched for it, and returns that object's uid, as the robust-api reader returns one.
func (r dataplaneTrainingReader) workloadKey(ctx context.Context, workloadID, _, _ string) (string, error) {
	var wl *dataplaneclient.WorkloadResponse
	if err := dataplaneObserve(func() (err error) { wl, err = r.dp.GetWorkload(ctx, workloadID); return }); err != nil {
		return "", err
	}
	if wl.UID == "" {
		return "", fmt.Errorf("dataplane-api returned no uid for workload %s", workloadID)
	}
	return wl.UID, nil
}

// availableMetrics lists each metric once, with the sources that record it.
func (r dataplaneTrainingReader) availableMetrics(ctx context.Context, key, dataSource string) ([]lensAvailableMetricRow, error) {
	var resp *dataplaneclient.TrainingMetrics
	if err := dataplaneObserve(func() (err error) { resp, err = r.dp.GetTrainingMetrics(ctx, key); return }); err != nil {
		return nil, err
	}
	dataSource = strings.TrimSpace(dataSource)
	rows := map[string]*lensAvailableMetricRow{}
	for _, source := range resp.Sources {
		if dataSource != "" && !strings.EqualFold(source.Source, dataSource) {
			continue
		}
		for _, name := range source.Metrics {
			row, ok := rows[name]
			if !ok {
				row = &lensAvailableMetricRow{Name: name}
				rows[name] = row
			}
			row.DataSource = append(row.DataSource, source.Source)
			row.Count += int(source.Points)
		}
	}
	out := make([]lensAvailableMetricRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// points pages through the workload's points by iteration, at most maxDataplaneTrainingPoints of
// them; the run's whole range is read, as the chart shows it, and a longer run is reported cut.
func (r dataplaneTrainingReader) points(ctx context.Context, key, dataSource, _, _ string) ([]PosttrainMetricPoint, bool, error) {
	var out []PosttrainMetricPoint
	opts := dataplaneclient.TrainingPointsOptions{Source: strings.TrimSpace(dataSource), Limit: dataplaneclient.MaxTrainingPoints}
	read := 0
	for {
		var page *dataplaneclient.TrainingPoints
		if err := dataplaneObserve(func() (err error) { page, err = r.dp.ListTrainingPoints(ctx, key, opts); return }); err != nil {
			return nil, false, err
		}
		out = appendTrainingPoints(out, page.Items)
		read += len(page.Items)
		if page.Continue == "" {
			return out, false, nil
		}
		if read >= maxDataplaneTrainingPoints {
			return out, true, nil
		}
		opts.Continue = page.Continue
	}
}

// latest reads one page of the newest points.
func (r dataplaneTrainingReader) latest(ctx context.Context, key, dataSource string) ([]PosttrainMetricPoint, error) {
	opts := dataplaneclient.TrainingPointsOptions{Source: strings.TrimSpace(dataSource), Limit: latestDataplaneTrainingPoints,
		Order: dataplaneclient.OrderDesc}
	var page *dataplaneclient.TrainingPoints
	if err := dataplaneObserve(func() (err error) { page, err = r.dp.ListTrainingPoints(ctx, key, opts); return }); err != nil {
		return nil, err
	}
	return appendTrainingPoints(nil, page.Items), nil
}

func appendTrainingPoints(out []PosttrainMetricPoint, items []dataplaneclient.TrainingPoint) []PosttrainMetricPoint {
	for _, p := range items {
		for name, value := range p.Metrics {
			out = append(out, PosttrainMetricPoint{
				MetricName: name,
				Value:      value,
				Timestamp:  p.RecordedAt.UnixMilli(),
				Iteration:  int32(p.Iteration),
				DataSource: p.Source,
			})
		}
	}
	return out
}
