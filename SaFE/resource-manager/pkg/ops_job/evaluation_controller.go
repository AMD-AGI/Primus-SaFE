/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ops_job

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonjob "github.com/AMD-AIG-AIMA/SAFE/common/pkg/ops_job"
	commons3 "github.com/AMD-AIG-AIMA/SAFE/common/pkg/s3"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	// Default resource requirements for evaluation workload
	DefaultEvalCPU    = "16"
	DefaultEvalMemory = "96Gi"

	// evalModelKeyEnv and evalJudgeArgsEnv are the environment variables an evaluation takes its
	// credentials from: the API key of the model, and the arguments of the judge model when they
	// hold an API key.
	evalModelKeyEnv  = "EVAL_MODEL_API_KEY"
	evalJudgeArgsEnv = "EVAL_JUDGE_MODEL_ARGS"
	// evalSecretSuffix follows the job name in the name of the Secret that holds these variables.
	evalSecretSuffix = "-keys"
)

// EvaluationJobReconciler reconciles evaluation type OpsJobs.
type EvaluationJobReconciler struct {
	*OpsJobBaseReconciler
	dbClient dbclient.Interface
	s3Client commons3.Interface
	sync.RWMutex
}

// SetupEvaluationJobController initializes and registers the EvaluationJobReconciler with the controller manager.
func SetupEvaluationJobController(ctx context.Context, mgr manager.Manager) error {
	var dbClient dbclient.Interface
	if commonconfig.IsDBEnable() {
		dbClient = dbclient.NewClient()
		if dbClient == nil {
			klog.Warning("Failed to create database client for EvaluationJobController")
		}
	}

	var s3Client commons3.Interface
	if commonconfig.IsS3Enable() {
		var err error
		s3Client, err = commons3.NewClient(ctx, commons3.Option{ExpireDay: commonconfig.GetS3ExpireDay()})
		if err != nil {
			klog.ErrorS(err, "Failed to create S3 client for EvaluationJobController, report upload will be disabled")
		}
	}

	r := &EvaluationJobReconciler{
		OpsJobBaseReconciler: &OpsJobBaseReconciler{
			Client: mgr.GetClient(),
		},
		dbClient: dbClient,
		s3Client: s3Client,
	}

	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.OpsJob{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, onFirstPhaseChangedPredicate()))).
		Watches(&v1.Workload{}, r.handleWorkloadEvent()).
		Complete(r)
	if err != nil {
		return err
	}

	klog.Info("Setup EvaluationJobController successfully")
	return nil
}

// handleWorkloadEvent creates an event handler that watches Workload resource events.
func (r *EvaluationJobReconciler) handleWorkloadEvent() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, evt event.CreateEvent, q v1.RequestWorkQueue) {
			workload, ok := evt.Object.(*v1.Workload)
			if !ok || !isEvaluationWorkload(workload) {
				return
			}
			r.handleWorkloadEventImpl(ctx, workload)
		},
		UpdateFunc: func(ctx context.Context, evt event.UpdateEvent, q v1.RequestWorkQueue) {
			oldWorkload, ok1 := evt.ObjectOld.(*v1.Workload)
			newWorkload, ok2 := evt.ObjectNew.(*v1.Workload)
			if !ok1 || !ok2 || !isEvaluationWorkload(newWorkload) {
				return
			}
			if (!oldWorkload.IsEnd() && newWorkload.IsEnd()) ||
				(!oldWorkload.IsRunning() && newWorkload.IsRunning()) {
				r.handleWorkloadEventImpl(ctx, newWorkload)
			}
		},
	}
}

// isEvaluationWorkload checks if a workload is an evaluation job workload.
func isEvaluationWorkload(workload *v1.Workload) bool {
	return v1.GetOpsJobId(workload) != "" &&
		v1.GetOpsJobType(workload) == string(v1.OpsJobEvaluationType)
}

// Reconcile is the main control loop for EvaluationJob resources.
func (r *EvaluationJobReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	clearFuncs := []ClearFunc{r.cleanupJobRelatedInfo}
	return r.OpsJobBaseReconciler.Reconcile(ctx, req, r, clearFuncs...)
}

// cleanupJobRelatedInfo cleans up job-related resources.
func (r *EvaluationJobReconciler) cleanupJobRelatedInfo(ctx context.Context, job *v1.OpsJob) error {
	return commonjob.CleanupJobRelatedResource(ctx, r.Client, job.Name)
}

// observe the job status. Returns true if the expected state is met (no handling required), false otherwise.
func (r *EvaluationJobReconciler) observe(_ context.Context, job *v1.OpsJob) (bool, error) {
	return job.IsEnd(), nil
}

// filter determines if the job should be processed by this evaluation job reconciler.
func (r *EvaluationJobReconciler) filter(_ context.Context, job *v1.OpsJob) bool {
	return job.Spec.Type != v1.OpsJobEvaluationType
}

// handle processes the evaluation job by creating a corresponding workload.
func (r *EvaluationJobReconciler) handle(ctx context.Context, job *v1.OpsJob) (ctrlruntime.Result, error) {
	if job.Status.Phase == "" {
		originalJob := client.MergeFrom(job.DeepCopy())
		job.Status.Phase = v1.OpsJobPending
		if err := r.Status().Patch(ctx, job, originalJob); err != nil {
			return ctrlruntime.Result{}, err
		}
		// Update database status
		r.updateDBStatus(ctx, job, dbclient.EvaluationTaskStatusPending)
		return newRequeueAfterResult(job), nil
	}

	// Check if workload already exists
	workload := &v1.Workload{}
	if r.Get(ctx, client.ObjectKey{Name: job.Name}, workload) == nil {
		return ctrlruntime.Result{}, nil
	}

	// Generate and create workload
	var err error
	workload, err = r.generateEvaluationWorkload(ctx, job)
	if err != nil {
		klog.ErrorS(err, "failed to generate evaluation workload", "job", job.Name)
		return ctrlruntime.Result{}, err
	}
	secret, err := r.generateEvaluationSecret(job, workload.Spec.Workspace)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if secret != nil {
		if err = r.applyEvaluationSecret(ctx, job, secret); err != nil {
			klog.ErrorS(err, "failed to create evaluation secret", "job", job.Name)
			return ctrlruntime.Result{}, err
		}
		workload.Spec.Secrets = []v1.SecretEntity{{Id: secret.Name, Type: v1.SecretGeneral, AsEnv: true}}
	}

	if err = r.Create(ctx, workload); err != nil {
		return ctrlruntime.Result{}, client.IgnoreAlreadyExists(err)
	}

	klog.Infof("Created evaluation workload %s for job %s", workload.Name, job.Name)
	return ctrlruntime.Result{}, nil
}

// getParamValue safely extracts string value from Parameter
func getParamValue(param *v1.Parameter) string {
	if param == nil {
		return ""
	}
	return param.Value
}

// generateEvaluationWorkload generates an evaluation workload based on the job specification.
func (r *EvaluationJobReconciler) generateEvaluationWorkload(ctx context.Context, job *v1.OpsJob) (*v1.Workload, error) {
	// Extract parameters from job inputs
	taskId := getParamValue(job.GetParameter(v1.ParameterEvalTaskId))
	modelEndpoint := getParamValue(job.GetParameter(v1.ParameterModelEndpoint))
	modelName := getParamValue(job.GetParameter(v1.ParameterModelName))
	modelApiKey := getParamValue(job.GetParameter(v1.ParameterModelApiKey)) // API key for remote_api model
	benchmarksJSON := getParamValue(job.GetParameter(v1.ParameterEvalBenchmarks))
	workspace := getParamValue(job.GetParameter(v1.ParameterWorkspace))
	clusterId := getParamValue(job.GetParameter(v1.ParameterCluster))

	// Judge model parameters (optional, for LLM-as-Judge evaluation)
	judgeModel := getParamValue(job.GetParameter(v1.ParameterJudgeModel))
	judgeEndpoint := getParamValue(job.GetParameter(v1.ParameterJudgeEndpoint))
	judgeApiKey := getParamValue(job.GetParameter(v1.ParameterJudgeApiKey))

	// Concurrency parameter (default 32)
	concurrency := 32
	if concurrencyStr := getParamValue(job.GetParameter(v1.ParameterEvalConcurrency)); concurrencyStr != "" {
		if c, err := strconv.Atoi(concurrencyStr); err == nil && c > 0 {
			concurrency = c
		}
	}

	if taskId == "" {
		taskId = job.Labels[dbclient.EvaluationTaskIdLabel]
	}
	if clusterId == "" {
		clusterId = v1.GetClusterId(job)
	}

	// Generate S3 presigned PUT URL for report upload
	var s3PresignedPutURL, s3ReportKey string
	if r.s3Client != nil {
		s3ReportKey = fmt.Sprintf("evaluations/%s/report.json", taskId)
		var err error
		s3PresignedPutURL, err = r.s3Client.GeneratePresignedPutURL(ctx, s3ReportKey, 24) // 24 hours expiry
		if err != nil {
			klog.ErrorS(err, "Failed to generate S3 presigned PUT URL", "taskId", taskId)
		}
	}

	// Build evalscope command with upload script
	// Pass the OpsJob timeout to use as evalscope command timeout
	timeoutSecond := job.Spec.TimeoutSecond
	if timeoutSecond <= 0 {
		timeoutSecond = 7200 // Default 2 hours
	}
	entryPoint, err := r.buildEvalCommand(ctx, modelEndpoint, modelName, modelApiKey, benchmarksJSON, taskId, s3PresignedPutURL, judgeModel, judgeEndpoint, judgeApiKey, timeoutSecond, concurrency)
	if err != nil {
		return nil, fmt.Errorf("failed to build eval command: %w", err)
	}

	// Base64 encode the entry point
	encodedEntryPoint := base64.StdEncoding.EncodeToString([]byte(entryPoint))

	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: job.Name,
			Labels: map[string]string{
				v1.ClusterIdLabel:              clusterId,
				v1.UserIdLabel:                 v1.GetUserId(job),
				v1.OpsJobIdLabel:               job.Name,
				v1.OpsJobTypeLabel:             string(job.Spec.Type),
				v1.DisplayNameLabel:            v1.GetDisplayName(job),
				dbclient.EvaluationTaskIdLabel: taskId,
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation:          v1.GetUserName(job),
				v1.WorkloadScheduledAnnotation: timeutil.FormatRFC3339(time.Now().UTC()),
				v1.DescriptionAnnotation:       commonworkload.EvaluationDescription,
			},
		},
		Spec: v1.WorkloadSpec{
			EntryPoints: []string{encodedEntryPoint},
			GroupVersionKind: v1.GroupVersionKind{
				Version: common.DefaultVersion,
				Kind:    common.JobKind,
			},
			IsTolerateAll: job.Spec.IsTolerateAll,
			Priority:      common.LowPriorityInt,
			Workspace:     workspace,
			Images:        []string{commonconfig.GetEvalScopeImage()},
			Resources: []v1.WorkloadResource{
				{
					CPU:              DefaultEvalCPU,
					Memory:           DefaultEvalMemory,
					EphemeralStorage: "50Gi",
					Replica:          1,
				},
			},
		},
	}

	// Set workspace default
	if workload.Spec.Workspace == "" {
		workload.Spec.Workspace = corev1.NamespaceDefault
	}

	// Set timeout
	if job.Spec.TimeoutSecond > 0 {
		workload.Spec.Timeout = pointer.Int(job.Spec.TimeoutSecond)
	}

	// Set TTL
	if job.Spec.TTLSecondsAfterFinished > 0 {
		workload.Spec.TTLSecondsAfterFinished = pointer.Int(job.Spec.TTLSecondsAfterFinished)
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(job, workload, r.Client.Scheme()); err != nil {
		return nil, err
	}

	return workload, nil
}

// BenchmarkConfig represents benchmark configuration from API
type BenchmarkConfig struct {
	DatasetId       string `json:"datasetId"`
	DatasetName     string `json:"datasetName"`     // Dataset displayName, used as evalscope benchmark name
	DatasetLocalDir string `json:"datasetLocalDir"` // Full local path to dataset, e.g. /wekafs/datasets/math_500
	EvalType        string `json:"evalType"`
	Limit           int    `json:"limit,omitempty"`
}

// buildEvalCommand builds the evalscope command based on parameters
// Supports multiple datasets and judge model (LLM-as-Judge) evaluation mode
// timeoutSecond is the OpsJob timeout, used to limit each evalscope command execution time
// concurrency controls batch processing parallelism (default 32)
func (r *EvaluationJobReconciler) buildEvalCommand(ctx context.Context, modelEndpoint, modelName, modelApiKey, benchmarksJSON, taskId, s3PresignedPutURL, judgeModel, judgeEndpoint, judgeApiKey string, timeoutSecond int, concurrency int) (string, error) {
	// Parse benchmarks
	var benchmarks []BenchmarkConfig
	if err := json.Unmarshal([]byte(benchmarksJSON), &benchmarks); err != nil {
		return "", fmt.Errorf("failed to parse benchmarks: %w", err)
	}

	if len(benchmarks) == 0 {
		return "", fmt.Errorf("no benchmarks specified")
	}

	// Build dataset list and dataset directories from enriched benchmark config
	// DatasetName: evalscope benchmark name (e.g. math_500)
	// DatasetLocalDir: full local path to dataset (e.g. /wekafs/datasets/math_500)
	var datasetNames []string
	var datasetDirs []string
	for _, b := range benchmarks {
		name := b.DatasetName
		if name == "" {
			// Fallback to datasetId if DatasetName not set (shouldn't happen)
			name = b.DatasetId
		}
		datasetNames = append(datasetNames, name)

		// Use DatasetLocalDir if provided, otherwise fallback
		localDir := b.DatasetLocalDir
		if localDir == "" {
			// Fallback (shouldn't happen if apiserver enriches properly)
			localDir = fmt.Sprintf("/wekafs/datasets/%s", name)
		}
		datasetDirs = append(datasetDirs, localDir)
	}

	// Output directory (for report)
	outputDir := fmt.Sprintf("/outputs/%s", taskId)

	// Pre-flight health check: verify model endpoint is reachable before starting evaluation
	healthCheck := fmt.Sprintf(`
echo "Pre-flight check: verifying model endpoint..."
if ! curl -s -m 10 %s > /dev/null 2>&1; then
  echo %s > /dev/termination-log
  exit 1
fi
echo "Model endpoint verified successfully"
`, shellQuote(modelEndpoint+"/models"), shellQuote("Model endpoint "+modelEndpoint+" not reachable"))

	// evalscope --datasets does NOT support comma-separated multiple datasets
	// We must run evalscope separately for each dataset
	var commands []string
	for i, benchmark := range benchmarks {
		var singleOutputDir string
		if len(benchmarks) == 1 {
			// Single dataset - use the base output dir
			singleOutputDir = outputDir
		} else {
			// Multiple datasets - use subdirectory for each dataset
			singleOutputDir = fmt.Sprintf("%s/%s", outputDir, datasetNames[i])
		}
		evalArgs := r.buildSingleEvalCommand(modelEndpoint, modelName, modelApiKey, datasetNames[i], datasetDirs[i], benchmark.Limit, singleOutputDir, judgeModel, judgeEndpoint, judgeApiKey, timeoutSecond, concurrency)
		commands = append(commands, strings.Join(evalArgs, " "))
	}

	// Join commands with && for sequential execution, prepend health check
	evalCommand := healthCheck + strings.Join(commands, " && ")

	// If S3 presigned URL is provided, add upload script after evalscope
	if s3PresignedPutURL != "" {
		uploadScript := r.buildReportUploadScript(outputDir, s3PresignedPutURL)
		evalCommand = fmt.Sprintf("%s && %s", evalCommand, uploadScript)
	}

	return evalCommand, nil
}

// buildSingleEvalCommand builds evalscope command arguments for a single evaluation run
// Each evalscope command is wrapped with a timeout to prevent infinite hanging
// concurrency controls --eval-batch-size, generation_config.batch_size, and --judge-worker-num
func (r *EvaluationJobReconciler) buildSingleEvalCommand(modelEndpoint, modelName, modelApiKey string, datasetName string, datasetDir string, limit int, outputDir, judgeModel, judgeEndpoint, judgeApiKey string, timeoutSecond int, concurrency int) []string {
	var evalArgs []string
	// Wrap with timeout to prevent infinite hanging on connection errors
	// Uses the OpsJob timeout value passed from API (default 7200 seconds = 2 hours)
	evalArgs = append(evalArgs, "timeout", fmt.Sprintf("%d", timeoutSecond), "evalscope", "eval")

	// Model configuration
	evalArgs = append(evalArgs, "--model", shellQuote(modelName))

	// API endpoint for remote/local inference
	if modelEndpoint != "" {
		evalArgs = append(evalArgs, "--api-url", shellQuote(modelEndpoint))
	}

	// API key for remote_api model (required for external APIs like OpenAI, SiliconFlow, etc.),
	// expanded by the shell from the Secret of the job
	if modelApiKey != "" {
		evalArgs = append(evalArgs, "--api-key", `"$`+evalModelKeyEnv+`"`)
	}

	// Dataset (single benchmark name)
	evalArgs = append(evalArgs, "--datasets", shellQuote(datasetName))

	// Dataset directory (parent directory containing dataset folders)
	if datasetDir != "" {
		// Extract parent directory for evalscope --dataset-dir
		parentDir := extractParentDir(datasetDir)
		evalArgs = append(evalArgs, "--dataset-dir", shellQuote(parentDir))
	}

	// Limit (sample count)
	if limit > 0 {
		evalArgs = append(evalArgs, "--limit", fmt.Sprintf("%d", limit))
	}

	// Concurrency settings:
	// --eval-batch-size: Number of samples to process concurrently
	// --generation-config batch_size: Batch size for model inference
	// --stream: Use streaming output, reduces timeout risk
	evalArgs = append(evalArgs, "--eval-batch-size", fmt.Sprintf("%d", concurrency))
	evalArgs = append(evalArgs, "--stream")

	// Generation config with batch_size and max_tokens
	// batch_size: controls inference parallelism
	// max_tokens: 2048 (official default) for balanced speed and quality
	evalArgs = append(evalArgs, "--generation-config", fmt.Sprintf(`'{"batch_size": %d, "max_tokens": 2048}'`, concurrency))

	// Judge model configuration (for LLM-as-Judge evaluation mode)
	// evalscope uses --judge-model-args with JSON format:
	// --judge-model-args '{"model_id": "xxx", "api_url": "xxx", "api_key": "xxx"}'
	// Arguments that hold an API key are expanded by the shell from the Secret of the job.
	if judgeModel != "" {
		judgeArgs := `"$` + evalJudgeArgsEnv + `"`
		if judgeApiKey == "" {
			judgeArgs = shellQuote(judgeModelArgs(judgeModel, judgeEndpoint, ""))
		}
		evalArgs = append(evalArgs, "--judge-model-args", judgeArgs)
		// Judge worker parallelism (only for judge mode)
		evalArgs = append(evalArgs, "--judge-worker-num", fmt.Sprintf("%d", concurrency))
	}

	// Output directory (for report)
	evalArgs = append(evalArgs, "--work-dir", shellQuote(outputDir))

	return evalArgs
}

// shellQuote returns s as one single-quoted shell word, with embedded single quotes escaped. Every
// name, address and path of an evaluation goes into its command through it: the shell that runs the
// command holds the API keys.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// judgeModelArgs returns the --judge-model-args of evalscope as JSON.
func judgeModelArgs(model, endpoint, apiKey string) string {
	args := map[string]string{"model_id": model}
	if endpoint != "" {
		args["api_url"] = endpoint
	}
	if apiKey != "" {
		args["api_key"] = apiKey
	}
	return string(jsonutils.MarshalSilently(args))
}

// evalSecretName returns the name of the Secret of an evaluation job. The volume of the Secret has
// the same name, so it fits into MaxNameLength: a longer job name is cut in the middle and keeps
// its generated end.
func evalSecretName(jobName string) string {
	if len(jobName)+len(evalSecretSuffix) <= commonutils.MaxNameLength {
		return jobName + evalSecretSuffix
	}
	// The generated end is what a name has beyond MaxGeneratedNameLength.
	end := jobName[len(jobName)-(commonutils.MaxNameLength-commonutils.MaxGeneratedNameLength):]
	start := jobName[:commonutils.MaxGeneratedNameLength-len(evalSecretSuffix)]
	return strings.TrimRight(start, "-.") + end + evalSecretSuffix
}

// generateEvaluationSecret returns the Secret that holds the credentials of an evaluation job as
// environment variables, or nil when the job has none. The workspace of the workload gets a copy.
// It is deleted with the job, and names no user: the owner of a Secret may read its values.
func (r *EvaluationJobReconciler) generateEvaluationSecret(job *v1.OpsJob, workspace string) (*corev1.Secret, error) {
	data := map[string][]byte{}
	if key := getParamValue(job.GetParameter(v1.ParameterModelApiKey)); key != "" {
		data[evalModelKeyEnv] = []byte(key)
	}
	judgeModel := getParamValue(job.GetParameter(v1.ParameterJudgeModel))
	if key := getParamValue(job.GetParameter(v1.ParameterJudgeApiKey)); key != "" && judgeModel != "" {
		data[evalJudgeArgsEnv] = []byte(judgeModelArgs(judgeModel, getParamValue(job.GetParameter(v1.ParameterJudgeEndpoint)), key))
	}
	if len(data) == 0 {
		return nil, nil
	}
	name := evalSecretName(job.Name)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel:  string(v1.SecretGeneral),
				v1.DisplayNameLabel: name,
				v1.OpsJobIdLabel:    job.Name,
			},
			Annotations: map[string]string{
				v1.WorkspaceIdsAnnotation: string(jsonutils.MarshalSilently([]string{workspace})),
			},
			Finalizers: []string{v1.SecretFinalizer},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := controllerutil.SetControllerReference(job, secret, r.Client.Scheme()); err != nil {
		return nil, err
	}
	return secret, nil
}

// applyEvaluationSecret creates the Secret of an evaluation job. One that exists already is brought
// to the wanted data when the job controls it; any other is an error that fails the job.
func (r *EvaluationJobReconciler) applyEvaluationSecret(ctx context.Context, job *v1.OpsJob, secret *corev1.Secret) error {
	err := r.Create(ctx, secret)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	existing := &corev1.Secret{}
	if err = r.Get(ctx, client.ObjectKeyFromObject(secret), existing); err != nil {
		// A cache that does not show the Secret yet is not a missing Secret, which fails the job.
		return fmt.Errorf("failed to read the existing secret %s: %v", secret.Name, err)
	}
	if !metav1.IsControlledBy(existing, job) {
		return commonerrors.NewBadRequest(fmt.Sprintf("the secret %s exists and does not belong to the job", secret.Name))
	}
	if maps.EqualFunc(existing.Data, secret.Data, bytes.Equal) {
		return nil
	}
	existing.Data = secret.Data
	return r.Update(ctx, existing)
}

// extractParentDir extracts the parent directory from a path
// e.g., /wekafs/datasets/math_500 -> /wekafs/datasets
func extractParentDir(path string) string {
	// Remove trailing slash if present
	path = strings.TrimSuffix(path, "/")
	// Find last slash
	lastSlash := strings.LastIndex(path, "/")
	if lastSlash > 0 {
		return path[:lastSlash]
	} else if lastSlash == 0 {
		// For paths like "/root", return "" (no meaningful parent to mount)
		return ""
	}
	return path
}

// buildReportUploadScript builds a bash command to upload evaluation report to S3
// For multiple datasets, it merges all reports into a single combined report using jq
func (r *EvaluationJobReconciler) buildReportUploadScript(outputDir, presignedURL string) string {
	// Shell script using jq to find, merge (if multiple), and upload reports
	// Requires jq to be installed in the evalscope image
	script := fmt.Sprintf(`
REPORTS=$(find %s -path "*/reports/*" -name "*.json" 2>/dev/null)
if [ -z "$REPORTS" ]; then
  REPORTS=$(find %s -name "*.json" 2>/dev/null)
fi

if [ -z "$REPORTS" ]; then
  ERROR_MSG="No report files found in output directory"
  echo "$ERROR_MSG"
  echo "$ERROR_MSG" > /dev/termination-log
  exit 1
fi

REPORT_COUNT=$(echo "$REPORTS" | wc -l)
echo "Found $REPORT_COUNT report(s)"

if [ "$REPORT_COUNT" -eq 1 ]; then
  REPORT_FILE="$REPORTS"
else
  # Merge multiple reports using jq
  REPORT_FILE=%s
  echo $REPORTS | xargs jq -s '{datasets: ., summary: {total_datasets: length, average_score: ([.[].score // 0] | add / length)}}' > "$REPORT_FILE"
  if [ $? -ne 0 ]; then
    ERROR_MSG="Failed to merge report files with jq"
    echo "$ERROR_MSG"
    echo "$ERROR_MSG" > /dev/termination-log
    exit 1
  fi
  echo "Created combined report: $REPORT_FILE"
fi

echo "Uploading report: $REPORT_FILE"
if ! curl -s -X PUT -T "$REPORT_FILE" -H "Content-Type: application/json" %s; then
  ERROR_MSG="Failed to upload report to S3"
  echo "$ERROR_MSG"
  echo "$ERROR_MSG" > /dev/termination-log
  exit 1
fi
echo "Report uploaded successfully"
`, shellQuote(outputDir), shellQuote(outputDir), shellQuote(outputDir+"/combined_report.json"), shellQuote(presignedURL))

	return script
}

// handleWorkloadEventImpl handles workload events and updates job/database status
func (r *EvaluationJobReconciler) handleWorkloadEventImpl(ctx context.Context, workload *v1.Workload) {
	// Use base reconciler's implementation to update OpsJob status
	r.OpsJobBaseReconciler.handleWorkloadEventImpl(ctx, workload)

	// Additionally update database status
	taskId := workload.Labels[dbclient.EvaluationTaskIdLabel]
	if taskId == "" || r.dbClient == nil {
		return
	}

	var status dbclient.EvaluationTaskStatus

	switch {
	case workload.IsEnd():
		if workload.Status.Phase == v1.WorkloadSucceeded {
			status = dbclient.EvaluationTaskStatusSucceeded
			// Try to get report path
			r.updateReportPath(ctx, taskId, workload)
		} else {
			// Check if task was already cancelled (by Stop API) before marking as Failed
			// This prevents the controller from overwriting the Cancelled status
			existingTask, err := r.dbClient.GetEvaluationTask(ctx, taskId)
			if err == nil && existingTask.Status == dbclient.EvaluationTaskStatusCancelled {
				klog.InfoS("task already cancelled, skipping failed status update", "taskId", taskId)
				return
			}
			status = dbclient.EvaluationTaskStatusFailed
			message := r.getWorkloadCompletionMessage(ctx, workload)
			if err = r.dbClient.SetEvaluationTaskFailed(ctx, taskId, message); err != nil {
				klog.ErrorS(err, "failed to set evaluation task failed", "taskId", taskId)
			}
			return
		}
	case workload.IsRunning():
		status = dbclient.EvaluationTaskStatusRunning
		// Update start time
		if err := r.dbClient.UpdateEvaluationTaskStartTime(ctx, taskId); err != nil {
			klog.ErrorS(err, "failed to update evaluation task start time", "taskId", taskId)
		}
	default:
		status = dbclient.EvaluationTaskStatusPending
	}

	r.updateDBStatus(ctx, workload, status)
}

// updateDBStatus updates the evaluation task status in database
func (r *EvaluationJobReconciler) updateDBStatus(ctx context.Context, obj client.Object, status dbclient.EvaluationTaskStatus) {
	if r.dbClient == nil {
		return
	}

	var taskId string
	switch o := obj.(type) {
	case *v1.OpsJob:
		taskId = o.Labels[dbclient.EvaluationTaskIdLabel]
	case *v1.Workload:
		taskId = o.Labels[dbclient.EvaluationTaskIdLabel]
	}

	if taskId == "" {
		return
	}

	if err := r.dbClient.UpdateEvaluationTaskStatus(ctx, taskId, status); err != nil {
		klog.ErrorS(err, "failed to update evaluation task status",
			"taskId", taskId,
			"status", status)
	}
}

// updateReportPath tries to extract report path from workload and update database
func (r *EvaluationJobReconciler) updateReportPath(ctx context.Context, taskId string, workload *v1.Workload) {
	if r.dbClient == nil {
		return
	}

	// S3 key for the evaluation report (same format as in generateEvaluationWorkload)
	s3Key := fmt.Sprintf("evaluations/%s/report.json", taskId)

	// Pass "{}" for empty result_summary since the field is JSONB type
	if err := r.dbClient.UpdateEvaluationTaskResult(ctx, taskId, "{}", s3Key); err != nil {
		klog.ErrorS(err, "failed to update evaluation task result",
			"taskId", taskId,
			"s3Key", s3Key)
	}
}
