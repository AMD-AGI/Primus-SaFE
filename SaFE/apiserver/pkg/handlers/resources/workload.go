/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/middleware"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	commonquota "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/concurrent"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	maputil "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/maps"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

type WorkloadBatchAction string

const (
	defaultLogTailLine int64 = 1000
	defaultRetryCount        = 5
	defaultRetryDelay        = 200 * time.Millisecond

	BatchDelete WorkloadBatchAction = "delete"
	BatchStop   WorkloadBatchAction = "stop"
)

// CreateWorkload handles the creation of a new workload resource.
// It parses the creation request, generates a workload object,
// and creates it in the system. Returns the created workload ID on success.
func (h *Handler) CreateWorkload(c *gin.Context) {
	handle(c, h.createWorkload)
}

// ListWorkload handles listing workload resources with filtering and pagination.
// Supports both database and etcd backends for workload storage.
// Returns a list of workloads matching the query criteria.
func (h *Handler) ListWorkload(c *gin.Context) {
	handle(c, h.listWorkload)
}

// GetWorkload retrieves detailed information about a specific workload.
// Supports both database and etcd backends for workload storage.
// Returns complete workload information including status and configuration.
func (h *Handler) GetWorkload(c *gin.Context) {
	handle(c, h.getWorkload)
}

// DeleteWorkload handles deletion of a single workload resource.
// Performs both administrative deletion and database marking as deleted.
func (h *Handler) DeleteWorkload(c *gin.Context) {
	handle(c, h.deleteWorkload)
}

// DeleteWorkloads handles batch deletion of multiple workload resources.
// Processes multiple workload deletions concurrently.
func (h *Handler) DeleteWorkloads(c *gin.Context) {
	handle(c, h.deleteWorkloads)
}

// StopWorkload handles stopping a single workload resource.
// Marks the workload as stopped in both etcd and database.
func (h *Handler) StopWorkload(c *gin.Context) {
	handle(c, h.stopWorkload)
}

// StopWorkloads handles batch stopping of multiple workload resources.
// Processes multiple workload stops concurrently.
func (h *Handler) StopWorkloads(c *gin.Context) {
	handle(c, h.stopWorkloads)
}

// PatchWorkload handles partial updates to a workload resource.
// Supports updating specific fields like priority, resources, and configuration.
func (h *Handler) PatchWorkload(c *gin.Context) {
	handle(c, h.patchWorkload)
}

// GetWorkloadPodLog retrieves logs from a specific pod associated with a workload.
// Fetches pod logs from the Kubernetes cluster and returns them in a structured format.
func (h *Handler) GetWorkloadPodLog(c *gin.Context) {
	handle(c, h.getWorkloadPodLog)
}

// GetWorkloadPodContainers retrieves the container list and available shells for a specific pod of a workload.
// It authorizes access to the workload, fetches the pod details from Kubernetes,
// and returns the container names along with available shell options (bash, sh, zsh).
func (h *Handler) GetWorkloadPodContainers(c *gin.Context) {
	handle(c, h.getWorkloadPodContainers)
}

// ResumeWorkload resumes an existing workload.
// The workload must already exist in the system. User information from the original workload is preserved
func (h *Handler) ResumeWorkload(c *gin.Context) {
	handle(c, h.resumeWorkload)
}

// createWorkload implements the workload creation logic.
// Parses the request, generates a workload object, and creates it in the system.
func (h *Handler) createWorkload(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	req := &view.CreateWorkloadRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		return nil, err
	}
	if key, found := redactedEnvKey(req.Env); found {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf(
			"env.%s holds the hidden value %q of the cloned workload; set its value", key, RedactedEnvValue))
	}
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(ctx, requestUser)
	if req.UserEntity != nil {
		if h.accessController.AuthorizeSystemAdmin(
			authority.AccessInput{Context: ctx, User: requestUser}, false) != nil {
			req.UserEntity = nil
		}
	}

	// The objects of a workload are named after its id. A user who may read their own workloads only does not choose
	// one, so that none of theirs has the name of another workload's.
	if req.WorkloadId != "" {
		scope, err := h.accessController.WorkloadScope(c)
		if err != nil {
			return nil, err
		}
		if scope.OwnOnly(req.WorkspaceId) != "" {
			return nil, commonerrors.NewForbidden("the workloadId cannot be chosen: " + authority.ErrOwnWorkloadsOnly)
		}
	}
	mainWorkload, err := h.generateWorkload(ctx, req, body, requestUser)
	if err != nil {
		if status, typed := err.(apierrors.APIStatus); typed &&
			(strings.Contains(status.Status().Message, "env.PROXY_") ||
				strings.Contains(status.Status().Message, "env.NO_PROXY:") ||
				strings.Contains(status.Status().Message, "workloadId:")) {
			return nil, err
		}
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	if req.WorkloadId != "" {
		if err = h.checkRecordedWorkloadId(ctx, mainWorkload, requestUser); err != nil {
			return nil, err
		}
	}
	var preheatWorkloads []*v1.Workload
	isSucceed := false
	defer func() {
		if !isSucceed {
			h.cleanUpWorkloads(ctx, mainWorkload, preheatWorkloads)
		}
	}()

	if req.Preheat {
		preheatWorkloads, err = h.createPreheatWorkloads(c, mainWorkload, req, requestUser, roles)
		if err != nil {
			return nil, err
		}
		for _, w := range preheatWorkloads {
			mainWorkload.Spec.Dependencies = append(mainWorkload.Spec.Dependencies, w.Name)
		}
	}

	resp, err := h.createWorkloadImpl(c, mainWorkload, requestUser, roles)
	if err != nil {
		return nil, err
	}

	// Update preheat workloads' OwnerReferences to point to mainWorkload
	// This must be done after mainWorkload is created since we need its UID
	if req.Preheat && len(preheatWorkloads) > 0 {
		for _, preheatWorkload := range preheatWorkloads {
			if err = controllerutil.SetControllerReference(mainWorkload, preheatWorkload, h.Client.Scheme()); err != nil {
				klog.ErrorS(err, "failed to set controller reference",
					"preheatWorkload", preheatWorkload.Name, "mainWorkload", mainWorkload.Name)
				continue
			}
			if err = h.Update(c.Request.Context(), preheatWorkload); err != nil {
				klog.ErrorS(err, "failed to update preheat workload owner reference",
					"preheatWorkload", preheatWorkload.Name, "mainWorkload", mainWorkload.Name)
			}
		}
	}

	isSucceed = true
	return resp, nil
}

// createWorkloadImpl performs the actual workload creation in the system.
// Handles authorization checks, workload creation in etcd, and initial phase setting.
func (h *Handler) createWorkloadImpl(c *gin.Context,
	workload *v1.Workload, requestUser *v1.User, roles []*v1.Role) (*view.CreateWorkloadResponse, error) {
	return h.createWorkloadImplWithHook(c, workload, requestUser, roles, nil)
}

// createWorkloadImplWithHook validates, authorizes, and creates the workload,
// then calls afterCreate before publishing the Pending phase.
func (h *Handler) createWorkloadImplWithHook(c *gin.Context, workload *v1.Workload,
	requestUser *v1.User, roles []*v1.Role, afterCreate func(context.Context) error) (*view.CreateWorkloadResponse, error) {
	var err error
	if err = h.authWorkloadAction(c, workload, v1.CreateVerb, v1.WorkloadKind, requestUser, roles); err != nil {
		klog.ErrorS(err, "failed to auth workload", "workload", workload.Name,
			"workspace", workload.Spec.Workspace, "user", c.GetString(common.UserName))
		return nil, err
	}
	if err = authority.LimitToKeyDirectories(c.Request.Context(), workload); err != nil {
		klog.ErrorS(err, "failed to auth workload mounts", "workload", workload.Name,
			"hostpath", workload.Spec.Hostpath, "user", c.GetString(common.UserName))
		return nil, err
	}
	if err = h.isolateWorkload(c.Request.Context(), requestUser, workload); err != nil {
		klog.ErrorS(err, "failed to isolate workload", "workload", workload.Name, "user", c.GetString(common.UserName))
		return nil, err
	}
	priorityKind := generatePriority(workload.Spec.Priority)
	if err = h.authWorkloadAction(c, workload, v1.CreateVerb, priorityKind, requestUser, roles); err != nil {
		klog.ErrorS(err, "failed to auth workload priority", "workload", workload.Name,
			"priority", workload.Spec.Priority, "user", c.GetString(common.UserName))
		return nil, err
	}

	// A privileged mode the request asks for takes workload/privileged. A CI/CD kind whose chart
	// template runs privileged containers takes workload/cicd-privileged instead and is marked for it.
	if v1.IsPrivileged(workload) {
		if err = h.authWorkloadPrivileged(c, workload, v1.CreateVerb, requestUser, roles); err != nil {
			klog.ErrorS(err, "failed to auth workload privileged",
				"workload", workload.Name, "user", c.GetString(common.UserName))
			return nil, err
		}
	}
	v1.RemoveAnnotation(workload, v1.WorkloadCICDPrivilegedAuthzAnnotation)
	if commonworkload.HasPrivilegedTemplate(workload) {
		if err = h.authWorkloadCICDPrivileged(c, workload, v1.CreateVerb, requestUser, roles); err != nil {
			klog.ErrorS(err, "failed to auth cicd workload privileged",
				"workload", workload.Name, "user", c.GetString(common.UserName))
			return nil, err
		}
		v1.SetAnnotation(workload, v1.WorkloadCICDPrivilegedAuthzAnnotation, v1.TrueStr)
	}
	if err = h.authWorkloadStorage(c, workload, requestUser, roles); err != nil {
		klog.ErrorS(err, "failed to auth workload storage", "workload", workload.Name,
			"hostpath", workload.Spec.Hostpath, "user", c.GetString(common.UserName))
		return nil, err
	}
	if err = h.authWorkloadUserDirMounts(c, workload, requestUser, roles); err != nil {
		klog.ErrorS(err, "failed to auth workload userDirMounts", "workload", workload.Name,
			"user", c.GetString(common.UserName))
		return nil, err
	}
	if err = h.authWorkloadDockerInPod(c, workload, requestUser, roles); err != nil {
		klog.ErrorS(err, "failed to auth workload docker in pod", "workload", workload.Name,
			"user", c.GetString(common.UserName))
		return nil, err
	}

	for i, sec := range workload.Spec.Secrets {
		secret, err := h.getAndAuthorizeSecret(c.Request.Context(), sec.Id, workload.Spec.Workspace, requestUser, v1.GetVerb)
		if err != nil {
			klog.ErrorS(err, "failed to get workload secrets", "workload", workload.Name,
				"secret", sec.Id, "user", c.GetString(common.UserName))
			return nil, err
		}
		if err = refuseEvaluationKeySecretElsewhere(workload, secret); err != nil {
			return nil, err
		}
		workload.Spec.Secrets[i].Type = v1.SecretType(v1.GetSecretType(secret))
	}
	if err = authority.CheckKeyDirectories(c.Request.Context(), workload); err != nil {
		klog.ErrorS(err, "failed to auth workload for the API key", "workload", workload.Name,
			"user", c.GetString(common.UserName))
		return nil, err
	}
	if v1.GetUserId(workload) == "" {
		v1.SetLabel(workload, v1.UserIdLabel, requestUser.Name)
	}
	if v1.GetUserName(workload) == "" {
		v1.SetAnnotation(workload, v1.UserNameAnnotation, v1.GetUserName(requestUser))
	}
	runtimeCond, err := h.authWorkloadCreateRuntime(c, workload, requestUser, roles)
	if err != nil {
		klog.ErrorS(err, "failed to auth workload timeout", "workload", workload.Name,
			"timeout", workload.GetTimeout(), "user", c.GetString(common.UserName))
		return nil, err
	}
	var exemptCond *metav1.Condition
	if isLowUtilExempt(workload) {
		if err = h.authWorkloadLowUtilExempt(c, workload, v1.CreateVerb, requestUser, roles); err != nil {
			klog.ErrorS(err, "failed to auth workload low utilization exemption", "workload", workload.Name,
				"user", c.GetString(common.UserName))
			return nil, err
		}
		exemptCond = newLowUtilExemptCondition(true, requestUserName(c, requestUser))
	}
	if err = h.checkRequiredNodes(c.Request.Context(), workload); err != nil {
		return nil, err
	}
	if err = h.attachCICDEncryptedAPIKey(c, workload, requestUser); err != nil {
		klog.ErrorS(err, "failed to attach CICD API key", "workload", workload.Name,
			"user", c.GetString(common.UserName))
		return nil, err
	}
	if err = h.Create(c.Request.Context(), workload); err != nil {
		return nil, err
	}
	if afterCreate != nil {
		if err = afterCreate(c.Request.Context()); err != nil {
			klog.ErrorS(err, "post-create workload cleanup failed", "workload", workload.Name)
		}
	}
	if err = h.updateWorkloadPhase(c.Request.Context(), workload, v1.WorkloadPending, nil); err != nil {
		return nil, err
	}
	// Written on its own: the Pending patch is dropped once a controller has set a phase.
	if runtimeCond != nil {
		if err = h.appendWorkloadCondition(c.Request.Context(), workload, runtimeCond); err != nil {
			klog.ErrorS(err, "failed to record the runtime extension", "workload", workload.Name)
		}
	}
	if exemptCond != nil {
		if err = h.appendWorkloadCondition(c.Request.Context(), workload, exemptCond); err != nil {
			klog.ErrorS(err, "failed to record the low utilization exemption", "workload", workload.Name)
		}
	}
	klog.Infof("create workload, name: %s, user: %s/%s, priority: %d, timeout: %d, resources: %s",
		workload.Name, c.GetString(common.UserName), c.GetString(common.UserId),
		workload.Spec.Priority, workload.GetTimeout(), string(jsonutils.MarshalSilently(workload.Spec.Resources)))
	return &view.CreateWorkloadResponse{WorkloadId: workload.Name}, nil
}

// cleanUpWorkloads cleans up workloads when workload creation fails
// It deletes the main workload and all preheat workloads if they exist,
// and cleans up any CICD secrets associated with the main workload
func (h *Handler) cleanUpWorkloads(ctx context.Context, mainWorkload *v1.Workload, preheatWorkloads []*v1.Workload) {
	h.cleanupCICDSecrets(ctx, mainWorkload)
	if len(preheatWorkloads) > 0 {
		for _, preheatWorkload := range preheatWorkloads {
			if err := h.Delete(ctx, preheatWorkload); err != nil && !apierrors.IsNotFound(err) {
				klog.ErrorS(err, "failed to delete preheat workload", "workload", preheatWorkload.Name)
			}
		}
	}
	// An empty UID means this request never created the object (e.g. AlreadyExists),
	// so a same-name workload that already exists must be left untouched.
	if mainWorkload != nil && mainWorkload.UID != "" {
		if err := h.Delete(ctx, mainWorkload); err != nil && !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete main workload", "workload", mainWorkload.Name)
		}
	}
}

// maxListBuildConcurrency caps how many workload list items are built in
// parallel. query.Limit is client-controlled and unbounded, so a fixed worker
// pool keeps a large page from spawning one goroutine / etcd Get per row.
const maxListBuildConcurrency = 16

// listWorkload implements the workload listing logic.
// Parses query parameters, builds database or etcd queries,
// and returns workloads matching the criteria.
func (h *Handler) listWorkload(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	query, err := parseListWorkloadQuery(c)
	if err != nil {
		return nil, err
	}
	ownOnly, err := h.authWorkloadList(c, query, requestUser, roles)
	if err != nil {
		return nil, err
	}

	dbSql, orderBy := cvtToListWorkloadSql(query)
	if ownOnly {
		dbSql = sqrl.And{dbSql, sqrl.Eq{dbclient.GetFieldTag(dbclient.GetWorkloadFieldTags(), "UserId"): requestUser.Name}}
	}
	ctx := c.Request.Context()
	workloads, err := h.dbClient.SelectWorkloadsForList(ctx, dbSql, orderBy, query.Limit, query.Offset)
	if err != nil {
		return nil, err
	}

	result := &view.ListWorkloadResponse{}
	if result.TotalCount, err = h.dbClient.CountWorkloads(ctx, dbSql); err != nil {
		return nil, err
	}

	// Batch-fetch GPU usage statistics for the page in one query to avoid an
	// N+1 lookup per workload.
	workloadIds := make([]string, 0, len(workloads))
	for _, w := range workloads {
		workloadIds = append(workloadIds, w.WorkloadId)
	}
	stats, err := h.dbClient.GetWorkloadStatisticsByWorkloadIDs(ctx, workloadIds)
	if err != nil {
		klog.V(4).InfoS("failed to batch get workload statistics", "error", err)
		stats = nil
	}

	// cvtDBWorkloadToResponseItem does a per-Pending-row etcd Get with no
	// inter-row dependency, so build the page items concurrently and write each
	// back to its original index to preserve the response order. Concurrency is
	// capped by a fixed worker pool (query.Limit is client-controlled and has no
	// upper bound) so a huge page cannot spawn one goroutine / etcd Get per row.
	items := make([]view.WorkloadResponseItem, len(workloads))
	idxCh := make(chan int, len(workloads))
	for i := range workloads {
		idxCh <- i
	}
	close(idxCh)
	workers := len(workloads)
	if workers > maxListBuildConcurrency {
		workers = maxListBuildConcurrency
	}
	_, _ = concurrent.Exec(workers, func() error {
		for i := range idxCh {
			w := workloads[i]
			item := h.cvtDBWorkloadToResponseItem(ctx, w)
			if ownOnly {
				item.Message = commonworkload.WithoutBlockerName(item.Message)
			}
			if stat := stats[w.WorkloadId]; stat != nil {
				item.AvgGpuUsage = stat.AvgGpuUsage3H
			} else {
				item.AvgGpuUsage = -1
			}
			items[i] = item
		}
		return nil
	})
	result.Items = items
	return result, nil
}

// authWorkloadList authorizes the list of the workloads the query names. ownOnly is true for a member of the workspace
// whose roles let them list their own workloads and not those of others: the list is then limited to their own.
func (h *Handler) authWorkloadList(c *gin.Context, query *view.ListWorkloadRequest,
	requestUser *v1.User, roles []*v1.Role) (ownOnly bool, err error) {
	all := generateWorkloadForAuth("", "", query.WorkspaceId, query.ClusterId)
	allowed, err := h.workloadActionAllowed(c, all, v1.ListVerb, requestUser, roles)
	if err != nil || allowed {
		return false, err
	}
	if commonuser.HasWorkspaceRight(extauth.ApplyOverlay(c.Request.Context(), requestUser), query.WorkspaceId) {
		own := generateWorkloadForAuth("", requestUser.Name, query.WorkspaceId, query.ClusterId)
		if allowed, err = h.workloadActionAllowed(c, own, v1.ListVerb, requestUser, roles); err != nil || allowed {
			return allowed, err
		}
	}
	return false, h.authWorkloadAction(c, all, v1.ListVerb, v1.WorkloadKind, requestUser, roles)
}

// getWorkload implements the logic for retrieving a single workload's detailed information.
// Supports both database and etcd backends and includes authorization checks.
func (h *Handler) getWorkload(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewInternalError("the database function is not enabled")
	}

	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	name := c.GetString(common.Name)
	ctx := c.Request.Context()
	dbWorkload, err := h.dbClient.GetWorkload(ctx, name)
	if err != nil {
		return nil, err
	}
	adminWorkload := generateWorkloadForAuth(name, dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
	// A caller who may list the workloads of the workspace reads the spec to clone it. The response
	// masks credential env values and omits secrets for anyone but the owner and system
	// administrators; the get grant still guards logs, services and SSH.
	allowed, err := h.workloadActionAllowed(c, adminWorkload, v1.GetVerb, requestUser, roles)
	if err == nil && !allowed {
		allowed, err = h.workloadActionAllowed(c, adminWorkload, v1.ListVerb, requestUser, roles)
	}
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, h.authWorkloadAction(c, adminWorkload, v1.GetVerb, v1.WorkloadKind, requestUser, roles)
	}
	scope, err := h.accessController.WorkloadScope(c)
	if err != nil {
		return nil, err
	}
	result := h.cvtDBWorkloadToGetResponse(ctx, requestUser, roles, dbWorkload)
	if scope.OwnOnly(dbWorkload.Workspace) != "" {
		result.Message = commonworkload.WithoutBlockerName(result.Message)
		for i := range result.Conditions {
			result.Conditions[i].Message = commonworkload.WithoutBlockerName(result.Conditions[i].Message)
		}
	}
	return result, nil
}

// deleteWorkload implements single workload deletion logic.
// Handles deletion from both etcd and database with proper authorization.
func (h *Handler) deleteWorkload(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	name := c.GetString(common.Name)
	return h.deleteWorkloadImpl(c, name, requestUser, roles)
}

// deleteWorkloads implements batch workload deletion logic.
// Processes multiple workload deletions concurrently with error handling.
func (h *Handler) deleteWorkloads(c *gin.Context) (interface{}, error) {
	return h.handleBatchWorkloads(c, BatchDelete)
}

// deleteWorkloadImpl performs the actual deletion of a workload.
// Handles deletion from both etcd and database based on system configuration.
func (h *Handler) deleteWorkloadImpl(c *gin.Context, name string, requestUser *v1.User, roles []*v1.Role) (interface{}, error) {
	adminWorkload, err := h.getAdminWorkload(c.Request.Context(), name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
	} else {
		if err = h.authWorkloadAction(c, adminWorkload, v1.DeleteVerb, v1.WorkloadKind, requestUser, roles); err != nil {
			return nil, err
		}
		message := fmt.Sprintf("the workload is deleted by %s", c.GetString(common.UserName))
		if err = h.deleteAdminWorkload(c.Request.Context(), adminWorkload, requestUserId(c, requestUser), message); err != nil {
			return nil, err
		}
	}

	if commonconfig.IsDBEnable() {
		dbWorkload, err := h.dbClient.GetWorkload(c.Request.Context(), name)
		if err != nil {
			return nil, commonerrors.IgnoreFound(err)
		}
		adminWorkload = generateWorkloadForAuth(name, dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
		if err = h.authWorkloadAction(c, adminWorkload, v1.DeleteVerb, v1.WorkloadKind, requestUser, roles); err != nil {
			return nil, err
		}
		if err = h.dbClient.SetWorkloadDeleted(c.Request.Context(), name); err != nil {
			return nil, err
		}
	}
	klog.Infof("delete workload %s by user %s/%s",
		name, c.GetString(common.UserName), c.GetString(common.UserId))
	return nil, nil
}

// deleteAdminWorkload removes a workload from the Kubernetes cluster.
// Sets the workload phase to stopped and deletes the resource from etcd.
// userId is the id of the user who stops the workload.
func (h *Handler) deleteAdminWorkload(ctx context.Context, adminWorkload *v1.Workload, userId, message string) error {
	h.recordManualStop(ctx, adminWorkload, userId)
	cond := &metav1.Condition{
		Type:               string(v1.AdminStopped),
		Status:             metav1.ConditionTrue,
		Message:            message,
		LastTransitionTime: metav1.NewTime(time.Now()),
		Reason:             commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(adminWorkload)),
	}
	if err := h.updateWorkloadPhase(ctx, adminWorkload, v1.WorkloadStopped, cond); err != nil {
		return err
	}
	if err := h.Delete(ctx, adminWorkload); err != nil {
		return err
	}

	return nil
}

// stopWorkload implements single workload stopping logic.
// Marks the workload as stopped in both etcd and database.
func (h *Handler) stopWorkload(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	name := c.GetString(common.Name)
	return h.stopWorkloadImpl(c, name, requestUser, roles)
}

// stopWorkloads implements batch workload stopping logic.
// Processes multiple workload stops concurrently with error handling.
func (h *Handler) stopWorkloads(c *gin.Context) (interface{}, error) {
	return h.handleBatchWorkloads(c, BatchStop)
}

// stopWorkloadImpl performs the actual stopping of a workload.
// Handles stopping in both etcd and database based on system configuration.
func (h *Handler) stopWorkloadImpl(c *gin.Context, name string, requestUser *v1.User, roles []*v1.Role) (interface{}, error) {
	adminWorkload, err := h.getAdminWorkload(c.Request.Context(), name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		if !commonconfig.IsDBEnable() {
			return nil, nil
		}
		dbWorkload, err := h.dbClient.GetWorkload(c.Request.Context(), name)
		if err != nil {
			return nil, commonerrors.IgnoreFound(err)
		}
		phase := dbutils.ParseNullString(dbWorkload.Phase)
		if phase == string(v1.WorkloadStopped) || phase == string(v1.WorkloadSucceeded) || phase == string(v1.WorkloadFailed) {
			return nil, nil
		}
		adminWorkload = generateWorkloadForAuth(name,
			dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
		if err = h.authWorkloadAction(c, adminWorkload, v1.DeleteVerb, v1.WorkloadKind, requestUser, roles); err != nil {
			return nil, err
		}
		if err = h.dbClient.SetWorkloadStopped(c.Request.Context(), name); err != nil {
			return nil, err
		}
	} else {
		if adminWorkload.IsEnd() {
			return nil, nil
		}
		if err = h.authWorkloadAction(c, adminWorkload, v1.DeleteVerb, v1.WorkloadKind, requestUser, roles); err != nil {
			return nil, err
		}
		message := fmt.Sprintf("the workload is stopped by %s", c.GetString(common.UserName))
		if err = h.deleteAdminWorkload(c.Request.Context(), adminWorkload, requestUserId(c, requestUser), message); err != nil {
			return nil, err
		}
	}
	klog.Infof("stop workload %s by user %s/%s",
		name, c.GetString(common.UserName), c.GetString(common.UserId))
	return nil, nil
}

// recordManualStop records on a workload that is stopped by a user the manual stop reason and the user's id, so
// that the removal of its pods can state both (see commonworkload.RecordManualStop). A failure is logged and does
// not block the stop.
func (h *Handler) recordManualStop(ctx context.Context, workload *v1.Workload, userId string) {
	if err := commonworkload.RecordManualStop(ctx, h.Client, workload, userId); err != nil {
		klog.ErrorS(err, "failed to record the stop reason", "workload", workload.Name)
	}
}

// patchWorkload implements partial update logic for a workload.
// Parses the patch request, validates authorization, and applies changes.
func (h *Handler) patchWorkload(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	roles := h.accessController.GetRoles(ctx, requestUser)

	name := c.GetString(common.Name)
	adminWorkload, err := h.getAdminWorkload(ctx, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewInternalError("The workload can only be edited when it is running.")
		}
		return nil, err
	}

	req := &view.PatchWorkloadRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	timeoutChange, err := h.authWorkloadUpdate(c, adminWorkload, requestUser, roles, req)
	if err != nil {
		return nil, err
	}
	var exemptCond *metav1.Condition
	if req.LowUtilizationExempt != nil && *req.LowUtilizationExempt != isLowUtilExempt(adminWorkload) {
		if err = h.authWorkloadLowUtilExempt(c, adminWorkload, v1.UpdateVerb, requestUser, roles); err != nil {
			return nil, err
		}
		exemptCond = newLowUtilExemptCondition(*req.LowUtilizationExempt, requestUserName(c, requestUser))
	}

	authorized := adminWorkload.UID
	if err = backoff.ConflictRetry(func() error {
		var innerError error
		storedEnv := adminWorkload.Spec.Env
		if innerError = applyWorkloadPatch(adminWorkload, req); innerError != nil {
			return innerError
		}
		if addsCredentialEnv(adminWorkload.Spec.Env, storedEnv) {
			authority.CloseToKeyDirectories(ctx, adminWorkload)
		}
		timeoutChange.apply(adminWorkload)
		if innerError = h.updateWorkload(ctx, adminWorkload, requestUser, req); innerError == nil {
			return nil
		}
		if apierrors.IsConflict(innerError) {
			adminWorkload, _ = h.getAdminWorkload(ctx, name)
			// One created again under the same id is another workload, which nobody authorized.
			if adminWorkload == nil || adminWorkload.UID != authorized {
				return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("The workload %s is not found", name))
			}
			// The change it met may have closed the workload to the key.
			if err := authority.CheckKeyDirectories(ctx, adminWorkload); err != nil {
				return err
			}
		}
		return innerError
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update workload", "name", name)
		return nil, err
	}
	if timeoutChange != nil && timeoutChange.condition != nil {
		if err = h.appendWorkloadCondition(ctx, adminWorkload, timeoutChange.condition); err != nil {
			klog.ErrorS(err, "failed to record the runtime extension", "name", adminWorkload.Name)
		}
	}
	if exemptCond != nil {
		if err = h.appendWorkloadCondition(ctx, adminWorkload, exemptCond); err != nil {
			klog.ErrorS(err, "failed to record the low utilization exemption", "name", adminWorkload.Name)
		}
	}
	klog.Infof("update workload, name: %s, request: %s, request.user: %s",
		name, string(jsonutils.MarshalSilently(sanitizePatchWorkloadRequestForLog(req))), c.GetString(common.UserId))
	return nil, nil
}

// isolateWorkload prepares a workload that is about to be created for an isolated user: the one who creates it,
// or the one it belongs to when somebody else resumes it (authority.IsolateWorkload). A kind whose Pods read
// the Pods of the workspace is refused, because these belong to other users, and so is one with privileged
// containers that somebody else resumes: the grant for these is not the owner's, who may open a shell in it.
func (h *Handler) isolateWorkload(ctx context.Context, requestUser *v1.User, workload *v1.Workload) error {
	authority.IsolateWorkload(ctx, requestUser, workload)
	if owner := v1.GetUserId(workload); owner != "" && owner != requestUser.Name {
		user, err := h.getAdminUser(ctx, owner)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil {
			ownerCtx := authority.WithRecordedGroups(ctx, user)
			authority.IsolateWorkload(ownerCtx, user, workload)
			if authority.IsIsolated(ownerCtx, user) {
				// Without its workspace, Docker in Pod counts as privileged.
				workspace, _ := h.getAdminWorkspace(ctx, workload.Spec.Workspace)
				if commonworkload.RunsPrivileged(workload) || commonworkload.DockerInPodNeedsGrant(workload, workspace) {
					return commonerrors.NewForbidden("a workload of an isolated user cannot run privileged containers")
				}
			}
		}
	}
	if v1.IsNodeVolumesOff(workload) && commonworkload.HasPodReaderTemplate(workload) {
		return commonerrors.NewForbidden(fmt.Sprintf("an isolated user cannot create a %s workload", workload.SpecKind()))
	}
	return nil
}

// authWorkloadUpdate performs authorization checks for workload update.
// The returned change, nil when there is none, is what the patch does to the
// runtime-extended-by mark.
func (h *Handler) authWorkloadUpdate(c *gin.Context, adminWorkload *v1.Workload,
	requestUser *v1.User, roles []*v1.Role, request *view.PatchWorkloadRequest) (*runtimeChange, error) {
	var err error
	var change *runtimeChange
	if err = h.authWorkloadAction(c, adminWorkload, v1.UpdateVerb, v1.WorkloadKind, requestUser, roles); err != nil {
		return nil, err
	}
	// What a change puts into the workload runs with the mounts the workload has.
	if err = authority.CheckKeyDirectories(c.Request.Context(), adminWorkload); err != nil {
		return nil, err
	}
	if err = authority.CheckIsolation(c.Request.Context(), requestUser, adminWorkload); err != nil {
		return nil, err
	}
	if request.Priority != nil && *request.Priority != adminWorkload.Spec.Priority {
		priorityKind := generatePriority(*request.Priority)
		if err = h.authWorkloadAction(c, adminWorkload, v1.UpdateVerb, priorityKind, requestUser, roles); err != nil {
			return nil, err
		}
	}
	if request.Timeout != nil && (adminWorkload.Spec.Timeout == nil || *request.Timeout != *adminWorkload.Spec.Timeout) {
		ceiling, err := h.runtimeCeiling(c.Request.Context(), adminWorkload)
		if err != nil {
			return nil, err
		}
		if aboveRuntimeCeiling(*request.Timeout, ceiling) {
			if err = h.authWorkloadLongRuntime(c, adminWorkload, v1.UpdateVerb, *request.Timeout, ceiling,
				requestUser, roles); err != nil {
				return nil, err
			}
			change = &runtimeChange{
				extendedBy: requestUser.Name,
				condition: commonworkload.NewRuntimeExtendedCondition(fmt.Sprintf(
					"runtime extended from %s to %s by %s", commonworkload.FormatRuntime(adminWorkload.GetTimeout()),
					commonworkload.FormatRuntime(*request.Timeout), requestUserName(c, requestUser))),
			}
		} else if ceiling > 0 {
			change = &runtimeChange{}
		}
	}
	// A change to a workload that asked for privileged mode changes what runs privileged, so it takes
	// the grant its creation took.
	if v1.IsPrivileged(adminWorkload) {
		if err = h.authWorkloadPrivileged(c, adminWorkload, v1.UpdateVerb, requestUser, roles); err != nil {
			return nil, err
		}
	}
	// A change to a workload that runs the privileged Docker daemon of Docker in Pod changes what
	// reaches that daemon, so it takes the grant its creation took.
	if v1.GetAnnotation(adminWorkload, v1.WorkloadDockerInPodAuthzAnnotation) == v1.TrueStr {
		if err = h.authWorkloadPrivileged(c, adminWorkload, v1.UpdateVerb, requestUser, roles); err != nil {
			return nil, err
		}
	}
	// A change to a CI/CD workload whose template runs privileged containers takes the grant its
	// creation took.
	if commonworkload.HasPrivilegedTemplate(adminWorkload) {
		if err = h.authWorkloadCICDPrivileged(c, adminWorkload, v1.UpdateVerb, requestUser, roles); err != nil {
			return nil, err
		}
	}
	// An evaluation that holds API keys would hand them to whatever it runs instead, so what it
	// runs is changed by a system administrator only, with a credential that is not limited.
	if commonworkload.HoldsEvaluationKeys(adminWorkload) &&
		(request.EntryPoints != nil || request.Images != nil || request.Env != nil) {
		if err = authority.RefuseLimitedCredential(c); err != nil {
			return nil, err
		}
		if err = h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
			Context: c.Request.Context(), User: requestUser, UserId: c.GetString(common.UserId)}, false); err != nil {
			return nil, err
		}
	}
	// A change to a workload that mounts whole volumes changes what runs with them, so it takes
	// the administrator its creation took.
	if v1.GetAnnotation(adminWorkload, v1.WorkloadUserDirMountsOffAnnotation) == v1.TrueStr {
		if err = h.requireUserDirMountsAdmin(c, requestUser, roles); err != nil {
			return nil, err
		}
	}
	return change, nil
}

// runtimeChange is what a timeout change does to WorkloadRuntimeExtendedByAnnotation.
type runtimeChange struct {
	// The user who set a timeout above the ceiling; empty removes the mark.
	extendedBy string
	// The timeline entry to record once the change is stored, if any.
	condition *metav1.Condition
}

// apply sets or removes the mark. A nil change leaves the workload as it is.
func (r *runtimeChange) apply(workload *v1.Workload) {
	if r == nil {
		return
	}
	if r.extendedBy == "" {
		v1.RemoveAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation)
		return
	}
	v1.SetAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation, r.extendedBy)
}

// authWorkloadCreateRuntime checks the workload/long-runtime grant for a new workload whose timeout
// is above its runtime ceiling, and marks it with WorkloadRuntimeExtendedByAnnotation. The mark is
// removed first, so a workload never carries it unless this check set it. When it is set, the
// timeline entry to record is returned. A timeout that is unset or 0 or less, as a clone or resume
// of a workload without a timeout sends, is filled from the ceiling by the webhook and needs nothing.
func (h *Handler) authWorkloadCreateRuntime(c *gin.Context, workload *v1.Workload,
	requestUser *v1.User, roles []*v1.Role) (*metav1.Condition, error) {
	v1.RemoveAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation)
	if workload.Spec.Timeout == nil || *workload.Spec.Timeout <= 0 {
		return nil, nil
	}
	ceiling, err := h.runtimeCeiling(c.Request.Context(), workload)
	if err != nil || !aboveRuntimeCeiling(*workload.Spec.Timeout, ceiling) {
		return nil, err
	}
	if err = h.authWorkloadLongRuntime(c, workload, v1.CreateVerb, *workload.Spec.Timeout, ceiling,
		requestUser, roles); err != nil {
		return nil, err
	}
	v1.SetAnnotation(workload, v1.WorkloadRuntimeExtendedByAnnotation, requestUser.Name)
	return commonworkload.NewRuntimeExtendedCondition(fmt.Sprintf("runtime set to %s by %s, above the policy limit %s",
		commonworkload.FormatRuntime(*workload.Spec.Timeout), requestUserName(c, requestUser),
		commonworkload.FormatRuntime(ceiling))), nil
}

// requestUserName is the name of the requesting user for messages, or its id when it has none.
func requestUserName(c *gin.Context, requestUser *v1.User) string {
	if name := c.GetString(common.UserName); name != "" {
		return name
	}
	if requestUser == nil {
		return ""
	}
	return requestUser.Name
}

// requestUserId is the id of the requesting user, or empty when it is not known.
func requestUserId(c *gin.Context, requestUser *v1.User) string {
	if id := c.GetString(common.UserId); id != "" {
		return id
	}
	if requestUser == nil {
		return ""
	}
	return requestUser.Name
}

// appendWorkloadCondition adds one timeline entry to the workload status. Unlike
// updateWorkloadPhase it does not skip a type the workload already has.
func (h *Handler) appendWorkloadCondition(ctx context.Context, workload *v1.Workload, cond *metav1.Condition) error {
	name := workload.Name
	return backoff.ConflictRetry(func() error {
		base := workload.DeepCopy()
		workload.Status.Conditions = append(workload.Status.Conditions, *cond)
		err := h.Status().Patch(ctx, workload, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			latest, getErr := h.getAdminWorkload(ctx, name)
			if getErr != nil {
				return getErr
			}
			workload = latest
		}
		return err
	}, defaultRetryCount, defaultRetryDelay)
}

// isLowUtilExempt reports whether the workload is kept out of the low utilization policy.
func isLowUtilExempt(workload *v1.Workload) bool {
	return v1.GetAnnotation(workload, v1.WorkloadLowUtilExemptAnnotation) == v1.TrueStr
}

// setLowUtilExempt sets or removes WorkloadLowUtilExemptAnnotation, which only the apiserver writes:
// it drops every primus-safe annotation a request carries.
func setLowUtilExempt(workload *v1.Workload, exempt bool) {
	if exempt {
		v1.SetAnnotation(workload, v1.WorkloadLowUtilExemptAnnotation, v1.TrueStr)
		return
	}
	v1.RemoveAnnotation(workload, v1.WorkloadLowUtilExemptAnnotation)
}

func newLowUtilExemptCondition(exempt bool, user string) *metav1.Condition {
	reason, message := "Cleared", "put back under the low utilization policy by "+user
	if exempt {
		reason, message = "Set", "exempted from the low utilization policy by "+user
	}
	return &metav1.Condition{
		Type:               string(v1.LowUtilizationExempt),
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(time.Now().UTC()),
	}
}

// lowUtilExemptFromConditions tells from the last LowUtilizationExempt entry whether the workload is
// exempt, for a workload whose object is gone.
func lowUtilExemptFromConditions(conditions []metav1.Condition) bool {
	for i := len(conditions) - 1; i >= 0; i-- {
		if conditions[i].Type == string(v1.LowUtilizationExempt) {
			return conditions[i].Reason == "Set"
		}
	}
	return false
}

// authWorkloadLowUtilExempt checks the workload/low-util-exempt grant in the workload's workspace.
// Among the built-in roles workspace-admin (in the workspaces it manages) and system-admin hold it.
func (h *Handler) authWorkloadLowUtilExempt(c *gin.Context, workload *v1.Workload, verb v1.RoleVerb,
	requestUser *v1.User, roles []*v1.Role) error {
	err := h.authWorkloadAction(c, workload, verb, authority.WorkloadLowUtilExemptKind, requestUser, roles)
	if err != nil && apierrors.IsForbidden(err) {
		return commonerrors.NewForbidden(fmt.Sprintf("setting or clearing lowUtilizationExempt on a workload "+
			"in workspace %s requires the %s grant in the workspace",
			workload.Spec.Workspace, authority.WorkloadLowUtilExemptKind))
	}
	return err
}

// aboveRuntimeCeiling reports whether a timeout is above a set ceiling. No timeout is above it.
func aboveRuntimeCeiling(timeout, ceiling int) bool {
	return ceiling > 0 && (timeout > ceiling || timeout <= 0)
}

// authWorkloadLongRuntime checks the workload/long-runtime grant in the workload's workspace for a
// timeout above the runtime ceiling. Among the built-in roles workspace-admin (in the workspaces it
// manages) and system-admin hold it.
func (h *Handler) authWorkloadLongRuntime(c *gin.Context, workload *v1.Workload, verb v1.RoleVerb,
	timeout, ceiling int, requestUser *v1.User, roles []*v1.Role) error {
	err := h.authWorkloadAction(c, workload, verb, authority.WorkloadLongRuntimeKind, requestUser, roles)
	if err != nil && apierrors.IsForbidden(err) {
		commonpolicy.RejectionsTotal.WithLabelValues(commonquota.WorkspaceID(workload), commonpolicy.RejectTimeout).Inc()
		return commonerrors.NewForbidden(fmt.Sprintf("timeout %s is above the limit of %s for %s workloads "+
			"in workspace %s; a longer or unlimited timeout requires the %s grant in the workspace",
			commonworkload.FormatRuntime(timeout), commonworkload.FormatRuntime(ceiling),
			commonworkload.GetScope(workload), workload.Spec.Workspace, authority.WorkloadLongRuntimeKind))
	}
	return err
}

// runtimeCeiling is the timeout ceiling, in seconds, the Policies give the workload. Zero means no
// timeout.
func (h *Handler) runtimeCeiling(ctx context.Context, workload *v1.Workload) (int, error) {
	ceiling, _, err := commonpolicy.RuntimeCeiling(ctx, h.Client, v1.GetUserId(workload),
		commonquota.WorkspaceID(workload), workload.SpecKind())
	return ceiling, err
}

// authWorkloadPrivileged checks the workload/privileged grant in the workload's workspace for a
// workload that asks for privileged mode. Among the built-in roles the important-user role (important
// users, and the owner for update), workspace-admin (in the workspaces it manages) and system-admin
// hold it.
func (h *Handler) authWorkloadPrivileged(c *gin.Context, workload *v1.Workload, verb v1.RoleVerb,
	requestUser *v1.User, roles []*v1.Role) error {
	return h.authWorkloadAction(c, workload, verb, authority.WorkloadPrivilegedKind, requestUser, roles)
}

// authWorkloadCICDPrivileged checks the workload/cicd-privileged grant in the workload's workspace for
// a CI/CD kind whose chart template runs privileged containers (commonworkload.HasPrivilegedTemplate).
// Among the built-in roles the default role (workspace members, and the owner for update),
// workspace-admin (in the workspaces it manages) and system-admin hold it.
func (h *Handler) authWorkloadCICDPrivileged(c *gin.Context, workload *v1.Workload, verb v1.RoleVerb,
	requestUser *v1.User, roles []*v1.Role) error {
	err := h.authWorkloadAction(c, workload, verb, authority.WorkloadCICDPrivilegedKind, requestUser, roles)
	if err != nil && apierrors.IsForbidden(err) {
		return commonerrors.NewForbidden(fmt.Sprintf("%s workloads run privileged containers; to %s one "+
			"in workspace %s requires the %s grant in the workspace", workload.SpecKind(), verb,
			workload.Spec.Workspace, authority.WorkloadCICDPrivilegedKind))
	}
	return err
}

// updateWorkload updates the workload in the system and handles CICD auth secret updates.
func (h *Handler) updateWorkload(ctx context.Context,
	adminWorkload *v1.Workload, requestUser *v1.User, req *view.PatchWorkloadRequest) error {
	if err := h.validateCICDProxyReference(ctx, adminWorkload, requestUser); err != nil {
		return err
	}
	if req.GitHubApp != nil {
		if !commonworkload.IsCICDGithubRunner(adminWorkload) {
			return errGithubAppKind
		}
		if err := validateGithubRunnerApp(req.GitHubApp); err != nil {
			return err
		}
	}
	err := h.Update(ctx, adminWorkload)
	if err != nil {
		return err
	}

	if commonworkload.IsCICDScalingRunnerSet(adminWorkload) {
		auth := normalizeCICDGitHubAuth(req.GitHubAuth, requestEnv(req))
		if auth != nil || req.ProxyAuth != nil {
			patch := client.MergeFrom(adminWorkload.DeepCopy())
			rotation, secretErr := h.updateCICDSecret(ctx, adminWorkload, requestUser, auth, req.ProxyAuth)
			if secretErr != nil {
				klog.ErrorS(secretErr, "failed to update cicd secret")
				return secretErr
			}
			// The rotation is only durable once the annotation lands. Until then the
			// stored workload still points at the previous secret, so a failed patch
			// discards the replacement and leaves the previous secret intact; the
			// superseded one is dropped only after the patch succeeds.
			if err = h.Patch(ctx, adminWorkload, patch); err != nil {
				klog.ErrorS(err, "failed to patch workload")
				h.discardRolledBackCICDSecret(ctx, adminWorkload, rotation, requestUser)
				return err
			}
			h.deleteSupersededCICDSecret(ctx, rotation, requestUser)
		}
	}
	if commonworkload.IsCICDGithubRunner(adminWorkload) {
		auth := githubRunnerAuthFromPatch(req)
		proxyAuth := req.ProxyAuth
		if auth != nil || proxyAuth != nil {
			patch := client.MergeFrom(adminWorkload.DeepCopy())
			rotation, secretErr := h.updateGithubRunnerSecret(
				ctx, adminWorkload, requestUser, auth, proxyAuth)
			if secretErr != nil {
				klog.ErrorS(secretErr, "failed to update github runner secret")
				return secretErr
			}
			if err = h.Patch(ctx, adminWorkload, patch); err != nil {
				klog.ErrorS(err, "failed to patch workload")
				h.discardRolledBackCICDSecret(ctx, adminWorkload, rotation, requestUser)
				return err
			}
			// Dispatcher prunes historical credentials only after the data-plane
			// StatefulSet references the replacement Secret.
		}
		if req.GitHubApp != nil {
			if err = h.replaceGithubRunnerApp(ctx, adminWorkload, requestUser, req.GitHubApp); err != nil {
				return err
			}
		}
	}
	return nil
}

// getWorkloadPodLog implements the logic for retrieving pod logs for a workload.
// Fetches logs from the Kubernetes cluster and formats them for the response.
func (h *Handler) getWorkloadPodLog(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	workload, err := h.getAdminWorkload(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.authWorkloadAction(c, workload, v1.GetVerb, v1.WorkloadKind, requestUser, roles); err != nil {
		return nil, err
	}

	k8sClients, err := commonutils.GetK8sClientFactory(h.clientManager, v1.GetClusterId(workload))
	if err != nil {
		return nil, err
	}
	podName := strings.TrimSpace(c.Param(common.PodId))
	if _, err = getPodOfWorkload(c.Request.Context(), k8sClients.ClientSet(), workload, podName); err != nil {
		return nil, err
	}
	mainContainerName := commonworkload.GetMainContainerByPod(workload, workload.SpecKind(), podName)
	podLogs, err := h.getPodLog(c, k8sClients.ClientSet(),
		workload.Spec.Workspace, podName, mainContainerName)
	if err != nil {
		return nil, err
	}
	return &view.GetWorkloadPodLogResponse{
		WorkloadId: workload.Name,
		PodId:      podName,
		Namespace:  workload.Spec.Workspace,
		Logs:       strings.Split(string(podLogs), "\n"),
	}, nil
}

// updateWorkloadPhase updates the phase of a workload and optionally adds a condition.
// Handles status updates including setting end time for stopped workloads.
func (h *Handler) updateWorkloadPhase(ctx context.Context,
	workload *v1.Workload, phase v1.WorkloadPhase, cond *metav1.Condition) error {
	shouldUpdateConditions := func(workload *v1.Workload, cond *metav1.Condition) bool {
		if cond == nil {
			return false
		}
		return meta.FindStatusCondition(workload.Status.Conditions, cond.Type) == nil
	}
	name := workload.Name
	if err := backoff.ConflictRetry(func() error {
		if phase == workload.Status.Phase && !shouldUpdateConditions(workload, cond) {
			return nil
		}
		// An ended phase is final and never moves back to a non-ended phase.
		if v1.IsWorkloadPhaseEnded(workload.Status.Phase) && !v1.IsWorkloadPhaseEnded(phase) {
			return nil
		}
		// Build a minimal JSON merge patch for status sub-resource with RV precondition
		statusPatch := map[string]any{}
		if phase != workload.Status.Phase {
			statusPatch["phase"] = phase
			if phase == v1.WorkloadStopped && workload.Status.EndTime == nil {
				statusPatch["endTime"] = &metav1.Time{Time: time.Now().UTC()}
			}
		}
		if shouldUpdateConditions(workload, cond) {
			statusPatch["conditions"] = append(workload.Status.Conditions, *cond)
		}
		patchObj := map[string]any{
			"metadata": map[string]any{
				"resourceVersion": workload.ResourceVersion,
			},
			"status": statusPatch,
		}
		p := jsonutils.MarshalSilently(patchObj)
		if innerError := h.Status().Patch(ctx, workload, client.RawPatch(apitypes.MergePatchType, p)); innerError == nil {
			return nil
		} else {
			if apierrors.IsConflict(innerError) {
				if workload, _ = h.getAdminWorkload(ctx, name); workload == nil {
					return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("The workload %s is not found", name))
				}
				// Pending is only an initial phase; never overwrite a phase set by a controller.
				if phase == v1.WorkloadPending && workload.Status.Phase != "" {
					return nil
				}
			}
			return innerError
		}
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update workload status", "name", workload.Name)
		return err
	}
	return nil
}

// getAdminWorkload retrieves a workload resource by ID from etcd.
// Returns an error if the workload doesn't exist or the ID is empty.
func (h *Handler) getAdminWorkload(ctx context.Context, workloadId string) (*v1.Workload, error) {
	if workloadId == "" {
		return nil, commonerrors.NewBadRequest("the workloadId is empty")
	}
	workload := &v1.Workload{}
	if err := h.Get(ctx, client.ObjectKey{Name: workloadId}, workload); err != nil {
		return nil, err
	}
	return workload.DeepCopy(), nil
}

// getWorkloadForAuth retrieves a workload for authorization purposes.
// Supports both database and etcd backends. From the database it includes the information for
// auth checks, the times and the conditions of the workload.
func (h *Handler) getWorkloadForAuth(ctx context.Context, workloadId string) (*v1.Workload, error) {
	if !commonconfig.IsDBEnable() {
		return h.getAdminWorkload(ctx, workloadId)
	}
	dbWorkload, err := h.dbClient.GetWorkload(ctx, workloadId)
	if err != nil {
		return nil, err
	}
	adminWorkload := generateWorkloadForAuth(workloadId, dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
	json.Unmarshal([]byte(dbWorkload.GVK), &adminWorkload.Spec.GroupVersionKind)
	adminWorkload.UID = apitypes.UID(dbutils.ParseNullString(dbWorkload.WorkloadUId))
	adminWorkload.CreationTimestamp = metav1.NewTime(dbutils.ParseNullTime(dbWorkload.CreationTime))
	endTime := dbutils.ParseNullTime(dbWorkload.EndTime)
	if !endTime.IsZero() {
		adminWorkload.Status.EndTime = &metav1.Time{Time: endTime}
	}
	startTime := dbutils.ParseNullTime(dbWorkload.StartTime)
	if !startTime.IsZero() {
		adminWorkload.Status.StartTime = &metav1.Time{Time: startTime}
	}
	if str := dbutils.ParseNullString(dbWorkload.Conditions); str != "" {
		json.Unmarshal([]byte(str), &adminWorkload.Status.Conditions)
	}
	if runnerSetId := dbutils.ParseNullString(dbWorkload.ScaleRunnerSet); runnerSetId != "" {
		v1.SetAnnotation(adminWorkload, v1.CICDScaleSetIdAnnotation, runnerSetId)
	}
	if runnerId := dbutils.ParseNullString(dbWorkload.ScaleRunnerId); runnerId != "" {
		v1.SetLabel(adminWorkload, v1.CICDScaleRunnerIdLabel, runnerId)
	}
	return adminWorkload, nil
}

// getRunningWorkloads retrieves workloads that are currently running.
// Filters workloads based on cluster and workspace criteria.
func (h *Handler) getRunningWorkloads(ctx context.Context, clusterName string, workspaceNames []string) ([]*v1.Workload, error) {
	filterFunc := func(w *v1.Workload) bool {
		if w.IsEnd() || !v1.IsWorkloadDispatched(w) {
			return true
		}
		return false
	}
	return commonworkload.GetWorkloadsOfWorkspace(ctx, h.Client, clusterName, workspaceNames, filterFunc)
}

// authWorkloadAction performs authorization checks for workload-related actions.
// Validates if the requesting user has permission to perform the specified action on the workload.
func (h *Handler) authWorkloadAction(c *gin.Context,
	adminWorkload *v1.Workload, verb v1.RoleVerb, resourceKind string, requestUser *v1.User, roles []*v1.Role) error {
	return h.accessController.Authorize(workloadAccessInput(c, adminWorkload, verb, resourceKind, requestUser, roles))
}

// workloadActionAllowed reports whether the verb on the workload is granted, without logging or
// counting a refusal.
func (h *Handler) workloadActionAllowed(c *gin.Context,
	adminWorkload *v1.Workload, verb v1.RoleVerb, requestUser *v1.User, roles []*v1.Role) (bool, error) {
	return h.accessController.Allowed(workloadAccessInput(c, adminWorkload, verb, v1.WorkloadKind, requestUser, roles))
}

// workloadAccessInput builds the authorization input of a verb on a workload in its workspace.
func workloadAccessInput(c *gin.Context,
	adminWorkload *v1.Workload, verb v1.RoleVerb, resourceKind string, requestUser *v1.User, roles []*v1.Role) authority.AccessInput {
	var workspaces []string
	if adminWorkload.Spec.Workspace != "" {
		workspaces = append(workspaces, adminWorkload.Spec.Workspace)
	}
	resourceOwner := v1.GetUserId(adminWorkload)
	if verb == v1.CreateVerb {
		resourceOwner = ""
	}
	return authority.AccessInput{
		Context:       c.Request.Context(),
		ResourceKind:  resourceKind,
		ResourceOwner: resourceOwner,
		ResourceName:  adminWorkload.Name,
		Verb:          verb,
		Workspaces:    workspaces,
		User:          requestUser,
		UserId:        c.GetString(common.UserId),
		Roles:         roles,
	}
}

// authWorkloadStorage checks what the workload mounts from the node and its workspace: hostpath
// entries the workspace does not declare for the workload's scope need the workload/privileged
// grant (authority.AccessController.AuthorizeWorkloadHostPath), and the workspace volumes that
// require that grant are mounted only when the creator holds it
// (authority.AccessController.AuthorizeWorkloadPrivilegedVolumes).
func (h *Handler) authWorkloadStorage(c *gin.Context,
	workload *v1.Workload, requestUser *v1.User, roles []*v1.Role) error {
	var workspace *v1.Workspace
	if commonworkload.MayMountWorkspaceStorage(workload) {
		var err error
		if workspace, err = h.getAdminWorkspace(c.Request.Context(), workload.Spec.Workspace); err != nil {
			// Without hostpath entries the workspace only decides the volumes that require the
			// grant: a workspace that does not exist has none, and no mark is set.
			if len(workload.Spec.Hostpath) > 0 || !apierrors.IsNotFound(err) {
				return err
			}
			workspace = nil
		}
	}
	in := authority.AccessInput{
		Context: c.Request.Context(),
		User:    requestUser,
		UserId:  c.GetString(common.UserId),
		Roles:   roles,
	}
	if err := h.accessController.AuthorizeWorkloadHostPath(in, workload, workspace); err != nil {
		return err
	}
	return h.accessController.AuthorizeWorkloadPrivilegedVolumes(in, workload, workspace)
}

// userDirMountsOffForbidden is the reason a non-administrator gets for userDirMounts false.
const userDirMountsOffForbidden = "setting userDirMounts to false requires a system administrator"

// authWorkloadUserDirMounts keeps the opt-out mark of userDirMounts false only for a system
// administrator. The mark is removed first, so it stays on a workload only when this check passes.
func (h *Handler) authWorkloadUserDirMounts(c *gin.Context,
	workload *v1.Workload, requestUser *v1.User, roles []*v1.Role) error {
	wanted := v1.GetAnnotation(workload, v1.WorkloadUserDirMountsOffAnnotation) == v1.TrueStr
	v1.RemoveAnnotation(workload, v1.WorkloadUserDirMountsOffAnnotation)
	if !wanted {
		return nil
	}
	if err := h.requireUserDirMountsAdmin(c, requestUser, roles); err != nil {
		return err
	}
	v1.SetAnnotation(workload, v1.WorkloadUserDirMountsOffAnnotation, v1.TrueStr)
	return nil
}

// setDockerInPod records the request's dockerInPod on the workload. A request without the field
// records false, except for an EphemeralRunner or UnifiedJob that names a scale set, which stays
// unset and takes the value of the scale set at admission.
func setDockerInPod(workload *v1.Workload, dockerInPod *bool) {
	if dockerInPod == nil && workload.GetEnv(common.ScaleRunnerSetID) != "" &&
		(commonworkload.IsCICDEphemeralRunner(workload) || workload.SpecKind() == common.UnifiedJobKind) {
		return
	}
	v1.SetAnnotation(workload, v1.WorkloadDockerInPodAnnotation,
		strconv.FormatBool(dockerInPod != nil && *dockerInPod))
}

// dockerInPodOfRecord returns the Docker in Pod value of a stored workload of the given kind. A
// record that stores none reports what a workload of the kind without the annotation runs with.
func dockerInPodOfRecord(dbWorkload *dbclient.Workload, kind string) bool {
	if dbWorkload.DockerInPod.Valid {
		return dbWorkload.DockerInPod.Bool
	}
	return commonworkload.DockerInPodWithoutValue(kind)
}

// authWorkloadDockerInPod authorizes Docker in Pod on create. A workspace with external capacity and
// a kind with a privileged template (authorized by workload/cicd-privileged) need nothing more. Any
// other workload takes the workload/privileged grant in its workspace and is marked with
// WorkloadDockerInPodAuthzAnnotation. The mark is removed first, so it stays on a workload only
// when this check set it.
func (h *Handler) authWorkloadDockerInPod(c *gin.Context,
	workload *v1.Workload, requestUser *v1.User, roles []*v1.Role) error {
	v1.RemoveAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation)
	if !commonworkload.DockerInPodNeedsGrant(workload, nil) {
		return nil
	}
	workspace, err := h.getAdminWorkspace(c.Request.Context(), workload.Spec.Workspace)
	if err != nil {
		return err
	}
	if !commonworkload.DockerInPodNeedsGrant(workload, workspace) {
		return nil
	}
	if err = h.authWorkloadPrivileged(c, workload, v1.CreateVerb, requestUser, roles); err != nil {
		if apierrors.IsForbidden(err) {
			return commonerrors.NewForbidden(fmt.Sprintf("Docker in Pod runs a privileged Docker daemon in "+
				"workspace %s; turning it on requires the %s grant in the workspace",
				workload.Spec.Workspace, authority.WorkloadPrivilegedKind))
		}
		return err
	}
	v1.SetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
	return nil
}

// requireUserDirMountsAdmin requires a system administrator, with the userDirMounts reason on refusal.
func (h *Handler) requireUserDirMountsAdmin(c *gin.Context, requestUser *v1.User, roles []*v1.Role) error {
	if h.accessController == nil {
		return commonerrors.NewForbidden(userDirMountsOffForbidden)
	}
	in := authority.AccessInput{
		Context: c.Request.Context(),
		User:    requestUser,
		UserId:  c.GetString(common.UserId),
		Roles:   roles,
	}
	if err := h.accessController.AuthorizeSystemAdmin(in, false); err != nil {
		if apierrors.IsForbidden(err) {
			return commonerrors.NewForbidden(userDirMountsOffForbidden)
		}
		return err
	}
	return nil
}

// validateWorkloadId checks a caller-chosen id against every constraint it has
// to satisfy downstream. Without this the first thing to reject it is the owner
// label on a Secret the caller never named, which reports the caller's id as an
// invalid label on an object they did not ask for.
func validateWorkloadId(id string) error {
	if errs := validation.IsDNS1123Subdomain(id); len(errs) != 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("workloadId: %s", strings.Join(errs, "; ")))
	}
	// The id becomes an owner label, whose values are shorter than object names.
	if errs := validation.IsValidLabelValue(id); len(errs) != 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("workloadId: %s", strings.Join(errs, "; ")))
	}
	return nil
}

// checkRecordedWorkloadId refuses a chosen id that the database has for a workload the owner of the new one may not read:
// the record goes to the new workload, and its logs and events with it.
func (h *Handler) checkRecordedWorkloadId(ctx context.Context, workload *v1.Workload, requestUser *v1.User) error {
	if !commonconfig.IsDBEnable() {
		return nil
	}
	recorded, err := h.dbClient.GetWorkload(ctx, workload.Name)
	if err != nil {
		if commonerrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	user, userCtx := requestUser, ctx
	if owner := v1.GetUserId(workload); owner != "" && owner != requestUser.Name {
		if user, err = h.getAdminUser(ctx, owner); err != nil {
			return client.IgnoreNotFound(err)
		}
		userCtx = authority.WithRecordedGroups(ctx, user)
	}
	allowed, err := h.accessController.Allowed(authority.AccessInput{
		Context:       userCtx,
		ResourceKind:  v1.WorkloadKind,
		ResourceOwner: dbutils.ParseNullString(recorded.UserId),
		Verb:          v1.GetVerb,
		Workspaces:    []string{recorded.Workspace},
		User:          user,
	})
	if err == nil && !allowed {
		err = commonerrors.NewAlreadyExist(fmt.Sprintf("the workloadId %s is taken by another workload", workload.Name))
	}
	return err
}

// generateWorkload creates a new workload object based on the creation request.
// Populates workload metadata, specifications, and customer labels.
func (h *Handler) generateWorkload(ctx context.Context,
	req *view.CreateWorkloadRequest, body []byte, requestUser *v1.User) (*v1.Workload, error) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName(req.DisplayName),
			Labels: map[string]string{
				v1.DisplayNameLabel: req.DisplayName,
			},
			Annotations: map[string]string{
				v1.DescriptionAnnotation: req.Description,
			},
		},
	}
	if req.WorkloadId != "" {
		if err := validateWorkloadId(req.WorkloadId); err != nil {
			return nil, err
		}
		workload.Name = req.WorkloadId
	}
	var err error
	if err = json.Unmarshal(body, &workload.Spec); err != nil {
		return nil, err
	}
	if req.GitHubApp != nil && !commonworkload.IsCICDGithubRunner(workload) {
		return nil, errGithubAppKind
	}
	controlPlaneIp, err := h.getAdminControlPlaneIp(ctx)
	if err != nil {
		return nil, err
	}
	v1.SetAnnotation(workload, v1.AdminControlPlaneAnnotation, controlPlaneIp)
	if len(req.SpecifiedNodes) > 0 {
		if req.NodesAffinity == nil {
			req.NodesAffinity = pointer.String(common.NodesAffinityRequired)
		}
	} else if len(req.ExcludedNodes) == 0 {
		req.NodesAffinity = nil
	}
	v1.SetLabel(workload, v1.WorkloadKindLabel, workload.SpecKind())
	v1.SetAnnotation(workload, v1.NodesAffinityAnnotation, req.GetNodesAffinity())
	genCustomerLabelsByNodes(workload, req.SpecifiedNodes, common.SpecifiedNodes)
	if len(req.SpecifiedNodes) == 0 || req.GetNodesAffinity() != common.NodesAffinityRequired {
		genCustomerLabelsByNodes(workload, req.ExcludedNodes, common.ExcludedNodes)
	}
	if req.WorkspaceId != "" {
		workload.Spec.Workspace = req.WorkspaceId
	}
	for key, val := range req.Labels {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
			workload.Labels[key] = val
		}
	}
	for key, val := range req.Annotations {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) && key != v1.WorkloadTimeoutSecondsAnnotation {
			workload.Annotations[key] = val
		}
	}
	if req.LowUtilizationExempt != nil {
		setLowUtilExempt(workload, *req.LowUtilizationExempt)
	}
	if req.UserDirMounts != nil && !*req.UserDirMounts {
		// Kept only if authWorkloadUserDirMounts finds a system administrator behind the request.
		v1.SetAnnotation(workload, v1.WorkloadUserDirMountsOffAnnotation, v1.TrueStr)
	}
	if commonworkload.IsCICDScalingRunnerSet(workload) {
		if err = h.generateCICDScaleRunnerSet(ctx, workload, requestUser, req.GitHubAuth, req.ProxyAuth); err != nil {
			return nil, err
		}
	}
	if commonworkload.IsCICDGithubRunner(workload) {
		if err = h.generateGithubRunner(ctx, workload, requestUser, req.GitHubAuth, req.GitHubApp, req.ProxyAuth); err != nil {
			return nil, err
		}
	}
	if req.UserEntity != nil {
		v1.SetLabel(workload, v1.UserIdLabel, req.UserEntity.Id)
		v1.SetAnnotation(workload, v1.UserNameAnnotation, req.UserEntity.Name)
	}
	if req.Privileged {
		v1.SetAnnotation(workload, v1.WorkloadPrivilegedAnnotation, v1.TrueStr)
	}
	setDockerInPod(workload, req.DockerInPod)
	if req.UseWorkspaceStorage != nil {
		v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, strconv.FormatBool(*req.UseWorkspaceStorage))
	} else {
		v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	}
	if req.WorkspaceStorageReadOnly {
		v1.SetAnnotation(workload, v1.WorkspaceStorageReadOnlyAnnotation, v1.TrueStr)
	}
	if req.ForceHostNetwork != nil && *req.ForceHostNetwork {
		v1.SetAnnotation(workload, v1.ForceHostNetworkAnnotation, strconv.FormatBool(*req.ForceHostNetwork))
	}
	if commonworkload.IsMonarchJob(workload) && !commonconfig.IsMonarchEnable() {
		return nil, commonerrors.NewNotImplemented("the Monarch is not enabled")
	}
	if commonworkload.IsSandBox(workload) && !commonconfig.IsSandboxEnable() {
		return nil, commonerrors.NewNotImplemented("the Sandbox is not enabled")
	}
	if req.OwnerId != "" {
		v1.SetLabel(workload, v1.OwnerLabel, req.OwnerId)
	}
	applyDynamoOptions(workload, req.DynamoOptions)
	applyInferaOptions(workload, req.InferaOptions)
	return workload, nil
}

// applyInferaOptions translates the structured InferaOptions API field into
// primus-safe.infera.* annotations, the Infera analogue of
// applyDynamoOptions. Semantic checks are performed by the validating webhook.
func applyInferaOptions(workload *v1.Workload, opts *view.DynamoOptions) {
	if opts == nil {
		return
	}
	if opts.BackendFramework != "" {
		v1.SetAnnotation(workload, v1.InferaBackendFrameworkAnnotation, opts.BackendFramework)
	}
	if opts.KVTransferBackend != "" {
		v1.SetAnnotation(workload, v1.InferaKVTransferBackendAnnotation, opts.KVTransferBackend)
	}
	if len(opts.ServiceRoles) > 0 {
		v1.SetAnnotation(workload, v1.InferaServiceRolesAnnotation,
			strings.Join(opts.ServiceRoles, ","))
	}
	if len(opts.MultinodeRoles) > 0 {
		v1.SetAnnotation(workload, v1.InferaMultinodeRolesAnnotation,
			strings.Join(opts.MultinodeRoles, ","))
	}
	if len(opts.IdleRoles) > 0 {
		v1.SetAnnotation(workload, v1.InferaIdleRolesAnnotation,
			strings.Join(opts.IdleRoles, ","))
	}
}

// applyDynamoOptions translates the structured DynamoOptions API field into
// the primus-safe.dynamo.* annotations that the dispatcher / webhook already
// consume. This is the only sanctioned path to set those annotations through
// the REST API because generateWorkload strips primus-safe-prefixed keys from
// the freeform Annotations map. All semantic checks (role enum, role/Resources
// length match, multinode-key references, kv-transfer-backend enum, etc.) are
// performed by validateDynamoDeployment in the validating webhook so this
// helper stays as a pure translation step.
func applyDynamoOptions(workload *v1.Workload, opts *view.DynamoOptions) {
	if opts == nil {
		return
	}
	if opts.BackendFramework != "" {
		v1.SetAnnotation(workload, v1.DynamoBackendFrameworkAnnotation, opts.BackendFramework)
	}
	if opts.KVTransferBackend != "" {
		v1.SetAnnotation(workload, v1.DynamoKVTransferBackendAnnotation, opts.KVTransferBackend)
	}
	if len(opts.ServiceRoles) > 0 {
		v1.SetAnnotation(workload, v1.DynamoServiceRolesAnnotation,
			strings.Join(opts.ServiceRoles, ","))
	}
	if len(opts.MultinodeRoles) > 0 {
		v1.SetAnnotation(workload, v1.DynamoMultinodeRolesAnnotation,
			strings.Join(opts.MultinodeRoles, ","))
	}
}

// createPreheatWorkloads create all preheat workloads based on the main workload images configuration
func (h *Handler) createPreheatWorkloads(c *gin.Context, mainWorkload *v1.Workload,
	mainQuery *view.CreateWorkloadRequest, requestUser *v1.User, roles []*v1.Role) ([]*v1.Workload, error) {
	var result []*v1.Workload
	uniqImageSet := sets.NewSet()
	for _, image := range mainWorkload.Spec.Images {
		if uniqImageSet.Has(image) {
			continue
		}
		uniqImageSet.Insert(image)
		preheatWorkload, err := h.createPreheatWorkload(c, mainWorkload, mainQuery, image, requestUser, roles)
		if err != nil {
			return result, err
		}
		result = append(result, preheatWorkload)
	}
	return result, nil
}

// createPreheatWorkload create a preheat workload based on the main workload image for resource warming up
func (h *Handler) createPreheatWorkload(c *gin.Context, mainWorkload *v1.Workload,
	mainQuery *view.CreateWorkloadRequest, image string, requestUser *v1.User, roles []*v1.Role) (*v1.Workload, error) {
	displayName := v1.GetDisplayName(mainWorkload)
	description := "preheat"
	if len(displayName) > commonutils.MaxPytorchJobNameLen-len(description)-1 {
		displayName = displayName[:commonutils.MaxPytorchJobNameLen-len(description)-1]
	}
	displayName = description + "-" + displayName

	preheatWorkload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName(displayName),
			Labels: map[string]string{
				v1.DisplayNameLabel: displayName,
				v1.OwnerLabel:       mainWorkload.Name,
			},
			Annotations: map[string]string{
				v1.DescriptionAnnotation:       v1.OpsJobKind,
				v1.RequireNodeSpreadAnnotation: v1.TrueStr,
				v1.WorkloadKindLabel:           mainWorkload.SpecKind(),
			},
		},
		Spec: v1.WorkloadSpec{
			Workspace: mainWorkload.Spec.Workspace,
			Resources: []v1.WorkloadResource{{
				CPU:              "1",
				Memory:           "8Gi",
				EphemeralStorage: "50Gi",
			}},
			Images:      []string{image},
			EntryPoints: []string{stringutil.Base64Encode("echo \"preheat finished\"")},
			GroupVersionKind: v1.GroupVersionKind{
				Kind:    common.JobKind,
				Version: common.DefaultVersion,
			},
			Priority:                mainWorkload.Spec.Priority,
			TTLSecondsAfterFinished: pointer.Int(10),
			Timeout:                 pointer.Int(3600),
			IsTolerateAll:           mainWorkload.Spec.IsTolerateAll,
			CustomerLabels:          mainWorkload.Spec.CustomerLabels,
			Secrets:                 mainWorkload.Spec.Secrets,
		},
	}
	if affinity, stated := mainWorkload.Annotations[v1.NodesAffinityAnnotation]; stated {
		preheatWorkload.Annotations[v1.NodesAffinityAnnotation] = affinity
	}
	if len(mainQuery.SpecifiedNodes) > 0 && mainQuery.GetNodesAffinity() == common.NodesAffinityRequired {
		preheatWorkload.Spec.Resources[0].Replica = len(mainQuery.SpecifiedNodes)
	} else {
		workspace, err := h.getAdminWorkspace(c.Request.Context(), preheatWorkload.Spec.Workspace)
		if err != nil {
			return nil, err
		}
		if mainWorkload.Spec.IsTolerateAll {
			preheatWorkload.Spec.Resources[0].Replica = workspace.CurrentReplica()
		} else {
			preheatWorkload.Spec.Resources[0].Replica = workspace.Status.AvailableReplica
		}
	}
	resp, err := h.createWorkloadImpl(c, preheatWorkload, requestUser, roles)
	if err != nil {
		return nil, err
	}
	preheatWorkload.Name = resp.WorkloadId
	return preheatWorkload, nil
}

func (h *Handler) getAdminControlPlaneIp(ctx context.Context) (string, error) {
	nodeList := &corev1.NodeList{}
	labelSelector := labels.SelectorFromSet(map[string]string{common.KubernetesControlPlane: ""})
	if err := h.List(ctx,
		nodeList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		return "", err
	}
	if len(nodeList.Items) == 0 {
		return "", commonerrors.NewInternalError("failed to find the control plane")
	}
	internalIp := commonnodes.GetInternalIp(&nodeList.Items[0])
	if internalIp == "" {
		return "", commonerrors.NewInternalError("failed to find the control plane ip")
	}
	return internalIp, nil
}

// handleBatchWorkloads processes batch operations on multiple workloads.
// Supports delete, stop, and clone actions with concurrent execution.
func (h *Handler) handleBatchWorkloads(c *gin.Context, action WorkloadBatchAction) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	req := &view.BatchWorkloadsRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	count := len(req.WorkloadIds)
	if count == 0 {
		return nil, commonerrors.NewBadRequest("workloadIds cannot be empty")
	}
	ch := make(chan string, count)
	defer close(ch)
	for _, id := range req.WorkloadIds {
		ch <- id
	}

	success, err := concurrent.Exec(count, func() error {
		workloadId := <-ch
		var innerErr error
		switch action {
		case BatchDelete:
			_, innerErr = h.deleteWorkloadImpl(c, workloadId, requestUser, roles)
		case BatchStop:
			_, innerErr = h.stopWorkloadImpl(c, workloadId, requestUser, roles)
		default:
			return commonerrors.NewInternalError("invalid action")
		}
		return innerErr
	})
	if success == 0 {
		return nil, commonerrors.NewInternalError(err.Error())
	}
	return nil, nil
}

// genCustomerLabelsByNodes generates customer labels based on specified nodes.
func genCustomerLabelsByNodes(workload *v1.Workload, nodeList []string, labelKey string) {
	if len(nodeList) == 0 {
		return
	}
	if len(workload.Spec.CustomerLabels) > 0 {
		if _, ok := workload.Spec.CustomerLabels[labelKey]; ok {
			return
		}
	} else {
		workload.Spec.CustomerLabels = make(map[string]string)
	}
	nodeNames := ""
	for i := range nodeList {
		n := strings.TrimSpace(nodeList[i])
		if n == "" {
			continue
		}
		if nodeNames != "" {
			nodeNames += " "
		}
		nodeNames += n
	}
	workload.Spec.CustomerLabels[labelKey] = nodeNames
}

// parseListWorkloadQuery parses and validates the query parameters for listing workloads.
// Handles URL decoding and sets default values for pagination and sorting.
func parseListWorkloadQuery(c *gin.Context) (*view.ListWorkloadRequest, error) {
	query := &view.ListWorkloadRequest{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if query.UserName != "" {
		if nameUnescape, err := url.QueryUnescape(query.UserName); err == nil {
			query.UserName = nameUnescape
		}
	}
	if query.Limit <= 0 {
		query.Limit = view.DefaultQueryLimit
	}
	if query.Offset < 0 {
		query.Offset = 0
	}
	if query.Order == "" {
		query.Order = dbclient.DESC
	}
	if query.Description != "" {
		if desUnescape, err := url.QueryUnescape(query.Description); err == nil {
			query.Description = desUnescape
		}
	}
	return query, nil
}

// parseGetPodLogQuery parses and validates the query parameters for retrieving pod logs.
// Sets default values for tail lines and container name if not specified.
func parseGetPodLogQuery(c *gin.Context, mainContainerName string) (*view.GetPodLogRequest, error) {
	query := &view.GetPodLogRequest{}
	var err error
	if err = c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if query.TailLines <= 0 {
		query.TailLines = defaultLogTailLine
	}
	if query.Container == "" {
		query.Container = mainContainerName
	}
	return query, nil
}

// cvtToListWorkloadSql converts workload list query parameters into a database SQL query.
// Builds WHERE conditions and ORDER BY clauses based on filter parameters.
func cvtToListWorkloadSql(query *view.ListWorkloadRequest) (sqrl.Sqlizer, []string) {
	dbTags := dbclient.GetWorkloadFieldTags()
	dbSql := sqrl.And{
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "IsDeleted"): false},
	}
	if clusterId := strings.TrimSpace(query.ClusterId); clusterId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Cluster"): clusterId})
	}
	if workspaceId := strings.TrimSpace(query.WorkspaceId); workspaceId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Workspace"): workspaceId})
	}
	if query.Phase != "" {
		values := strings.Split(query.Phase, ",")
		var sqlList []sqrl.Sqlizer
		for _, val := range values {
			sqlList = append(sqlList, sqrl.Eq{dbclient.GetFieldTag(dbTags, "Phase"): val})
		}
		dbSql = append(dbSql, sqrl.Or(sqlList))
	}
	descriptionField := dbclient.GetFieldTag(dbTags, "Description")
	if description := strings.TrimSpace(query.Description); description != "" {
		dbSql = append(dbSql,
			sqrl.Like{descriptionField: fmt.Sprintf("%%%s%%", description)})
	} else {
		dbSql = append(dbSql, sqrl.Or{
			sqrl.Eq{descriptionField: nil},              // Description IS NULL
			sqrl.NotEq{descriptionField: v1.OpsJobKind}, // Description != 'OpsJobKind'
		})
	}

	userNameField := dbclient.GetFieldTag(dbTags, "UserName")
	if userName := strings.TrimSpace(query.UserName); userName != "" {
		dbSql = append(dbSql, sqrl.Like{userNameField: fmt.Sprintf("%%%s%%", userName)})
	}
	if userId := strings.TrimSpace(query.UserId); userId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "UserId"): userId})
	}
	if sinceTime := strings.TrimSpace(query.Since); sinceTime != "" {
		if t, err := timeutil.CvtStrToRFC3339Milli(sinceTime); err == nil {
			dbSql = append(dbSql, sqrl.GtOrEq{dbclient.GetFieldTag(dbTags, "CreationTime"): t})
		} else {
			klog.ErrorS(err, "failed to parse since time")
		}
	}
	if untilTime := strings.TrimSpace(query.Until); untilTime != "" {
		if t, err := timeutil.CvtStrToRFC3339Milli(untilTime); err == nil {
			dbSql = append(dbSql, sqrl.LtOrEq{dbclient.GetFieldTag(dbTags, "CreationTime"): t})
		} else {
			klog.ErrorS(err, "failed to parse until time")
		}
	}
	if kind := strings.TrimSpace(query.Kind); kind != "" {
		values := strings.Split(query.Kind, ",")
		var sqlList []sqrl.Sqlizer
		for _, val := range values {
			gvk := v1.GroupVersionKind{Kind: val, Version: common.DefaultVersion}
			gvkStr := string(jsonutils.MarshalSilently(gvk))
			sqlList = append(sqlList, sqrl.Eq{dbclient.GetFieldTag(dbTags, "GVK"): gvkStr})
		}
		dbSql = append(dbSql, sqrl.Or(sqlList))
	}
	if workloadId := strings.TrimSpace(query.WorkloadId); workloadId != "" {
		dbSql = append(dbSql, sqrl.Like{
			dbclient.GetFieldTag(dbTags, "WorkloadId"): fmt.Sprintf("%%%s%%", workloadId),
		})
	}
	if scaleRunnerSet := strings.TrimSpace(query.ScaleRunnerSet); scaleRunnerSet != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "ScaleRunnerSet"): scaleRunnerSet})
	}
	if scaleRunnerId := strings.TrimSpace(query.ScaleRunnerId); scaleRunnerId != "" {
		dbSql = append(dbSql, sqrl.Eq{dbclient.GetFieldTag(dbTags, "ScaleRunnerId"): scaleRunnerId})
	}
	if envCond := buildEnvFilter(query.EnvKey, query.EnvValue, dbTags); envCond != nil {
		dbSql = append(dbSql, envCond)
	}
	orderBy := buildOrderBy(query.SortBy, query.Order, dbTags)
	return dbSql, orderBy
}

// buildEnvFilter builds a SQL condition to filter workloads by an environment
// variable stored as a JSON object in the env column. When only the key is
// provided, it matches workloads that contain the key; when both key and value
// are provided, it matches the exact value of that key. NULLIF guards against
// NULL/empty env so the jsonb cast never fails. Returns nil when no key is set.
func buildEnvFilter(envKey, envValue string, dbTags map[string]string) sqrl.Sqlizer {
	key := strings.TrimSpace(envKey)
	if key == "" {
		return nil
	}
	envField := dbclient.GetFieldTag(dbTags, "Env")
	if envValue == "" {
		expr := fmt.Sprintf("NULLIF(%s, '')::jsonb ->> ? IS NOT NULL", envField)
		return sqrl.Expr(expr, key)
	}
	expr := fmt.Sprintf("NULLIF(%s, '')::jsonb ->> ? = ?", envField)
	return sqrl.Expr(expr, key, envValue)
}

// buildOrderBy constructs ORDER BY clause for input parameters.
// Handles primary sort field with null ordering, and adds creation_time as secondary sort.
// Returns formatted ORDER BY expressions.
func buildOrderBy(sortBy, order string, dbTags map[string]string) []string {
	var nullOrder string
	if order == dbclient.DESC {
		nullOrder = "NULLS FIRST"
	} else {
		nullOrder = "NULLS LAST"
	}

	var orderBy []string
	sortBy = strings.TrimSpace(sortBy)
	sortByTag := dbclient.GetFieldTag(dbTags, sortBy)
	if sortByTag != "" {
		orderBy = append(orderBy, fmt.Sprintf("%s %s %s", sortByTag, order, nullOrder))
	}

	creationTimeTag := dbclient.GetFieldTag(dbTags, "CreationTime")
	if sortByTag != creationTimeTag {
		if len(orderBy) > 0 {
			order = dbclient.DESC
		}
		orderBy = append(orderBy, fmt.Sprintf("%s %s %s", creationTimeTag, order, nullOrder))
	}
	return orderBy
}

// applyWorkloadPatch applies updates to a workload based on the patch request.
// Handles changes to priority, resources, image, entrypoint, and other workload properties.
func applyWorkloadPatch(adminWorkload *v1.Workload, req *view.PatchWorkloadRequest) error {
	if req.Priority != nil {
		adminWorkload.Spec.Priority = *req.Priority
	}
	if req.Resources != nil {
		reqCount := 0
		for _, res := range *req.Resources {
			reqCount += res.Replica
		}
		// A new runner pod has no registered identity and needs a fresh registration token, so a
		// runner keeps its single resource entry and replica. Splitting the replica across entries
		// keeps the total but the webhook then drops all entries except the first.
		if commonworkload.IsCICDGithubRunner(adminWorkload) &&
			(len(*req.Resources) != 1 || reqCount != commonworkload.GetTotalReplica(adminWorkload)) {
			return commonerrors.NewBadRequest(
				"cannot update replica of a github runner, create a new runner with the wanted replica instead")
		}
		if reqCount != commonworkload.GetTotalReplica(adminWorkload) {
			if len(commonworkload.GetSpecifiedNodes(adminWorkload)) > 0 {
				return commonerrors.NewBadRequest("cannot update replica when specifying nodes")
			}
		}
		adminWorkload.Spec.Resources = *req.Resources
	}
	if req.Images != nil && len(*req.Images) > 0 {
		adminWorkload.Spec.Images = *req.Images
	}
	if req.EntryPoints != nil && len(*req.EntryPoints) > 0 {
		adminWorkload.Spec.EntryPoints = *req.EntryPoints
	}
	if req.Description != nil {
		v1.SetAnnotation(adminWorkload, v1.DescriptionAnnotation, *req.Description)
	}
	if req.Timeout != nil {
		adminWorkload.Spec.Timeout = pointer.Int(*req.Timeout)
	}
	if req.PendingTimeout != nil {
		if *req.PendingTimeout < 0 {
			return commonerrors.NewBadRequest("pendingTimeout must not be negative")
		}
		if adminWorkload.GetPendingTimeout() != *req.PendingTimeout {
			if !adminWorkload.IsWaitingToStart() {
				return commonerrors.NewBadRequest("pendingTimeout can only be changed before the workload starts")
			}
			adminWorkload.Spec.PendingTimeout = pointer.Int(*req.PendingTimeout)
		}
	}
	if req.LowUtilizationExempt != nil {
		setLowUtilExempt(adminWorkload, *req.LowUtilizationExempt)
	}
	if req.Env != nil {
		env := maputil.Copy(*req.Env, GithubPAT, common.RunnerToken)
		// A caller who read the workload without the right to see its env got
		// RedactedEnvValue back; sending that placeholder unchanged keeps the
		// stored value instead of overwriting the secret with the mask.
		restoreRedactedEnv(env, adminWorkload.Spec.Env)
		adminWorkload.Spec.Env = env
	}
	if req.MaxRetry != nil {
		adminWorkload.Spec.MaxRetry = *req.MaxRetry
	}
	if req.CronJobs != nil {
		adminWorkload.Spec.CronJobs = *req.CronJobs
	}
	if req.Service != nil {
		adminWorkload.Spec.Service = req.Service
	}
	return nil
}

func requestEnv(req *view.PatchWorkloadRequest) map[string]string {
	if req.Env == nil {
		return nil
	}
	return *req.Env
}

func sanitizePatchWorkloadRequestForLog(req *view.PatchWorkloadRequest) view.PatchWorkloadRequest {
	if req == nil {
		return view.PatchWorkloadRequest{}
	}
	sanitized := *req
	if sanitized.GitHubAuth != nil {
		auth := *sanitized.GitHubAuth
		auth.Token = ""
		auth.PrivateKey = ""
		sanitized.GitHubAuth = &auth
	}
	if sanitized.GitHubApp != nil {
		app := *sanitized.GitHubApp
		app.PrivateKey = ""
		sanitized.GitHubApp = &app
	}
	if sanitized.ProxyAuth != nil {
		auth := *sanitized.ProxyAuth
		auth.Password = ""
		sanitized.ProxyAuth = &auth
	}
	if sanitized.Env != nil {
		// The update log keeps only the names: a value may hold a password in a query string that
		// neither the name nor HasURLPassword would catch.
		env := maskEnvValuesForLog(*sanitized.Env)
		sanitized.Env = &env
	}
	return sanitized
}

// maskEnvValuesForLog keeps every env key and replaces every value for the workload-update log.
func maskEnvValuesForLog(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k := range env {
		out[k] = RedactedEnvValue
	}
	return out
}

// cvtDBWorkloadToResponseItem converts a database workload record to a response item format.
// Maps database fields to the appropriate response structure with proper null value handling.
func (h *Handler) cvtDBWorkloadToResponseItem(ctx context.Context, dbWorkload *dbclient.Workload) view.WorkloadResponseItem {
	result := view.WorkloadResponseItem{
		WorkloadId:     dbWorkload.WorkloadId,
		WorkspaceId:    dbWorkload.Workspace,
		ClusterId:      dbWorkload.Cluster,
		Phase:          dbutils.ParseNullString(dbWorkload.Phase),
		CreationTime:   dbutils.ParseNullTimeToString(dbWorkload.CreationTime),
		StartTime:      dbutils.ParseNullTimeToString(dbWorkload.StartTime),
		EndTime:        dbutils.ParseNullTimeToString(dbWorkload.EndTime),
		DeletionTime:   dbutils.ParseNullTimeToString(dbWorkload.DeletionTime),
		QueuePosition:  dbWorkload.QueuePosition,
		DispatchCount:  dbWorkload.DispatchCount,
		DisplayName:    dbWorkload.DisplayName,
		Description:    dbutils.ParseNullString(dbWorkload.Description),
		UserId:         dbutils.ParseNullString(dbWorkload.UserId),
		UserName:       dbutils.ParseNullString(dbWorkload.UserName),
		Priority:       dbWorkload.Priority,
		IsTolerateAll:  dbWorkload.IsTolerateAll,
		WorkloadUid:    dbutils.ParseNullString(dbWorkload.WorkloadUId),
		AvgGpuUsage:    -1, // Default value when statistics are not available
		ScaleRunnerSet: dbutils.ParseNullString(dbWorkload.ScaleRunnerSet),
		ScaleRunnerId:  dbutils.ParseNullString(dbWorkload.ScaleRunnerId),
		MaxRetry:       dbWorkload.MaxRetry,
	}
	if result.EndTime == "" && result.DeletionTime != "" {
		result.EndTime = result.DeletionTime
	}
	if startTime := dbutils.ParseNullTime(dbWorkload.StartTime); !startTime.IsZero() {
		endTime, err := timeutil.CvtStrToRFC3339Milli(result.EndTime)
		nowTime := time.Now().UTC()
		if err != nil || endTime.After(nowTime) {
			endTime = nowTime
		}
		result.Duration = timeutil.FormatDuration(int64(endTime.Sub(startTime).Seconds()))
	} else {
		result.Duration = "0s"
	}
	json.Unmarshal([]byte(dbWorkload.GVK), &result.GroupVersionKind)
	result.Resources = cvtToWorkloadResources(dbWorkload, result.GroupVersionKind.Kind)

	if dbWorkload.Timeout > 0 {
		result.Timeout = pointer.Int(dbWorkload.Timeout)
		if result.EndTime == "" {
			if t := dbutils.ParseNullTime(dbWorkload.StartTime); !t.IsZero() {
				result.SecondsUntilTimeout = t.Unix() + int64(dbWorkload.Timeout) - time.Now().Unix()
				if result.SecondsUntilTimeout < 0 {
					result.SecondsUntilTimeout = 0
				}
			} else {
				result.SecondsUntilTimeout = -1
			}
		}
	}
	// Pending carries the queue reason. NotReady carries the wait of a dispatched
	// workload whose Pod no node has taken yet (on the kube-scheduler path: the
	// scheduler's account and the autoscaler's TriggeredScaleUp / NotTriggerScaleUp
	// decision). Callers read this field to tell a node being added from a Pod no
	// node will take, so it is served from the live object in both phases.
	if result.Phase == string(v1.WorkloadPending) || result.Phase == string(v1.WorkloadNotReady) {
		adminWorkload, err := h.getAdminWorkload(ctx, result.WorkloadId)
		if err == nil {
			result.Message = adminWorkload.Status.Message
			if v := adminWorkload.GetPendingTimeout(); v > 0 && adminWorkload.IsWaitingToStart() {
				result.PendingTimeout = pointer.Int(v)
			}
		}
	}
	if result.Phase == string(v1.WorkloadFailed) {
		result.Message = failedDBWorkloadMessage(dbWorkload)
	}
	return result
}

func failedDBWorkloadMessage(workload *dbclient.Workload) string {
	var conditions []metav1.Condition
	if workload.Conditions.Valid && workload.Conditions.String != "" {
		if err := json.Unmarshal([]byte(workload.Conditions.String), &conditions); err != nil {
			klog.Error("failed to decode stored workload failure conditions")
			return "Workload failed; stored failure details could not be read."
		}
	}
	return commonworkload.GetWorkloadFailureMessage(conditions, workload.DispatchCount)
}

// cvtDBWorkloadToGetResponse converts a database workload record to a detailed response format.
// Maps all database fields to the appropriate response structure including conditions, pods, etc.
func (h *Handler) cvtDBWorkloadToGetResponse(ctx context.Context,
	user *v1.User, roles []*v1.Role, dbWorkload *dbclient.Workload) *view.GetWorkloadResponse {
	result := &view.GetWorkloadResponse{
		WorkloadResponseItem: h.cvtDBWorkloadToResponseItem(ctx, dbWorkload),
		IsSupervised:         dbWorkload.IsSupervised,
		NodesAffinity:        dbutils.ParseNullString(dbWorkload.NodesAffinity),
		Privileged:           dbWorkload.IsPrivileged,
		UseWorkspaceStorage:  dbWorkload.UseWorkspaceStorage,
		ForceHostNetwork:     dbWorkload.ForceHostNetwork,
	}
	result.DockerInPod = dockerInPodOfRecord(dbWorkload, result.GroupVersionKind.Kind)
	result.Images = cvtToWorkloadImages(dbWorkload, len(result.Resources))
	if result.GroupVersionKind.Kind != common.AuthoringKind {
		result.EntryPoints = cvtToWorkloadEntryPoints(dbWorkload, len(result.Resources))
	}
	for i := range result.EntryPoints {
		result.EntryPoints[i] = commonworkload.RedactEvaluationKeys(result.EntryPoints[i])
	}

	if dbWorkload.TTLSecond > 0 {
		result.TTLSecondsAfterFinished = pointer.Int(dbWorkload.TTLSecond)
	}
	if str := dbutils.ParseNullString(dbWorkload.Conditions); str != "" {
		json.Unmarshal([]byte(str), &result.Conditions)
	}
	result.LowUtilizationExempt = lowUtilExemptFromConditions(result.Conditions)
	if !v1.IsWorkloadPhaseEnded(v1.WorkloadPhase(result.Phase)) {
		if adminWorkload, err := h.getAdminWorkload(ctx, result.WorkloadId); err == nil {
			result.LowUtilizationExempt = isLowUtilExempt(adminWorkload)
		}
	}
	// Pods: prefer the workload_pod table (status offload), fall back to the
	// legacy pods column so pre-offload workloads still render.
	if pods := h.listOffloadedPods(ctx, dbWorkload.WorkloadId,
		dbutils.ParseNullString(dbWorkload.WorkloadUId)); len(pods) > 0 {
		result.Pods = pods
	} else if str := dbutils.ParseNullString(dbWorkload.Pods); str != "" {
		json.Unmarshal([]byte(str), &result.Pods)
	}
	for i := range result.Pods {
		result.Pods[i].SSHCommand = h.buildSSHCommand(ctx,
			&result.Pods[i].WorkloadPod, user.Name, result.WorkspaceId, result.ClusterId, result.GroupVersionKind)
	}
	// Nodes/Ranks: prefer the workload_dispatch_node table, fall back to columns.
	if rows := h.listOffloadedDispatchNodes(ctx, dbWorkload.WorkloadId,
		dbutils.ParseNullString(dbWorkload.WorkloadUId)); len(rows) > 0 {
		result.Nodes = dbclient.DispatchNodesToV1(rows)
		result.Ranks = dbclient.DispatchRanksToV1(rows)
	} else {
		if str := dbutils.ParseNullString(dbWorkload.Nodes); str != "" {
			json.Unmarshal([]byte(str), &result.Nodes)
		}
		if str := dbutils.ParseNullString(dbWorkload.Ranks); str != "" {
			json.Unmarshal([]byte(str), &result.Ranks)
		}
	}
	result.Nodes, result.Ranks = compactDispatchNodeHistory(result.Nodes, result.Ranks)
	result.NodesHistory = cvtToWorkloadNodesHistory(dbutils.ParseNullString(dbWorkload.NodesHistory))
	if str := dbutils.ParseNullString(dbWorkload.CustomerLabels); str != "" {
		var customerLabels map[string]string
		json.Unmarshal([]byte(str), &customerLabels)
		if len(customerLabels) > 0 {
			result.CustomerLabels, result.SpecifiedNodes, result.ExcludedNodes = parseCustomerLabels(customerLabels)
		}
	}
	if str := dbutils.ParseNullString(dbWorkload.Liveness); str != "" {
		json.Unmarshal([]byte(str), &result.Liveness)
	}
	if str := dbutils.ParseNullString(dbWorkload.Readiness); str != "" {
		json.Unmarshal([]byte(str), &result.Readiness)
	}
	if str := dbutils.ParseNullString(dbWorkload.Service); str != "" {
		json.Unmarshal([]byte(str), &result.Service)
	}
	canSeeSecrets := h.canSeeWorkloadSecrets(ctx, user, result.UserId)
	if str := dbutils.ParseNullString(dbWorkload.Env); str != "" {
		json.Unmarshal([]byte(str), &result.Env)
		if !canSeeSecrets {
			result.Env = redactEnvValues(result.Env)
		}
	}
	if str := dbutils.ParseNullString(dbWorkload.Hostpath); str != "" {
		json.Unmarshal([]byte(str), &result.Hostpath)
	}
	if str := dbutils.ParseNullString(dbWorkload.Dependencies); str != "" {
		var dependencies []string
		json.Unmarshal([]byte(str), &dependencies)
		for _, id := range dependencies {
			item, err := h.dbClient.GetWorkload(ctx, id)
			if err == nil && dbutils.ParseNullString(item.Description) != v1.OpsJobKind {
				result.Dependencies = append(result.Dependencies, id)
			}
		}
	}
	if str := dbutils.ParseNullString(dbWorkload.CronJobs); str != "" {
		json.Unmarshal([]byte(str), &result.CronJobs)
	}
	// Only the owner or a system administrator can get this info.
	if canSeeSecrets {
		if str := dbutils.ParseNullString(dbWorkload.Secrets); str != "" {
			json.Unmarshal([]byte(str), &result.Secrets)
		}
	}
	return result
}

// RedactedEnvValue replaces the value of a credential env variable of a workload
// returned to a caller who is neither its owner nor a system administrator.
const RedactedEnvValue = "******"

// canSeeWorkloadSecrets reports whether user may see a workload's credential env
// values and secrets: only its owner or a system administrator (read-only included).
// Being allowed to get the workload is not enough: workspace members and any
// role granted to all users ("*") can get workloads they do not own, and env
// commonly carries the owner's credentials.
// An API key limited to directories never sees them: it reads no secret of its user.
func (h *Handler) canSeeWorkloadSecrets(ctx context.Context, user *v1.User, ownerId string) bool {
	if user == nil || len(extauth.KeyDirectories(ctx)) > 0 {
		return false
	}
	if ownerId != "" && user.Name == ownerId {
		return true
	}
	if h.accessController == nil {
		return false
	}
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: ctx,
		User:    user,
	}, true) == nil
}

// evaluationModelKeyEnv and evaluationJudgeArgsEnv are the data keys of the Secret of an
// evaluation ops job.
const (
	evaluationModelKeyEnv  = "EVAL_MODEL_API_KEY"
	evaluationJudgeArgsEnv = "EVAL_JUDGE_MODEL_ARGS"
)

// isEvaluationKeySecret reports whether secret holds the API keys of an evaluation ops job.
func isEvaluationKeySecret(secret *corev1.Secret) bool {
	if secret == nil || v1.GetOpsJobId(secret) == "" {
		return false
	}
	_, hasModel := secret.Data[evaluationModelKeyEnv]
	_, hasJudge := secret.Data[evaluationJudgeArgsEnv]
	return hasModel || hasJudge
}

// refuseEvaluationKeySecretElsewhere refuses attaching the Secret of an evaluation to any
// workload that is not that evaluation.
func refuseEvaluationKeySecretElsewhere(workload *v1.Workload, secret *corev1.Secret) error {
	if !isEvaluationKeySecret(secret) {
		return nil
	}
	jobId := v1.GetOpsJobId(secret)
	if commonworkload.IsOpsJob(workload) && v1.GetOpsJobId(workload) == jobId &&
		v1.GetOpsJobType(workload) == string(v1.OpsJobEvaluationType) {
		return nil
	}
	return commonerrors.NewForbidden("the secret of an evaluation cannot be attached to another workload")
}

// isCredentialEnv reports whether an env variable holds a credential: its name names
// one (the audit log's judgement, middleware.IsCredentialName), or its value is a URL
// with a password in it.
func isCredentialEnv(name, value string) bool {
	return middleware.IsCredentialName(name) || middleware.HasURLPassword(value)
}

// addsCredentialEnv reports whether env holds a credential that stored does not.
func addsCredentialEnv(env, stored map[string]string) bool {
	for k, v := range env {
		if old, ok := stored[k]; (!ok || old != v) && isCredentialEnv(k, v) {
			return true
		}
	}
	return false
}

// redactEnvValues keeps every env key and every value that is plain configuration
// (IMAGES, REPLICA_COUNT, UNIFIED_JOB_ENABLE, ...), which callers such as the Web UI
// parse, and replaces the value of each credential variable with RedactedEnvValue.
func redactEnvValues(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if isCredentialEnv(k, v) {
			out[k] = RedactedEnvValue
		} else {
			out[k] = v
		}
	}
	return out
}

// restoreRedactedEnv puts the stored value back for every variable of env sent as
// RedactedEnvValue that the workload already has. A key it never had is kept as sent.
func restoreRedactedEnv(env, stored map[string]string) {
	for k, v := range env {
		if v != RedactedEnvValue {
			continue
		}
		if orig, ok := stored[k]; ok {
			env[k] = orig
		}
	}
}

// redactedEnvKey returns a key of env whose value is RedactedEnvValue, and whether there is one.
func redactedEnvKey(env map[string]string) (string, bool) {
	for k, v := range env {
		if v == RedactedEnvValue {
			return k, true
		}
	}
	return "", false
}

// restoreRedactedResumeBody returns the resume request body with the env values masked for a
// caller who could not see them put back from the stored workload; req is updated to match.
// Secrets are not restored: such a caller resumes with the secrets it names, each authorized
// against the caller as on create, so it cannot attach the owner's secrets to a spec it wrote.
func restoreRedactedResumeBody(body []byte, req *view.CreateWorkloadRequest, dbWorkload *dbclient.Workload) ([]byte, error) {
	if len(req.Env) == 0 {
		return body, nil
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	var stored map[string]string
	if str := dbutils.ParseNullString(dbWorkload.Env); str != "" {
		if err := json.Unmarshal([]byte(str), &stored); err != nil {
			return nil, err
		}
	}
	restoreRedactedEnv(req.Env, stored)
	raw, err := json.Marshal(req.Env)
	if err != nil {
		return nil, err
	}
	fields["env"] = raw
	return json.Marshal(fields)
}

// listOffloadedPods returns a workload's pods from the workload_pod table as
// response wrappers, or nil when the DB is unavailable, errors, or has no rows
// so the caller can fall back to the legacy pods column without erroring.
func (h *Handler) listOffloadedPods(
	ctx context.Context, workloadId, workloadUid string,
) []view.WorkloadPodWrapper {
	if h.dbClient == nil {
		return nil
	}
	rows, err := h.dbClient.ListWorkloadPods(ctx, workloadId, workloadUid)
	if err != nil || len(rows) == 0 {
		return nil
	}
	pods := dbclient.WorkloadPodsToV1(rows)
	wrappers := make([]view.WorkloadPodWrapper, 0, len(pods))
	for i := range pods {
		wrappers = append(wrappers, view.WorkloadPodWrapper{WorkloadPod: pods[i]})
	}
	return wrappers
}

// listOffloadedDispatchNodes returns a workload's dispatch rows, or nil when the
// DB is unavailable or errors so the caller can fall back to legacy columns.
func (h *Handler) listOffloadedDispatchNodes(
	ctx context.Context, workloadId, workloadUid string,
) []*dbclient.WorkloadDispatchNode {
	if h.dbClient == nil {
		return nil
	}
	rows, err := h.dbClient.ListWorkloadDispatchNodes(ctx, workloadId, workloadUid)
	if err != nil {
		return nil
	}
	return rows
}

// cvtToWorkloadNodesHistory renders the archived node assignment of the runs
// that earlier shared this workload id.
func cvtToWorkloadNodesHistory(raw string) []view.WorkloadNodesHistoryItem {
	entries := dbclient.DecodeWorkloadNodesHistory(raw)
	if len(entries) == 0 {
		return nil
	}
	items := make([]view.WorkloadNodesHistoryItem, 0, len(entries))
	for _, entry := range entries {
		nodes, ranks := compactDispatchNodeHistory(entry.Nodes, entry.Ranks)
		items = append(items, view.WorkloadNodesHistoryItem{
			DispatchCount: entry.DispatchCount,
			Phase:         entry.Phase,
			StartTime:     entry.StartTime,
			EndTime:       entry.EndTime,
			Nodes:         nodes,
			Ranks:         ranks,
		})
	}
	return items
}

func compactDispatchNodesAndRanks(nodes, ranks []string) ([]string, []string) {
	if len(nodes) == 0 {
		return nil, nil
	}
	cleanNodes := make([]string, 0, len(nodes))
	cleanRanks := make([]string, 0, len(nodes))
	for i, node := range nodes {
		if strings.TrimSpace(node) == "" {
			continue
		}
		cleanNodes = append(cleanNodes, node)
		if i < len(ranks) {
			cleanRanks = append(cleanRanks, ranks[i])
		}
	}
	return cleanNodes, cleanRanks
}

func compactDispatchNodeHistory(nodes, ranks [][]string) ([][]string, [][]string) {
	for i := range nodes {
		var groupRanks []string
		if i < len(ranks) {
			groupRanks = ranks[i]
		}
		nodes[i], groupRanks = compactDispatchNodesAndRanks(nodes[i], groupRanks)
		if i < len(ranks) {
			ranks[i] = groupRanks
		}
	}
	return nodes, ranks
}

// parseCustomerLabels separates user-defined labels from node selection labels.
// Returns custom labels, specified nodes, and excluded nodes.
func parseCustomerLabels(labels map[string]string) (map[string]string, []string, []string) {
	var specifiedNodes []string
	var excludedNodes []string
	customerLabels := make(map[string]string)
	for key, val := range labels {
		switch key {
		case common.SpecifiedNodes, v1.K8sHostName:
			specifiedNodes = strings.Split(val, " ")
		case common.ExcludedNodes:
			excludedNodes = strings.Split(val, " ")
		default:
			customerLabels[key] = val
		}
	}
	return customerLabels, specifiedNodes, excludedNodes
}

// sshTemplateGVK maps kinds that render Deployments onto the Deployment template.
func sshTemplateGVK(gvk v1.GroupVersionKind) v1.GroupVersionKind {
	if gvk.Kind == common.AtomKind || gvk.Kind == common.SGLangRouterKind {
		gvk.Kind = common.DeploymentKind
	}
	return gvk
}

// buildSSHCommand constructs the SSH command for accessing a workload pod.
func (h *Handler) buildSSHCommand(ctx context.Context, pod *v1.WorkloadPod, userId, workspace, clusterId string, gvk v1.GroupVersionKind) string {
	if !commonconfig.IsSSHEnable() || pod.Phase != corev1.PodRunning {
		return ""
	}
	if userId == "" {
		userId = "none"
	}

	template, err := commonworkload.GetWorkloadTemplate(ctx, h.Client, sshTemplateGVK(gvk).ToSchemaGVK(), clusterId)
	if err != nil {
		klog.ErrorS(err, "Failed to get workload template")
		return ""
	}
	// pattern: {userId}.{podId}.{container}.sh.{workspace}@{host}
	// e.g. ssh -o ServerAliveInterval=60 7fda556669b09dcec5d779438e7432c5.verl40-fpg88-master-0.pytorch.bash.x-flannel-prod@tw325.primus-safe.amd.com -p 2222
	return fmt.Sprintf("ssh -o ServerAliveInterval=60 %s.%s.%s.bash.%s@%s -p %d",
		userId, pod.PodId, commonworkload.GetMainContainerByPod(template, gvk.Kind, pod.PodId),
		workspace, commonconfig.GetSystemHost(), commonconfig.GetSSHServerPort())
}

// generateWorkloadForAuth creates a minimal workload object for authorization checks.
// Includes only the necessary information for performing authorization validations.
func generateWorkloadForAuth(name, userId, workspace, clusterId string) *v1.Workload {
	return &v1.Workload{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.WorkloadKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1.UserIdLabel:      userId,
				v1.ClusterIdLabel:   clusterId,
				v1.WorkspaceIdLabel: workspace,
			},
		},
		Spec: v1.WorkloadSpec{
			Workspace: workspace,
		},
	}
}

// getPodOfWorkload returns a pod of the workload. A pod that belongs to another workload is not found: the caller
// is authorized for the workload, and the name of the pod comes from the request.
func getPodOfWorkload(ctx context.Context, clientSet kubernetes.Interface, workload *v1.Workload, podName string) (*corev1.Pod, error) {
	var err error
	start := time.Now()
	pod, err := clientSet.CoreV1().Pods(workload.Spec.Workspace).Get(ctx, podName, metav1.GetOptions{})
	apimetrics.ObserveDependency("k8s_dataplane", start, &err)
	if err != nil {
		return nil, err
	}
	if v1.GetWorkloadId(pod) != workload.Name {
		return nil, commonerrors.NewNotFound("pod", podName)
	}
	return pod, nil
}

func (h *Handler) getWorkloadPodContainers(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	var (
		ctx           = c.Request.Context()
		name          = c.GetString(common.Name)
		podName       = strings.TrimSpace(c.Param(common.PodId))
		adminWorkload *v1.Workload
	)

	if commonconfig.IsDBEnable() {
		dbWorkload, err := h.dbClient.GetWorkload(ctx, name)
		if err != nil {
			return nil, err
		}
		adminWorkload = generateWorkloadForAuth(name,
			dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
	} else {
		adminWorkload, err = h.getAdminWorkload(ctx, name)
		if err != nil {
			return nil, err
		}
	}

	if err = h.authWorkloadAction(c, adminWorkload, v1.GetVerb, v1.WorkloadKind, requestUser, roles); err != nil {
		return nil, err
	}

	k8sClients, err := commonutils.GetK8sClientFactory(h.clientManager, v1.GetClusterId(adminWorkload))
	if err != nil {
		return nil, err
	}
	pod, err := getPodOfWorkload(ctx, k8sClients.ClientSet(), adminWorkload, podName)
	if err != nil {
		return nil, err
	}
	containers := make([]view.GetWorkloadPodContainersItem, len(pod.Spec.Containers))
	for index, container := range pod.Spec.Containers {
		containers[index] = view.GetWorkloadPodContainersItem{Name: container.Name}
	}

	return &view.GetWorkloadPodContainersResponse{
		Containers: containers,
		Shells:     []string{"bash", "sh", "zsh"},
	}, nil
}

func (h *Handler) resumeWorkload(c *gin.Context) (interface{}, error) {
	if !commonconfig.IsDBEnable() {
		return nil, commonerrors.NewBadRequest("DB is not enabled")
	}
	workloadId := c.GetString(common.Name)
	if workloadId == "" {
		return nil, commonerrors.NewBadRequest("workloadId is required")
	}
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	req := &view.CreateWorkloadRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		return nil, err
	}

	dbWorkload, err := h.dbClient.GetWorkload(ctx, workloadId)
	if err != nil {
		return nil, err
	}
	adminWorkload := generateWorkloadForAuth(workloadId,
		dbutils.ParseNullString(dbWorkload.UserId), dbWorkload.Workspace, dbWorkload.Cluster)
	if err = h.authWorkloadAction(c, adminWorkload, v1.ResumeVerb, v1.WorkloadKind, requestUser, nil); err != nil {
		klog.ErrorS(err, "failed to auth workload", "workload", workloadId,
			"workspace", dbWorkload.Workspace, "user", c.GetString(common.UserName))
		return nil, err
	}
	req.WorkloadId = workloadId
	req.UserEntity = &view.UserEntity{
		Id:   dbutils.ParseNullString(dbWorkload.UserId),
		Name: dbutils.ParseNullString(dbWorkload.UserName),
	}
	// A caller who may resume the workload but not see its credentials read it with
	// the credential env values masked and without its secrets (GET), and sends that
	// back: the stored env values are kept, so the owner's workload is not restarted
	// with the mask in place of its credentials. Its secrets are those the caller
	// names, authorized against the caller below, as before.
	if len(extauth.KeyDirectories(ctx)) > 0 {
		// Put into the workload, the stored values could be read there by the key.
		if key, found := redactedEnvKey(req.Env); found {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf(
				"env.%s holds the hidden value %q; set its value", key, RedactedEnvValue))
		}
	} else if !h.canSeeWorkloadSecrets(ctx, requestUser, req.UserEntity.Id) {
		if body, err = restoreRedactedResumeBody(body, req, dbWorkload); err != nil {
			return nil, commonerrors.NewBadRequest(err.Error())
		}
	}

	adminWorkload, err = h.generateWorkload(ctx, req, body, requestUser)
	if err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	previousUid := dbutils.ParseNullString(dbWorkload.WorkloadUId)
	dispatchRows, snapshotErr := h.dbClient.ListWorkloadDispatchNodes(ctx, workloadId, previousUid)
	if snapshotErr != nil {
		klog.ErrorS(snapshotErr, "failed to snapshot previous workload nodes", "workload", workloadId)
	}
	roles := h.accessController.GetRoles(ctx, requestUser)
	resp, err := h.createWorkloadImplWithHook(c, adminWorkload, requestUser, roles, func(ctx context.Context) error {
		return h.dbClient.ArchiveWorkloadNodesForResume(
			ctx, dbWorkload, string(adminWorkload.UID), dispatchRows)
	})
	if err != nil {
		h.cleanupCICDSecrets(ctx, adminWorkload)
		return nil, err
	}
	return resp, nil
}

func cvtToWorkloadResources(dbWorkload *dbclient.Workload, kind string) []v1.WorkloadResource {
	var resources []v1.WorkloadResource
	if val := dbutils.ParseNullString(dbWorkload.Resources); val != "" {
		json.Unmarshal([]byte(val), &resources)
	}
	if len(resources) == 0 {
		var resource v1.WorkloadResource
		if json.Unmarshal([]byte(dbWorkload.Resource), &resource) == nil {
			resources = commonworkload.ConvertResourceToList(resource, kind)
		}
	}
	return resources
}

func cvtToWorkloadImages(dbWorkload *dbclient.Workload, count int) []string {
	var images []string
	if val := dbutils.ParseNullString(dbWorkload.Images); val != "" {
		json.Unmarshal([]byte(val), &images)
	}
	if len(images) == 0 && dbWorkload.Image != "" {
		for i := 0; i < count; i++ {
			images = append(images, dbWorkload.Image)
		}
	}
	return images
}
func cvtToWorkloadEntryPoints(dbWorkload *dbclient.Workload, count int) []string {
	var entryPoints []string
	if val := dbutils.ParseNullString(dbWorkload.EntryPoints); val != "" {
		json.Unmarshal([]byte(val), &entryPoints)
	}
	if len(entryPoints) == 0 && dbWorkload.EntryPoint != "" {
		for i := 0; i < count; i++ {
			entryPoints = append(entryPoints, dbWorkload.EntryPoint)
		}
	}
	for i := 0; i < len(entryPoints); i++ {
		if stringutil.IsBase64(entryPoints[i]) {
			entryPoints[i] = stringutil.Base64Decode(entryPoints[i])
		}
	}
	return entryPoints
}

func generatePriority(priority int) string {
	return fmt.Sprintf("workload/%s", commonworkload.GeneratePriority(priority))
}
