/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package posttraininghandlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

const (
	defaultListLimit = 50
	maxListLimit     = 500
)

// listQuery holds the filters of GET /post-training/runs.
type listQuery struct {
	Workspace   string `form:"workspace"`
	Framework   string `form:"framework"`
	TrainType   string `form:"trainType"`
	Method      string `form:"method"`
	Status      string `form:"status"`
	Stage       string `form:"stage"`
	BaseModelID string `form:"baseModelId"`
	Owner       string `form:"owner"`
	Search      string `form:"search"`
	Limit       int    `form:"limit"`
	Offset      int    `form:"offset"`
}

// listResponse is one page of runs.
type listResponse struct {
	Total int64      `json:"total"`
	Items []listItem `json:"items"`
}

// listItem is a run of the list with how many runs of its recipe hash succeeded on the platform and the latest of
// them in the list's workspace.
type listItem struct {
	*dbclient.PostTrainingRun
	VerifiedRuns      int    `json:"verifiedRuns,omitempty"`
	LatestVerifiedRun string `json:"latestVerifiedRun,omitempty"`
}

// runDetail is a run with its parsed recipe, stage history and output model.
type runDetail struct {
	*dbclient.PostTrainingRun
	Recipe       json.RawMessage `json:"recipe,omitempty"`
	StageHistory json.RawMessage `json:"stageHistory,omitempty"`
	Summary      json.RawMessage `json:"metricSummary,omitempty"`
	OutputModel  *outputModel    `json:"outputModel,omitempty"`
	// ImageListed is whether the registry still lists the run's image, which a copy of the run then keeps.
	ImageListed bool `json:"imageListed"`
}

// outputModel summarizes the model a run registered.
type outputModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Phase       string `json:"phase"`
}

// ListRuns returns a workspace's runs, newest first.
func (h *Handler) ListRuns(c *gin.Context) {
	if _, _, ok := h.requireEnabled(c); !ok {
		return
	}
	var q listQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("invalid query: "+err.Error()))
		return
	}
	if q.Workspace == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("workspace is required"))
		return
	}
	ownOnly, err := h.authorizeList(c, q.Workspace)
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	if ownOnly != "" {
		q.Owner = ownOnly
	}
	filter := dbclient.PostTrainingRunFilter{Workspace: q.Workspace, Framework: q.Framework, TrainType: q.TrainType,
		Method: q.Method, Stage: q.Stage, BaseModelID: q.BaseModelID, UserID: q.Owner, Search: q.Search,
		Limit: q.Limit, Offset: q.Offset}
	if q.Status != "" {
		filter.Statuses = strings.Split(q.Status, ",")
	}
	filter.Limit, filter.Offset = pageLimit(filter.Limit, defaultListLimit), max(filter.Offset, 0)
	runs, total, err := h.db.ListPostTrainingRuns(c.Request.Context(), filter)
	if err != nil {
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("failed to list runs: "+err.Error()))
		return
	}
	hashes := make([]string, 0, len(runs))
	for _, r := range runs {
		r.Recipe = ""
		if r.RecipeHash != "" {
			hashes = append(hashes, r.RecipeHash)
		}
	}
	records, err := h.db.ListPostTrainingRecipeRecords(c.Request.Context(), q.Workspace, hashes)
	if err != nil {
		klog.ErrorS(err, "failed to count the successful runs of the listed recipes")
	}
	items := make([]listItem, 0, len(runs))
	for _, r := range runs {
		rec := records[r.RecipeHash]
		if ownOnly != "" {
			// It may be the run of another user.
			rec.LatestRun = ""
		}
		items = append(items, listItem{PostTrainingRun: r, VerifiedRuns: rec.Succeeded, LatestVerifiedRun: rec.LatestRun})
	}
	c.JSON(http.StatusOK, listResponse{Total: total, Items: items})
}

// pageLimit returns a list's page size: limit, def when limit is not positive, and at most maxListLimit.
func pageLimit(limit, def int) int {
	if limit <= 0 {
		return def
	}
	return min(limit, maxListLimit)
}

// getRun loads a run and checks the caller may act on it with verb.
func (h *Handler) getRun(c *gin.Context, verb v1.RoleVerb) (*dbclient.PostTrainingRun, error) {
	run, err := h.db.GetPostTrainingRun(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("run %s not found", c.Param("id")))
		}
		return nil, commonerrors.NewInternalError("failed to read the run: " + err.Error())
	}
	if err := h.authorize(c, verb, run.Workspace, run.UserID, run.WorkloadID, 0); err != nil {
		return nil, err
	}
	return run, nil
}

// GetRun returns a run with its recipe snapshot, stage history and output model.
func (h *Handler) GetRun(c *gin.Context) {
	reg, _, ok := h.requireEnabled(c)
	if !ok {
		return
	}
	run, err := h.getRun(c, v1.GetVerb)
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	ctx := c.Request.Context()
	detail := &runDetail{PostTrainingRun: run, Recipe: rawJSON(run.Recipe), StageHistory: rawJSON(run.StageHistory),
		Summary: rawJSON(run.MetricSummary), ImageListed: reg != nil && reg.ImageByName(run.Image) != nil}
	if run.OutputModelID != "" {
		m := &v1.Model{}
		if err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: run.OutputModelID}, m); err == nil {
			detail.OutputModel = &outputModel{ID: m.Name, DisplayName: baseModelName(m), Phase: string(m.Status.Phase)}
		}
	}
	c.JSON(http.StatusOK, detail)
}

// rawJSON returns s as raw JSON, or nil when it is empty or not JSON.
func rawJSON(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}

// StopRun stops the run's training workload; the controller then records the run as Stopped.
func (h *Handler) StopRun(c *gin.Context) {
	if _, _, ok := h.requireEnabled(c); !ok {
		return
	}
	run, err := h.getRun(c, v1.DeleteVerb)
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	message := fmt.Sprintf("Stopped by %s", c.GetString(common.UserName))
	if err := h.stopWorkload(c.Request.Context(), run.WorkloadID, c.GetString(common.UserId), message); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	klog.Infof("stop post training run %s by user %s", run.RunID, c.GetString(common.UserName))
	c.JSON(http.StatusOK, gin.H{"runId": run.RunID})
}

// authorizeModelDelete checks the caller may delete a model the way the model API does: its owner, or a role that
// grants model deletion; a missing model needs no check.
func (h *Handler) authorizeModelDelete(c *gin.Context, name string) error {
	m := &v1.Model{}
	if err := h.client.Get(c.Request.Context(), ctrlclient.ObjectKey{Name: name}, m); err != nil {
		return ctrlclient.IgnoreNotFound(err)
	}
	in := authority.AccessInput{Context: c.Request.Context(), ResourceKind: v1.ModelKind, Verb: v1.DeleteVerb,
		UserId: c.GetString(common.UserId), ResourceOwner: v1.GetUserId(m)}
	if m.Spec.Workspace != "" {
		in.Workspaces = []string{m.Spec.Workspace}
	}
	return h.access.Authorize(in)
}

// sourceModelEnv is the environment variable by which a workload names the model it runs on.
const sourceModelEnv = "PRIMUS_SOURCE_MODEL"

// checkModelUnused refuses to delete the run's output model while a running or pending workload still runs on it,
// the way the model API does.
func (h *Handler) checkModelUnused(c *gin.Context, run *dbclient.PostTrainingRun) error {
	ctx := c.Request.Context()
	scope, err := h.access.WorkloadScope(c)
	if err != nil {
		return err
	}
	workloads := &v1.WorkloadList{}
	if err := h.client.List(ctx, workloads); err != nil {
		return commonerrors.NewInternalError("failed to check the workloads of the model: " + err.Error())
	}
	var inUse []string
	others := 0
	add := func(name, owner, workspace string) {
		if scope.Includes(owner, workspace) {
			inUse = append(inUse, name)
		} else {
			others++
		}
	}
	for i := range workloads.Items {
		w := &workloads.Items[i]
		if w.GetEnv(sourceModelEnv) != run.OutputModelID {
			continue
		}
		if w.Status.Phase == v1.WorkloadRunning || w.Status.Phase == v1.WorkloadPending {
			add(w.Name, v1.GetUserId(w), w.Spec.Workspace)
		}
	}
	// A run that takes the model as its base reads the model's weights, and does not name it the way a workload
	// that serves it does.
	based, _, err := h.db.ListPostTrainingRuns(ctx, dbclient.PostTrainingRunFilter{BaseModelID: run.OutputModelID,
		Statuses: []string{string(v1.WorkloadPending), string(v1.WorkloadRunning)}})
	if err != nil {
		return commonerrors.NewInternalError("failed to check the runs of the model: " + err.Error())
	}
	for _, r := range based {
		if r.RunID != run.RunID {
			add(r.RunID, r.UserID, r.Workspace)
		}
	}
	if others > 0 {
		inUse = append(inUse, fmt.Sprintf("%d of other users", others))
	}
	if len(inUse) > 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("cannot delete model %s: running/pending workloads exist: %v. "+
			"Stop or delete these workloads first, or delete the run without its model", run.OutputModelID, inUse))
	}
	return nil
}

// checkModelDelete checks that the caller may delete the output model of a run together with the run, and that no
// other workload runs on that model; a run with no model of its own to delete passes.
func (h *Handler) checkModelDelete(c *gin.Context, run *dbclient.PostTrainingRun) error {
	if run.OutputModelID == "" {
		return nil
	}
	if err := h.authorizeModelDelete(c, run.OutputModelID); err != nil {
		return err
	}
	return h.checkModelUnused(c, run)
}

// stopWorkload marks a run's training workload Stopped and deletes it, the way the workload stop API does,
// recording that the user userId stopped it; the controller then records the run. A missing or finished workload
// is left alone.
func (h *Handler) stopWorkload(ctx context.Context, name, userId, message string) error {
	w := &v1.Workload{}
	if err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: name}, w); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if w.IsEnd() {
		return nil
	}
	if err := commonworkload.RecordManualStop(ctx, h.client, w, userId); err != nil {
		klog.ErrorS(err, "failed to record the stop reason", "workload", name)
	}
	patch := ctrlclient.MergeFrom(w.DeepCopy())
	now := metav1.NewTime(time.Now().UTC())
	w.Status.Phase = v1.WorkloadStopped
	if w.Status.EndTime == nil {
		w.Status.EndTime = &now
	}
	meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
		Type: string(v1.AdminStopped), Status: metav1.ConditionTrue, Message: message, LastTransitionTime: now,
		Reason: commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(w)),
	})
	if err := h.client.Status().Patch(ctx, w, patch); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := h.client.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// DeleteRun stops a running run, then soft-deletes it and its metric points; deleteModel=true also deletes the model
// it registered, whose weights the model controller removes.
func (h *Handler) DeleteRun(c *gin.Context) {
	if _, _, ok := h.requireEnabled(c); !ok {
		return
	}
	run, err := h.getRun(c, v1.DeleteVerb)
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	if err := h.deleteRun(c, run, c.Query("deleteModel") == "true"); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"runId": run.RunID})
}

// deleteRun stops the run's workload, deletes its output model when asked and soft-deletes the run with its metric
// points.
func (h *Handler) deleteRun(c *gin.Context, run *dbclient.PostTrainingRun, deleteModel bool) error {
	ctx := c.Request.Context()
	if deleteModel {
		if err := h.checkModelDelete(c, run); err != nil {
			return err
		}
	}
	message := fmt.Sprintf("Deleted by %s", c.GetString(common.UserName))
	if err := h.stopWorkload(ctx, run.WorkloadID, c.GetString(common.UserId), message); err != nil {
		return err
	}
	if deleteModel && run.OutputModelID != "" {
		m := &v1.Model{}
		m.Name = run.OutputModelID
		if err := h.client.Delete(ctx, m); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if err := h.db.SetPostTrainingRunDeleted(ctx, run.RunID); err != nil {
		return commonerrors.NewInternalError("failed to delete the run: " + err.Error())
	}
	if err := h.db.DeletePostTrainingRunMetrics(ctx, run.RunID); err != nil {
		klog.ErrorS(err, "failed to delete the run's metric points", "run", run.RunID)
	}
	klog.Infof("delete post training run %s by user %s", run.RunID, c.GetString(common.UserName))
	return nil
}
