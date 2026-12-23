/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/google/uuid"
	"github.com/lib/pq"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	modelprewarm "github.com/AMD-AIG-AIMA/SAFE/common/pkg/model_prewarm"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	commonjob "github.com/AMD-AIG-AIMA/SAFE/common/pkg/ops_job"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	commonworkspace "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workspace"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// CreateOpsJob handles the creation of a new ops job resource.
// It parses the request, generates the appropriate job type, and creates it in the system.
// Returns the created job ID on success.
func (h *Handler) CreateOpsJob(c *gin.Context) {
	handle(c, h.createOpsJob)
}

// ListOpsJob handles listing ops job resources with filtering and pagination.
// It queries the database for ops jobs based on provided query parameters.
// Returns a list of ops jobs matching the criteria.
func (h *Handler) ListOpsJob(c *gin.Context) {
	handle(c, h.listOpsJob)
}

// GetOpsJob retrieves detailed information about a specific ops job.
// It queries the database for the specified job and returns its complete information.
// Returns an error if the job is not found.
func (h *Handler) GetOpsJob(c *gin.Context) {
	handle(c, h.getOpsJob)
}

// DeleteOpsJob handles deletion of an ops job resource.
// It removes the job from both the k8s cluster and database (if enabled),
// and cleans up any related job resource.
func (h *Handler) DeleteOpsJob(c *gin.Context) {
	handle(c, h.deleteOpsJob)
}

// StopOpsJob handles stopping an ops job resource.
// It removes the job from the k8s cluster and cleans up related job information.
func (h *Handler) StopOpsJob(c *gin.Context) {
	handle(c, h.stopOpsJob)
}

// createOpsJob implements the ops job creation logic.
// It determines the job type, generates the appropriate job object,
// and persists it in the system.
func (h *Handler) createOpsJob(c *gin.Context) (interface{}, error) {
	req, body, err := parseCreateOpsJobRequest(c)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	var job *v1.OpsJob
	switch req.Type {
	case v1.OpsJobAddonType:
		job, err = h.generateAddonJob(c, body)
	case v1.OpsJobPreflightType:
		job, err = h.generatePreflightJob(c, body)
	case v1.OpsJobDumpLogType:
		job, err = h.generateDumpLogJob(c, body)
	case v1.OpsJobRebootType:
		job, err = h.generateRebootJob(c, body)
	case v1.OpsJobExportImageType:
		job, err = h.generateExportImageJob(c, body)
	case v1.OpsJobPrewarmType:
		job, err = h.generatePrewarmImageJob(c, body)
	case v1.OpsJobModelPrewarmType:
		job, err = h.generateModelPrewarmJob(c, body)
	case v1.OpsJobDownloadType:
		job, err = h.generateDownloadJob(c, body)
	case v1.OpsJobEvaluationType:
		job, err = h.generateEvaluationJob(c, body)

	default:
		err = fmt.Errorf("unsupported ops job type(%s)", req.Type)
	}
	if err != nil || job == nil {
		return nil, err
	}

	if err = h.Create(ctx, job); err != nil {
		klog.ErrorS(err, "failed to create ops job")
		// Rollback: delete evaluation_task record if OpsJob creation failed
		if req.Type == v1.OpsJobEvaluationType {
			if taskId := getParamValue(job.Spec.Inputs, v1.ParameterEvalTaskId); taskId != "" {
				if delErr := h.dbClient.SetEvaluationTaskDeleted(ctx, taskId); delErr != nil {
					klog.ErrorS(delErr, "failed to rollback evaluation task after OpsJob creation failed", "taskId", taskId)
				} else {
					klog.InfoS("rolled back evaluation task after OpsJob creation failed", "taskId", taskId)
				}
			}
		}
		return nil, err
	}
	klog.Infof("create ops job: %s, type: %s, params: %v, user: %s",
		job.Name, job.Spec.Type, withoutCredentials(job.Spec.Inputs), c.GetString(common.UserName))
	return &view.CreateOpsJobResponse{JobId: job.Name}, nil
}

// listOpsJob implements the ops job listing logic.
// It checks if database functionality is enabled, parses query parameters,
// executes database queries, and formats the response.
func (h *Handler) listOpsJob(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	query, err := h.parseListOpsJobQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		return nil, err
	}
	if err = h.authListOpsJob(c, query); err != nil {
		return nil, err
	}

	dbSql, orderBy := cvtToListOpsJobSql(query)
	jobs, err := h.dbClient.SelectJobs(c.Request.Context(), dbSql, orderBy, query.Limit, query.Offset)
	if err != nil {
		return nil, err
	}
	count, err := h.dbClient.CountJobs(c.Request.Context(), dbSql)
	if err != nil {
		return nil, err
	}
	result := &view.ListOpsJobResponse{
		TotalCount: count,
	}
	for _, job := range jobs {
		result.Items = append(result.Items, cvtToOpsJobResponseItem(job))
	}
	return result, nil
}

// getOpsJob implements the logic for retrieving a single ops job's detailed information
// Returns an error if the job is not found or database is not enabled.
func (h *Handler) getOpsJob(c *gin.Context) (interface{}, error) {
	opsJob, err := h.getOpsJobFromDB(c)
	if err != nil {
		return nil, err
	}
	workspaceId := dbutils.ParseNullString(opsJob.Workspace)
	if err = h.authGetOpsJob(c, workspaceId, opsJob.Type, dbutils.ParseNullString(opsJob.UserId)); err != nil {
		return nil, err
	}
	return cvtToGetOpsJobResponse(opsJob), nil
}

// getOpsJobFromDB queries the database for the specified job
// Returns an error if the job is not found or database is not enabled.
func (h *Handler) getOpsJobFromDB(c *gin.Context) (*dbclient.OpsJob, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	dbSql, err := h.cvtToGetOpsJobSql(c)
	if err != nil {
		return nil, err
	}
	jobs, err := h.dbClient.SelectJobs(c.Request.Context(), dbSql, []string{}, 1, 0)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, commonerrors.NewNotFoundWithMessage("the opsjob is not found")
	}
	return jobs[0], nil
}

// deleteOpsJob implements ops job deletion logic.
// It removes the job from the k8s cluster, marks it as deleted in the database (if enabled),
// and cleans up any related job information.
func (h *Handler) deleteOpsJob(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	name := c.GetString(common.Name)
	isFound, err := h.deleteAdminOpsJob(c, name)
	if err != nil {
		return nil, err
	}
	if commonconfig.IsDBEnable() {
		opsJob, err := h.getOpsJobFromDB(c)
		if err != nil {
			if !commonerrors.IsNotFound(err) {
				return nil, err
			}
		} else {
			if err = h.accessController.Authorize(authority.AccessInput{
				Context:       c.Request.Context(),
				ResourceKind:  v1.OpsJobKind,
				ResourceOwner: dbutils.ParseNullString(opsJob.UserId),
				Verb:          v1.DeleteVerb,
				User:          requestUser,
			}); err != nil {
				return nil, err
			}
			if err = h.dbClient.SetOpsJobDeleted(c.Request.Context(), name); err != nil {
				return nil, err
			}
			isFound = true
		}
	}
	if !isFound {
		return nil, commonerrors.NewNotFoundWithMessage("the opsjob is not found")
	}

	if err = commonjob.CleanupJobRelatedResource(c.Request.Context(), h.Client, name); err != nil {
		klog.ErrorS(err, "failed to cleanup ops job labels")
	}
	klog.Infof("delete opsJob %s", name)
	return nil, nil
}

// stopOpsJob implements ops job stopping logic.
// It removes the job from the k8s cluster and cleans up related job resource.
func (h *Handler) stopOpsJob(c *gin.Context) (interface{}, error) {
	name := c.GetString(common.Name)
	isFound, err := h.deleteAdminOpsJob(c, name)
	if err != nil {
		return nil, err
	}
	if !isFound {
		return nil, commonerrors.NewNotFoundWithMessage("the opsjob is not found")
	}
	if err = commonjob.CleanupJobRelatedResource(c.Request.Context(), h.Client, name); err != nil {
		klog.ErrorS(err, "failed to cleanup ops job labels")
	}
	klog.Infof("stop opsJob %s", name)
	return nil, nil
}

// deleteAdminOpsJob removes an ops job resource from the k8s cluster.
// It performs authorization checks, retrieves the job, and deletes it from the cluster.
// Returns true if the job was found and deleted, false if not found.
func (h *Handler) deleteAdminOpsJob(c *gin.Context, opsJobId string) (bool, error) {
	if opsJobId == "" {
		return false, commonerrors.NewBadRequest("the opsJobId is empty")
	}
	ctx := c.Request.Context()
	opsJob := &v1.OpsJob{}
	err := h.Get(ctx, client.ObjectKey{Name: opsJobId}, opsJob)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}

	if err = h.accessController.Authorize(authority.AccessInput{
		Context:  ctx,
		Resource: opsJob,
		Verb:     v1.DeleteVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
		return false, err
	}
	if err = h.Delete(ctx, opsJob); err != nil {
		return false, err
	}
	return true, nil
}

// generateAddonJob creates an addon-type ops job.
// It authorizes the request, parses addon-specific parameters,
// and generates a job object with appropriate annotations.
func (h *Handler) generateAddonJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	req := &view.CreateAddonRequest{}
	if err = jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}
	job := genDefaultOpsJob(&req.BaseOpsJobRequest, requestUser)
	job.Spec.ExcludedNodes = req.ExcludedNodes
	if _, err = h.generateOpsJobNodesInput(c.Request.Context(), job); err != nil {
		return nil, err
	}

	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.AddOnTemplateKind,
		Verb:         v1.CreateVerb,
		Workspaces:   []string{v1.GetWorkspaceId(job)},
		User:         requestUser,
	}); err != nil {
		return nil, err
	}

	if req.BatchCount <= 0 {
		req.BatchCount = 1
	}
	if req.AvailableRatio == nil || *req.AvailableRatio <= 0 {
		req.AvailableRatio = pointer.Float64(1.0)
	}

	v1.SetAnnotation(job, v1.OpsJobBatchCountAnnotation, strconv.Itoa(req.BatchCount))
	v1.SetAnnotation(job, v1.OpsJobAvailRatioAnnotation,
		strconv.FormatFloat(*req.AvailableRatio, 'f', -1, 64))

	return job, nil
}

// generatePreflightJob creates a preflight-type ops job.
// It generates a job object with resource, image, and entrypoint specifications, and authorizes
// both the preflight job and, because the job runs privileged, a privileged workload in its
// workspace.
func (h *Handler) generatePreflightJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	req := &view.CreatePreflightRequest{}
	if err := jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}

	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	job := genDefaultOpsJob(&req.BaseOpsJobRequest, requestUser)
	job.Spec.Resource = req.Resource
	job.Spec.Image = req.Image
	job.Spec.EntryPoint = req.EntryPoint
	job.Spec.Env = req.Env
	job.Spec.IsTolerateAll = req.IsTolerateAll
	job.Spec.ExcludedNodes = req.ExcludedNodes
	job.Spec.Hostpath = req.Hostpath
	if req.WorkspaceId != "" {
		v1.SetLabel(job, v1.WorkspaceIdLabel, req.WorkspaceId)
	}
	if err = h.generatePreflightNodesInput(c.Request.Context(), job, req); err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: authority.PreflightKind,
		Verb:         v1.CreateVerb,
		Workspaces:   []string{v1.GetWorkspaceId(job)},
		User:         requestUser,
	}); err != nil {
		return nil, err
	}
	// The job runs the caller's image and entry point as a privileged container on each of its
	// nodes, with the host's PID and IPC namespaces and the host paths it names (see the preflight
	// controller and the dispatcher). That is what a privileged workload is, so it takes the same
	// grant a privileged workload in this workspace takes.
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: authority.WorkloadPrivilegedKind,
		Verb:         v1.CreateVerb,
		Workspaces:   []string{v1.GetWorkspaceId(job)},
		User:         requestUser,
	}); err != nil {
		return nil, err
	}
	return job, nil
}

// generateDumpLogJob creates a dump log-type ops job.
// It checks if logging and S3 functionality are enabled, authorizes the request,
// validates workload access, and generates a job object with appropriate labels.
func (h *Handler) generateDumpLogJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	if !commonconfig.IsOpenSearchEnable() {
		return nil, commonerrors.NewInternalError("The logging function is not enabled")
	}
	if !commonconfig.IsS3Enable() {
		return nil, commonerrors.NewInternalError("The s3 function is not enabled")
	}

	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	req := &view.CreateDumplogRequest{}
	if err = jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}
	job := genDefaultOpsJob(&req.BaseOpsJobRequest, requestUser)

	workloadParam := job.GetParameter(v1.ParameterWorkload)
	if workloadParam == nil {
		return nil, commonerrors.NewBadRequest(
			fmt.Sprintf("%s must be specified in the job.", v1.ParameterWorkload))
	}
	job.Name = workloadParam.Value
	v1.SetLabel(job, v1.DisplayNameLabel, commonutils.GetBaseFromName(workloadParam.Value))

	workload, err := h.getWorkloadForAuth(c.Request.Context(), workloadParam.Value)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    c.Request.Context(),
		Resource:   workload,
		Verb:       v1.GetVerb,
		Workspaces: []string{workload.Spec.Workspace},
		User:       requestUser,
	}); err != nil {
		return nil, err
	}
	v1.SetLabel(job, v1.WorkspaceIdLabel, workload.Spec.Workspace)
	return job, nil
}

// generateRebootJob create a reboot-type ops job.
func (h *Handler) generateRebootJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.NodeKind,
		Verb:         v1.UpdateVerb,
		User:         requestUser,
	}); err != nil {
		return nil, err
	}

	req := &view.BaseOpsJobRequest{}
	if err = jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}

	return genDefaultOpsJob(req, requestUser), nil
}

// exportImageWorkloadIdParam is the other name an export request may give its workload by.
const exportImageWorkloadIdParam = "workloadId"

// isExportImageParam reports whether a request parameter is one of names as the job will
// carry it. The OpsJob webhook rewrites every input name with stringutil.NormalizeName
// before the controller reads it, so "Image", " IMAGE " and "image" all reach the
// controller as "image"; comparing the raw name would let such a variant past this
// handler and be read as the one it set.
func isExportImageParam(name string, names ...string) bool {
	normalized := stringutil.NormalizeName(name)
	for _, n := range names {
		if normalized == stringutil.NormalizeName(n) {
			return true
		}
	}
	return false
}

// generateExportImageJob creates an export-image-type ops job.
// It parses the workload ID from request body, retrieves workload information,
// and generates a job object to export the workload image to Harbor.
func (h *Handler) generateExportImageJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	// Parse request to get workload ID
	req := &view.BaseOpsJobRequest{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, commonerrors.NewBadRequest("failed to parse request body: " + err.Error())
	}

	// Extract workload ID from inputs. The workload authorized here must be the one the
	// controller saves, and the controller reads only "workload": every name the request
	// may give it by has to agree, or a second parameter would pick another workload. An
	// empty value names no workload.
	var workloadId string
	for _, param := range req.Inputs {
		if param.Value == "" || !isExportImageParam(param.Name, v1.ParameterWorkload, exportImageWorkloadIdParam) {
			continue
		}
		if workloadId != "" && param.Value != workloadId {
			return nil, commonerrors.NewBadRequest("the inputs name more than one workload")
		}
		workloadId = param.Value
	}
	if workloadId == "" {
		return nil, commonerrors.NewBadRequest("workload ID is required in inputs")
	}

	// Get workload information for authorization
	ctx := c.Request.Context()
	workload, err := h.getWorkloadForAuth(ctx, workloadId)
	if err != nil {
		return nil, err
	}

	// Saving a workload's container publishes everything in it, so it takes the right to
	// change the workload (its owner, or someone granted update), not merely to see it.
	if err = h.authWorkloadAction(c, workload, v1.UpdateVerb, v1.WorkloadKind, requestUser, nil); err != nil {
		return nil, err
	}

	// Get full workload to access image field
	adminWorkload, err := h.getAdminWorkload(ctx, workloadId)
	if err != nil {
		return nil, err
	}

	// Validate workload has image
	if len(adminWorkload.Spec.Images) == 0 {
		return nil, commonerrors.NewBadRequest("workload image is empty")
	}

	// Build BaseOpsJobRequest for genDefaultOpsJob
	jobName := fmt.Sprintf("custom-%s", workloadId)

	// The workload and image parameters are the ones authorized and read here, never the
	// request's; the user's other inputs (label, etc.) are kept.
	newInputs := make([]v1.Parameter, 0, len(req.Inputs)+2)
	newInputs = append(newInputs, v1.Parameter{Name: v1.ParameterWorkload, Value: workloadId})
	for _, param := range req.Inputs {
		if isExportImageParam(param.Name, v1.ParameterWorkload, exportImageWorkloadIdParam, v1.ParameterImage) {
			continue
		}
		newInputs = append(newInputs, param)
	}
	newInputs = append(newInputs, v1.Parameter{Name: v1.ParameterImage, Value: adminWorkload.Spec.Images[0]})

	// An export has its own default timeout: it may take hours, unlike other ops jobs.
	timeoutSecond := req.TimeoutSecond
	if timeoutSecond <= 0 {
		timeoutSecond = commonconfig.GetExportImageTimeoutSecond()
	}
	jobReq := &view.BaseOpsJobRequest{
		Name:                    jobName,
		Type:                    v1.OpsJobExportImageType,
		Inputs:                  newInputs, // Use merged inputs
		TimeoutSecond:           timeoutSecond,
		TTLSecondsAfterFinished: commonconfig.GetOpsJobTTLSecond(),
	}

	// Generate base OpsJob using genDefaultOpsJob
	job := genDefaultOpsJob(jobReq, requestUser)

	// Add export-image specific labels
	job.Labels[v1.WorkloadIdLabel] = workloadId
	job.Labels[v1.WorkspaceIdLabel] = adminWorkload.Spec.Workspace

	return job, nil
}

// generatePrewarmImageJob creates a prewarm-type ops job.
// It parses the workload ID from request body, retrieves workload information,
// and generates a job object to prewarm the workload image on cluster nodes.
func (h *Handler) generatePrewarmImageJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	// Parse request to get workload ID
	req := &view.BaseOpsJobRequest{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, commonerrors.NewBadRequest("failed to parse request body: " + err.Error())
	}

	// Extract image and workspace from inputs
	var image, workspace string
	for i, param := range req.Inputs {
		if param.Name == v1.ParameterImage {
			image = strings.TrimSpace(param.Value)
			req.Inputs[i].Value = image
		}
		if param.Name == v1.ParameterWorkspace {
			workspace = strings.TrimSpace(param.Value)
			req.Inputs[i].Value = workspace
		}
	}
	if image == "" {
		return nil, commonerrors.NewBadRequest("image is required in inputs")
	}
	if workspace == "" {
		return nil, commonerrors.NewBadRequest("workspace is required in inputs")
	}

	// Get workspace information to retrieve cluster id
	ctx := c.Request.Context()
	workspaceObj, err := h.getAdminWorkspace(ctx, workspace)
	if err != nil {
		return nil, commonerrors.NewBadRequest("failed to get workspace: " + err.Error())
	}

	// Check authorization
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   workspaceObj,
		Verb:       v1.GetVerb,
		User:       requestUser,
		Workspaces: []string{workspace},
	}); err != nil {
		return nil, err
	}

	jobName := fmt.Sprintf("prewarm-%s", time.Now().Format("200601021504"))

	// Build BaseOpsJobRequest for prewarm job
	jobReq := &view.BaseOpsJobRequest{
		Name:                    jobName,
		Type:                    v1.OpsJobPrewarmType,
		Inputs:                  req.Inputs,
		TimeoutSecond:           commonconfig.GetOpsJobTimeoutSecond(),
		TTLSecondsAfterFinished: commonconfig.GetOpsJobTTLSecond(),
	}

	// Generate base OpsJob using genDefaultOpsJob
	job := genDefaultOpsJob(jobReq, requestUser)

	// Add workspace and cluster labels for statistics and tracking
	job.Labels[v1.WorkspaceIdLabel] = workspace
	job.Labels[v1.ClusterIdLabel] = workspaceObj.Spec.Cluster

	return job, nil
}

// generateModelPrewarmJob creates a model-prewarm-type ops job.
func (h *Handler) generateModelPrewarmJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	req := &view.CreateModelPrewarmRequest{}
	if err := jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}

	modelPath := ""
	glob := modelprewarm.DefaultGlob
	parallelism := modelprewarm.DefaultParallelism
	for i, param := range req.Inputs {
		switch param.Name {
		case v1.ParameterModelPath:
			modelPath = strings.TrimSpace(param.Value)
			req.Inputs[i].Value = modelPath
		case v1.ParameterModelGlob:
			glob = strings.TrimSpace(param.Value)
			if glob == "" {
				glob = modelprewarm.DefaultGlob
			}
			req.Inputs[i].Value = glob
		case v1.ParameterParallelism:
			if param.Value != "" {
				p, parseErr := strconv.Atoi(strings.TrimSpace(param.Value))
				if parseErr != nil || p <= 0 {
					return nil, commonerrors.NewBadRequest("parallelism must be a positive integer")
				}
				parallelism = p
				req.Inputs[i].Value = strconv.Itoa(parallelism)
			}
		}
	}
	if err := modelprewarm.ValidateModelPath(modelPath); err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	if err := modelprewarm.ValidateGlob(glob); err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}

	timeoutSecond := req.TimeoutSecond
	if timeoutSecond == 0 {
		timeoutSecond = commonconfig.GetModelPrewarmTimeoutSecond()
	}

	jobReq := &view.BaseOpsJobRequest{
		Name:                    req.Name,
		Type:                    v1.OpsJobModelPrewarmType,
		Inputs:                  req.Inputs,
		TimeoutSecond:           timeoutSecond,
		TTLSecondsAfterFinished: req.TTLSecondsAfterFinished,
	}
	job := genDefaultOpsJob(jobReq, requestUser)
	job.Spec.ExcludedNodes = req.ExcludedNodes

	ctx := c.Request.Context()
	if _, err = h.generateOpsJobNodesInput(ctx, job); err != nil {
		return nil, err
	}
	if job.GetParameter(v1.ParameterNode) == nil {
		return nil, commonerrors.NewBadRequest("opsJob nodes are either empty or unhealthy")
	}
	if err = h.authModelPrewarmExternalNodes(c, job, requestUser); err != nil {
		return nil, err
	}

	if workspaceId := v1.GetWorkspaceId(job); workspaceId != "" {
		workspaceObj, err := h.getAdminWorkspace(ctx, workspaceId)
		if err != nil {
			return nil, commonerrors.NewBadRequest("failed to get workspace: " + err.Error())
		}
		v1.SetLabel(job, v1.ClusterIdLabel, workspaceObj.Spec.Cluster)
		if err = h.accessController.Authorize(authority.AccessInput{
			Context:    ctx,
			Resource:   workspaceObj,
			Verb:       v1.GetVerb,
			User:       requestUser,
			Workspaces: []string{workspaceId},
		}); err != nil {
			return nil, err
		}
	} else {
		if err = h.accessController.Authorize(authority.AccessInput{
			Context:      ctx,
			ResourceKind: v1.NodeKind,
			Verb:         v1.UpdateVerb,
			User:         requestUser,
		}); err != nil {
			return nil, err
		}
		if clusterParam := job.GetParameter(v1.ParameterCluster); clusterParam != nil {
			v1.SetLabel(job, v1.ClusterIdLabel, clusterParam.Value)
		}
	}

	if job.GetParameter(v1.ParameterModelGlob) == nil {
		job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterModelGlob, Value: glob})
	}
	if job.GetParameter(v1.ParameterParallelism) == nil {
		job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterParallelism, Value: strconv.Itoa(parallelism)})
	}

	return job, nil
}

// modelPrewarmExternalForbidden is the reason a non-administrator gets for prewarming an external node.
const modelPrewarmExternalForbidden = "prewarming a model on an external node requires a system administrator"

// authModelPrewarmExternalNodes requires a system administrator when the job prewarms an external node:
// its pod mounts the whole hostpath volume of the workspace. Excluded nodes have an empty value and
// are skipped; a job of nodes with node-agent keeps its workspace authorization.
func (h *Handler) authModelPrewarmExternalNodes(c *gin.Context, job *v1.OpsJob, requestUser *v1.User) error {
	ctx := c.Request.Context()
	for _, param := range job.GetParameters(v1.ParameterNode) {
		if param.Value == "" {
			continue
		}
		node, err := h.getAdminNode(ctx, param.Value)
		if err != nil {
			return err
		}
		if !node.IsExternal() {
			continue
		}
		in := authority.AccessInput{Context: ctx, User: requestUser, UserId: c.GetString(common.UserId)}
		if err = h.accessController.AuthorizeSystemAdmin(in, false); err != nil {
			if apierrors.IsForbidden(err) {
				return commonerrors.NewForbidden(modelPrewarmExternalForbidden)
			}
			return err
		}
		return nil
	}
	return nil
}

// generateDownloadJob creates a download file-type ops job.
// it validates workspace access, and generates a job object with appropriate labels.
func (h *Handler) generateDownloadJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	if commonconfig.GetDownloadJoImage() == "" {
		return nil, commonerrors.NewNotImplemented("download job image is not configured")
	}
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	req := &view.CreateDownloadRequest{}
	if err = jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}
	job := genDefaultOpsJob(&req.BaseOpsJobRequest, requestUser)

	secretParam := job.GetParameter(v1.ParameterSecret)
	if secretParam == nil {
		return nil, commonerrors.NewBadRequest(
			fmt.Sprintf("%s must be specified in the job.", v1.ParameterSecret))
	}
	workspaceParam := job.GetParameter(v1.ParameterWorkspace)
	if workspaceParam == nil {
		return nil, commonerrors.NewBadRequest(
			fmt.Sprintf("%s must be specified in the job.", v1.ParameterWorkspace))
	}
	workspace, err := h.getAdminWorkspace(c.Request.Context(), workspaceParam.Value)
	if err != nil {
		return nil, err
	}

	_, err = h.getAndAuthorizeSecret(c.Request.Context(), secretParam.Value, workspaceParam.Value, requestUser, v1.GetVerb)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: authority.DownloadKind,
		Verb:         v1.CreateVerb,
		Workspaces:   []string{workspaceParam.Value},
		User:         requestUser,
	}); err != nil {
		return nil, err
	}

	job.Spec.Image = pointer.String(commonconfig.GetDownloadJoImage())
	v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceParam.Value)
	v1.SetLabel(job, v1.ClusterIdLabel, workspace.Spec.Cluster)
	return job, nil
}

// genDefaultOpsJob creates a default ops job object with common properties.
// It sets up the job metadata including name, labels, annotations, and basic specifications.
func genDefaultOpsJob(req *view.BaseOpsJobRequest, requestUser *v1.User) *v1.OpsJob {
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName(req.Name),
			Labels: map[string]string{
				v1.UserIdLabel:      requestUser.Name,
				v1.DisplayNameLabel: req.Name,
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation: v1.GetUserName(requestUser),
			},
		},
		Spec: v1.OpsJobSpec{
			Type:                    req.Type,
			Inputs:                  req.Inputs,
			TimeoutSecond:           req.TimeoutSecond,
			TTLSecondsAfterFinished: req.TTLSecondsAfterFinished,
		},
	}
	if v1.GetUserName(job) == "" {
		v1.SetAnnotation(job, v1.UserNameAnnotation, v1.GetUserId(job))
	}
	if req.SecurityOperation {
		v1.SetAnnotation(job, v1.OpsJobSecurityOperationAnnotation, v1.TrueStr)
	}
	return job
}

// generateOpsJobNodesInput generates node parameters for an ops job based on the specified scope.
// It determines the target nodes by resolving the job's scope parameter (workload, workspace, or cluster)
// and populates the job inputs with the corresponding node names. Nodes in the excludedNodes(parameter of request) list
// are filtered out. The function ensures that ops jobs are ultimately executed on a per-node basis.
// Returning true indicates that no specific node was explicitly selected (via workspace or cluster).
func (h *Handler) generateOpsJobNodesInput(ctx context.Context, job *v1.OpsJob) (bool, error) {
	excludedNodesSet := sets.NewSetByKeys(job.Spec.ExcludedNodes...)
	workspaceId := ""
	allTheSameWorkspace := true
	isNodesSpecified := true
	if nodeParams := job.GetParameters(v1.ParameterNode); len(nodeParams) > 0 {
		for i, n := range nodeParams {
			if excludedNodesSet.Has(n.Value) {
				// if set empty, it will be ignored by webhook
				nodeParams[i].Value = ""
				continue
			}
			node, err := h.getAdminNode(ctx, n.Value)
			if err != nil {
				return false, err
			}
			if workspaceId == "" {
				workspaceId = v1.GetWorkspaceId(node)
			} else if workspaceId != v1.GetWorkspaceId(node) {
				allTheSameWorkspace = false
			}
		}
		if allTheSameWorkspace && workspaceId != "" {
			v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceId)
		}
	} else if nodeHostParams := job.GetParameters(v1.ParameterNodeHost); len(nodeHostParams) > 0 {
		for _, n := range nodeHostParams {
			labelSelector := labels.SelectorFromSet(map[string]string{v1.NodeHostnameLabel: n.Value})
			nodeList, err := h.getAdminNodes(ctx, labelSelector)
			if err != nil {
				return false, err
			}
			if len(nodeList) == 0 || excludedNodesSet.Has(nodeList[0].Name) {
				continue
			}
			if workspaceId == "" {
				workspaceId = v1.GetWorkspaceId(&nodeList[0])
			} else if workspaceId != v1.GetWorkspaceId(&nodeList[0]) {
				allTheSameWorkspace = false
			}
			job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterNode, Value: nodeList[0].Name})
		}
		if allTheSameWorkspace && workspaceId != "" {
			v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceId)
		}
	} else if workloadParam := job.GetParameter(v1.ParameterWorkload); workloadParam != nil {
		nodes, workspaceId, err := h.getNodesOfWorkload(ctx, workloadParam.Value)
		if err != nil {
			return false, err
		}
		for _, n := range nodes {
			if excludedNodesSet.Has(n) {
				continue
			}
			job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterNode, Value: n})
		}
		v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceId)
	} else if workspaceParam := job.GetParameter(v1.ParameterWorkspace); workspaceParam != nil {
		// The claim, not the label -- see FilterUnclaimedNode. This is the list an ops job is
		// then run against, so a node whose label has not caught up with its release would put
		// this workspace's job onto a machine another workspace is already running on. The
		// filter also excludes nodes on their way out, which passing nil did not.
		nodes, err := commonnodes.GetNodesOfWorkspaces(ctx, h.Client, []string{workspaceParam.Value},
			commonnodes.FilterUnclaimedNode(workspaceParam.Value))
		if err != nil {
			return false, err
		}
		for _, n := range nodes {
			if excludedNodesSet.Has(n.Name) {
				continue
			}
			job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterNode, Value: n.Name})
		}
		isNodesSpecified = false
		v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceParam.Value)
	} else if clusterParam := job.GetParameter(v1.ParameterCluster); clusterParam != nil {
		if v1.GetWorkspaceId(job) != "" {
			return false, commonerrors.NewBadRequest("cannot run cluster-wide job when workspaceId is already specified")
		}
		nodes, err := commonnodes.GetNodesOfCluster(ctx, h.Client, clusterParam.Value, nil)
		if err != nil {
			return false, err
		}
		for _, n := range nodes {
			if excludedNodesSet.Has(n.Name) {
				continue
			}
			job.Spec.Inputs = append(job.Spec.Inputs, v1.Parameter{Name: v1.ParameterNode, Value: n.Name})
		}
		isNodesSpecified = false
	} else {
		return false, commonerrors.NewBadRequest("the nodes of ops-job is not specified")
	}
	return isNodesSpecified, nil
}

// generatePreflightNodesInput generates node parameters for a preflight job based on the specified scope.
func (h *Handler) generatePreflightNodesInput(ctx context.Context, job *v1.OpsJob, req *view.CreatePreflightRequest) error {
	if isNodesSpecified, err := h.generateOpsJobNodesInput(ctx, job); err != nil {
		return err
	} else if isNodesSpecified || req.Replica < 0 {
		req.Replica = 0
	}
	if req.SecurityOperation {
		if err := h.excludeBusyNodes(ctx, job); err != nil {
			return err
		}
	}
	if req.Replica > 0 {
		nodeParams := job.GetParameters(v1.ParameterNode)
		for i := req.Replica; i < len(nodeParams); i++ {
			nodeParams[i].Value = ""
		}
	}
	return nil
}

// getNodesOfWorkload retrieves the list of nodes associated with a workload.
// It queries either the database or k8s cluster based on configuration to get node information.
// the workspaceId is also returned
func (h *Handler) getNodesOfWorkload(ctx context.Context, workloadId string) ([]string, string, error) {
	if commonconfig.IsDBEnable() && h.dbClient != nil {
		workload, err := h.dbClient.GetWorkload(ctx, workloadId)
		if err != nil {
			return nil, "", err
		}
		// Prefer the per-dispatch workload_dispatch_node table; fall back to the
		// legacy mirrored Nodes column.
		if rows, derr := h.dbClient.ListWorkloadDispatchNodes(
			ctx, workloadId, dbutils.ParseNullString(workload.WorkloadUId),
		); derr == nil && len(rows) > 0 {
			if nodes := dbclient.LatestDispatchNodes(rows); len(nodes) > 0 {
				return nodes, workload.Workspace, nil
			}
		}
		if str := dbutils.ParseNullString(workload.Nodes); str != "" {
			var nodes [][]string
			if json.Unmarshal([]byte(str), &nodes) == nil && len(nodes) > 0 {
				return nodes[len(nodes)-1], workload.Workspace, nil
			}
		}
	} else {
		workload, err := h.getAdminWorkload(ctx, workloadId)
		if err != nil {
			return nil, "", err
		}
		if len(workload.Status.Nodes) > 0 {
			return workload.Status.Nodes[len(workload.Status.Nodes)-1], workload.Spec.Workspace, nil
		}
	}
	return nil, "", nil
}

// excludeBusyNodes removes nodes that are currently used by running workloads
func (h *Handler) excludeBusyNodes(ctx context.Context, job *v1.OpsJob) error {
	var workspaceNames []string
	if v1.GetWorkspaceId(job) != "" {
		workspaceNames = append(workspaceNames, v1.GetWorkspaceId(job))
	}
	workloads, err := h.getRunningWorkloads(ctx, "", workspaceNames)
	if err != nil {
		return err
	}

	usingNodesSet := sets.NewSet()
	for _, w := range workloads {
		// Dual-read: prefer the etcd NodePodUsage aggregate; fall back to Status.Pods.
		if len(w.Status.NodeUsage) > 0 {
			for _, u := range w.Status.NodeUsage {
				usingNodesSet.Insert(u.Node)
			}
			continue
		}
		for _, p := range w.Status.Pods {
			usingNodesSet.Insert(p.AdminNodeName)
		}
	}
	nodeParams := job.GetParameters(v1.ParameterNode)
	for i, n := range nodeParams {
		if usingNodesSet.Has(n.Value) {
			// if set empty, it will be ignored by webhook
			nodeParams[i].Value = ""
		}
	}
	return nil
}

// parseListOpsJobQuery parses and validates the query parameters for listing ops jobs.
// It sets default values, validates time ranges, and handles authorization for system admin vs regular users.
func (h *Handler) parseListOpsJobQuery(c *gin.Context) (*view.ListOpsJobRequest, error) {
	query := &view.ListOpsJobRequest{}
	err := c.ShouldBindWith(&query, binding.Query)
	if err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if query.Limit <= 0 {
		query.Limit = view.DefaultQueryLimit
	}
	if query.Order == "" {
		query.Order = dbclient.DESC
	}
	if query.SortBy == "" {
		dbTags := dbclient.GetOpsJobFieldTags()
		query.SortBy = dbclient.GetFieldTag(dbTags, "CreationTime")
	} else {
		query.SortBy = strings.ToLower(query.SortBy)
	}

	if query.Until == "" {
		query.UntilTime = time.Now().UTC()
	} else {
		query.UntilTime, err = time.Parse(timeutil.TimeRFC3339Milli, query.Until)
		if err != nil {
			return nil, err
		}
	}
	if query.Since != "" {
		query.SinceTime, err = time.Parse(timeutil.TimeRFC3339Milli, query.Since)
		if err != nil {
			return nil, err
		}
	} else {
		query.SinceTime = query.UntilTime.Add(-time.Hour * 24 * 30).UTC()
	}
	if query.SinceTime.After(query.UntilTime) {
		return nil, commonerrors.NewBadRequest("the since time is greater than until time")
	}
	return query, nil
}

// cvtToListOpsJobSql converts the ops job list query parameters into an SQL query.
// It builds WHERE conditions based on filter parameters like cluster ID, phase, job type, user, and time range.
func cvtToListOpsJobSql(query *view.ListOpsJobRequest) (sqrl.Sqlizer, []string) {
	dbTags := dbclient.GetOpsJobFieldTags()
	creationTime := dbclient.GetFieldTag(dbTags, "CreationTime")
	dbSql := sqrl.And{
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "IsDeleted"): false},
		sqrl.GtOrEq{creationTime: query.SinceTime},
		sqrl.LtOrEq{creationTime: query.UntilTime},
	}
	if clusterId := strings.TrimSpace(query.ClusterId); clusterId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Cluster"): clusterId})
	}
	if workspaceId := strings.TrimSpace(query.WorkspaceId); workspaceId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Workspace"): workspaceId})
	}
	if phase := strings.TrimSpace(string(query.Phase)); phase != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Phase"): phase})
	}
	if jobType := strings.TrimSpace(string(query.Type)); jobType != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "type"): jobType})
	}
	if userId := strings.TrimSpace(query.UserId); userId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "UserId"): userId})
	}
	if userName := strings.TrimSpace(query.UserName); userName != "" {
		dbSql = append(dbSql, sqrl.Like{
			dbclient.GetFieldTag(dbTags, "UserName"): fmt.Sprintf("%%%s%%", userName)})
	}
	if jobName := strings.TrimSpace(query.JobName); jobName != "" {
		dbSql = append(dbSql, sqrl.Like{
			dbclient.GetFieldTag(dbTags, "JobId"): fmt.Sprintf("%%%s%%", jobName)})
	}
	orderBy := buildOrderBy(query.SortBy, query.Order, dbTags)
	return dbSql, orderBy
}

// cvtToGetOpsJobSql converts the get ops job request into an SQL query.
// It builds a query to retrieve a specific job by ID, with user access restrictions if not system admin.
func (h *Handler) cvtToGetOpsJobSql(c *gin.Context) (sqrl.Sqlizer, error) {
	jobId := c.GetString(common.Name)
	if jobId == "" {
		return nil, commonerrors.NewBadRequest("the jobId is empty")
	}
	dbTags := dbclient.GetOpsJobFieldTags()
	dbSql := sqrl.And{
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "JobId"): jobId},
	}
	return dbSql, nil
}

// authGetOpsJob checks the right to read an ops job: who may read every job of its type and
// workspace may, and so may its owner.
func (h *Handler) authGetOpsJob(c *gin.Context, workspaceId, opsType, owner string) error {
	if owner != "" && owner == c.GetString(common.UserId) {
		if own, err := h.accessController.Allowed(ownOpsJobInput(c, opsType)); err != nil || own {
			return err
		}
	}
	in, err := h.opsJobReadInput(c, workspaceId, opsType)
	if err != nil {
		return err
	}
	return h.accessController.Authorize(in)
}

// authListOpsJob checks the right to list the ops jobs a query asks for. A user who may not read
// every one of them is served their own: the query is narrowed to them.
func (h *Handler) authListOpsJob(c *gin.Context, query *view.ListOpsJobRequest) error {
	in, err := h.opsJobReadInput(c, query.WorkspaceId, string(query.Type))
	if err != nil {
		return err
	}
	if all, err := h.accessController.Allowed(in); err != nil || all {
		return err
	}
	if own, err := h.accessController.Allowed(ownOpsJobInput(c, string(query.Type))); err != nil {
		return err
	} else if own {
		query.UserId = c.GetString(common.UserId)
		return nil
	}
	return h.accessController.Authorize(in)
}

// ownOpsJobInput is the authorization input for a user to read the ops jobs of their own.
func ownOpsJobInput(c *gin.Context, opsType string) authority.AccessInput {
	return authority.AccessInput{
		Context:       c.Request.Context(),
		ResourceKind:  opsJobKind(opsType),
		ResourceOwner: c.GetString(common.UserId),
		Verb:          v1.GetVerb,
		UserId:        c.GetString(common.UserId),
	}
}

// opsJobKind is the resource kind the roles grant the ops jobs of a type under.
func opsJobKind(opsType string) string {
	switch opsType {
	case string(v1.OpsJobPreflightType):
		return authority.PreflightKind
	case string(v1.OpsJobDownloadType):
		return authority.DownloadKind
	case string(v1.OpsJobDumpLogType):
		return authority.DumpLogKind
	case string(v1.OpsJobAddonType):
		return v1.AddOnTemplateKind
	default:
		return v1.OpsJobKind
	}
}

// opsJobReadInput is the authorization input to read every ops job of a type and workspace.
func (h *Handler) opsJobReadInput(c *gin.Context, workspaceId, opsType string) (authority.AccessInput, error) {
	if opsType == string(v1.OpsJobModelPrewarmType) {
		return h.modelPrewarmReadInput(c, workspaceId)
	}
	var workspaces []string
	if workspaceId != "" {
		workspaces = []string{workspaceId}
	}
	return authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: opsJobKind(opsType),
		Verb:         v1.GetVerb,
		Workspaces:   workspaces,
		UserId:       c.GetString(common.UserId),
	}, nil
}

// modelPrewarmReadInput mirrors create authorization for model-prewarm list/detail.
func (h *Handler) modelPrewarmReadInput(c *gin.Context, workspaceId string) (authority.AccessInput, error) {
	in := authority.AccessInput{Context: c.Request.Context(), Verb: v1.GetVerb, UserId: c.GetString(common.UserId)}
	if workspaceId == "" {
		// Cluster-scoped jobs have no workspace; use global OpsJob read roles (incl. readonly admin).
		in.ResourceKind = v1.OpsJobKind
		return in, nil
	}
	workspaceObj, err := h.getAdminWorkspace(in.Context, workspaceId)
	if err != nil {
		return in, err
	}
	in.Resource = workspaceObj
	in.Workspaces = []string{workspaceId}
	return in, nil
}

// parseCreateOpsJobRequest parses and validates the request for creating an ops job.
// It ensures required fields like name, type, and inputs are provided.
func parseCreateOpsJobRequest(c *gin.Context) (*view.BaseOpsJobRequest, []byte, error) {
	req := &view.BaseOpsJobRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		return nil, nil, err
	}
	if req.Name == "" {
		return nil, nil, commonerrors.NewBadRequest("the job name is empty")
	}
	if req.Type == "" {
		return nil, nil, commonerrors.NewBadRequest("the job type is empty")
	}
	if len(req.Inputs) == 0 {
		return nil, nil, commonerrors.NewBadRequest("the job inputs is empty")
	}
	return req, body, nil
}

// cvtToOpsJobResponseItem converts a database ops job record to a response item format.
// Maps database fields to the appropriate response structure with proper null value handling.
func cvtToOpsJobResponseItem(job *dbclient.OpsJob) view.OpsJobResponseItem {
	result := view.OpsJobResponseItem{
		JobId:         job.JobId,
		JobName:       commonutils.GetBaseFromName(job.JobId),
		ClusterId:     job.Cluster,
		WorkspaceId:   dbutils.ParseNullString(job.Workspace),
		UserId:        dbutils.ParseNullString(job.UserId),
		UserName:      dbutils.ParseNullString(job.UserName),
		Type:          v1.OpsJobType(job.Type),
		Phase:         v1.OpsJobPhase(dbutils.ParseNullString(job.Phase)),
		CreationTime:  dbutils.ParseNullTimeToString(job.CreationTime),
		StartTime:     dbutils.ParseNullTimeToString(job.StartTime),
		EndTime:       dbutils.ParseNullTimeToString(job.EndTime),
		DeletionTime:  dbutils.ParseNullTimeToString(job.DeletionTime),
		TimeoutSecond: job.Timeout,
	}
	if result.Phase == "" {
		result.Phase = v1.OpsJobPending
	}
	return result
}

// cvtToGetOpsJobResponse converts a database ops job record to a detailed response format.
// Maps all database fields to the appropriate response structure including conditions, inputs, outputs, etc.
func cvtToGetOpsJobResponse(job *dbclient.OpsJob) view.GetOpsJobResponse {
	result := view.GetOpsJobResponse{
		OpsJobResponseItem: cvtToOpsJobResponseItem(job),
		IsTolerateAll:      job.IsTolerateAll,
		SecurityOperation:  job.SecurityOperation,
	}
	if conditions := dbutils.ParseNullString(job.Conditions); conditions != "" {
		json.Unmarshal([]byte(conditions), &result.Conditions)
	}
	result.Inputs = withoutCredentials(deserializeParams(string(job.Inputs)))
	if result.Type == v1.OpsJobAddonType || result.Type == v1.OpsJobPreflightType {
		if hasParameters(result.Inputs, v1.ParameterWorkload, v1.ParameterWorkspace, v1.ParameterCluster) {
			result.Inputs = getParametersExcept(result.Inputs, v1.ParameterNode)
		}
	}
	if outputs := dbutils.ParseNullString(job.Outputs); outputs != "" {
		json.Unmarshal([]byte(outputs), &result.Outputs)
	}
	if env := dbutils.ParseNullString(job.Env); env != "" {
		json.Unmarshal([]byte(env), &result.Env)
	}
	if resource := dbutils.ParseNullString(job.Resource); resource != "" {
		json.Unmarshal([]byte(resource), &result.Resource)
	}
	if image := dbutils.ParseNullString(job.Image); image != "" {
		result.Image = image
	}
	if entryPoint := dbutils.ParseNullString(job.EntryPoint); entryPoint != "" {
		result.EntryPoint = entryPoint
	}
	if hostpath := dbutils.ParseNullString(job.Hostpath); hostpath != "" {
		json.Unmarshal([]byte(hostpath), &result.Hostpath)
	}
	if nodes := dbutils.ParseNullString(job.ExcludedNodes); nodes != "" {
		json.Unmarshal([]byte(nodes), &result.ExcludedNodes)
	}
	return result
}

// credentialParams are the parameters of an ops job that hold a credential.
var credentialParams = []string{v1.ParameterModelApiKey, v1.ParameterJudgeApiKey}

// withoutCredentials returns a copy of the parameters with the value of each credential redacted.
func withoutCredentials(params []v1.Parameter) []v1.Parameter {
	result := slices.Clone(params)
	for i := range result {
		if slices.Contains(credentialParams, result[i].Name) && result[i].Value != "" {
			result[i].Value = "[REDACTED]"
		}
	}
	return result
}

// deserializeParams converts a serialized parameter string into a slice of Parameter objects.
// It reads a PostgreSQL text array, whose elements are quoted and escaped where needed; any other
// bracketed list is split at its commas.
func deserializeParams(strInput string) []v1.Parameter {
	if len(strInput) <= 1 {
		return nil
	}
	var splitParams pq.StringArray
	if splitParams.Scan(strInput) != nil {
		splitParams = strings.Split(strInput[1:len(strInput)-1], ",")
	}
	var result []v1.Parameter
	for _, p := range splitParams {
		param := v1.CvtStringToParam(p)
		if param != nil {
			result = append(result, *param)
		}
	}
	return result
}

// getParametersExcept returns all parameters except those with the specified name
func getParametersExcept(inputs []v1.Parameter, ignoreName string) []v1.Parameter {
	var result []v1.Parameter
	for i, param := range inputs {
		if param.Name == ignoreName {
			continue
		}
		result = append(result, inputs[i])
	}
	return result
}

// hasParameters checks if a parameter with the given names exist.
func hasParameters(inputs []v1.Parameter, names ...string) bool {
	for _, name := range names {
		for _, param := range inputs {
			if param.Name == name {
				return true
			}
		}
	}
	return false
}

// authEvaluationModel checks that the user may see a model an evaluation calls.
func (h *Handler) authEvaluationModel(c *gin.Context, model *dbclient.Model) error {
	user, err := h.accessController.GetRequestUser(c.Request.Context(), c.GetString(common.UserId))
	if err != nil {
		return err
	}
	if !authority.CanViewModel(user, model.UserId, model.Workspace) {
		return commonerrors.NewForbidden(fmt.Sprintf("the user is not allowed to use the model %s", model.ID))
	}
	return nil
}

// authEvaluationWorkload checks that the user may read a workload an evaluation calls.
func (h *Handler) authEvaluationWorkload(c *gin.Context, requestUser *v1.User, dbWorkload *dbclient.Workload) error {
	workload := generateWorkloadForAuth(dbWorkload.WorkloadId, dbutils.ParseNullString(dbWorkload.UserId),
		dbWorkload.Workspace, dbWorkload.Cluster)
	return h.authWorkloadAction(c, workload, v1.GetVerb, v1.WorkloadKind, requestUser, nil)
}

// evaluationWorkload is the workload an evaluation creates in a workspace, for authorization.
func evaluationWorkload(workspaceId string) *v1.Workload {
	return &v1.Workload{Spec: v1.WorkloadSpec{Workspace: workspaceId, Priority: common.LowPriorityInt}}
}

// authEvaluationWorkspace checks that the user may create the workload of an evaluation in a
// workspace, as creating a workload does.
func (h *Handler) authEvaluationWorkspace(c *gin.Context, requestUser *v1.User, workspaceId string) error {
	workload := evaluationWorkload(workspaceId)
	for _, kind := range []string{v1.WorkloadKind, generatePriority(workload.Spec.Priority)} {
		if err := h.authWorkloadAction(c, workload, v1.CreateVerb, kind, requestUser, nil); err != nil {
			return err
		}
	}
	return nil
}

// mayEvaluateIn reports whether the user may create workloads in a workspace, without recording
// a refusal.
func (h *Handler) mayEvaluateIn(c *gin.Context, requestUser *v1.User, workspaceId string) bool {
	allowed, err := h.workloadActionAllowed(c, evaluationWorkload(workspaceId), v1.CreateVerb, requestUser, nil)
	return err == nil && allowed
}

// generateEvaluationJob creates an evaluation-type ops job.
// It parses evaluation parameters from inputs, validates the service and benchmarks,
// creates an EvaluationTask database record, and generates the OpsJob.
func (h *Handler) generateEvaluationJob(c *gin.Context, body []byte) (*v1.OpsJob, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	req := &view.BaseOpsJobRequest{}
	if err = jsonutils.Unmarshal(body, req); err != nil {
		return nil, err
	}

	// Extract evaluation parameters from inputs
	serviceId := getParamValue(req.Inputs, v1.ParameterEvalServiceId)
	serviceType := getParamValue(req.Inputs, v1.ParameterEvalServiceType)
	benchmarksJSON := getParamValue(req.Inputs, v1.ParameterEvalBenchmarks)
	workspaceId := getParamValue(req.Inputs, v1.ParameterWorkspace)

	// Extract judge model parameters (optional, for LLM-as-Judge evaluation)
	judgeJSON := getParamValue(req.Inputs, "eval.judge") // {"serviceId":"xxx","serviceType":"remote_api"}

	// Extract concurrency parameter (optional, default 32)
	concurrencyStr := getParamValue(req.Inputs, v1.ParameterEvalConcurrency)
	concurrency := 32 // Default value
	if concurrencyStr != "" {
		if c, err := strconv.Atoi(concurrencyStr); err == nil && c > 0 {
			concurrency = c
		}
	}

	// Validate required parameters
	if serviceId == "" {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("%s is required", v1.ParameterEvalServiceId))
	}
	if serviceType == "" {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("%s is required", v1.ParameterEvalServiceType))
	}
	if benchmarksJSON == "" {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("%s is required", v1.ParameterEvalBenchmarks))
	}

	ctx := c.Request.Context()

	// Parse and enrich benchmarks with dataset info
	var benchmarks []benchmarkConfig
	if err := json.Unmarshal([]byte(benchmarksJSON), &benchmarks); err != nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid benchmarks JSON: %v", err))
	}

	// Enrich benchmarks with dataset info from database
	for i, b := range benchmarks {
		if b.DatasetId == "" {
			return nil, commonerrors.NewBadRequest("datasetId is required in benchmarks")
		}
		dataset, err := h.dbClient.GetDataset(ctx, b.DatasetId)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("dataset not found: %s", b.DatasetId))
		}
		if dataset.DatasetType != "evaluation" {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("dataset %s is not an evaluation type dataset", b.DatasetId))
		}
		benchmarks[i].DatasetName = dataset.DisplayName
		// DatasetLocalDir will be set after we know the workspace
	}

	// Generate task ID
	taskId := fmt.Sprintf("eval-task-%s", uuid.New().String()[:8])

	// Get service info and construct endpoint
	var serviceName, modelEndpoint, modelName, modelAPIKey, clusterId string
	if serviceType == "remote_api" {
		// Get model from database for basic info
		dbModel, err := h.dbClient.GetModelByID(ctx, serviceId)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("model not found: %s", serviceId))
		}
		if err = h.authEvaluationModel(c, dbModel); err != nil {
			return nil, err
		}
		serviceName = dbModel.DisplayName
		modelEndpoint = dbModel.SourceURL

		// Get K8s Model CR to access Source.ApiKey secret reference
		k8sModel := &v1.Model{}
		if err := h.Get(ctx, client.ObjectKey{Name: serviceId}, k8sModel); err != nil {
			klog.ErrorS(err, "failed to get K8s Model CR", "modelId", serviceId)
		} else if k8sModel.Spec.Source.ApiKey != nil && k8sModel.Spec.Source.ApiKey.Name != "" {
			// Get API Key from the referenced Secret
			secret, err := h.getAdminSecret(ctx, k8sModel.Spec.Source.ApiKey.Name)
			if err != nil {
				klog.ErrorS(err, "failed to get secret for model API key", "secretName", k8sModel.Spec.Source.ApiKey.Name, "modelId", serviceId)
			} else {
				// Try different possible key names in secret data
				for _, key := range []string{"api-key", "apiKey", "token", "api_key"} {
					if val, ok := secret.Data[key]; ok && len(val) > 0 {
						modelAPIKey = string(val)
						break
					}
				}
			}
		}

		// Use ModelName if available, otherwise fallback to DisplayName
		if dbModel.ModelName != "" {
			modelName = dbModel.ModelName
		} else {
			modelName = dbModel.DisplayName
		}

		// For remote_api, get workspace/cluster from dataset's localPaths
		// The evaluation workload needs to run in a cluster that has the dataset
		if len(benchmarks) > 0 && workspaceId == "" {
			dataset, err := h.dbClient.GetDataset(ctx, benchmarks[0].DatasetId)
			if err == nil && dataset != nil && dataset.LocalPaths != "" {
				var localPaths []dbclient.DatasetLocalPathDB
				if err := json.Unmarshal([]byte(dataset.LocalPaths), &localPaths); err == nil {
					// Find first Ready workspace the user may create workloads in
					for _, lp := range localPaths {
						if lp.Status == dbclient.DatasetStatusReady && lp.Workspace != "" &&
							h.mayEvaluateIn(c, requestUser, lp.Workspace) {
							workspaceId = lp.Workspace
							klog.InfoS("Got workspace from dataset localPaths for remote_api evaluation",
								"datasetId", benchmarks[0].DatasetId, "workspace", workspaceId)
							break
						}
					}
				}
			}
		}
		// Get clusterId from workspace
		if workspaceId != "" && clusterId == "" {
			ws := &v1.Workspace{}
			if err := h.Get(ctx, client.ObjectKey{Name: workspaceId}, ws); err == nil {
				clusterId = ws.Spec.Cluster
				klog.InfoS("Got clusterId from workspace for remote_api evaluation",
					"workspace", workspaceId, "cluster", clusterId)
			}
		}
	} else {
		// local_workload
		workload, err := h.dbClient.GetWorkload(ctx, serviceId)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("workload not found: %s", serviceId))
		}
		if err = h.authEvaluationWorkload(c, requestUser, workload); err != nil {
			return nil, err
		}
		serviceName = workload.DisplayName
		clusterId = workload.Cluster

		modelEndpoint = fmt.Sprintf("http://%s:8000/v1", workload.WorkloadId)

		// Parse real model name: priority is --served-model-name from entryPoint > env > displayName
		modelName = extractServedModelName(workload.EntryPoint, workload.EntryPoints)
		if modelName == "" {
			modelName = extractModelNameFromEnv(workload.Env)
		}
		if modelName == "" {
			modelName = workload.DisplayName // fallback to displayName
		}

		if workspaceId == "" {
			workspaceId = workload.Workspace
		}
	}

	if err = h.authEvaluationWorkspace(c, requestUser, workspaceId); err != nil {
		return nil, err
	}

	// Set DatasetLocalDir for benchmarks based on workspace volume path
	volumeMountPath := "/wekafs" // default
	if workspaceId != "" {
		ws := &v1.Workspace{}
		if err := h.Get(ctx, client.ObjectKey{Name: workspaceId}, ws); err == nil {
			if path := commonworkspace.GetNfsPathFromWorkspace(ws); path != "" {
				volumeMountPath = path
			}
		}
	}
	for i := range benchmarks {
		benchmarks[i].DatasetLocalDir = fmt.Sprintf("%s/datasets/%s", volumeMountPath, benchmarks[i].DatasetName)
	}

	// Re-serialize enriched benchmarks
	enrichedBenchmarksJSON, err := json.Marshal(benchmarks)
	if err != nil {
		return nil, commonerrors.NewInternalError(fmt.Sprintf("failed to serialize benchmarks: %v", err))
	}
	benchmarksJSON = string(enrichedBenchmarksJSON)

	// Parse judge config to get judge service info for task record
	var judgeServiceId, judgeServiceType, judgeServiceName string
	judgeAllowed := false // the judge was found and the user may read it
	if judgeJSON != "" {
		var judgeConfig struct {
			ServiceId   string `json:"serviceId"`
			ServiceType string `json:"serviceType"`
		}
		if err := json.Unmarshal([]byte(judgeJSON), &judgeConfig); err == nil && judgeConfig.ServiceId != "" {
			judgeServiceId = judgeConfig.ServiceId
			judgeServiceType = judgeConfig.ServiceType
			// Get judge service display name
			if judgeConfig.ServiceType == "remote_api" {
				if judgeDbModel, err := h.dbClient.GetModelByID(ctx, judgeConfig.ServiceId); err == nil && judgeDbModel != nil {
					if err = h.authEvaluationModel(c, judgeDbModel); err != nil {
						return nil, err
					}
					judgeAllowed = true
					judgeServiceName = judgeDbModel.DisplayName
				}
			} else if judgeConfig.ServiceType == "local_workload" {
				if judgeWorkload, err := h.dbClient.GetWorkload(ctx, judgeConfig.ServiceId); err == nil && judgeWorkload != nil {
					if err = h.authEvaluationWorkload(c, requestUser, judgeWorkload); err != nil {
						return nil, err
					}
					judgeAllowed = true
					judgeServiceName = judgeWorkload.DisplayName
				}
			}
		}
	}

	// Create EvaluationTask record in database
	task := &dbclient.EvaluationTask{
		TaskId:           taskId,
		TaskName:         req.Name,
		ServiceId:        serviceId,
		ServiceType:      serviceType,
		ServiceName:      serviceName,
		Benchmarks:       benchmarksJSON,
		EvalParams:       "{}", // EvalParams is deprecated, always set to empty JSON
		Status:           dbclient.EvaluationTaskStatusPending,
		JudgeServiceId:   sql.NullString{String: judgeServiceId, Valid: judgeServiceId != ""},
		JudgeServiceType: sql.NullString{String: judgeServiceType, Valid: judgeServiceType != ""},
		JudgeServiceName: sql.NullString{String: judgeServiceName, Valid: judgeServiceName != ""},
		Timeout:          req.TimeoutSecond,
		Concurrency:      concurrency,
		Workspace:        workspaceId,
		UserId:           requestUser.Name,
		UserName:         v1.GetUserName(requestUser),
		CreationTime:     pq.NullTime{Time: time.Now().UTC(), Valid: true},
	}
	if err := h.dbClient.UpsertEvaluationTask(ctx, task); err != nil {
		return nil, commonerrors.NewInternalError(fmt.Sprintf("failed to create evaluation task: %v", err))
	}

	// Build complete inputs for OpsJob
	inputs := []v1.Parameter{
		{Name: v1.ParameterEvalTaskId, Value: taskId},
		{Name: v1.ParameterEvalServiceId, Value: serviceId},
		{Name: v1.ParameterEvalServiceType, Value: serviceType},
		{Name: v1.ParameterEvalBenchmarks, Value: benchmarksJSON},
		{Name: v1.ParameterModelEndpoint, Value: modelEndpoint},
		{Name: v1.ParameterModelName, Value: modelName},
	}
	// Add model API key for remote_api type
	if modelAPIKey != "" {
		inputs = append(inputs, v1.Parameter{Name: v1.ParameterModelApiKey, Value: modelAPIKey})
	}
	if clusterId != "" {
		inputs = append(inputs, v1.Parameter{Name: v1.ParameterCluster, Value: clusterId})
	}
	if workspaceId != "" {
		inputs = append(inputs, v1.Parameter{Name: v1.ParameterWorkspace, Value: workspaceId})
	}
	// Add judge model parameters if provided
	if judgeAllowed {
		var judgeConfig struct {
			ServiceId   string `json:"serviceId"`   // Model ID or Workload ID
			ServiceType string `json:"serviceType"` // "remote_api" or "local_workload"
		}
		if err := json.Unmarshal([]byte(judgeJSON), &judgeConfig); err == nil && judgeConfig.ServiceId != "" {
			var judgeModelName, judgeEndpoint, judgeAPIKey string

			if judgeConfig.ServiceType == "remote_api" {
				// Remote API model - get from Model table
				judgeDbModel, err := h.dbClient.GetModelByID(ctx, judgeConfig.ServiceId)
				if err != nil {
					klog.ErrorS(err, "failed to get judge model from database", "serviceId", judgeConfig.ServiceId)
				} else if judgeDbModel != nil {
					judgeModelName = judgeDbModel.ModelName
					judgeEndpoint = judgeDbModel.SourceURL

					// Get API Key from K8s Model CR's Secret reference
					judgeK8sModel := &v1.Model{}
					if err := h.Get(ctx, client.ObjectKey{Name: judgeDbModel.ID}, judgeK8sModel); err != nil {
						klog.ErrorS(err, "failed to get K8s Model CR for judge model", "serviceId", judgeConfig.ServiceId)
					} else if judgeK8sModel.Spec.Source.ApiKey != nil && judgeK8sModel.Spec.Source.ApiKey.Name != "" {
						secret, err := h.getAdminSecret(ctx, judgeK8sModel.Spec.Source.ApiKey.Name)
						if err != nil {
							klog.ErrorS(err, "failed to get secret for judge model API key", "secretName", judgeK8sModel.Spec.Source.ApiKey.Name)
						} else {
							for _, key := range []string{"api-key", "apiKey", "token", "api_key"} {
								if val, ok := secret.Data[key]; ok && len(val) > 0 {
									judgeAPIKey = string(val)
									klog.InfoS("got judge model API key from secret", "serviceId", judgeConfig.ServiceId)
									break
								}
							}
						}
					}
				}
			} else if judgeConfig.ServiceType == "local_workload" {
				// Local workload - get endpoint from Workload
				judgeWorkload, err := h.dbClient.GetWorkload(ctx, judgeConfig.ServiceId)
				if err != nil {
					klog.ErrorS(err, "failed to get judge workload from database", "serviceId", judgeConfig.ServiceId)
				} else if judgeWorkload != nil {
					// Get K8s Workload to extract endpoint and model name
					k8sWorkload := &v1.Workload{}
					if err := h.Get(ctx, client.ObjectKey{
						Name:      judgeWorkload.WorkloadId,
						Namespace: judgeWorkload.Workspace,
					}, k8sWorkload); err != nil {
						klog.ErrorS(err, "failed to get K8s Workload for judge", "workloadId", judgeWorkload.WorkloadId)
					} else {
						judgeEndpoint = fmt.Sprintf("http://%s.%s.svc.cluster.local:8000/v1",
							commonworkload.GetK8sServiceName(k8sWorkload), judgeWorkload.Workspace)

						// Extract served model name from workload
						entryPoint := ""
						if len(k8sWorkload.Spec.EntryPoints) > 0 {
							entryPoint = k8sWorkload.Spec.EntryPoints[0]
						}
						judgeModelName = extractServedModelName(entryPoint, judgeWorkload.EntryPoints)
						if judgeModelName == "" {
							judgeModelName = judgeWorkload.DisplayName
						}
					}
				}
			}

			// Add judge parameters to inputs
			if judgeModelName != "" {
				inputs = append(inputs, v1.Parameter{Name: v1.ParameterJudgeModel, Value: judgeModelName})
			}
			if judgeEndpoint != "" {
				inputs = append(inputs, v1.Parameter{Name: v1.ParameterJudgeEndpoint, Value: judgeEndpoint})
			}
			if judgeAPIKey != "" {
				inputs = append(inputs, v1.Parameter{Name: v1.ParameterJudgeApiKey, Value: judgeAPIKey})
			}
		}
	}

	// Add concurrency parameter
	inputs = append(inputs, v1.Parameter{Name: v1.ParameterEvalConcurrency, Value: strconv.Itoa(concurrency)})

	// Set default timeout
	if req.TimeoutSecond <= 0 {
		req.TimeoutSecond = 7200 // 2 hours default for evaluation
	}

	// Create the OpsJob
	req.Inputs = inputs
	job := genDefaultOpsJob(req, requestUser)

	// Set labels
	if clusterId != "" {
		v1.SetLabel(job, v1.ClusterIdLabel, clusterId)
	}
	if workspaceId != "" {
		v1.SetLabel(job, v1.WorkspaceIdLabel, workspaceId)
	}

	// Update task with OpsJob name
	if err := h.dbClient.UpdateEvaluationTaskOpsJobId(ctx, taskId, job.Name); err != nil {
		klog.ErrorS(err, "failed to update task with ops_job_id", "taskId", taskId, "opsJobId", job.Name)
	}

	return job, nil
}

// getParamValue retrieves the value of a parameter by name from the inputs slice
func getParamValue(inputs []v1.Parameter, name string) string {
	for _, p := range inputs {
		if p.Name == name {
			return p.Value
		}
	}
	return ""
}

// extractServedModelName parses the --served-model-name parameter from entryPoint or entryPoints.
// This is the actual model name registered in vLLM/inference service.
func extractServedModelName(entryPoint string, entryPoints sql.NullString) string {
	// Try single entryPoint first
	if entryPoint != "" {
		decoded, err := base64.StdEncoding.DecodeString(entryPoint)
		if err == nil {
			if name := parseServedModelNameFromCmd(string(decoded)); name != "" {
				return name
			}
		}
	}

	// Try entryPoints array
	if entryPoints.Valid && entryPoints.String != "" {
		var points []string
		if err := json.Unmarshal([]byte(entryPoints.String), &points); err == nil {
			for _, ep := range points {
				decoded, err := base64.StdEncoding.DecodeString(ep)
				if err == nil {
					if name := parseServedModelNameFromCmd(string(decoded)); name != "" {
						return name
					}
				}
			}
		}
	}
	return ""
}

// parseServedModelNameFromCmd extracts --served-model-name value from a command string.
func parseServedModelNameFromCmd(cmd string) string {
	// Look for --served-model-name parameter
	const flag = "--served-model-name"
	idx := strings.Index(cmd, flag)
	if idx == -1 {
		return ""
	}

	// Extract the value after the flag
	rest := cmd[idx+len(flag):]
	rest = strings.TrimLeft(rest, " =")

	// Get the value (until space or end of string)
	parts := strings.Fields(rest)
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// extractModelNameFromEnv parses the real model name from workload env JSON.
// It looks for PRIMUS_SOURCE_MODEL or MODEL_NAME environment variables.
// The env is expected to be a JSON object like {"PRIMUS_SOURCE_MODEL": "Qwen/Qwen2.5-0.5B-Instruct", ...}
func extractModelNameFromEnv(env sql.NullString) string {
	if !env.Valid || env.String == "" {
		return ""
	}

	var envMap map[string]string
	if err := json.Unmarshal([]byte(env.String), &envMap); err != nil {
		return ""
	}

	// Priority: PRIMUS_SOURCE_MODEL > MODEL_NAME > SERVED_MODEL_NAME
	if modelName, ok := envMap["PRIMUS_SOURCE_MODEL"]; ok && modelName != "" {
		return modelName
	}
	if modelName, ok := envMap["MODEL_NAME"]; ok && modelName != "" {
		return modelName
	}
	if modelName, ok := envMap["SERVED_MODEL_NAME"]; ok && modelName != "" {
		return modelName
	}
	return ""
}

// benchmarkConfig represents a benchmark configuration for evaluation
type benchmarkConfig struct {
	DatasetId       string `json:"datasetId"`
	DatasetName     string `json:"datasetName,omitempty"`
	DatasetLocalDir string `json:"datasetLocalDir,omitempty"`
	EvalType        string `json:"evalType,omitempty"`
	Limit           *int   `json:"limit,omitempty"`
}
