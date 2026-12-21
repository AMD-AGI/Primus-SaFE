/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// maxDataplaneTrainingPoints bounds the rows read for one run's chart, each a point of every
// metric of its row; with metrics named, only those come back.
const maxDataplaneTrainingPoints = dataplaneclient.MaxTrainingPoints

// latestDataplaneTrainingPoints is the page of newest rows read for a run's latest loss, and
// latestPages how many pages are read back for a row that carries the loss.
const (
	latestDataplaneTrainingPoints = 200
	latestPages                   = 5
)

// trainingReader reads the training points training-analyzer recorded for a cluster's workloads.
type trainingReader interface {
	// workloadKey is the key the other calls take for a SaFE workload.
	workloadKey(ctx context.Context, workloadID, workspace, trainType string) (string, error)
	availableMetrics(ctx context.Context, key, dataSource string) ([]lensAvailableMetricRow, error)
	// points are the points of dataSource, or of every source when it is empty, one per metric, by
	// iteration, of metrics only when it is set; truncated says the run has more than were read.
	points(ctx context.Context, key, dataSource, start, end string, metrics []string) (points []PosttrainMetricPoint, truncated bool, err error)
	// latest is a page of at most limit of the newest rows of dataSource, or of every source, one
	// point per metric, from cont, of the rows that carry one of metrics when it is set, and the token
	// of the next older page, "" at the end.
	latest(ctx context.Context, key, dataSource, cont string, metrics []string, limit int) (points []PosttrainMetricPoint, next string, err error)
}

// dataplaneObserve runs a dataplane-api call and records its dependency latency.
func dataplaneObserve(fn func() error) error {
	start := time.Now()
	err := fn()
	apimetrics.ObserveDependency("dataplane_api", start, &err)
	return err
}

// dataplaneReadErr is an error of a read of a cluster's dataplane-api, or of reaching it.
type dataplaneReadErr struct {
	cluster string
	err     error
}

func (e *dataplaneReadErr) Error() string { return e.err.Error() }

func (e *dataplaneReadErr) Unwrap() error { return e.err }

// unavailableDataplane is the answer to a training read that failed on the cluster's data plane: 429 Primus.00053
// or 503 Primus.00052, so the chart shows the data plane as unavailable rather than the run as having no points.
// It is nil for a read through robust-api, and for dataplane-api's answer about the request, such as a workload it
// does not know, which the chart shows as no points.
func unavailableDataplane(err error) error {
	var de *dataplaneReadErr
	if !errors.As(err, &de) || apiutils.IsDataplaneRefusal(err) {
		return nil
	}
	return apiutils.DataplaneReadError(de.cluster, "the training points", err)
}

// clusterClients returns the client factories the cluster controller keeps, by cluster name.
var clusterClients = commonutils.NewObjectManagerSingleton

// trainingReaderFor returns the training reader of a cluster: robust-api while the cluster has a
// robust-api address, as its logs keep robust-api's log proxy, else its own dataplane-api. As for
// the logs, a cluster without a robust-api client is read through dataplane-api only once robust
// discovery has synced: before that, the missing client may only be one not registered yet.
func trainingReaderFor(cluster string) (trainingReader, error) {
	cluster = strings.TrimSpace(cluster)
	if cluster == "" {
		return nil, fmt.Errorf("cluster is required to resolve workload metrics")
	}
	if rc := GetRobustClient(); rc != nil {
		if cc := rc.ForCluster(cluster); cc != nil {
			return robustTrainingReader{cc: cc, cluster: cluster}, nil
		}
		if !rc.Synced() {
			return nil, fmt.Errorf("robust discovery has not synced yet; cluster %q may still get a robust-api address", cluster)
		}
	}
	factory, err := commonutils.GetK8sClientFactory(clusterClients(), cluster)
	if err != nil {
		return nil, &dataplaneReadErr{cluster: cluster, err: fmt.Errorf("cluster %q has no robust-api address and no client: %w", cluster, err)}
	}
	dp, err := dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(),
		dataplaneclient.Options{Caller: dataplaneclient.CallerAPIServer})
	if err != nil {
		return nil, &dataplaneReadErr{cluster: cluster, err: err}
	}
	return dataplaneTrainingReader{dp: dp, cluster: cluster}, nil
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
	dp      dataplaneTrainingClient
	cluster string
}

// read runs one call to the cluster's dataplane-api, its error marked as the data plane's.
func (r dataplaneTrainingReader) read(fn func() error) error {
	if err := dataplaneObserve(fn); err != nil {
		return &dataplaneReadErr{cluster: r.cluster, err: err}
	}
	return nil
}

// workloadKey resolves the SaFE workload id as dataplane-api does, to the newest object SaFE
// dispatched for it, and returns that object's uid, as the robust-api reader returns one.
func (r dataplaneTrainingReader) workloadKey(ctx context.Context, workloadID, _, _ string) (string, error) {
	var wl *dataplaneclient.WorkloadResponse
	if err := r.read(func() (err error) { wl, err = r.dp.GetWorkload(ctx, workloadID); return }); err != nil {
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
	if err := r.read(func() (err error) { resp, err = r.dp.GetTrainingMetrics(ctx, key); return }); err != nil {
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

// points pages through the workload's points by iteration, at most maxDataplaneTrainingPoints rows
// of them, of metrics only when it is set; the run's whole range is read, as the chart shows it, and
// a longer run is reported cut.
func (r dataplaneTrainingReader) points(ctx context.Context, key, dataSource, _, _ string, metrics []string) ([]PosttrainMetricPoint, bool, error) {
	var out []PosttrainMetricPoint
	opts := dataplaneclient.TrainingPointsOptions{Source: strings.TrimSpace(dataSource), Metrics: metrics,
		Limit: dataplaneclient.MaxTrainingPoints}
	read := 0
	for {
		var page *dataplaneclient.TrainingPoints
		if err := r.read(func() (err error) { page, err = r.dp.ListTrainingPoints(ctx, key, opts); return }); err != nil {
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

// latest reads a page of the newest points from cont.
func (r dataplaneTrainingReader) latest(ctx context.Context, key, dataSource, cont string, metrics []string, limit int) ([]PosttrainMetricPoint, string, error) {
	opts := dataplaneclient.TrainingPointsOptions{Source: strings.TrimSpace(dataSource), Metrics: metrics, Limit: limit,
		Order: dataplaneclient.OrderDesc, Continue: cont}
	var page *dataplaneclient.TrainingPoints
	if err := r.read(func() (err error) { page, err = r.dp.ListTrainingPoints(ctx, key, opts); return }); err != nil {
		return nil, "", err
	}
	return appendTrainingPoints(nil, page.Items), page.Continue, nil
}

// newestLoss reads the newest points of source, a page at a time and at most latestPages, until
// one carries a loss metric, picked from the names of the points read: the loss the run logs now,
// without reading the run's metric names. It returns those names as well.
func newestLoss(ctx context.Context, reader trainingReader, key, source string) (*lossSummary, []string, error) {
	known := map[string]bool{}
	var read []PosttrainMetricPoint
	cont := ""
	for page := 0; page < latestPages; page++ {
		points, next, err := reader.latest(ctx, key, source, cont, nil, latestDataplaneTrainingPoints)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range points {
			if p.MetricName == "" {
				continue
			}
			read = append(read, p)
			known[p.MetricName] = true
		}
		all := make([]string, 0, len(known))
		for n := range known {
			all = append(all, n)
		}
		sort.Strings(all)
		if loss := latestLossSummaryFromPoints(read, all); loss != nil || next == "" {
			return loss, all, nil
		}
		cont = next
	}
	all := make([]string, 0, len(known))
	for n := range known {
		all = append(all, n)
	}
	sort.Strings(all)
	return nil, all, nil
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
