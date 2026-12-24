/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/lib/pq"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkspace "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workspace"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

// accessModeS3Sync is an API-only mode: stored in the cluster as v1.AccessModeLocal with s3:// URL and
// label primus-safe.model.s3-import. Resource-manager runs s3-to-platform-bucket copy then the usual PFS path.
const accessModeS3Sync = "s3_sync"

// CreateModel handles the creation of a new playground model.
func (h *Handler) CreateModel(c *gin.Context) {
	handle(c, h.createModel)
}

// ListModels handles listing of playground models.
func (h *Handler) ListModels(c *gin.Context) {
	handle(c, h.listModels)
}

// GetModel handles getting a single playground model by ID.
func (h *Handler) GetModel(c *gin.Context) {
	handle(c, h.getModel)
}

// DeleteModel handles the deletion of a playground model.
func (h *Handler) DeleteModel(c *gin.Context) {
	handle(c, h.deleteModel)
}

// RetryModel handles retrying a failed model download.
func (h *Handler) RetryModel(c *gin.Context) {
	handle(c, h.retryModel)
}

// PatchModel handles partial updates to a model's mutable fields.
func (h *Handler) PatchModel(c *gin.Context) {
	handle(c, h.patchModel)
}

// GetModelWorkloads handles listing workloads associated with a model.
func (h *Handler) GetModelWorkloads(c *gin.Context) {
	handle(c, h.getModelWorkloads)
}

// GetWorkloadConfig handles generating workload configuration for a model.
func (h *Handler) GetWorkloadConfig(c *gin.Context) {
	handle(c, h.getWorkloadConfig)
}

// createModel implements the model creation logic.
func (h *Handler) createModel(c *gin.Context) (interface{}, error) {
	var req CreateModelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid request body: %v", err))
	}

	ctx := c.Request.Context()
	userId := c.GetString(common.UserId)
	userName := c.GetString(common.UserName)

	// Resource-level RBAC: creating in a workspace requires workspace membership;
	// creating a public model (empty workspace) requires system-admin.
	if err := h.authorizeModel(c, v1.CreateVerb, "", req.Workspace); err != nil {
		return nil, err
	}

	// Import from user S3 (API-only s3_sync → cluster local + s3:// + label)
	if req.Source.AccessMode == accessModeS3Sync {
		return h.createModelFromS3Sync(ctx, &req, userId, userName)
	}
	// Handle local_path mode (SFT training output) — separate flow
	if req.Source.AccessMode == string(v1.AccessModeLocalPath) {
		return h.createModelFromLocalPath(ctx, &req, userId, userName)
	}

	// Validate URL first
	if req.Source.URL == "" {
		return nil, commonerrors.NewBadRequest("model source url is required")
	}

	// Validate AccessMode
	if req.Source.AccessMode != string(v1.AccessModeLocal) && req.Source.AccessMode != string(v1.AccessModeRemoteAPI) {
		return nil, commonerrors.NewBadRequest("accessMode must be 'local', 'remote_api', 'local_path', or 's3_sync'")
	}

	// For remote_api mode, modelName is required
	if req.Source.AccessMode == string(v1.AccessModeRemoteAPI) {
		if req.Source.ModelName == "" {
			return nil, commonerrors.NewBadRequest("modelName is required for remote_api mode")
		}
		if req.DisplayName == "" {
			return nil, commonerrors.NewBadRequest("displayName is required for remote_api mode")
		}
		if req.Source.ApiKey == "" {
			klog.Warningf("Creating remote_api model '%s' without apiKey, authentication may fail", req.DisplayName)
		}
	}

	// Normalize URL for consistent matching (trim trailing slash and spaces)
	normalizedURL := strings.TrimSuffix(strings.TrimSpace(req.Source.URL), "/")

	// For local mode: ensure URL has complete HuggingFace prefix
	// This handles cases like "Qwen/Qwen2.5-7B-Instruct" -> "https://huggingface.co/Qwen/Qwen2.5-7B-Instruct"
	if req.Source.AccessMode == string(v1.AccessModeLocal) && !isFullURL(normalizedURL) {
		normalizedURL = fmt.Sprintf("https://huggingface.co/%s", normalizedURL)
		klog.InfoS("Added HuggingFace URL prefix", "original", req.Source.URL, "normalized", normalizedURL)
	}

	// Check if model with same URL already exists (only for local mode)
	// Remote API mode skips duplicate check since each user has their own API key
	if req.Source.AccessMode == string(v1.AccessModeLocal) && normalizedURL != "" {
		existingModel, err := h.findModelBySourceURL(ctx, normalizedURL, req.Workspace)
		if err != nil {
			return nil, err
		}
		if existingModel != nil {
			if existingModel.Phase == string(v1.ModelPhaseReady) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("model with URL '%s' already exists and is ready (id: %s)", existingModel.SourceURL, existingModel.ID))
			} else if existingModel.Phase == string(v1.ModelPhaseUploading) || existingModel.Phase == string(v1.ModelPhaseDownloading) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("model with URL '%s' is currently being processed (id: %s, phase: %s)", existingModel.SourceURL, existingModel.ID, existingModel.Phase))
			} else if existingModel.Phase == string(v1.ModelPhasePending) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("model with URL '%s' already exists and is pending (id: %s)", existingModel.SourceURL, existingModel.ID))
			} else if existingModel.Phase == string(v1.ModelPhaseFailed) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("model with URL '%s' already exists but failed (id: %s). Please use the retry API (POST /models/%s/retry) to re-download", existingModel.SourceURL, existingModel.ID, existingModel.ID))
			}
		}
	}

	var (
		displayName string
		description string
		icon        string
		label       string
		tags        []string
		maxTokens   int
		modelName   string
	)

	// Handle metadata based on AccessMode
	if req.Source.AccessMode == string(v1.AccessModeLocal) {
		// Local mode: Auto-fill metadata from Hugging Face
		if hfInfo, err := GetHFModelInfo(req.Source.URL); err == nil {
			displayName = hfInfo.DisplayName
			description = hfInfo.Description
			icon = hfInfo.Icon
			label = hfInfo.Label
			tags = hfInfo.Tags
			maxTokens = hfInfo.MaxTokens
			// For local models, modelName defaults to the repo ID (e.g., "meta-llama/Llama-2-7b")
			modelName = cleanRepoID(normalizedURL)
			klog.InfoS("Auto-filled model metadata from Hugging Face", "model", hfInfo.DisplayName, "maxTokens", maxTokens)
		} else {
			klog.ErrorS(err, "Failed to fetch metadata from Hugging Face", "url", req.Source.URL)
			return nil, commonerrors.NewBadRequest("failed to fetch model info from Hugging Face: " + err.Error())
		}
	} else {
		// Remote API mode: Use user-provided metadata
		displayName = req.DisplayName
		description = req.Description
		icon = req.Icon
		label = req.Label
		tags = req.Tags
		maxTokens = req.MaxTokens
		modelName = req.Source.ModelName // Required for remote_api
		klog.InfoS("Using user-provided metadata for remote API model", "displayName", displayName, "modelName", modelName)
	}

	// Generate Name
	name := commonutils.GenerateName("model")

	// Determine initial phase based on access mode
	var initialPhase v1.ModelPhase
	if req.Source.AccessMode == string(v1.AccessModeRemoteAPI) {
		// Remote API models are immediately ready
		initialPhase = v1.ModelPhaseReady
	} else {
		// Local models need to be uploaded to S3 first
		initialPhase = v1.ModelPhasePending
	}

	// Validate target.volume early — before we create any secrets — so a misconfigured
	// request never leaves orphaned secrets behind.
	targetVolume, targetSubpath, err := extractTarget(req.Target)
	if err != nil {
		return nil, err
	}
	if err := h.validateTargetVolumeForWorkspace(ctx, req.Workspace, targetVolume); err != nil {
		return nil, err
	}
	if req.Source.AccessMode == string(v1.AccessModeLocal) {
		candidate := &v1.Model{Spec: v1.ModelSpec{
			DisplayName:   displayName,
			Workspace:     req.Workspace,
			TargetVolume:  targetVolume,
			TargetSubpath: targetSubpath,
			Source:        v1.ModelSource{URL: normalizedURL, AccessMode: v1.AccessModeLocal},
		}}
		if err := h.checkTargetPaths(ctx, candidate); err != nil {
			return nil, err
		}
	}

	// Pre-create Secrets BEFORE creating Model to avoid concurrent update conflicts
	// This way we can reference them directly in the Model spec during creation
	var tokenSecretRef, apiKeySecretRef *corev1.LocalObjectReference

	// If user provided a token (for local mode HuggingFace access), create a Secret first
	if req.Source.Token != "" {
		tokenSecretName := name + "-token" // Secret name: model-xxx-token
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      tokenSecretName,
				Namespace: common.PrimusSafeNamespace,
				Labels: map[string]string{
					v1.ModelIdLabel: name,
				},
			},
			StringData: map[string]string{
				"token": req.Source.Token,
			},
			Type: corev1.SecretTypeOpaque,
		}

		if err := h.k8sClient.Create(ctx, secret); err != nil {
			klog.ErrorS(err, "Failed to create token Secret")
			return nil, commonerrors.NewInternalError("failed to create token secret: " + err.Error())
		}
		klog.Infof("Created token Secret: %s for Model %s", tokenSecretName, name)
		tokenSecretRef = &corev1.LocalObjectReference{Name: tokenSecretName}
	}

	// If user provided an API key (for remote_api mode), create a Secret first
	if req.Source.ApiKey != "" {
		apiKeySecretName := name + "-apikey" // Secret name: model-xxx-apikey
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      apiKeySecretName,
				Namespace: common.PrimusSafeNamespace,
				Labels: map[string]string{
					v1.ModelIdLabel: name,
				},
			},
			StringData: map[string]string{
				"apiKey": req.Source.ApiKey,
			},
			Type: corev1.SecretTypeOpaque,
		}

		if err := h.k8sClient.Create(ctx, secret); err != nil {
			klog.ErrorS(err, "Failed to create apiKey Secret")
			// Cleanup token secret if it was created
			if tokenSecretRef != nil {
				_ = h.k8sClient.Delete(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: tokenSecretRef.Name, Namespace: common.PrimusSafeNamespace},
				})
			}
			return nil, commonerrors.NewInternalError("failed to create apiKey secret: " + err.Error())
		}
		klog.Infof("Created apiKey Secret: %s for Model %s", apiKeySecretName, name)
		apiKeySecretRef = &corev1.LocalObjectReference{Name: apiKeySecretName}
	}

	// Create K8s Model CR with Secret references already set
	modelLabels := map[string]string{
		v1.DisplayNameLabel: sanitizeLabelValue(displayName),
	}
	if userId != "" {
		modelLabels[v1.UserIdLabel] = userId
	}
	modelAnnotations := map[string]string{}
	if userName != "" {
		modelAnnotations[v1.UserNameAnnotation] = userName
	}
	k8sModel := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      modelLabels,
			Annotations: modelAnnotations,
		},
		Spec: v1.ModelSpec{
			DisplayName:   displayName,
			Description:   description,
			Icon:          icon,
			Label:         label,
			Tags:          tags,
			MaxTokens:     maxTokens,
			Workspace:     req.Workspace, // Empty means public (available to all workspaces)
			Origin:        normalizeModelOrigin(""),
			TargetVolume:  targetVolume,
			TargetSubpath: targetSubpath,
			Source: v1.ModelSource{
				URL:        normalizedURL,
				AccessMode: v1.AccessMode(req.Source.AccessMode),
				ModelName:  modelName,
				Token:      tokenSecretRef,  // Already set, no need for subsequent update
				ApiKey:     apiKeySecretRef, // Already set, no need for subsequent update
			},
		},
		Status: v1.ModelStatus{
			Phase:      initialPhase,
			UpdateTime: &metav1.Time{Time: time.Now().UTC()},
		},
	}

	if err := h.k8sClient.Create(ctx, k8sModel); err != nil {
		klog.ErrorS(err, "Failed to create Model CR")
		// Cleanup secrets if model creation failed
		if tokenSecretRef != nil {
			_ = h.k8sClient.Delete(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: tokenSecretRef.Name, Namespace: common.PrimusSafeNamespace},
			})
		}
		if apiKeySecretRef != nil {
			_ = h.k8sClient.Delete(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: apiKeySecretRef.Name, Namespace: common.PrimusSafeNamespace},
			})
		}
		return nil, commonerrors.NewInternalError("failed to create model resource: " + err.Error())
	}

	return &CreateResponse{ID: name}, nil
}

// getModel implements the logic to get a single model by ID.
// canViewModel reports whether a user may see a model given its owner and
// workspace. Read visibility mirrors the write-path RBAC: public models (empty
// workspace) are visible to everyone; otherwise only the owner, members of the
// model's workspace, and system administrators may see it.
func canViewModel(user *v1.User, owner, workspace string) bool {
	return authority.CanViewModel(user, owner, workspace)
}

// canAccessWorkspace reports whether a user may access resources scoped to the
// given workspace (e.g. deployed inference workloads). It fails closed: a nil
// user is denied. System administrators (read-only admins included) may access
// every workspace; other users must be members of the workspace. An empty
// workspace is not accessible to non-admins because workspace-scoped resources
// always carry a concrete workspace.
func canAccessWorkspace(user *v1.User, workspace string) bool {
	if user == nil {
		return false
	}
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() {
		return true
	}
	return commonuser.HasWorkspaceRight(user, workspace)
}

// readVisibilityUser resolves the requesting user for read-path visibility
// filtering. It fails closed: when the access controller is unavailable or the
// user cannot be resolved it returns nil, which limits the caller to public
// models only.
func (h *Handler) readVisibilityUser(ctx context.Context, userId string) *v1.User {
	if h.accessController == nil || userId == "" {
		return nil
	}
	user, err := h.accessController.GetRequestUser(ctx, userId)
	if err != nil {
		klog.ErrorS(err, "read RBAC: failed to resolve request user; restricting to public models", "userId", userId)
		return nil
	}
	return user
}

func (h *Handler) getModel(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	ctx := c.Request.Context()
	user := h.readVisibilityUser(ctx, c.GetString(common.UserId))

	// 1. Try to fetch from database first (if available)
	if h.dbClient != nil {
		dbModel, err := h.dbClient.GetModelByID(ctx, modelId)
		if err == nil && dbModel != nil && !dbModel.IsDeleted {
			if !canViewModel(user, dbModel.UserId, dbModel.Workspace) {
				return nil, commonerrors.NewForbidden("you are not allowed to access this model")
			}
			return cvtDBModelToInfo(dbModel), nil
		}
		// If not found in DB or error, fall through to K8s
	}

	// 2. Fallback to K8s
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("playground model", modelId)
		}
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	if !canViewModel(user, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace) {
		return nil, commonerrors.NewForbidden("you are not allowed to access this model")
	}

	return h.convertK8sModelToInfo(k8sModel), nil
}

func parseListModelQuery(c *gin.Context) (*ListModelQuery, error) {
	query := &ListModelQuery{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if query.Offset < 0 {
		query.Offset = 0
	}
	return query, nil
}

// createModelFromLocalPath creates a model from an existing NFS/PFS path (SFT training output).
// The model is immediately set to Ready phase — no download is needed.
func (h *Handler) createModelFromLocalPath(ctx context.Context, req *CreateModelRequest, userId, userName string) (interface{}, error) {
	if req.Source.LocalPath == "" {
		return nil, commonerrors.NewBadRequest("localPath is required for local_path mode")
	}
	if req.DisplayName == "" {
		return nil, commonerrors.NewBadRequest("displayName is required for local_path mode")
	}

	origin := strings.TrimSpace(req.Origin)
	if origin == "" {
		// Default rule: only auto-mark as fine_tuned when SFT/RL provides a sftJobId
		// (its internal callers always set origin explicitly anyway). Otherwise treat as
		// user-imported external model so it isn't filtered into the "custom" group.
		if strings.TrimSpace(req.SftJobId) != "" {
			origin = "fine_tuned"
		} else {
			origin = "external"
		}
	}

	modelId := commonutils.GenerateName(req.DisplayName)

	// Build local paths — the model is already on disk
	localPaths := []v1.ModelLocalPath{{
		Workspace: req.Workspace,
		Path:      req.Source.LocalPath,
		Status:    v1.LocalPathStatusReady,
	}}

	// Create Model CR directly in Ready state
	model := &v1.Model{}
	model.Name = modelId
	model.Labels = map[string]string{
		v1.DisplayNameLabel: sanitizeLabelValue(req.DisplayName),
	}
	if userId != "" {
		model.Labels[v1.UserIdLabel] = userId
	}
	if userName != "" {
		model.Annotations = map[string]string{
			v1.UserNameAnnotation: userName,
		}
	}
	targetVolumeLP, targetSubpathLP, err := extractTarget(req.Target)
	if err != nil {
		return nil, err
	}
	if err := h.validateTargetVolumeForWorkspace(ctx, req.Workspace, targetVolumeLP); err != nil {
		return nil, err
	}
	model.Spec = v1.ModelSpec{
		DisplayName:   req.DisplayName,
		Description:   req.Description,
		Icon:          req.Icon,
		Label:         req.Label,
		Tags:          req.Tags,
		MaxTokens:     req.MaxTokens,
		TargetVolume:  targetVolumeLP,
		TargetSubpath: targetSubpathLP,
		Source: v1.ModelSource{
			AccessMode: v1.AccessModeLocalPath,
			LocalPath:  req.Source.LocalPath,
			ModelName:  req.Source.ModelName,
			URL:        req.Source.URL,
		},
		Workspace: req.Workspace,
		Origin:    origin,
		SftJobId:  req.SftJobId,
		BaseModel: req.BaseModel,
	}
	model.Status = v1.ModelStatus{
		Phase:      v1.ModelPhaseReady,
		LocalPaths: localPaths,
	}

	if err := h.k8sClient.Create(ctx, model); err != nil {
		klog.ErrorS(err, "failed to create local_path model", "name", modelId)
		return nil, commonerrors.NewInternalError(fmt.Sprintf("failed to create model: %v", err))
	}

	// Also insert into DB if available
	if h.dbClient != nil {
		dbModel := &dbclient.Model{
			ID:            modelId,
			DisplayName:   req.DisplayName,
			Description:   req.Description,
			Icon:          req.Icon,
			Label:         req.Label,
			Tags:          tagsToDB(req.Tags),
			MaxTokens:     req.MaxTokens,
			SourceURL:     req.Source.URL,
			AccessMode:    string(v1.AccessModeLocalPath),
			Phase:         string(v1.ModelPhaseReady),
			ModelName:     req.Source.ModelName,
			Workspace:     req.Workspace,
			Origin:        origin,
			SftJobId:      req.SftJobId,
			BaseModel:     req.BaseModel,
			TargetVolume:  targetVolumeLP,
			TargetSubpath: targetSubpathLP,
			UserId:        userId,
			UserName:      userName,
		}
		if localPathsJSON, err := json.Marshal(localPaths); err == nil {
			dbModel.LocalPaths = string(localPathsJSON)
		}
		if err := h.dbClient.UpsertModel(ctx, dbModel); err != nil {
			klog.ErrorS(err, "failed to insert local_path model into DB", "id", modelId)
		}
	}

	klog.InfoS("created model from local path",
		"modelId", modelId,
		"localPath", req.Source.LocalPath,
		"origin", origin,
		"sftJobId", req.SftJobId,
	)

	return &CreateResponse{ID: modelId}, nil
}

// createModelFromS3Sync creates a model whose weights are copied from a user s3:// URI into the
// platform bucket (then the existing controller syncs to PFS). Cluster Model uses AccessMode local.
func (h *Handler) createModelFromS3Sync(ctx context.Context, req *CreateModelRequest, userId, userName string) (interface{}, error) {
	if req.S3Source == nil || strings.TrimSpace(req.S3Source.URI) == "" {
		return nil, commonerrors.NewBadRequest("s3Source.uri is required for s3_sync mode")
	}
	if req.DisplayName == "" {
		return nil, commonerrors.NewBadRequest("displayName is required for s3_sync mode")
	}
	uri := strings.TrimSuffix(strings.TrimSpace(req.S3Source.URI), "/")
	if !strings.HasPrefix(uri, "s3://") {
		return nil, commonerrors.NewBadRequest("s3Source.uri must start with s3://")
	}
	rest := strings.TrimPrefix(uri, "s3://")
	if rest == "" {
		return nil, commonerrors.NewBadRequest("s3Source.uri must include a bucket, e.g. s3://my-bucket/prefix")
	}
	if bucket := strings.SplitN(rest, "/", 2)[0]; bucket == "" {
		return nil, commonerrors.NewBadRequest("s3Source.uri must include a non-empty bucket")
	}
	// Enforce safe character set: avoid shell metacharacters reaching the Job script.
	// S3 keys allow more characters in theory, but the import flow runs `aws s3 sync` with
	// this URI, and we restrict to a safe subset for now.
	if !isSafeS3URI(uri) {
		return nil, commonerrors.NewBadRequest("s3Source.uri may only contain letters, digits, and characters .-_/:")
	}
	if req.S3Source.Endpoint != "" && !isSafeURL(req.S3Source.Endpoint) {
		return nil, commonerrors.NewBadRequest("s3Source.endpoint contains unsupported characters")
	}
	ak := strings.TrimSpace(req.S3Source.AccessKeyID)
	sk := strings.TrimSpace(req.S3Source.SecretAccessKey)
	endpoint := strings.TrimSpace(req.S3Source.Endpoint)
	if (ak != "" && sk == "") || (ak == "" && sk != "") {
		return nil, commonerrors.NewBadRequest("for s3_sync, provide both accessKeyId and secretAccessKey, or omit both (use platform credentials on the job only if the source allows it)")
	}
	// If user supplies own credentials, they MUST also supply the endpoint —
	// otherwise the download Job would point at the platform S3 endpoint and never
	// find their bucket (silent 404s).
	if ak != "" && sk != "" && endpoint == "" {
		return nil, commonerrors.NewBadRequest("s3Source.endpoint is required when accessKeyId/secretAccessKey are provided (e.g. https://s3.us-west-2.amazonaws.com)")
	}

	modelName := strings.TrimSpace(req.Source.ModelName)
	if modelName == "" {
		modelName = stringutil.NormalizeForDNS(req.DisplayName)
	}
	if modelName == "" {
		return nil, commonerrors.NewBadRequest("modelName could not be derived; set source.modelName")
	}

	existing, err := h.findModelBySourceURL(ctx, uri, req.Workspace)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("a model with the same s3 source already exists (id: %s, phase: %s)", existing.ID, existing.Phase))
	}

	// Validate target.volume early — before any secret is materialized.
	targetVolumeS3, targetSubpathS3, err := extractTarget(req.Target)
	if err != nil {
		return nil, err
	}
	if err := h.validateTargetVolumeForWorkspace(ctx, req.Workspace, targetVolumeS3); err != nil {
		return nil, err
	}
	// An import is a local model like any other: its directory is checked by the same
	// rule before anything is created.
	candidate := &v1.Model{Spec: v1.ModelSpec{
		DisplayName:   req.DisplayName,
		Workspace:     req.Workspace,
		TargetVolume:  targetVolumeS3,
		TargetSubpath: targetSubpathS3,
		Source:        v1.ModelSource{URL: uri, AccessMode: v1.AccessModeLocal},
	}}
	if err := h.checkTargetPaths(ctx, candidate); err != nil {
		return nil, err
	}

	name := commonutils.GenerateName("model")
	var s3SrcSecretName string
	if ak != "" && sk != "" {
		s3SrcSecretName = name + "-s3src"
		region := strings.TrimSpace(req.S3Source.Region)
		if region == "" {
			region = "us-east-1"
		}
		// Write keys in both modern (access_key_id/secret_access_key) and legacy
		// (access_key/secret_key) forms so the s3-downloader image — which reads
		// the platform's primus-safe-s3 secret — can consume our per-model secret
		// without modification. Bucket is derived from the URI by the downloader.
		bucket := strings.SplitN(strings.TrimPrefix(uri, "s3://"), "/", 2)[0]
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      s3SrcSecretName,
				Namespace: common.PrimusSafeNamespace,
				Labels:    map[string]string{v1.ModelIdLabel: name},
			},
			StringData: map[string]string{
				"access_key_id":     ak,
				"secret_access_key": sk,
				"access_key":        ak,
				"secret_key":        sk,
				"region":            region,
				"endpoint":          endpoint,
				"bucket":            bucket,
			},
			Type: corev1.SecretTypeOpaque,
		}
		if err := h.k8sClient.Create(ctx, secret); err != nil {
			return nil, commonerrors.NewInternalError("failed to create S3 source secret: " + err.Error())
		}
	}

	labels := map[string]string{
		v1.DisplayNameLabel:   sanitizeLabelValue(req.DisplayName),
		v1.ModelS3ImportLabel: v1.TrueStr,
	}
	if userId != "" {
		labels[v1.UserIdLabel] = userId
	}
	annotations := map[string]string{}
	if s3SrcSecretName != "" {
		annotations[v1.ModelS3SourceSecretAnn] = s3SrcSecretName
	}
	if endpoint != "" {
		annotations[v1.ModelS3SourceEndpointAnn] = endpoint
	}
	if userName != "" {
		annotations[v1.UserNameAnnotation] = userName
	}

	origin := normalizeModelOrigin(req.Origin)
	if origin == "" {
		origin = "external"
	}

	k8sModel := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: v1.ModelSpec{
			DisplayName:   req.DisplayName,
			Description:   req.Description,
			Icon:          req.Icon,
			Label:         req.Label,
			Tags:          req.Tags,
			MaxTokens:     req.MaxTokens,
			Workspace:     req.Workspace,
			Origin:        origin,
			TargetVolume:  targetVolumeS3,
			TargetSubpath: targetSubpathS3,
			Source: v1.ModelSource{
				URL:        uri,
				AccessMode: v1.AccessModeLocal,
				ModelName:  modelName,
			},
		},
		Status: v1.ModelStatus{
			Phase:      v1.ModelPhasePending,
			UpdateTime: &metav1.Time{Time: time.Now().UTC()},
		},
	}

	if err := h.k8sClient.Create(ctx, k8sModel); err != nil {
		if s3SrcSecretName != "" {
			_ = h.k8sClient.Delete(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: s3SrcSecretName, Namespace: common.PrimusSafeNamespace},
			})
		}
		return nil, commonerrors.NewInternalError("failed to create model: " + err.Error())
	}

	if h.dbClient != nil {
		dbModel := &dbclient.Model{
			ID:            name,
			DisplayName:   req.DisplayName,
			Description:   req.Description,
			Icon:          req.Icon,
			Label:         req.Label,
			Tags:          tagsToDB(req.Tags),
			MaxTokens:     req.MaxTokens,
			SourceURL:     uri,
			AccessMode:    accessModeS3Sync,
			Phase:         string(v1.ModelPhasePending),
			ModelName:     modelName,
			Workspace:     req.Workspace,
			Origin:        origin,
			TargetVolume:  targetVolumeS3,
			TargetSubpath: targetSubpathS3,
			UserId:        userId,
			UserName:      userName,
		}
		if err := h.dbClient.UpsertModel(ctx, dbModel); err != nil {
			klog.ErrorS(err, "failed to insert s3_sync model into DB", "id", name)
		}
	}

	return &CreateResponse{ID: name}, nil
}

func tagsToDB(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	return strings.Join(tags, ",")
}

// extractTarget normalizes the optional ModelTargetReq into spec fields and validates
// the subpath. The subpath is later joined into a filesystem path that the download
// container writes to, so we must reject path-traversal patterns ("..") and any
// absolute prefix; we also restrict to a conservative character set.
func extractTarget(t *ModelTargetReq) (volume, subpath string, err error) {
	if t == nil {
		return "", "", nil
	}
	volume = strings.TrimSpace(t.Volume)
	subpath = strings.Trim(strings.TrimSpace(t.Subpath), "/")
	if subpath == "" {
		return volume, "", nil
	}
	if !isSafeSubpath(subpath) {
		return "", "", commonerrors.NewBadRequest(
			"target.subpath may only contain letters, digits, '.', '-', '_' and '/'; '..' segments are forbidden")
	}
	return volume, subpath, nil
}

// isSafeSubpath rejects path-traversal patterns and characters that would let a user
// escape the workspace volume root.
func isSafeSubpath(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == '_' || r == '/':
		default:
			return false
		}
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// validateTargetVolumeForWorkspace fails the request when target.volume is set on a private
// (workspace-bound) model but no volume in that workspace exposes that mountPath / hostPath —
// otherwise the controller silently falls back to the default volume and the user thinks the
// pin worked.
func (h *Handler) validateTargetVolumeForWorkspace(ctx context.Context, workspace, target string) error {
	if workspace == "" || target == "" {
		return nil
	}
	ws := &v1.Workspace{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: workspace}, ws); err != nil {
		if errors.IsNotFound(err) {
			return commonerrors.NewBadRequest(fmt.Sprintf("workspace %q not found", workspace))
		}
		return commonerrors.NewInternalError("failed to load workspace: " + err.Error())
	}
	if commonworkspace.GetVolumeMountPathByPreference(ws, target) != "" {
		return nil
	}
	available := make([]string, 0, len(ws.Spec.Volumes))
	for _, v := range ws.Spec.Volumes {
		mp := strings.TrimSpace(v.MountPath)
		if mp == "" {
			mp = strings.TrimSpace(v.HostPath)
		}
		if mp != "" {
			available = append(available, mp)
		}
	}
	return commonerrors.NewBadRequest(fmt.Sprintf(
		"target.volume %q does not exist in workspace %q (available: %v)",
		target, workspace, available,
	))
}

// isSafeS3URI returns true if the URI only contains characters considered safe to
// pass through to a shell-invoked aws s3 sync. Limits to ASCII alphanumerics and
// `._-/:` which is sufficient for the s3:// scheme + bucket + object key.
func isSafeS3URI(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == '_' || r == '/' || r == ':':
		default:
			return false
		}
	}
	return true
}

// isSafeURL is a permissive but injection-safe check for the optional source S3 endpoint URL.
func isSafeURL(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == '_' || r == '/' || r == ':':
		default:
			return false
		}
	}
	return true
}

func modelMatchesK8sAccessModeFilter(m *v1.Model, want string) bool {
	if want == accessModeS3Sync {
		return m.Labels != nil && m.Labels[v1.ModelS3ImportLabel] == v1.TrueStr
	}
	if want == string(v1.AccessModeLocal) {
		if m.Labels != nil && m.Labels[v1.ModelS3ImportLabel] == v1.TrueStr {
			return false
		}
		return m.Spec.Source.AccessMode == v1.AccessModeLocal
	}
	return string(m.Spec.Source.AccessMode) == want
}

// listModels implements the model listing logic.
// sortModelItems sorts the model list in place according to the sort key.
// Supported keys (case-insensitive prefix "-" means descending):
//   - "name" / "-name": by displayName, case-insensitive
//   - "createdAt" / "-createdAt": by creation time
//
// When sortKey is empty the original ordering is preserved (DB returns
// created_at DESC; the K8s fallback keeps the API's natural order), so callers
// that want an alphabetical model picker must opt in with sort=name.
func sortModelItems(items []ModelInfo, sortKey string) {
	if sortKey == "" {
		return
	}

	desc := strings.HasPrefix(sortKey, "-")
	key := strings.ToLower(strings.TrimPrefix(sortKey, "-"))

	switch key {
	case "createdat", "created_at", "createtime":
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].CreatedAt == items[j].CreatedAt {
				return strings.ToLower(items[i].DisplayName) < strings.ToLower(items[j].DisplayName)
			}
			if desc {
				return items[i].CreatedAt > items[j].CreatedAt
			}
			return items[i].CreatedAt < items[j].CreatedAt
		})
	case "name":
		sort.SliceStable(items, func(i, j int) bool {
			ni := modelNameSortKey(items[i].DisplayName)
			nj := modelNameSortKey(items[j].DisplayName)
			if ni == nj {
				return items[i].ID < items[j].ID // stable tie-breaker
			}
			if desc {
				return ni > nj
			}
			return ni < nj
		})
	}
}

// modelNameSortKey returns the case-insensitive sort key for a model displayName.
// HuggingFace-style names carry an org/author prefix (e.g. "amd/MiniMax-M2.5-MXFP4",
// "deepseek-ai/DeepSeek-R1-0528"); we sort by the part after the last "/" so models
// are ordered by their actual model name rather than grouped by org prefix.
func modelNameSortKey(displayName string) string {
	name := displayName
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	return strings.ToLower(strings.TrimSpace(name))
}

func (h *Handler) listModels(c *gin.Context) (interface{}, error) {
	queryArgs, err := parseListModelQuery(c)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	user := h.readVisibilityUser(ctx, c.GetString(common.UserId))

	var (
		items      []ModelInfo
		listedFrom bool
	)
	// 1. Try to list from database first (if available)
	if h.dbClient != nil {
		dbOrigin := queryArgs.Origin
		if dbOrigin == "custom" {
			dbOrigin = "" // "custom" is a virtual filter; fetch all from DB, filter in-memory below
		}
		dbModels, err := h.dbClient.ListModels(ctx, queryArgs.AccessMode, queryArgs.Workspace, false, dbOrigin)
		if err == nil && len(dbModels) > 0 {
			listedFrom = true
			for _, dbModel := range dbModels {
				if !canViewModel(user, dbModel.UserId, dbModel.Workspace) {
					continue
				}
				if queryArgs.Origin != "" && !matchModelOrigin(normalizeModelOrigin(dbModel.Origin), queryArgs.Origin) {
					continue
				}
				if queryArgs.Phase != "" && !strings.EqualFold(dbModel.Phase, queryArgs.Phase) {
					continue
				}
				info := cvtDBModelToInfo(dbModel)
				if queryArgs.Search != "" && !strings.Contains(strings.ToLower(info.DisplayName), strings.ToLower(queryArgs.Search)) {
					continue
				}
				items = append(items, info)
			}
		}
		// If error or empty, fall through to K8s
	}

	// 2. Fallback to K8s. Models being deleted are read from K8s as well: their CR is
	// what still exists while the finalizer cleans up their files.
	if !listedFrom || queryArgs.IncludeDeleting {
		k8sModelList := &v1.ModelList{}
		if err := h.k8sClient.List(ctx, k8sModelList); err != nil {
			return nil, commonerrors.NewInternalError("failed to list models from K8s: " + err.Error())
		}
		listed := make(map[string]bool, len(items))
		for _, item := range items {
			listed[item.ID] = true
		}
		for i := range k8sModelList.Items {
			k8sModel := &k8sModelList.Items[i]
			deleting := k8sModel.DeletionTimestamp != nil
			if deleting && !queryArgs.IncludeDeleting {
				continue
			}
			// Live models already come from the database.
			if listed[k8sModel.Name] || (listedFrom && !deleting) {
				continue
			}
			if !k8sModelMatchesQuery(k8sModel, queryArgs, user) {
				continue
			}
			info := h.convertK8sModelToInfo(k8sModel)
			if queryArgs.Search != "" && !strings.Contains(strings.ToLower(info.DisplayName), strings.ToLower(queryArgs.Search)) {
				continue
			}
			items = append(items, info)
		}
	}

	// Optional sort before pagination (e.g. sort=name for alphabetical)
	sortModelItems(items, queryArgs.Sort)

	// Apply pagination (limit=0 means return all)
	total := int64(len(items))
	start := queryArgs.Offset
	if start > int(total) {
		start = int(total)
	}
	end := int(total)
	if queryArgs.Limit > 0 {
		end = queryArgs.Offset + queryArgs.Limit
		if end > int(total) {
			end = int(total)
		}
	}

	paged := items[start:end]
	enrichInferenceXInfo(paged)
	return &ListModelResponse{
		Total: total,
		Items: paged,
	}, nil
}

// k8sModelMatchesQuery applies the visibility and list filters to a Model CR.
func k8sModelMatchesQuery(k8sModel *v1.Model, queryArgs *ListModelQuery, user *v1.User) bool {
	if !canViewModel(user, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace) {
		return false
	}
	// Apply filters (s3_sync is API-only; cluster stores s3 imports as local + label)
	if queryArgs.AccessMode != "" && !modelMatchesK8sAccessModeFilter(k8sModel, queryArgs.AccessMode) {
		return false
	}
	// For workspace filter: include public models (empty workspace) + specific workspace models
	if queryArgs.Workspace != "" && k8sModel.Spec.Workspace != "" && k8sModel.Spec.Workspace != queryArgs.Workspace {
		return false
	}
	if queryArgs.Origin != "" && !matchModelOrigin(normalizeModelOrigin(k8sModel.Spec.Origin), queryArgs.Origin) {
		return false
	}
	if queryArgs.Phase != "" && !strings.EqualFold(string(k8sModel.Status.Phase), queryArgs.Phase) {
		return false
	}
	return true
}

// convertK8sModelToInfo converts a K8s Model CR to ModelInfo response format
func (h *Handler) convertK8sModelToInfo(k8sModel *v1.Model) ModelInfo {
	// Convert local paths
	var localPaths []LocalPathInfo
	for _, lp := range k8sModel.Status.LocalPaths {
		localPaths = append(localPaths, LocalPathInfo{
			Workspace: lp.Workspace,
			Path:      lp.Path,
			Status:    string(lp.Status),
			Message:   lp.Message,
			SizeBytes: lp.SizeBytes,
		})
	}

	// Determine tags for categorization
	var tagsStr string
	if len(k8sModel.Spec.Tags) > 0 {
		tagsStr = strings.Join(k8sModel.Spec.Tags, ",")
	}

	// Include unmatched tags for remote_api models
	includeUnmatched := k8sModel.Spec.Source.AccessMode == v1.AccessModeRemoteAPI

	access := string(k8sModel.Spec.Source.AccessMode)
	if k8sModel.Labels != nil && k8sModel.Labels[v1.ModelS3ImportLabel] == v1.TrueStr {
		access = accessModeS3Sync
	}

	return ModelInfo{
		ID:              k8sModel.Name,
		DisplayName:     k8sModel.Spec.DisplayName,
		Description:     k8sModel.Spec.Description,
		Icon:            k8sModel.Spec.Icon,
		Label:           k8sModel.Spec.Label,
		Tags:            tagsStr,
		CategorizedTags: CategorizeTagString(tagsStr, includeUnmatched),
		MaxTokens:       k8sModel.Spec.MaxTokens,
		SourceURL:       k8sModel.Spec.Source.URL,
		AccessMode:      access,
		ModelName:       k8sModel.Spec.Source.ModelName,
		Phase:           string(k8sModel.Status.Phase),
		Message:         k8sModel.Status.Message,
		Workspace:       k8sModel.Spec.Workspace,
		S3Path:          k8sModel.Status.S3Path,
		LocalPaths:      localPaths,
		Origin:          normalizeModelOrigin(k8sModel.Spec.Origin),
		SftJobId:        k8sModel.Spec.SftJobId,
		BaseModel:       k8sModel.Spec.BaseModel,
		TargetVolume:    k8sModel.Spec.TargetVolume,
		TargetSubpath:   k8sModel.Spec.TargetSubpath,
		UserId:          v1.GetUserId(k8sModel),
		UserName:        v1.GetUserName(k8sModel),
		CreatedAt:       k8sModel.CreationTimestamp.Format(time.RFC3339),
		UpdatedAt:       formatMetaV1Time(k8sModel.Status.UpdateTime),
		DeletionTime:    formatMetaV1Time(k8sModel.GetDeletionTimestamp()),
		IsDeleted:       k8sModel.DeletionTimestamp != nil,

		PostTrainingRunId: k8sModel.Spec.PostTrainingRunId,
	}
}

// deleteModel implements the model deletion logic with safety checks.
// - Blocks deletion if any running/pending workloads exist
// - Automatically cleans up S3 storage and local PFS paths via controller finalizer
func (h *Handler) deleteModel(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	ctx := c.Request.Context()

	// 1. Get the model from K8s
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("model", modelId)
		}
		klog.ErrorS(err, "Failed to get model from K8s", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	// Resource-level RBAC: only the model owner (or an admin) may delete it.
	if err := h.authorizeModel(c, v1.DeleteVerb, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace); err != nil {
		return nil, err
	}

	// 2. Check for associated workloads by env variable PRIMUS_SOURCE_MODEL
	// Note: source-model is stored in env to avoid affecting scheduling (labels/customerLabels affect node selection)
	workloadList := &v1.WorkloadList{}
	if err := h.k8sClient.List(ctx, workloadList); err != nil {
		klog.ErrorS(err, "Failed to list workloads", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to check associated workloads: " + err.Error())
	}

	// 3. Safety check: Reject deletion if any running/pending workloads exist
	scope, err := h.workloadScope(c)
	if err != nil {
		return nil, err
	}
	var runningWorkloads []string
	others := 0
	for _, w := range workloadList.Items {
		// Check if workload is associated with this model via env variable
		sourceModel := w.GetEnv("PRIMUS_SOURCE_MODEL")
		if sourceModel != modelId {
			continue
		}
		phase := w.Status.Phase
		if phase == v1.WorkloadRunning || phase == v1.WorkloadPending {
			if scope.Includes(v1.GetUserId(&w), w.Spec.Workspace) {
				runningWorkloads = append(runningWorkloads, w.Name)
			} else {
				others++
			}
		}
	}
	if others > 0 {
		runningWorkloads = append(runningWorkloads, fmt.Sprintf("%d of other users", others))
	}

	if len(runningWorkloads) > 0 {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf(
			"cannot delete model: running/pending workloads exist: %v. Please stop or delete these workloads first",
			runningWorkloads,
		))
	}

	// 4. Delete Token Secret manually (if exists)
	if k8sModel.Spec.Source.Token != nil && k8sModel.Spec.Source.Token.Name != "" {
		tokenSecret := &corev1.Secret{}
		tokenSecretKey := ctrlclient.ObjectKey{
			Name:      k8sModel.Spec.Source.Token.Name,
			Namespace: common.PrimusSafeNamespace,
		}
		if err := h.k8sClient.Get(ctx, tokenSecretKey, tokenSecret); err == nil {
			if err := h.k8sClient.Delete(ctx, tokenSecret); err != nil && !errors.IsNotFound(err) {
				klog.ErrorS(err, "Failed to delete token secret", "secret", tokenSecretKey.Name)
			} else {
				klog.InfoS("Token secret deleted", "secret", tokenSecretKey.Name, "model", modelId)
			}
		}
	}

	// 5. Delete ApiKey Secret manually (if exists)
	if k8sModel.Spec.Source.ApiKey != nil && k8sModel.Spec.Source.ApiKey.Name != "" {
		apiKeySecret := &corev1.Secret{}
		apiKeySecretKey := ctrlclient.ObjectKey{
			Name:      k8sModel.Spec.Source.ApiKey.Name,
			Namespace: common.PrimusSafeNamespace,
		}
		if err := h.k8sClient.Get(ctx, apiKeySecretKey, apiKeySecret); err == nil {
			if err := h.k8sClient.Delete(ctx, apiKeySecret); err != nil && !errors.IsNotFound(err) {
				klog.ErrorS(err, "Failed to delete apiKey secret", "secret", apiKeySecretKey.Name)
			} else {
				klog.InfoS("ApiKey secret deleted", "secret", apiKeySecretKey.Name, "model", modelId)
			}
		}
	}

	// 5b. S3 import source Secret (s3_sync)
	if k8sModel.Annotations != nil {
		if sn := strings.TrimSpace(k8sModel.Annotations[v1.ModelS3SourceSecretAnn]); sn != "" {
			s3src := &corev1.Secret{}
			s3key := ctrlclient.ObjectKey{Name: sn, Namespace: common.PrimusSafeNamespace}
			if err := h.k8sClient.Get(ctx, s3key, s3src); err == nil {
				if err := h.k8sClient.Delete(ctx, s3src); err != nil && !errors.IsNotFound(err) {
					klog.ErrorS(err, "Failed to delete s3 source secret", "secret", sn)
				} else {
					klog.InfoS("S3 source secret deleted", "secret", sn, "model", modelId)
				}
			}
		}
	}

	// 6. Delete K8s Model CR
	// The model controller finalizer will handle:
	// - S3 storage cleanup
	// - Local PFS path cleanup
	if err := h.k8sClient.Delete(ctx, k8sModel); err != nil {
		if !errors.IsNotFound(err) {
			klog.ErrorS(err, "Failed to delete model from K8s", "model", modelId)
			return nil, commonerrors.NewInternalError("failed to delete model: " + err.Error())
		}
	}

	// 7. Soft-delete DB row so listModels (DB-first path) stops returning the model.
	// Without this, the DB-first listing keeps showing the model after the K8s CR is gone.
	if h.dbClient != nil {
		if err := h.dbClient.DeleteModel(ctx, modelId); err != nil {
			klog.ErrorS(err, "Failed to soft-delete model row in DB", "model", modelId)
		}
	}

	klog.InfoS("Model deletion initiated", "model", modelId)

	return gin.H{
		"message": "model deleted successfully",
		"id":      modelId,
	}, nil
}

// retryModel implements the logic to retry a failed model download.
func (h *Handler) retryModel(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	ctx := c.Request.Context()

	// Get the model from K8s
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("model", modelId)
		}
		klog.ErrorS(err, "Failed to get model from K8s", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	// Resource-level RBAC: retrying re-downloads the model, a state-changing
	// write, so require the same permission as an update (owner or admin).
	if err := h.authorizeModel(c, v1.UpdateVerb, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace); err != nil {
		return nil, err
	}

	// Check if model is in Failed phase
	if k8sModel.Status.Phase != v1.ModelPhaseFailed {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("model is not in Failed phase, current phase: %s. Only failed models can be retried", k8sModel.Status.Phase))
	}

	// Reset model status to Pending
	originalPhase := k8sModel.Status.Phase
	k8sModel.Status.Phase = v1.ModelPhasePending
	k8sModel.Status.Message = "Retry requested, re-downloading model..."

	if err := h.k8sClient.Status().Update(ctx, k8sModel); err != nil {
		klog.ErrorS(err, "Failed to update model status", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to update model status: " + err.Error())
	}

	klog.InfoS("Model retry initiated", "model", modelId, "previousPhase", originalPhase, "newPhase", v1.ModelPhasePending)

	return gin.H{
		"message":       "model retry initiated successfully",
		"id":            modelId,
		"previousPhase": string(originalPhase),
		"currentPhase":  string(v1.ModelPhasePending),
	}, nil
}

// patchModel implements partial update of a model's mutable fields.
func (h *Handler) patchModel(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	var req PatchModelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid request body: %v", err))
	}

	// Check if any field is provided
	if req.ModelName == nil && req.DisplayName == nil && req.Description == nil &&
		req.Icon == nil && req.Label == nil && req.Tags == nil && req.MaxTokens == nil {
		return nil, commonerrors.NewBadRequest("at least one field must be provided for update")
	}

	ctx := c.Request.Context()

	// Get the model from K8s
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("model", modelId)
		}
		klog.ErrorS(err, "Failed to get model from K8s", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	// Resource-level RBAC: only the model owner (or an admin) may modify it.
	if err := h.authorizeModel(c, v1.UpdateVerb, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace); err != nil {
		return nil, err
	}

	// Apply updates using patch
	patch := ctrlclient.MergeFrom(k8sModel.DeepCopy())

	if req.ModelName != nil {
		k8sModel.Spec.Source.ModelName = *req.ModelName
	}
	if req.DisplayName != nil {
		k8sModel.Spec.DisplayName = *req.DisplayName
		// A model stored under its display name must keep a usable directory name.
		if k8sModel.Spec.Source.AccessMode == v1.AccessModeLocal {
			if err := validateLocalDirName(k8sModel); err != nil {
				return nil, err
			}
		}
	}
	if req.Description != nil {
		k8sModel.Spec.Description = *req.Description
	}
	if req.Icon != nil {
		k8sModel.Spec.Icon = *req.Icon
	}
	if req.Label != nil {
		k8sModel.Spec.Label = *req.Label
	}
	if req.Tags != nil {
		k8sModel.Spec.Tags = *req.Tags
	}
	if req.MaxTokens != nil {
		k8sModel.Spec.MaxTokens = *req.MaxTokens
	}

	if err := h.k8sClient.Patch(ctx, k8sModel, patch); err != nil {
		klog.ErrorS(err, "Failed to patch model", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to update model: " + err.Error())
	}

	// Sync mutable fields to DB so list/detail (DB-first path) sees the new values.
	if h.dbClient != nil {
		if dbModel, err := h.dbClient.GetModelByID(ctx, modelId); err == nil && dbModel != nil {
			if req.ModelName != nil {
				dbModel.ModelName = *req.ModelName
			}
			if req.DisplayName != nil {
				dbModel.DisplayName = *req.DisplayName
			}
			if req.Description != nil {
				dbModel.Description = *req.Description
			}
			if req.Icon != nil {
				dbModel.Icon = *req.Icon
			}
			if req.Label != nil {
				dbModel.Label = *req.Label
			}
			if req.Tags != nil {
				dbModel.Tags = tagsToDB(*req.Tags)
			}
			if req.MaxTokens != nil {
				dbModel.MaxTokens = *req.MaxTokens
			}
			if err := h.dbClient.UpsertModel(ctx, dbModel); err != nil {
				klog.ErrorS(err, "Failed to sync patched model to DB", "model", modelId)
			}
		}
	}

	klog.InfoS("Model patched successfully", "model", modelId,
		"modelName", req.ModelName,
		"displayName", req.DisplayName,
		"description", req.Description,
		"icon", req.Icon != nil, "label", req.Label != nil,
		"tags", req.Tags != nil, "maxTokens", req.MaxTokens != nil)

	return h.convertK8sModelToInfo(k8sModel), nil
}

// getModelWorkloads lists all workloads associated with a model via env variable PRIMUS_SOURCE_MODEL.
func (h *Handler) getModelWorkloads(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	ctx := c.Request.Context()

	// Verify model exists
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("model", modelId)
		}
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	// Enforce the same read visibility as getModel: this endpoint exposes the
	// model's associated workloads, so callers who cannot see the model must not
	// be able to enumerate them.
	user := h.readVisibilityUser(ctx, c.GetString(common.UserId))
	if !canViewModel(user, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace) {
		return nil, commonerrors.NewForbidden("you are not allowed to access this model")
	}

	scope, err := h.workloadScope(c)
	if err != nil {
		return nil, err
	}

	// List all workloads and filter by env variable in memory
	workloadList := &v1.WorkloadList{}
	if err := h.k8sClient.List(ctx, workloadList); err != nil {
		klog.ErrorS(err, "Failed to list workloads", "model", modelId)
		return nil, commonerrors.NewInternalError("failed to list workloads: " + err.Error())
	}

	// Convert to response format (filter by PRIMUS_SOURCE_MODEL env)
	var items []AssociatedWorkload
	for _, w := range workloadList.Items {
		// Check if workload is associated with this model via env variable
		sourceModel := w.GetEnv("PRIMUS_SOURCE_MODEL")
		if sourceModel != modelId {
			continue
		}
		// Whoever may see the model, a user sees the workloads the roles give access to.
		if !scope.Includes(v1.GetUserId(&w), w.Spec.Workspace) {
			continue
		}

		items = append(items, AssociatedWorkload{
			WorkloadID:  w.Name,
			DisplayName: w.Name, // Workload doesn't have DisplayName, use Name
			Workspace:   w.Spec.Workspace,
			Phase:       string(w.Status.Phase),
			CreatedAt:   w.CreationTimestamp.Format(time.RFC3339),
		})
	}

	return &ModelWorkloadsResponse{
		Total: len(items),
		Items: items,
	}, nil
}

// getWorkloadConfig generates a pre-filled workload configuration for deploying a model.
func (h *Handler) getWorkloadConfig(c *gin.Context) (interface{}, error) {
	modelId := c.Param("id")
	if modelId == "" {
		return nil, commonerrors.NewBadRequest("model id is required")
	}

	workspace := c.Query("workspace")
	if workspace == "" {
		return nil, commonerrors.NewBadRequest("workspace query parameter is required")
	}

	ctx := c.Request.Context()

	// Get the model
	k8sModel := &v1.Model{}
	if err := h.k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: modelId}, k8sModel); err != nil {
		if errors.IsNotFound(err) {
			return nil, commonerrors.NewNotFound("model", modelId)
		}
		return nil, commonerrors.NewInternalError("failed to fetch model: " + err.Error())
	}

	// Enforce the same read visibility as getModel: this endpoint returns the
	// on-disk model path and launch command, which must not leak to callers who
	// cannot see the model.
	user := h.readVisibilityUser(ctx, c.GetString(common.UserId))
	if !canViewModel(user, v1.GetUserId(k8sModel), k8sModel.Spec.Workspace) {
		return nil, commonerrors.NewForbidden("you are not allowed to access this model")
	}

	// Only deployable local models (local or local_path) can be deployed as workloads
	if k8sModel.Spec.Source.AccessMode != v1.AccessModeLocal && k8sModel.Spec.Source.AccessMode != v1.AccessModeLocalPath {
		return nil, commonerrors.NewBadRequest("only local models can be deployed as workloads")
	}

	// Check if model is ready
	if k8sModel.Status.Phase != v1.ModelPhaseReady {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("model is not ready, current phase: %s", k8sModel.Status.Phase))
	}

	// Get the local path for the specified workspace
	// Priority: 1. Exact workspace match, 2. Path-accessible match (shared storage)
	var modelPath string
	for _, lp := range k8sModel.Status.LocalPaths {
		if lp.Status != v1.LocalPathStatusReady {
			continue
		}
		// 1. Exact workspace match
		if lp.Workspace == workspace {
			modelPath = lp.Path
			break
		}
		// 2. Path-accessible match: check if the requested workspace can access
		//    this path (shared storage scenario, e.g., workspace A, B, C share /wekafs)
		if modelPath == "" {
			if accessible, _ := commonworkspace.IsPathAccessibleFromWorkspace(h.k8sClient, lp.Path, workspace); accessible {
				modelPath = lp.Path
				klog.InfoS("Model path matched via shared storage",
					"model", modelId,
					"requestedWorkspace", workspace,
					"recordedWorkspace", lp.Workspace,
					"path", lp.Path)
				// Don't break - continue to check for exact match
			}
		}
	}

	if modelPath == "" && k8sModel.Spec.Source.LocalPath != "" {
		modelPath = k8sModel.Spec.Source.LocalPath
	}

	// A public model created before status.localPaths was recorded keeps the path it
	// was always deployed from. Otherwise only a recorded Ready directory holds the
	// model; a path guessed from the name may not exist.
	if modelPath == "" && k8sModel.IsPublic() && len(k8sModel.Status.LocalPaths) == 0 {
		modelPath = legacyPublicModelPath(k8sModel)
	}
	if modelPath == "" {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("model is not available in workspace %s", workspace))
	}

	// Generate workload configuration
	// Pre-filled fields: DisplayName, Description, Env, ModelID, ModelName, ModelPath, AccessMode, MaxTokens, Workspace
	// User-provided fields: Image, EntryPoint, CPU, Memory, GPU (must be filled by frontend)
	// Note: PRIMUS_SOURCE_MODEL is stored in env to associate workload with model (not labels/annotations to avoid affecting scheduling)
	config := WorkloadConfigResponse{
		DisplayName: stringutil.NormalizeForDNS(fmt.Sprintf("%s-infer", k8sModel.Spec.DisplayName)),
		Description: fmt.Sprintf("Inference service for %s", k8sModel.Spec.DisplayName),
		Env: map[string]string{
			"PRIMUS_SOURCE_MODEL": modelId,
			"MODEL_PATH":          modelPath,
		},
		ModelID:          modelId,
		ModelName:        k8sModel.GetModelName(),
		ModelPath:        modelPath,
		AccessMode:       string(k8sModel.Spec.Source.AccessMode),
		MaxTokens:        k8sModel.Spec.MaxTokens,
		Workspace:        workspace,
		Image:            "rocm/vllm:latest",
		EntryPoint:       fmt.Sprintf("vllm serve %s --served-model-name %s", modelPath, k8sModel.GetModelName()),
		CPU:              "16",
		Memory:           "64",
		GPU:              "1",
		Replica:          "1",
		EphemeralStorage: "50Gi",
		Service: WorkloadServiceConfig{
			Protocol:    "TCP",
			Port:        8000,
			TargetPort:  8000,
			ServiceType: "ClusterIP",
		},
	}

	return config, nil
}

// findModelBySourceURL checks if a model with the given source URL and workspace already exists.
func (h *Handler) findModelBySourceURL(ctx context.Context, sourceURL string, workspace string) (*dbclient.Model, error) {
	// Check K8s directly for immediate consistency. A List failure must surface
	// as an error: silently skipping the duplicate check can create duplicate
	// models when the API server is briefly unavailable.
	modelList := &v1.ModelList{}
	if err := h.k8sClient.List(ctx, modelList); err != nil {
		return nil, commonerrors.NewInternalError("failed to list models for duplicate check: " + err.Error())
	}
	for _, m := range modelList.Items {
		if m.Spec.Source.URL == sourceURL && m.DeletionTimestamp == nil {
			// For local models, also check workspace
			if m.Spec.Source.AccessMode == v1.AccessModeLocal {
				// Public models (empty workspace) are considered duplicates regardless of workspace
				// Specific workspace models are duplicates only for the same workspace
				if m.Spec.Workspace == "" || m.Spec.Workspace == workspace || workspace == "" {
					return &dbclient.Model{
						ID:        m.Name,
						SourceURL: m.Spec.Source.URL,
						Phase:     string(m.Status.Phase),
						Workspace: m.Spec.Workspace,
					}, nil
				}
			} else {
				return &dbclient.Model{
					ID:        m.Name,
					SourceURL: m.Spec.Source.URL,
					Phase:     string(m.Status.Phase),
				}, nil
			}
		}
	}

	// Also try with different URL formats for HuggingFace repos
	repoId := cleanRepoID(sourceURL)
	if repoId != sourceURL {
		fullURL := fmt.Sprintf("https://huggingface.co/%s", repoId)
		if fullURL != sourceURL {
			return h.findModelBySourceURL(ctx, fullURL, workspace)
		}
	}

	return nil, nil
}

// checkTargetPaths refuses a local model whose directories are taken by other models,
// using the same rule as the Model controller: a model directory is named after the
// HuggingFace repository alone (not the workspace), and two directories are the same
// when they have the same path on the same cluster.
//   - A directory still being removed by the deletion of another model refuses the
//     model for now: the download would race that cleanup. The caller can retry once
//     the deletion has finished.
//   - A directory a live model holds is not shared: a private model whose directory is
//     taken is refused, naming the model that holds it, since the existing model can
//     be used instead. A public model is refused only when every one of its
//     directories is taken; otherwise the controller skips the taken ones and
//     downloads the rest.
func (h *Handler) checkTargetPaths(ctx context.Context, candidate *v1.Model) error {
	if err := validateLocalDirName(candidate); err != nil {
		return err
	}
	modelList := &v1.ModelList{}
	if err := h.k8sClient.List(ctx, modelList); err != nil {
		return commonerrors.NewInternalError("failed to list models for path check: " + err.Error())
	}
	wsList := &v1.WorkspaceList{}
	if err := h.k8sClient.List(ctx, wsList); err != nil {
		return commonerrors.NewInternalError("failed to list workspaces for path check: " + err.Error())
	}
	clusterOf := make(map[string]string, len(wsList.Items))
	for i := range wsList.Items {
		clusterOf[wsList.Items[i].Name] = wsList.Items[i].Spec.Cluster
	}

	var workspaces []v1.Workspace
	for i := range wsList.Items {
		if candidate.Spec.Workspace == "" || wsList.Items[i].Name == candidate.Spec.Workspace {
			workspaces = append(workspaces, wsList.Items[i])
		}
	}
	dir := candidate.GetLocalDirName()
	targets, taken := 0, 0
	var held []string
	seen := map[string]bool{}
	for i := range workspaces {
		ws := &workspaces[i]
		root := commonworkspace.ResolveDownloadRoot(ws, candidate.Spec.TargetVolume)
		if root == "" {
			continue
		}
		target := v1.BuildModelLocalPath(root, candidate.Spec.TargetSubpath, dir)
		key := ws.Spec.Cluster + "\x00" + target
		if seen[key] {
			continue
		}
		seen[key] = true
		targets++
		owner, deleting := modelOnPath(modelList.Items, clusterOf, ws.Spec.Cluster, target)
		switch {
		case owner == "":
		case deleting:
			return commonerrors.NewResourceProcessing(fmt.Sprintf(
				"path %s is still being cleaned up by the deletion of model %s, please retry later", target, owner))
		default:
			taken++
			held = append(held, fmt.Sprintf("%s (model %s)", target, owner))
		}
	}
	if taken > 0 && taken == targets {
		return commonerrors.NewAlreadyExist(fmt.Sprintf(
			"the model directory is already used by another model: %s; use that model, or choose another target subpath",
			strings.Join(held, ", ")))
	}
	return nil
}

// validateLocalDirName refuses a local model that has no safe directory name. A model
// that is not a HuggingFace repository (an S3 import) is stored under its display name,
// which must then be one path segment of letters, digits, '.', '-' and '_' (spaces, '/',
// ':' and '\' become '-'), and neither "." nor "..".
func validateLocalDirName(m *v1.Model) error {
	if m.GetLocalDirName() != "" {
		return nil
	}
	return commonerrors.NewBadRequest(fmt.Sprintf(
		"displayName %q cannot be used as the model directory name: use letters, digits, "+
			"'.', '-', '_', spaces, '/' or ':' only, and not \".\" or \"..\"", m.Spec.DisplayName))
}

// modelOnPath returns a local model that records path on cluster in its status, and
// whether that model is being deleted; a live model wins over one being deleted. A
// recorded entry whose workspace is gone has no known cluster and matches any cluster.
// A live model's Failed entry does not hold the directory (it was never downloaded
// there, or gave up on it); a deleting model's does, its cleanup removes the directory.
func modelOnPath(models []v1.Model, clusterOf map[string]string, cluster, path string) (string, bool) {
	owner, deleting := "", false
	for i := range models {
		m := &models[i]
		if m.Spec.Source.AccessMode != v1.AccessModeLocal {
			continue
		}
		for _, lp := range m.Status.LocalPaths {
			if lp.Path != path {
				continue
			}
			if c, ok := clusterOf[lp.Workspace]; ok && c != cluster {
				continue
			}
			if m.DeletionTimestamp == nil {
				if lp.Status == v1.LocalPathStatusFailed {
					continue
				}
				return m.Name, false
			}
			owner, deleting = m.Name, true
		}
	}
	return owner, deleting
}

// isFullURL checks if the input is a full URL (starts with http:// or https://)
func isFullURL(input string) bool {
	return len(input) > 7 && (input[:7] == "http://" || input[:8] == "https://")
}

// cvtDBModelToInfo converts database model to ModelInfo (for backward compatibility).
func cvtDBModelToInfo(dbModel *dbclient.Model) ModelInfo {
	includeUnmatched := dbModel.AccessMode == string(v1.AccessModeRemoteAPI)

	// Parse local paths from JSON
	var localPaths []LocalPathInfo
	if dbModel.LocalPaths != "" {
		var dbLocalPaths []dbclient.ModelLocalPathDB
		if err := json.Unmarshal([]byte(dbModel.LocalPaths), &dbLocalPaths); err == nil {
			for _, lp := range dbLocalPaths {
				localPaths = append(localPaths, LocalPathInfo{
					Workspace: lp.Workspace,
					Path:      lp.Path,
					Status:    lp.Status,
					Message:   lp.Message,
					SizeBytes: lp.SizeBytes,
				})
			}
		}
	}

	return ModelInfo{
		ID:              dbModel.ID,
		DisplayName:     dbModel.DisplayName,
		Description:     dbModel.Description,
		Icon:            dbModel.Icon,
		Label:           dbModel.Label,
		Tags:            dbModel.Tags,
		CategorizedTags: CategorizeTagString(dbModel.Tags, includeUnmatched),
		MaxTokens:       dbModel.MaxTokens,
		Version:         dbModel.Version,
		SourceURL:       dbModel.SourceURL,
		AccessMode:      dbModel.AccessMode,
		ModelName:       dbModel.ModelName,
		Phase:           dbModel.Phase,
		Message:         dbModel.Message,
		Workspace:       dbModel.Workspace,
		S3Path:          dbModel.S3Path,
		LocalPaths:      localPaths,
		Origin:          normalizeModelOrigin(dbModel.Origin),
		SftJobId:        dbModel.SftJobId,
		BaseModel:       dbModel.BaseModel,
		TargetVolume:    dbModel.TargetVolume,
		TargetSubpath:   dbModel.TargetSubpath,
		UserId:          dbModel.UserId,
		UserName:        dbModel.UserName,
		CreatedAt:       formatNullTime(dbModel.CreatedAt),
		UpdatedAt:       formatNullTime(dbModel.UpdatedAt),
		DeletionTime:    formatNullTime(dbModel.DeletionTime),
		IsDeleted:       dbModel.IsDeleted,

		PostTrainingRunId: dbModel.PostTrainingRunID,
	}
}

// formatNullTime formats pq.NullTime to RFC3339 string.
func formatNullTime(nt pq.NullTime) string {
	if nt.Valid {
		return nt.Time.Format(time.RFC3339)
	}
	return ""
}

func formatMetaV1Time(t *metav1.Time) string {
	if t != nil {
		return t.Time.Format(time.RFC3339)
	}
	return ""
}

func normalizeModelOrigin(origin string) string {
	if origin == "" {
		return "external"
	}
	return origin
}

// matchModelOrigin checks if a model's origin matches the query filter.
// "custom" is a virtual filter that matches all non-external origins (fine_tuned, rl_trained, etc).
func matchModelOrigin(modelOrigin, queryOrigin string) bool {
	if queryOrigin == "custom" {
		return modelOrigin != "external"
	}
	return modelOrigin == queryOrigin
}

// sanitizeLabelValue ensures a string is valid as a Kubernetes label value.
// Label values must match: (([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?
// Max 63 characters. Characters like '/' are replaced with '_'.
func sanitizeLabelValue(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteRune(c)
		} else {
			b.WriteRune('_')
		}
	}
	result := b.String()
	result = strings.Trim(result, "-_.")
	if len(result) > 63 {
		result = result[:63]
		result = strings.TrimRight(result, "-_.")
	}
	return result
}

// inferenceXModels caches the model list from InferenceX /filters API.
// Populated lazily on first call, refreshed every 24h.
var (
	inferenceXModelCache     []string
	inferenceXModelCacheTime time.Time
)

var inferenceXFallbackModels = []string{
	"DeepSeek-R1-0528", "GLM-5", "gpt-oss-120b",
	"Llama-3.3-70B-Instruct-FP8", "Qwen-3.5-397B-A17B",
	"Kimi-K2.5", "MiniMax-M2.5",
}

func getInferenceXModels() []string {
	if len(inferenceXModelCache) > 0 && time.Since(inferenceXModelCacheTime) < 24*time.Hour {
		return inferenceXModelCache
	}

	models, err := fetchInferenceXModelList()
	if err != nil {
		klog.Warningf("Failed to fetch InferenceX model list, using fallback: %v", err)
		return inferenceXFallbackModels
	}
	inferenceXModelCache = models
	inferenceXModelCacheTime = time.Now()
	return models
}

func fetchInferenceXModelList() ([]string, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get("https://inferencex.semianalysis.com/api/v1/availability")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gr, gzErr := gzip.NewReader(resp.Body)
		if gzErr != nil {
			return nil, gzErr
		}
		defer gr.Close()
		reader = gr
	}

	var rows []struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(reader).Decode(&rows); err != nil {
		return nil, err
	}

	// availability returns DB keys (e.g. "dsr1"), map to display names
	dbToDisplay := map[string]string{
		"dsr1":        "DeepSeek-R1-0528",
		"glm5":        "GLM-5",
		"gptoss120b":  "gpt-oss-120b",
		"llama70b":    "Llama-3.3-70B-Instruct-FP8",
		"qwen3.5":     "Qwen-3.5-397B-A17B",
		"kimik2.5":    "Kimi-K2.5",
		"minimaxm2.5": "MiniMax-M2.5",
	}

	seen := make(map[string]bool)
	var result []string
	for _, r := range rows {
		if name, ok := dbToDisplay[r.Model]; ok && !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	return result, nil
}

// displayNameToInferenceX maps our model DisplayName patterns to InferenceX model names.
// Key is lowercased suffix after the org prefix (e.g. "deepseek-r1-0528" from "deepseek-ai/DeepSeek-R1-0528").
var displayNameToInferenceX = map[string]string{
	"deepseek-r1-0528":           "DeepSeek-R1-0528",
	"glm-5":                      "GLM-5",
	"gpt-oss-120b":               "gpt-oss-120b",
	"llama-3.3-70b-instruct-fp8": "Llama-3.3-70B-Instruct-FP8",
	"qwen3.5-397b-a17b":          "Qwen-3.5-397B-A17B",
	"kimi-k2.5":                  "Kimi-K2.5",
	"minimax-m2.5":               "MiniMax-M2.5",
}

func enrichInferenceXInfo(items []ModelInfo) {
	for i := range items {
		displayName := items[i].DisplayName
		// Strip org prefix: "deepseek-ai/DeepSeek-R1-0528" → "DeepSeek-R1-0528"
		if idx := strings.LastIndex(displayName, "/"); idx >= 0 {
			displayName = displayName[idx+1:]
		}
		lower := strings.ToLower(displayName)
		if infxModel, ok := displayNameToInferenceX[lower]; ok {
			items[i].HasInferenceX = true
			items[i].InferenceXModel = infxModel
		}
	}
}

// legacyPublicModelPath is where a public model created before status.localPaths was
// recorded was deployed from: the path earlier releases derived from its display name.
func legacyPublicModelPath(m *v1.Model) string {
	return fmt.Sprintf("/wekafs/models/%s", m.GetSafeDisplayName())
}
