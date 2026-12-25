/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ops_job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/controller"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	commons3 "github.com/AMD-AIG-AIMA/SAFE/common/pkg/s3"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	minBatchSize      = 5 * 1024 * 1024
	defaultConcurrent = 8
)

// maxBatchNum is the most parts of a multipart upload S3 takes.
var maxBatchNum int32 = 10000

type workloadInfo struct {
	workloadId string
	uid        string
	cluster    string
	startTime  time.Time
	endTime    time.Time
}

type DumpLogJobReconciler struct {
	*OpsJobBaseReconciler
	s3Client commons3.Interface
	dbClient dbclient.Interface
	*controller.Controller[string]
}

// SetupDumpLogJobController initializes and registers the DumpLogJobReconciler with the controller manager.
func SetupDumpLogJobController(ctx context.Context, mgr manager.Manager) error {
	if !commonconfig.IsS3Enable() || !commonconfig.IsOpenSearchEnable() {
		return nil
	}
	s3Client, err := commons3.NewClient(ctx, commons3.Option{ExpireDay: commonconfig.GetS3ExpireDay()})
	if err != nil {
		return err
	}

	r := &DumpLogJobReconciler{
		OpsJobBaseReconciler: &OpsJobBaseReconciler{
			Client: mgr.GetClient(),
		},
		s3Client: s3Client,
		dbClient: dbclient.NewClient(),
	}
	if r.dbClient == nil {
		return fmt.Errorf("failed to new db-client")
	}
	r.Controller = controller.NewController[string](r, defaultConcurrent)
	r.start(ctx)

	err = ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.OpsJob{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, onFirstPhaseChangedPredicate()))).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup DumpLog Controller successfully")
	return nil
}

// Reconcile is the main control loop for DumpLogJob resources.
func (r *DumpLogJobReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	return r.OpsJobBaseReconciler.Reconcile(ctx, req, r)
}

// observe checks the job status for dump log operations.
func (r *DumpLogJobReconciler) observe(_ context.Context, _ *v1.OpsJob) (bool, error) {
	return false, nil
}

// filter determines if the job should be processed by this dump log reconciler.
func (r *DumpLogJobReconciler) filter(_ context.Context, job *v1.OpsJob) bool {
	return job.Spec.Type != v1.OpsJobDumpLogType
}

// handle processes the dump log job by adding it to the work queue, trigger subsequent parallel processing using the Do interface.
func (r *DumpLogJobReconciler) handle(ctx context.Context, job *v1.OpsJob) (ctrlruntime.Result, error) {
	if job.IsPending() {
		if err := r.setJobPhase(ctx, job, v1.OpsJobRunning); err != nil {
			return ctrlruntime.Result{}, err
		}
		// ensure that job will be reconciled when it is timeout
		return newRequeueAfterResult(job), nil
	}
	r.Add(job.Name)
	return ctrlruntime.Result{}, nil
}

// start initializes and runs the worker routines for processing dump log jobs.
func (r *DumpLogJobReconciler) start(ctx context.Context) {
	for i := 0; i < r.MaxConcurrent; i++ {
		r.Run(ctx)
	}
}

// Do process a dump log job by retrieving logs and uploading to S3.
func (r *DumpLogJobReconciler) Do(ctx context.Context, jobId string) (ctrlruntime.Result, error) {
	job := &v1.OpsJob{}
	if err := r.Get(ctx, client.ObjectKey{Name: jobId}, job); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if job.IsEnd() {
		return ctrlruntime.Result{}, nil
	}

	result, err := r.processDumpLogJob(ctx, job)
	if err != nil {
		klog.ErrorS(err, "failed to handle job", "job", jobId)
		if commonerrors.IsNonRetryableError(err) {
			err = r.setJobCompleted(ctx, job, v1.OpsJobFailed, err.Error(), nil)
		}
	}
	return result, err
}

// do perform the main dump log operation including search, upload, and status update.
func (r *DumpLogJobReconciler) processDumpLogJob(ctx context.Context, job *v1.OpsJob) (ctrlruntime.Result, error) {
	workload, err := r.getInputWorkload(ctx, job)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	opensearchClient := commonsearch.GetOpensearchClient(workload.cluster)
	if opensearchClient == nil {
		return ctrlruntime.Result{}, commonerrors.NewInternalError("There is no OpenSearch in cluster " + workload.cluster)
	}
	total, err := r.count(ctx, opensearchClient, job, workload)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	err = r.upload(ctx, opensearchClient, job, workload, total)
	logName := buildLogName(workload)
	if err != nil {
		if err2 := r.s3Client.DeleteObject(ctx, logName, 0); err2 != nil {
			klog.ErrorS(err2, "failed to delete object", "object", logName)
		}
		klog.Infof("failed to upload %s log", logName)
		return ctrlruntime.Result{}, commonerrors.NewInternalError(err.Error())
	}

	if err = r.setOutput(ctx, job, logName); err == nil {
		klog.Infof("Processing dumplog job %s for workload %s", job.Name, workload.workloadId)
		return ctrlruntime.Result{}, nil
	} else {
		klog.Error(err, "failed to update job status")
		return ctrlruntime.Result{}, commonerrors.NewInternalError(err.Error())
	}
}

// errEnoughParts ends the search once the upload has as many parts as S3 takes; the rest of the log
// is left out.
var errEnoughParts = errors.New("the upload has as many parts as S3 takes")

// upload reads the workload's total log documents window by window, in time order, and writes them
// to S3 as one object: in one put when they come to less than minBatchSize, else as a multipart
// upload of parts of at least minBatchSize, the last excepted.
func (r *DumpLogJobReconciler) upload(ctx context.Context, client *commonsearch.SearchClient, job *v1.OpsJob,
	workload *workloadInfo, total int) error {
	param := &commons3.MultiUploadParam{Key: buildLogName(workload), PartNumber: 1}
	sendPart := func() error {
		if param.UploadId == "" {
			id, err := r.s3Client.CreateMultiPartUpload(ctx, param.Key, job.GetLeftTime())
			if err != nil {
				return err
			}
			param.UploadId = id
		}
		if err := r.s3Client.MultiPartUpload(ctx, param, job.GetLeftTime()); err != nil {
			klog.ErrorS(err, "failed to multi-upload", "partNumber", param.PartNumber)
			return err
		}
		param.Value = ""
		param.PartNumber++
		return nil
	}
	var buf strings.Builder
	// The searches end with the job: a run of timed-out windows does not reach fn, where the job's
	// timeout is checked. The S3 calls keep ctx, so the abort after a failure still runs.
	searchCtx := ctx
	if job.Spec.TimeoutSecond > 0 {
		var cancel context.CancelFunc
		searchCtx, cancel = context.WithTimeout(ctx, time.Duration(max(job.GetLeftTime(), 0))*time.Second)
		defer cancel()
	}
	err := client.SearchWindows(searchCtx, workload.startTime, workload.endTime.Add(time.Millisecond), "",
		commonsearch.MaxDocsPerQuery, total,
		func(from, to time.Time, size int) []byte { return buildSearchBody(job, workload, from, to, size) },
		func(resp *commonsearch.OpenSearchLogResponse) error {
			if job.IsTimeout() {
				return fmt.Errorf("job is timeout")
			}
			buf.WriteString(serializeSearchResponse(resp))
			if buf.Len() < minBatchSize {
				return nil
			}
			if param.PartNumber >= maxBatchNum {
				return errEnoughParts
			}
			param.Value = buf.String()
			buf.Reset()
			return sendPart()
		})
	if errors.Is(err, errEnoughParts) {
		klog.Warningf("the log of workload %s is cut at %d parts", workload.workloadId, maxBatchNum)
		err = nil
	}
	if err == nil && param.UploadId == "" {
		_, err = r.s3Client.PutObject(ctx, param.Key, buf.String(), job.GetLeftTime())
		return err
	}
	if err == nil && buf.Len() > 0 {
		param.Value = buf.String()
		err = sendPart()
	}
	if err != nil {
		if param.UploadId != "" {
			if abortErr := r.s3Client.AbortMultiPartUpload(ctx, param, 0); abortErr != nil {
				klog.ErrorS(abortErr, "failed to abort multi-part upload", "job", job.Name)
			}
		}
		return err
	}
	output, err := r.s3Client.CompleteMultiPartUpload(ctx, param, job.GetLeftTime())
	if err != nil {
		return err
	}
	location := ""
	if output != nil && output.Location != nil {
		location = *output.Location
	}
	klog.Infof("uploaded %s log Successfully, output: %s", workload.workloadId, location)
	return nil
}

// getInputWorkload retrieves workload information from job parameters.
func (r *DumpLogJobReconciler) getInputWorkload(ctx context.Context, job *v1.OpsJob) (*workloadInfo, error) {
	param := job.GetParameter(v1.ParameterWorkload)
	if param == nil || param.Value == "" {
		return nil, commonerrors.NewBadRequest("the workload param is empty")
	}
	result := &workloadInfo{
		workloadId: param.Value,
	}
	if commonconfig.IsDBEnable() {
		workload, err := r.dbClient.GetWorkload(ctx, param.Value)
		if err != nil {
			return nil, err
		}
		result.uid = dbutils.ParseNullString(workload.WorkloadUId)
		result.cluster = workload.Cluster
		result.startTime = dbutils.ParseNullTime(workload.CreationTime)
		result.endTime = dbutils.ParseNullTime(workload.EndTime)
	} else {
		workload := &v1.Workload{}
		if err := r.Get(ctx, client.ObjectKey{Name: param.Value}, workload); err != nil {
			return nil, err
		}
		result.uid = string(workload.UID)
		result.cluster = v1.GetClusterId(workload)
		result.startTime = workload.CreationTimestamp.Time
		result.endTime = workload.EndTime()
	}
	if result.endTime.IsZero() {
		result.endTime = time.Now().UTC()
	}
	return result, nil
}

// count returns how many log documents the workload has; none is a not-found error. A count
// OpenSearch cut at its timeout after finding documents returns 0 without an error: the count runs
// over the whole range in one search, and the windows of the upload find their own sizes. A
// timed-out count that found none, and one with failed shards, are errors, not a count.
func (r *DumpLogJobReconciler) count(ctx context.Context, client *commonsearch.SearchClient, job *v1.OpsJob,
	workload *workloadInfo) (int, error) {
	end := workload.endTime.Add(time.Millisecond)
	data, err := client.SearchByTimeRangeContext(ctx, workload.startTime, end, "", "/_search",
		buildSearchBody(job, workload, workload.startTime, end, 0))
	result := &commonsearch.OpenSearchLogResponse{}
	if err == nil {
		if err = json.Unmarshal(data, result); err != nil {
			return 0, commonerrors.NewInternalError(err.Error())
		}
		err = result.Incomplete()
	}
	var partial *commonsearch.PartialAnswerError
	if errors.As(err, &partial) && partial.TimedOut && partial.FailedShards == 0 && partial.Total > 0 {
		klog.Warningf("workload: %s, the log count timed out after %d documents; reading it by windows",
			workload.workloadId, partial.Total)
		return 0, nil
	}
	if err != nil {
		return 0, commonerrors.NewInternalError("count the log of workload(" + workload.workloadId + "): " + err.Error())
	}
	if result.Hits.Total.Value == 0 {
		return 0, commonerrors.NewNotFoundWithMessage(
			fmt.Sprintf("the log of workload(%s) is not found", workload.workloadId))
	}
	klog.Infof("workload: %s, total log count: %d", workload.workloadId, result.Hits.Total.Value)
	return result.Hits.Total.Value, nil
}

// buildSearchBody constructs the OpenSearch query body for the workload's logs from from to to, to
// excluded: size documents sorted by time, with every hit counted.
func buildSearchBody(job *v1.OpsJob, workload *workloadInfo, from, to time.Time, size int) []byte {
	searchRequest := &commonsearch.OpenSearchRequest{
		Size:           size,
		TrackTotalHits: true,
		Sort: []commonsearch.OpenSearchField{{
			"@timestamp": map[string]interface{}{
				"order": "asc",
				// An index of the pattern without the field sorts as empty instead of failing its shards.
				"unmapped_type": "date",
			}},
		},
	}
	searchRequest.Query.Bool.Must = []commonsearch.OpenSearchField{{
		"range": map[string]interface{}{
			"@timestamp": map[string]string{
				"gte": from.UTC().Format(timeutil.TimeRFC3339Milli),
				"lt":  to.UTC().Format(timeutil.TimeRFC3339Milli),
			},
		},
	}}

	dispatchCntKey := strings.ReplaceAll(v1.WorkloadDispatchCntLabel, ".", "_")
	searchRequest.Source = []string{
		commonsearch.TimeField, commonsearch.MessageField, commonsearch.LogField,
		commonsearch.StreamField, "kubernetes.host", "kubernetes.pod_name",
		"kubernetes.labels.training_kubeflow_org/replica-index", "kubernetes.labels.training_kubeflow_org/replica-type",
		fmt.Sprintf("kubernetes.labels.%s", dispatchCntKey),
	}

	workloadIdKey := strings.ReplaceAll(v1.WorkloadIdLabel, ".", "_")
	searchRequest.Query.Bool.Filter = append(searchRequest.Query.Bool.Filter, commonsearch.OpenSearchField{
		"term": map[string]interface{}{
			fmt.Sprintf("kubernetes.labels.%s.keyword", workloadIdKey): workload.workloadId,
		},
	})

	var nodes []map[string]interface{}
	for _, param := range job.Spec.Inputs {
		if param.Name == v1.ParameterNode {
			nodes = append(nodes, map[string]interface{}{
				"term": map[string]string{
					"kubernetes.host.keyword": param.Value,
				},
			})
		}
	}
	if len(nodes) > 0 {
		searchRequest.Query.Bool.Must = append(searchRequest.Query.Bool.Must, commonsearch.OpenSearchField{
			"bool": map[string]interface{}{
				"should": nodes,
			},
		})
	}

	return jsonutils.MarshalSilently(searchRequest)
}

// setOutput updates job status with the S3 presigned URL for log access.
func (r *DumpLogJobReconciler) setOutput(ctx context.Context, job *v1.OpsJob, logName string) error {
	var expireHour int32 = 3
	if commonconfig.GetS3ExpireDay() > 0 {
		expireHour = commonconfig.GetS3ExpireDay() * 24
	}
	endpoint, err := r.s3Client.GeneratePresignedURL(ctx, logName, expireHour)
	if err != nil {
		return err
	}

	outputs := []v1.Parameter{{Name: v1.ParameterEndpoint, Value: endpoint}}
	maxRetry := 3
	if err = backoff.ConflictRetry(func() error {
		err = r.setJobCompleted(ctx, job, v1.OpsJobSucceeded, "", outputs)
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) {
			r.Get(ctx, client.ObjectKey{Name: job.Name}, job)
		}
		return err
	}, maxRetry, time.Millisecond*100); err != nil {
		return err
	}
	return nil
}

// serializeSearchResponse converts OpenSearch response to formatted log string.
func serializeSearchResponse(data *commonsearch.OpenSearchLogResponse) string {
	var logBuffer strings.Builder
	for _, doc := range data.Hits.Hits {
		logBuffer.WriteString(doc.Source.Timestamp)
		logBuffer.WriteString(" ")
		logBuffer.WriteString(doc.Source.Kubernetes.Host)
		logBuffer.WriteString(" ")
		if doc.Source.Kubernetes.Labels.ReplicaType != "" && doc.Source.Kubernetes.Labels.ReplicaIndex != "" {
			logBuffer.WriteString(doc.Source.Kubernetes.Labels.ReplicaType + "-" + doc.Source.Kubernetes.Labels.ReplicaIndex)
			logBuffer.WriteString(" ")
		}
		logBuffer.WriteString(doc.Source.Kubernetes.Labels.DispatchCount)
		logBuffer.WriteString(" ")
		logBuffer.WriteString(doc.EffectiveMessage())
		logBuffer.WriteString("\n")
	}
	return logBuffer.String()
}

// buildLogName returns the key of the object a dump job writes: a file named after the workload, below the UID of the
// workload. Later dumps of the workload replace it, and a workload created again under the id has its own.
func buildLogName(workload *workloadInfo) string {
	return path.Join(workload.uid, workload.workloadId+".log")
}
