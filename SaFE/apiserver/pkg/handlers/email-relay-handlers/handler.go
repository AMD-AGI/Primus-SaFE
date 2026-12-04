/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package emailrelayhandlers

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbClient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbModel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/channel"
)

// EmailRelayTokenHeader carries the dedicated token that authorizes only POST /api/v1/email-relay/submit.
const EmailRelayTokenHeader = "X-Email-Relay-Token"

// emailOutboxStore is the subset of the database client used by the email relay
// handler. Declaring it as an interface lets unit tests inject a mock store.
type emailOutboxStore interface {
	CreateEmailOutbox(ctx context.Context, outbox *dbModel.EmailOutbox) error
	ListPendingEmailOutbox(ctx context.Context, limit int) ([]*dbModel.EmailOutbox, error)
	ListPendingEmailOutboxAfter(ctx context.Context, afterID int32, limit int) ([]*dbModel.EmailOutbox, error)
	DispatchEmailOutbox(ctx context.Context, id int32) (int64, error)
	AckEmailOutbox(ctx context.Context, id int32) error
	FailEmailOutbox(ctx context.Context, id int32, errMsg string) error
	ResetStaleDispatched(ctx context.Context, olderThan time.Duration) (int64, error)
}

const (
	// maxSubmitBodyBytes bounds the request body of the submit route.
	maxSubmitBodyBytes = 1 << 20
	// maxSubmitRecipients bounds the recipients of one submitted e-mail.
	maxSubmitRecipients = 50
	// maxSubmitSubjectLength bounds the subject of one submitted e-mail, in characters.
	maxSubmitSubjectLength = 512
	// submitUserLimit bounds the submissions of each user within submitUserWindow. The count is kept
	// by each apiserver replica on its own.
	submitUserLimit  = 60
	submitUserWindow = time.Minute
)

type Handler struct {
	dbClient         emailOutboxStore
	accessController *authority.AccessController
	submitLimiters   *userLimiters
}

// NewHandler returns the e-mail relay handler; accessController authorizes the users that call it.
func NewHandler(accessController *authority.AccessController) (*Handler, error) {
	client := dbClient.NewClient()
	if client == nil {
		return nil, fmt.Errorf("database client not available for email relay handler")
	}
	return &Handler{dbClient: client, accessController: accessController, submitLimiters: newUserLimiters()}, nil
}

// userLimiters counts the recent submissions of each user in a sliding window.
type userLimiters struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	now  func() time.Time
}

// newUserLimiters returns an empty set of per-user counters.
func newUserLimiters() *userLimiters {
	return &userLimiters{hits: map[string][]time.Time{}, now: time.Now}
}

// allow reports whether the user may submit one more e-mail now, and records the submission when it may.
// A nil set allows every submission.
func (l *userLimiters) allow(userId string) bool {
	if l == nil {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.hits[userId]
	keep := 0
	for keep < len(recent) && now.Sub(recent[keep]) >= submitUserWindow {
		keep++
	}
	recent = recent[keep:]
	if len(recent) >= submitUserLimit {
		l.hits[userId] = recent
		return false
	}
	l.hits[userId] = append(recent, now)
	return true
}

// Stream handles the SSE long-connection for relaying pending emails.
// GET /api/v1/email-relay/stream
func (h *Handler) Stream(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	flusher, _ := c.Writer.(interface{ Flush() })
	ctx := c.Request.Context()

	apimetrics.StreamConnectionsActive.WithLabelValues("email_relay_stream").Inc()
	defer apimetrics.StreamConnectionsActive.WithLabelValues("email_relay_stream").Dec()

	relay := channel.GetEmailRelayInstance()
	var sub chan *dbModel.EmailOutbox
	if relay != nil {
		sub = relay.Subscribe()
		defer relay.Unsubscribe(sub)
	}

	// Send backlog first, track last sent ID for polling
	var lastSentID int32
	pending, err := h.dbClient.ListPendingEmailOutbox(ctx, 100)
	if err != nil {
		klog.Errorf("failed to list pending outbox: %v", err)
	} else {
		for _, item := range pending {
			h.dispatchAndSend(c, flusher, item, &lastSentID)
		}
	}

	// Heartbeat ticker
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	// Poll for new pending emails every 5s (handles cross-process writes from resource-manager)
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()

	// Periodically reset entries stuck in "dispatched" (relay crashed before ack)
	staleReset := time.NewTicker(2 * time.Minute)
	defer staleReset.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("Email relay SSE client disconnected")
			return
		case item, ok := <-sub:
			if !ok {
				return
			}
			h.dispatchAndSend(c, flusher, item, &lastSentID)
		case <-poll.C:
			newPending, err := h.dbClient.ListPendingEmailOutboxAfter(ctx, lastSentID, 100)
			if err != nil {
				klog.Errorf("failed to poll pending outbox: %v", err)
				continue
			}
			for _, item := range newPending {
				h.dispatchAndSend(c, flusher, item, &lastSentID)
			}
		case <-staleReset.C:
			if n, err := h.dbClient.ResetStaleDispatched(ctx, 5*time.Minute); err != nil {
				klog.Errorf("failed to reset stale dispatched: %v", err)
			} else if n > 0 {
				klog.Infof("reset %d stale dispatched outbox entries back to pending", n)
			}
		case <-heartbeat.C:
			c.SSEvent("heartbeat", "ping")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// dispatchAndSend atomically marks the outbox entry as dispatched then pushes it via SSE.
// If another SSE connection already dispatched this entry, it is skipped to prevent duplicates.
func (h *Handler) dispatchAndSend(c *gin.Context, flusher interface{ Flush() }, item *dbModel.EmailOutbox, lastSentID *int32) {
	affected, err := h.dbClient.DispatchEmailOutbox(c.Request.Context(), item.ID)
	if err != nil {
		klog.Errorf("failed to dispatch outbox id=%d: %v", item.ID, err)
		return
	}
	if affected == 0 {
		// Already dispatched by another connection or already acked — skip
		if item.ID > *lastSentID {
			*lastSentID = item.ID
		}
		return
	}
	h.sendSSEEvent(c, flusher, item)
	if item.ID > *lastSentID {
		*lastSentID = item.ID
	}
}

// Ack acknowledges that an outbox entry was successfully sent.
// POST /api/v1/email-relay/:id/ack
func (h *Handler) Ack(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	if err := h.dbClient.AckEmailOutbox(c.Request.Context(), int32(id)); err != nil {
		klog.Errorf("failed to ack outbox id=%d: %v", id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	klog.Infof("Email outbox id=%d acknowledged as sent", id)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// Fail marks an outbox entry as failed.
// POST /api/v1/email-relay/:id/fail
func (h *Handler) Fail(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var body struct {
		Error string `json:"error"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		body.Error = "unknown error"
	}

	if err := h.dbClient.FailEmailOutbox(c.Request.Context(), int32(id), body.Error); err != nil {
		klog.Errorf("failed to mark outbox id=%d as failed: %v", id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	klog.Infof("Email outbox id=%d marked as failed: %s", id, body.Error)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// SubmitRequest is the request body for the Submit endpoint.
type SubmitRequest struct {
	Source     string   `json:"source"`
	Recipients []string `json:"recipients"`
	Subject    string   `json:"subject"`
	Content    string   `json:"content"`
}

// Submit allows external services (e.g., Lens) to push emails into the outbox.
// POST /api/v1/email-relay/submit
// A request authenticated as a user is rate limited per user; a service token is not.
func (h *Handler) Submit(c *gin.Context) {
	if userId := c.GetString(common.UserId); userId != "" && !h.submitLimiters.allow(userId) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many e-mail submissions, retry later"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSubmitBodyBytes)
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("request body exceeds %d bytes", maxSubmitBodyBytes)})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}
	defer c.Request.Body.Close()

	var req SubmitRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}

	if len(req.Recipients) == 0 || req.Subject == "" || req.Content == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "recipients, subject, and content are required"})
		return
	}
	if len(req.Recipients) > maxSubmitRecipients {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("at most %d recipients are allowed", maxSubmitRecipients)})
		return
	}
	if utf8.RuneCountInString(req.Subject) > maxSubmitSubjectLength {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("the subject exceeds %d characters", maxSubmitSubjectLength)})
		return
	}

	source := req.Source
	if source == "" {
		source = dbModel.EmailOutboxSourceLens
	}

	outbox := &dbModel.EmailOutbox{
		Source:      source,
		Recipients:  dbModel.StringArray(req.Recipients),
		Subject:     req.Subject,
		HTMLContent: req.Content,
		Status:      dbModel.EmailOutboxStatusPending,
	}

	if err := h.dbClient.CreateEmailOutbox(c.Request.Context(), outbox); err != nil {
		klog.Errorf("failed to submit email to outbox: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Notify SSE listeners in-process
	relay := channel.GetEmailRelayInstance()
	if relay != nil {
		relay.Notify(outbox)
	}

	klog.Infof("External email submitted to outbox (id=%d, source=%s)", outbox.ID, source)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "id": outbox.ID})
}

func (h *Handler) sendSSEEvent(c *gin.Context, flusher interface{ Flush() }, item *dbModel.EmailOutbox) {
	data, err := json.Marshal(item)
	if err != nil {
		klog.Errorf("failed to marshal outbox item: %v", err)
		return
	}
	c.SSEvent("email", string(data))
	if flusher != nil {
		flusher.Flush()
	}
}

// LimitSubmitBody returns the middleware that bounds the request body of the submit route. It runs
// before the audit middleware, which buffers the whole body.
func (h *Handler) LimitSubmitBody() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSubmitBodyBytes)
		c.Next()
	}
}

// AuthorizeSubmit returns the middleware of the submit route. A request with the EmailRelayTokenHeader
// header is accepted only when it matches the configured submit token (constant-time comparison) and is
// refused with 401 otherwise; any other request is authorized by AuthorizeRelay.
func (h *Handler) AuthorizeSubmit() gin.HandlerFunc {
	authorizeRelay := h.AuthorizeRelay()
	return func(c *gin.Context) {
		token := c.GetHeader(EmailRelayTokenHeader)
		if token == "" {
			authorizeRelay(c)
			return
		}
		want := commonconfig.GetEmailRelaySubmitToken()
		if want == "" || subtle.ConstantTimeCompare([]byte(want), []byte(token)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid " + EmailRelayTokenHeader})
			c.Abort()
			return
		}
		c.Next()
	}
}

// AuthorizeRelay returns a middleware that accepts either:
//   - X-Internal-Token header (service-to-service)
//   - Authorization: Bearer <api-key> (SaFE API key) of a system administrator
//   - SaFE user session token (Cookie) of a system administrator
//
// A read-only system administrator and a delegated credential are refused: streaming dispatches the outbox entries.
func (h *Handler) AuthorizeRelay() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Try internal token first (service-to-service, e.g. Lens -> SaFE)
		internalToken := c.GetHeader(authority.InternalAuthTokenHeader)
		if internalToken != "" {
			internalAuth := authority.InternalAuthInstance()
			if internalAuth != nil && internalAuth.Validate(internalToken) {
				c.Next()
				return
			}
		}

		// Fall back to standard SaFE auth (API key or session token)
		err := authority.AuthenticateRequest(c)
		if apierrors.IsForbidden(err) {
			// Authenticated, and refused: the user holds no access (authority.ErrNoAccess). That is not a missing credential.
			apiutils.AbortWithApiError(c, err)
			return
		}
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required: provide X-Internal-Token or Authorization: Bearer <api-key>"})
			c.Abort()
			return
		}
		if authority.IsDelegatedRequest(c) {
			apiutils.AbortWithApiError(c, commonerrors.NewForbidden("this operation is not available with a delegated token"))
			return
		}
		if err = h.authorizeSystemAdmin(c); err != nil {
			apiutils.AbortWithApiError(c, err)
			return
		}
		c.Next()
	}
}

// authorizeSystemAdmin refuses an authenticated user who is not a system administrator.
func (h *Handler) authorizeSystemAdmin(c *gin.Context) error {
	if h.accessController == nil {
		return commonerrors.NewForbidden(authority.SystemAdminRequired)
	}
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, false)
}
