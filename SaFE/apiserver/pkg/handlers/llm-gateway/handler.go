/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package llmgateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/middleware"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commoncrypto "github.com/AMD-AIG-AIMA/SAFE/common/pkg/crypto"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

const (
	createBindingOperationTimeout = 30 * time.Second
	litellmRollbackTimeout        = 15 * time.Second
)

// userLookupBackoff bounds the User CR read retries in the request path: three
// attempts spanning ~150ms total.
var userLookupBackoff = wait.Backoff{
	Steps:    3,
	Duration: 50 * time.Millisecond,
	Factor:   2.0,
}

type llmBindingAdvisoryLocker interface {
	WithLLMBindingAdvisoryLock(ctx context.Context, email string, fn func(context.Context) error) error
}

// NewHandler creates a new LLM Gateway handler.
func NewHandler(accessController *authority.AccessController, dbClient dbclient.Interface) (*Handler, error) {
	endpoint := commonconfig.GetLLMGatewayEndpoint()
	adminKey := commonconfig.GetLLMGatewayAdminKey()
	teamID := commonconfig.GetLLMGatewayTeamID()

	if endpoint == "" || teamID == "" {
		klog.Warning("LLM Gateway: configuration incomplete (endpoint and teamID required), feature disabled")
		return nil, nil
	}
	if adminKey == "" {
		klog.Warning("LLM Gateway: litellm_admin_key not configured, calling LiteLLM API without authentication")
	}

	proxy, err := newLLMProxy(endpoint)
	if err != nil {
		return nil, err
	}

	crypto := commoncrypto.NewCrypto()

	return &Handler{
		accessController: accessController,
		dbClient:         dbClient,
		litellmClient:    NewLiteLLMClient(endpoint, adminKey, teamID),
		crypto:           crypto,
		proxy:            proxy,
	}, nil
}

// InitRoutes registers LLM Gateway routes on the Gin engine.
func InitRoutes(engine *gin.Engine, handler *Handler) {
	if handler == nil {
		klog.Info("LLM Gateway: handler is nil, routes not registered")
		return
	}

	// Management API (requires SaFE user auth via Cookie or API Key)
	mgmt := engine.Group("/api/v1/llm-gateway")
	mgmt.Use(middleware.Authorize())
	{
		mgmt.POST("/binding", middleware.AuditRedacting("llm-binding", "create", "apim_key"), handler.CreateBinding)
		mgmt.PUT("/binding", middleware.AuditRedacting("llm-binding", "update", "apim_key"), handler.UpdateBinding)
		mgmt.DELETE("/binding", middleware.Audit("llm-binding"), handler.DeleteBinding)
		mgmt.DELETE("/binding/*email", middleware.Audit("llm-binding"), handler.DeleteUserBinding)
		mgmt.GET("/binding", handler.GetBinding)
		mgmt.GET("/binding/apim-key", handler.RevealApimKey)
		mgmt.GET("/usage", handler.GetUsage)
		mgmt.GET("/summary", handler.GetSummary)
		mgmt.GET("/budget", handler.GetBudget)
		mgmt.PUT("/budget", middleware.Audit("llm-budget", "update"), handler.SetBudget)
		mgmt.DELETE("/budget", middleware.Audit("llm-budget"), handler.RemoveBudget)
		mgmt.GET("/tags/usage", handler.GetTagUsage)
	}

	// LLM reverse proxy: /api/v1/llm-proxy/* -> LiteLLM
	// Authenticates SaFE API Key, resolves Virtual Key, and forwards the request.
	// User calls: /api/llm-proxy/v1/chat/completions
	// Web proxy forwards as: /api/v1/llm-proxy/v1/chat/completions
	// Director strips /api/v1/llm-proxy, forwards /v1/chat/completions to LiteLLM.
	llmProxy := engine.Group(llmProxyPrefix)
	llmProxy.Use(normalizeProxyAPIKeyHeader, middleware.Authorize())
	llmProxy.Any("/*proxyPath", handler.ProxyLLMRequest)

	klog.Info("LLM Gateway: routes registered successfully (management + LLM proxy)")
}

const (
	llmProxyAuthHeaderStyleKey = "llm_proxy_auth_header_style"
	llmProxyAuthHeaderAuth     = "authorization"
	llmProxyAuthHeaderXAPIKey  = "x-api-key"
)

type llmProxyAuthHeaderMapping struct {
	style  string
	header string
}

var llmProxyAuthHeaderMappings = []llmProxyAuthHeaderMapping{
	{style: llmProxyAuthHeaderAuth, header: "Authorization"},
	{style: llmProxyAuthHeaderXAPIKey, header: "X-Api-Key"},
}

func normalizeProxyAPIKeyHeader(c *gin.Context) {
	mapping, apiKey, ok := selectProxyAuthHeader(c)
	if !ok {
		return
	}
	c.Set(llmProxyAuthHeaderStyleKey, mapping.style)
	if mapping.style == llmProxyAuthHeaderXAPIKey {
		c.Request.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func selectProxyAuthHeader(c *gin.Context) (llmProxyAuthHeaderMapping, string, bool) {
	mappings := llmProxyAuthHeaderMappings
	if isAnthropicMessagesRequest(c) {
		mappings = []llmProxyAuthHeaderMapping{
			{style: llmProxyAuthHeaderXAPIKey, header: "X-Api-Key"},
			{style: llmProxyAuthHeaderAuth, header: "Authorization"},
		}
	}
	for _, mapping := range mappings {
		value := c.GetHeader(mapping.header)
		if value == "" {
			continue
		}
		if mapping.style == llmProxyAuthHeaderAuth {
			return mapping, authority.ExtractApiKeyFromRequest(value), true
		}
		return mapping, value, true
	}
	return llmProxyAuthHeaderMapping{}, "", false
}

func isAnthropicMessagesRequest(c *gin.Context) bool {
	return strings.HasSuffix(c.Request.URL.Path, "/v1/messages")
}

// ── Handlers ──────────────────────────────────────────────────────────────

// CreateBinding handles POST /api/v1/llm-gateway/binding
func (h *Handler) CreateBinding(c *gin.Context) {
	var req CreateBindingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("apim_key is required"))
		return
	}

	if err := validateApimKey(req.ApimKey); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}

	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	var response BindingResponse
	if h.changeBinding(c, email, func(lockedCtx context.Context) error {
		resp, err := h.createBindingLocked(lockedCtx, email, req.ApimKey)
		if err != nil {
			return err
		}
		response = *resp
		return nil
	}) {
		c.JSON(http.StatusCreated, response)
	}
}

// changeBinding runs change while it holds the lock of the binding stored under email, and reports
// whether it succeeded. A failure is answered to the caller. The work has its own deadline, so a
// caller that disconnects does not leave it half done, and the lock outlives it by the time an undo
// may take (restoreApimKey). Waiting for the lock counts as work.
func (h *Handler) changeBinding(c *gin.Context, email string, change func(context.Context) error) bool {
	deadline := time.Now().Add(createBindingOperationTimeout)
	lockCtx, cancelLock := context.WithDeadline(context.Background(), deadline.Add(litellmRollbackTimeout))
	defer cancelLock()

	err := h.withLLMBindingAdvisoryLock(lockCtx, email, func(lockedCtx context.Context) error {
		opCtx, cancel := context.WithDeadline(lockedCtx, deadline)
		defer cancel()
		return change(opCtx)
	})
	if errors.Is(err, dbclient.ErrLLMBindingLockBusy) {
		err = commonerrors.NewConflict("LLM binding operation already in progress, please retry")
	} else if err != nil && !commonerrors.IsPrimus(err) {
		klog.ErrorS(err, "LLM Gateway: the change of a binding failed", "email", email)
		err = commonerrors.NewInternalError("service temporarily unavailable, please try again later")
	}
	if err != nil {
		apiutils.AbortWithApiError(c, err)
		return false
	}
	return true
}

func (h *Handler) withLLMBindingAdvisoryLock(ctx context.Context, email string, fn func(context.Context) error) error {
	locker, ok := h.dbClient.(llmBindingAdvisoryLocker)
	if !ok {
		return fn(ctx)
	}
	return locker.WithLLMBindingAdvisoryLock(ctx, email, fn)
}

func (h *Handler) createBindingLocked(ctx context.Context, email, apimKey string) (*BindingResponse, error) {
	existing, err := h.dbClient.GetLLMBindingByEmail(ctx, email)
	if err != nil {
		klog.ErrorS(err, "CreateBinding: DB query failed", "email", email)
		return nil, commonerrors.NewInternalError("service temporarily unavailable, please try again later")
	}
	if existing != nil {
		if hasApimKey(existing) {
			return nil, commonerrors.NewAlreadyExist("APIM Key already bound for " + email + ", use PUT to update")
		}
		// The proxy already gave this user a virtual key without an APIM key;
		// uploading one fills that binding rather than creating a second.
		return h.fillApimKeyLocked(ctx, existing, email, apimKey)
	}

	binding, virtualKey, err := h.provisionBindingLocked(ctx, email, apimKey)
	if err != nil {
		return nil, err
	}
	return &BindingResponse{
		UserEmail:  email,
		KeyAlias:   email,
		HasAPIMKey: true,
		VirtualKey: virtualKey,
		CreatedAt:  binding.CreatedAt.Format("2006-01-02T15:04:05Z"),
	}, nil
}

// provisionBindingLocked creates the user's LiteLLM virtual key and persists
// the binding for it. An empty apimKey provisions a binding that carries only
// the virtual key. The caller holds the user's binding lock and has verified
// that no binding exists. It returns the stored binding and the plaintext
// virtual key.
func (h *Handler) provisionBindingLocked(ctx context.Context, email, apimKey string) (*dbclient.LLMGatewayUserBinding, string, error) {
	var apimKeyHash, encryptedApimKey string
	if apimKey != "" {
		apimKeyHash = dbclient.ComputeApimKeyHash(apimKey)

		var err error
		encryptedApimKey, err = h.crypto.Encrypt([]byte(apimKey))
		if err != nil {
			klog.ErrorS(err, "CreateBinding: failed to encrypt APIM Key", "email", email)
			return nil, "", commonerrors.NewInternalError("service temporarily unavailable, please try again later")
		}
	}

	if err := h.litellmClient.CreateUser(ctx, email); err != nil {
		klog.ErrorS(err, "CreateBinding: LiteLLM create user failed", "email", email)
		return nil, "", commonerrors.NewInternalError("LLM service unavailable, please try again later")
	}

	litellmResp, err := h.createLiteLLMKeyWithRecovery(ctx, email, apimKey)
	if err != nil {
		klog.ErrorS(err, "CreateBinding: LiteLLM create key failed", "email", email)
		if commonerrors.IsPrimus(err) {
			return nil, "", err
		}
		return nil, "", commonerrors.NewInternalError("LLM service unavailable, please try again later")
	}

	encryptedVKey, err := h.crypto.Encrypt([]byte(litellmResp.Key))
	if err != nil {
		klog.ErrorS(err, "CreateBinding: failed to encrypt Virtual Key", "email", email)
		h.rollbackLiteLLMKeyByHash(litellmResp.TokenID, email, "virtual key encryption failed")
		return nil, "", commonerrors.NewInternalError("service temporarily unavailable, please try again later")
	}

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         email,
		ApimKey:           encryptedApimKey,
		ApimKeyHash:       apimKeyHash,
		LiteLLMVirtualKey: encryptedVKey,
		LiteLLMKeyHash:    litellmResp.TokenID,
		KeyAlias:          email,
	}

	if err := h.dbClient.CreateLLMBinding(ctx, binding); err != nil {
		klog.ErrorS(err, "CreateBinding: DB save failed, rolling back LiteLLM key", "email", email)
		h.rollbackLiteLLMKeyByHash(litellmResp.TokenID, email, "DB save failed")
		return nil, "", commonerrors.NewInternalError("failed to save binding, please try again later")
	}

	klog.Infof("LLM Gateway: binding created for %s (apim key: %t)", email, apimKey != "")
	return binding, litellmResp.Key, nil
}

// fillApimKeyLocked stores the first APIM key on a binding that has only the
// virtual key and answers like a fresh create: the virtual key is returned
// because the user has never seen it.
func (h *Handler) fillApimKeyLocked(ctx context.Context, existing *dbclient.LLMGatewayUserBinding, email, apimKey string) (*BindingResponse, error) {
	virtualKey, err := h.crypto.Decrypt(existing.LiteLLMVirtualKey)
	if err != nil {
		klog.ErrorS(err, "CreateBinding: failed to decrypt Virtual Key", "email", email)
		return nil, commonerrors.NewInternalError("service temporarily unavailable, please try again later")
	}
	if err := h.replaceApimKey(ctx, existing, email, apimKey, "CreateBinding"); err != nil {
		return nil, err
	}
	klog.Infof("LLM Gateway: APIM key added to existing binding for %s", email)
	return &BindingResponse{
		UserEmail:  email,
		KeyAlias:   existing.KeyAlias,
		HasAPIMKey: true,
		VirtualKey: virtualKey,
		CreatedAt:  existing.CreatedAt.Format("2006-01-02T15:04:05Z"),
	}, nil
}

// replaceApimKey makes apimKey the APIM key of an existing binding: LiteLLM
// key metadata first, then the row, undoing the metadata when the row cannot
// be saved. op names the calling endpoint in logs.
func (h *Handler) replaceApimKey(ctx context.Context, existing *dbclient.LLMGatewayUserBinding, email, apimKey, op string) error {
	newApimKeyHash := dbclient.ComputeApimKeyHash(apimKey)

	oldApimKey, _ := h.crypto.Decrypt(existing.ApimKey)
	// A previous key that could not be read back cannot be restored; a binding
	// that never had one is restored to having none.
	restorable := oldApimKey != "" || !hasApimKey(existing)

	if err := h.litellmClient.UpdateKeyMetadata(ctx, existing.LiteLLMKeyHash, apimKey, email); err != nil {
		klog.ErrorS(err, op+": LiteLLM update key failed", "email", email)
		return commonerrors.NewInternalError("LLM service unavailable, please try again later")
	}

	encryptedApimKey, err := h.crypto.Encrypt([]byte(apimKey))
	if err != nil {
		klog.ErrorS(err, op+": failed to encrypt APIM Key", "email", email)
		if restorable {
			h.restoreApimKey(ctx, existing.LiteLLMKeyHash, oldApimKey, email)
		}
		return commonerrors.NewInternalError("service temporarily unavailable, please try again later")
	}
	existing.ApimKey = encryptedApimKey
	existing.ApimKeyHash = newApimKeyHash
	if err := h.dbClient.UpdateLLMBinding(ctx, existing); err != nil {
		klog.ErrorS(err, op+": DB save failed, rolling back LiteLLM key", "email", email)
		if restorable {
			h.restoreApimKey(ctx, existing.LiteLLMKeyHash, oldApimKey, email)
		}
		return commonerrors.NewInternalError("failed to update binding, please try again later")
	}
	return nil
}

// restoreApimKey puts the previous APIM key back into the metadata of the LiteLLM key after a failed
// change. It has its own deadline, because the one of the change may be what has passed.
func (h *Handler) restoreApimKey(ctx context.Context, tokenHash, apimKey, email string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), litellmRollbackTimeout)
	defer cancel()
	if err := h.litellmClient.UpdateKeyMetadata(cleanupCtx, tokenHash, apimKey, email); err != nil {
		klog.ErrorS(err, "LLM Gateway: failed to restore the previous APIM key", "email", email)
	}
}

func (h *Handler) createLiteLLMKeyWithRecovery(ctx context.Context, email, apimKey string) (*CreateKeyResponse, error) {
	resp, err := h.litellmClient.CreateKey(ctx, email, apimKey)
	if err == nil {
		return resp, nil
	}

	if !isKeyAliasExistsErr(err) && !isUncertainLiteLLMWriteErr(err) {
		return nil, err
	}

	if isKeyAliasExistsErr(err) {
		existing, dbErr := h.dbClient.GetLLMBindingByEmail(ctx, email)
		if dbErr != nil {
			return nil, fmt.Errorf("failed to recheck LLM binding after alias conflict: %w", dbErr)
		}
		if existing != nil {
			return nil, commonerrors.NewAlreadyExist("APIM Key already bound for " + email + ", use PUT to update")
		}
	}

	klog.Warningf("CreateBinding: cleaning up possible orphan LiteLLM key for %s after create error: %v", email, err)
	if cleanupErr := h.deleteLiteLLMKeyByAlias(email); cleanupErr != nil {
		return nil, fmt.Errorf("failed to clean orphan LiteLLM key alias %s: %w (original error: %v)", email, cleanupErr, err)
	}

	return h.litellmClient.CreateKey(ctx, email, apimKey)
}

func (h *Handler) rollbackLiteLLMKeyByHash(tokenHash, email, reason string) {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), litellmRollbackTimeout)
	defer cleanupCancel()
	if err := h.litellmClient.DeleteKeyByHash(cleanupCtx, tokenHash); err != nil {
		klog.Warningf("CreateBinding: failed to rollback LiteLLM key by hash for %s after %s: %v", email, reason, err)
	}
}

func (h *Handler) deleteLiteLLMKeyByAlias(email string) error {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), litellmRollbackTimeout)
	defer cleanupCancel()
	return h.litellmClient.DeleteKeyByAlias(cleanupCtx, email)
}

// UpdateBinding handles PUT /api/v1/llm-gateway/binding
func (h *Handler) UpdateBinding(c *gin.Context) {
	var req CreateBindingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("apim_key is required"))
		return
	}

	if err := validateApimKey(req.ApimKey); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}

	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	var existing *dbclient.LLMGatewayUserBinding
	if !h.changeBinding(c, email, func(lockedCtx context.Context) error {
		var err error
		existing, err = h.dbClient.GetLLMBindingByEmail(lockedCtx, email)
		if err != nil {
			klog.ErrorS(err, "UpdateBinding: DB query failed", "email", email)
			return commonerrors.NewInternalError("service temporarily unavailable, please try again later")
		}
		if existing == nil {
			return commonerrors.NewNotFoundWithMessage("no APIM Key bound yet, please bind first")
		}
		return h.replaceApimKey(lockedCtx, existing, email, req.ApimKey, "UpdateBinding")
	}) {
		return
	}

	klog.Infof("LLM Gateway: binding updated for %s", email)
	c.JSON(http.StatusOK, BindingResponse{
		UserEmail:  email,
		KeyAlias:   email,
		HasAPIMKey: true,
		UpdatedAt:  existing.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	})
}

// DeleteBinding handles DELETE /api/v1/llm-gateway/binding
func (h *Handler) DeleteBinding(c *gin.Context) {
	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}
	h.deleteBinding(c, email)
}

// DeleteUserBinding handles DELETE /api/v1/llm-gateway/binding/*email
// It deletes the binding stored under the given name, which may contain slashes, whoever it belongs
// to. Only a system administrator may call it, and not with a delegated token or a scoped API key.
func (h *Handler) DeleteUserBinding(c *gin.Context) {
	if err := authority.RefuseLimitedCredential(c); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	if err := h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, false); err != nil {
		apiutils.AbortWithApiError(c, err)
		return
	}
	email := strings.TrimPrefix(c.Param("email"), "/")
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("the name of the binding is required"))
		return
	}
	h.deleteBinding(c, email)
}

// deleteBinding deletes the virtual key of the binding stored under email, then the binding.
func (h *Handler) deleteBinding(c *gin.Context, email string) {
	if !h.changeBinding(c, email, func(lockedCtx context.Context) error {
		existing, err := h.dbClient.GetLLMBindingByEmail(lockedCtx, email)
		if err != nil {
			klog.ErrorS(err, "DeleteBinding: DB query failed", "email", email)
			return commonerrors.NewInternalError("service temporarily unavailable, please try again later")
		}
		if existing == nil {
			return commonerrors.NewNotFoundWithMessage("no APIM Key bound for " + email)
		}
		if err := h.litellmClient.DeleteKey(lockedCtx, existing.LiteLLMKeyHash, existing.KeyAlias); err != nil {
			klog.ErrorS(err, "DeleteBinding: LiteLLM delete key failed", "email", email)
			return commonerrors.NewInternalError("LLM service unavailable, please try again later")
		}
		if err := h.dbClient.DeleteLLMBinding(lockedCtx, email); err != nil {
			klog.ErrorS(err, "DeleteBinding: DB delete failed", "email", email)
			return commonerrors.NewInternalError("failed to delete binding, please try again later")
		}
		return nil
	}) {
		return
	}

	klog.Infof("LLM Gateway: binding deleted for %s", email)
	c.Status(http.StatusNoContent)
}

// GetBinding handles GET /api/v1/llm-gateway/binding
func (h *Handler) GetBinding(c *gin.Context) {
	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	existing, err := h.dbClient.GetLLMBindingByEmail(c.Request.Context(), email)
	if err != nil {
		klog.ErrorS(err, "GetBinding: DB query failed", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("service temporarily unavailable, please try again later"))
		return
	}

	if existing == nil {
		c.JSON(http.StatusOK, BindingResponse{
			UserEmail:  email,
			HasAPIMKey: false,
		})
		return
	}

	var apimKeyHint string
	if hasApimKey(existing) {
		if plainKey, err := h.crypto.Decrypt(existing.ApimKey); err == nil && plainKey != "" {
			apimKeyHint = maskKey(plainKey)
		}
	}

	c.JSON(http.StatusOK, BindingResponse{
		UserEmail:   email,
		KeyAlias:    existing.KeyAlias,
		HasAPIMKey:  hasApimKey(existing),
		ApimKeyHint: apimKeyHint,
		CreatedAt:   existing.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:   existing.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	})
}

// RevealApimKey handles GET /api/v1/llm-gateway/binding/apim-key
// Returns the full plaintext APIM Key for the current user. This is the only
// endpoint that discloses the full key, so each reveal is audit-logged.
func (h *Handler) RevealApimKey(c *gin.Context) {
	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	existing, err := h.dbClient.GetLLMBindingByEmail(c.Request.Context(), email)
	if err != nil {
		klog.ErrorS(err, "RevealApimKey: DB query failed", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("service temporarily unavailable, please try again later"))
		return
	}
	if existing == nil || !hasApimKey(existing) {
		apiutils.AbortWithApiError(c, commonerrors.NewNotFoundWithMessage("no APIM Key bound for "+email))
		return
	}

	plainKey, err := h.crypto.Decrypt(existing.ApimKey)
	if err != nil {
		klog.ErrorS(err, "RevealApimKey: decrypt failed", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("failed to decrypt APIM Key, please try again later"))
		return
	}
	if plainKey == "" {
		klog.ErrorS(nil, "RevealApimKey: decrypted APIM Key is empty", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("failed to decrypt APIM Key, please try again later"))
		return
	}

	// Audit: record who revealed the full APIM Key, from where.
	klog.InfoS("LLM Gateway audit: apim key revealed",
		"userId", c.GetString(common.UserId),
		"email", email,
		"clientIP", c.ClientIP())

	// Prevent the full key from being cached by browsers or intermediary proxies.
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")

	c.JSON(http.StatusOK, RevealApimKeyResponse{
		UserEmail: email,
		ApimKey:   plainKey,
	})
}

// GetSummary handles GET /api/v1/llm-gateway/summary
// Returns cumulative total spend for the user (not tied to a date range).
func (h *Handler) GetSummary(c *gin.Context) {
	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	existing, err := h.dbClient.GetLLMBindingByEmail(c.Request.Context(), email)
	if err != nil {
		klog.ErrorS(err, "GetSummary: DB query failed", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("service temporarily unavailable, please try again later"))
		return
	}
	if existing == nil {
		apiutils.AbortWithApiError(c, commonerrors.NewNotFoundWithMessage("no APIM Key bound yet, summary unavailable"))
		return
	}

	userInfo, err := h.litellmClient.GetUserInfo(c.Request.Context(), email)
	if err != nil {
		klog.ErrorS(err, "GetSummary: LiteLLM query failed", "email", email)
		c.JSON(http.StatusBadGateway, gin.H{"errorMessage": "summary data temporarily unavailable, please try again later"})
		return
	}

	c.JSON(http.StatusOK, SummaryResponse{
		UserEmail:  email,
		TotalSpend: userInfo.UserInfo.Spend,
		ModelSpend: userInfo.UserInfo.ModelSpend,
	})
}

// GetUsage handles GET /api/v1/llm-gateway/usage?start_date=...&end_date=...&timezone=...&timezone_offset=...
func (h *Handler) GetUsage(c *gin.Context) {
	email := h.getUserEmail(c)
	if email == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("unable to identify user email"))
		return
	}

	startDate := c.Query("start_date")
	endDate := c.Query("end_date")
	if startDate == "" || endDate == "" {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest("start_date and end_date are required, format: YYYY-MM-DD"))
		return
	}

	_, err := resolveTimezone(c.Query("timezone"))
	if err != nil {
		apiutils.AbortWithApiError(c, commonerrors.NewBadRequest(err.Error()))
		return
	}
	timezoneOffset := c.DefaultQuery("timezone_offset", "0")

	existing, err := h.dbClient.GetLLMBindingByEmail(c.Request.Context(), email)
	if err != nil {
		klog.ErrorS(err, "GetUsage: DB query failed", "email", email)
		apiutils.AbortWithApiError(c, commonerrors.NewInternalError("service temporarily unavailable, please try again later"))
		return
	}
	if existing == nil {
		apiutils.AbortWithApiError(c, commonerrors.NewNotFoundWithMessage("no APIM Key bound yet, usage data unavailable"))
		return
	}

	activity, err := h.litellmClient.GetUserDailyActivity(
		c.Request.Context(),
		email,
		startDate,
		endDate,
		timezoneOffset,
	)
	if err != nil {
		klog.ErrorS(err, "GetUsage: LiteLLM query failed", "email", email)
		c.JSON(http.StatusBadGateway, gin.H{"errorMessage": "usage data temporarily unavailable, please try again later"})
		return
	}

	var (
		totalSpend              float64
		totalPromptTokens       int64
		totalCompletionTokens   int64
		totalAPIRequests        int64
		totalSuccessfulRequests int64
		totalFailedRequests     int64
	)

	daily := make([]UsageDailyEntry, 0, len(activity.Results))
	for _, r := range activity.Results {
		entry := UsageDailyEntry{
			Date:               r.Date,
			Spend:              r.Metrics.Spend,
			PromptTokens:       r.Metrics.PromptTokens,
			CompletionTokens:   r.Metrics.CompletionTokens,
			TotalTokens:        r.Metrics.TotalTokens,
			APIRequests:        r.Metrics.APIRequests,
			SuccessfulRequests: r.Metrics.SuccessfulRequests,
			FailedRequests:     r.Metrics.FailedRequests,
		}
		if r.Breakdown != nil && len(r.Breakdown.Models) > 0 {
			entry.Models = make(map[string]UsageModelData, len(r.Breakdown.Models))
			for model, mwm := range r.Breakdown.Models {
				m := mwm.Metrics
				entry.Models[model] = UsageModelData{
					Spend:              m.Spend,
					PromptTokens:       m.PromptTokens,
					CompletionTokens:   m.CompletionTokens,
					APIRequests:        m.APIRequests,
					SuccessfulRequests: m.SuccessfulRequests,
					FailedRequests:     m.FailedRequests,
				}
			}
		}
		daily = append(daily, entry)

		totalSpend += r.Metrics.Spend
		totalPromptTokens += r.Metrics.PromptTokens
		totalCompletionTokens += r.Metrics.CompletionTokens
		totalAPIRequests += r.Metrics.APIRequests
		totalSuccessfulRequests += r.Metrics.SuccessfulRequests
		totalFailedRequests += r.Metrics.FailedRequests
	}

	c.JSON(http.StatusOK, UsageResponse{
		UserEmail:               email,
		TotalSpend:              totalSpend,
		TotalPromptTokens:       totalPromptTokens,
		TotalCompletionTokens:   totalCompletionTokens,
		TotalTokens:             totalPromptTokens + totalCompletionTokens,
		TotalAPIRequests:        totalAPIRequests,
		TotalSuccessfulRequests: totalSuccessfulRequests,
		TotalFailedRequests:     totalFailedRequests,
		Daily:                   daily,
	})
}

// validateApimKey rejects keys that look like LiteLLM virtual keys or access
// keys (ak-/sk- prefix, case-insensitive), which are not valid APIM Keys.
func validateApimKey(apimKey string) error {
	lower := strings.ToLower(strings.TrimSpace(apimKey))
	if strings.HasPrefix(lower, "ak-") || strings.HasPrefix(lower, "sk-") {
		return commonerrors.NewBadRequest("invalid apim_key: keys starting with 'ak-' or 'sk-' are not accepted")
	}
	return nil
}

// ── Helpers ───────────────────────────────────────────────────────────────

// getUserEmail retrieves the user's email by looking up the K8s User CR
// via AccessController.GetRequestUser (same pattern as resources/cd-handlers).
// Falls back to userName if User CR lookup fails or email annotation is not set.
func (h *Handler) getUserEmail(c *gin.Context) string {
	email, _ := h.getUserIdentity(c)
	return email
}

// getUserIdentity resolves the caller's email and NTID from one User CR read,
// so the proxy path can stamp an upstream attribution header without a second
// lookup per request.
//
// The two results do not share a fallback. Email keeps the old chain (userName,
// then userId) because every caller uses it as a database key and needs
// something. NTID is sent upstream as the identity APIM bills, so a userName
// that merely looks like one would attribute the request to the wrong person:
// unresolved stays empty, and the header is then removed rather than guessed.
func (h *Handler) getUserIdentity(c *gin.Context) (email string, ntid string) {
	userId := c.GetString(common.UserId)
	if userId == "" {
		return "", ""
	}

	// Look up User CR to get the real email
	if h.accessController != nil {
		user, err := h.getRequestUserWithRetry(c.Request.Context(), userId)
		if err != nil {
			klog.ErrorS(err, "LLM Gateway: failed to get user, falling back to userName",
				"userId", userId)
		} else {
			email = v1.GetUserEmail(user)
			ntid = v1.NtidFromPreferredName(v1.GetAnnotation(user, v1.UserPreferredNameAnnotation))
		}
	}
	if email != "" {
		return email, ntid
	}

	// Fallback: userName
	if name := c.GetString(common.UserName); name != "" {
		return name, ntid
	}
	return userId, ntid
}

// getRequestUserWithRetry reads the User CR, retrying a few times before giving
// up. The read is served from a shared informer cache, so a user that was just
// created -- or one whose watch is briefly behind -- can miss on the first
// attempt and hit moments later. Retrying converts that transient miss into a
// resolved identity instead of a request proxied without an NTID.
//
// A user that genuinely does not exist costs the full budget, which is bounded
// and cache-local, so it stays well inside a request's latency budget.
func (h *Handler) getRequestUserWithRetry(ctx context.Context, userId string) (*v1.User, error) {
	var user *v1.User
	err := retry.OnError(userLookupBackoff, func(error) bool { return true }, func() error {
		var getErr error
		user, getErr = h.accessController.GetRequestUser(ctx, userId)
		return getErr
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// maskKey returns a masked version of a key, showing the first 4 and last 4 characters.
// e.g. "abcdefghijklmnop" → "abcd********mnop"
func maskKey(key string) string {
	if len(key) <= 8 {
		if len(key) <= 4 {
			return "****"
		}
		return key[:2] + "****"
	}
	return key[:4] + "********" + key[len(key)-4:]
}
