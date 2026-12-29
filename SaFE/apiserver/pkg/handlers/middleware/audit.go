/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

const (
	// maxAuditBodySize is the maximum body size to capture for audit logs (8KB)
	maxAuditBodySize = 8192
	// auditBufferSize is the capacity of the audit log buffer channel
	auditBufferSize = 1000
	// auditBatchSize is the number of logs to batch before writing
	auditBatchSize = 50
	// auditFlushInterval is the interval to flush audit logs even if batch is not full
	auditFlushInterval = 5 * time.Second
)

// auditResponseWriter wraps gin.ResponseWriter to capture response body
type auditResponseWriter struct {
	gin.ResponseWriter
	body *bytes.Buffer
}

// auditLogBuffer is a singleton buffer for batching audit logs
type auditLogBuffer struct {
	ch     chan *dbclient.AuditLog
	client dbclient.Interface
	once   sync.Once
}

var auditBuffer *auditLogBuffer

// initAuditBuffer initializes the audit log buffer and starts the background worker
func initAuditBuffer(client dbclient.Interface) *auditLogBuffer {
	buf := &auditLogBuffer{
		ch:     make(chan *dbclient.AuditLog, auditBufferSize),
		client: client,
	}
	buf.once.Do(func() {
		go buf.flushWorker()
	})
	return buf
}

// send adds an audit log to the buffer, returns false if buffer is full
func (b *auditLogBuffer) send(log *dbclient.AuditLog) bool {
	select {
	case b.ch <- log:
		return true
	default:
		// Buffer is full, log warning
		apimetrics.AuditLogsDroppedTotal.Inc()
		klog.Warning("audit log buffer full, dropping log",
			"userId", log.UserId,
			"method", log.HttpMethod,
			"path", log.RequestPath)
		return false
	}
}

// flushWorker is a background goroutine that batches and writes audit logs
func (b *auditLogBuffer) flushWorker() {
	ticker := time.NewTicker(auditFlushInterval)
	defer ticker.Stop()

	batch := make([]*dbclient.AuditLog, 0, auditBatchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		b.writeBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case log, ok := <-b.ch:
			if !ok {
				// Channel closed, flush remaining and exit
				flush()
				return
			}
			batch = append(batch, log)
			if len(batch) >= auditBatchSize {
				flush()
			}
		case <-ticker.C:
			// Periodic flush for low-traffic scenarios
			flush()
		}
	}
}

// writeBatch writes a batch of audit logs to the database using batch insert
func (b *auditLogBuffer) writeBatch(batch []*dbclient.AuditLog) {
	if len(batch) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err := b.client.BatchInsertAuditLogs(ctx, batch)
	if err != nil {
		klog.ErrorS(err, "failed to batch insert audit logs", "count", len(batch))
		// Fallback to individual inserts if batch fails
		for _, log := range batch {
			if err := b.client.InsertAuditLog(ctx, log); err != nil {
				klog.ErrorS(err, "failed to insert audit log",
					"userId", log.UserId,
					"method", log.HttpMethod,
					"path", log.RequestPath)
			}
		}
	} else {
		klog.V(4).Infof("batch inserted %d audit logs to database", len(batch))
	}
}

func (w *auditResponseWriter) Write(b []byte) (int, error) {
	if w.body.Len() < maxAuditBodySize {
		remaining := maxAuditBodySize - w.body.Len()
		if len(b) <= remaining {
			w.body.Write(b)
		} else {
			w.body.Write(b[:remaining])
		}
	}
	return w.ResponseWriter.Write(b)
}

// Audit creates audit middleware for route groups or routes.
// GET requests are skipped automatically. Action is inferred from HTTP method if not provided.
// POST->create, DELETE->delete, PATCH->update, PUT->replace.
func Audit(resourceType string, action ...string) gin.HandlerFunc {
	if !commonconfig.IsDBEnable() {
		return func(c *gin.Context) {
			c.Next()
		}
	}

	client := dbclient.NewClient()
	if client == nil {
		klog.Warning("audit middleware: database client not initialized")
		return func(c *gin.Context) {
			c.Next()
		}
	}

	// Initialize the audit buffer singleton (only once)
	if auditBuffer == nil {
		auditBuffer = initAuditBuffer(client)
		klog.Infof("audit log buffer initialized with batch size %d, flush interval %v", auditBatchSize, auditFlushInterval)
	}

	// Determine if action is explicitly provided
	var explicitAction string
	if len(action) > 0 && action[0] != "" {
		explicitAction = action[0]
	}

	return auditHandler(resourceType, explicitAction)
}

// AuditRedacting is Audit for a route whose body carries a secret under a name sanitizeBody does not know: the
// string value of each member named in fields is redacted too, as a notification channel's url, whose path or
// query holds the channel's credential.
func AuditRedacting(resourceType, action string, fields ...string) gin.HandlerFunc {
	audit := Audit(resourceType, action)
	return func(c *gin.Context) {
		c.Set(auditRedactKey, fields)
		audit(c)
	}
}

// auditRedactKey holds, on a request's context, the extra members AuditRedacting redacts.
const auditRedactKey = "audit-redact-fields"

// redactMembers is body with the value of each member named in fields redacted, at any depth. Names are compared as
// the handlers' decoder compares them: once unescaped, and in any case. A body that is not a JSON object, or that was
// cut, is not stored at all, as it could hold the value where no name can be matched.
func redactMembers(body string, fields []string) string {
	if body == "" {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return `"[REDACTED: not a JSON object]"`
	}
	out, err := json.Marshal(redactValue(doc, fields))
	if err != nil {
		return `"[REDACTED]"`
	}
	return string(out)
}

// redactValue is v with the members named in fields redacted, in v and everything it holds.
func redactValue(v any, fields []string) any {
	switch x := v.(type) {
	case map[string]any:
		for k, member := range x {
			if slices.ContainsFunc(fields, func(f string) bool { return strings.EqualFold(f, k) }) {
				x[k] = "[REDACTED]"
			} else {
				x[k] = redactValue(member, fields)
			}
		}
	case []any:
		for i := range x {
			x[i] = redactValue(x[i], fields)
		}
	}
	return v
}

// auditHandler records non-GET requests into the audit buffer.
func auditHandler(resourceType, explicitAction string) gin.HandlerFunc {
	return func(c *gin.Context) {
		method := c.Request.Method

		// Skip GET requests - read operations should not be audited
		if method == http.MethodGet {
			c.Next()
			return
		}

		startTime := time.Now()

		var requestBody string
		if c.Request.Body != nil {
			bodyBytes, err := io.ReadAll(c.Request.Body)
			if err == nil {
				if len(bodyBytes) > maxAuditBodySize {
					requestBody = string(bodyBytes[:maxAuditBodySize]) + "...(truncated)"
				} else {
					requestBody = string(bodyBytes)
				}
				c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
			}
		}

		bodyWriter := &auditResponseWriter{
			ResponseWriter: c.Writer,
			body:           bytes.NewBufferString(""),
		}
		c.Writer = bodyWriter

		c.Next()

		latencyMs := time.Since(startTime).Milliseconds()
		if latencyMs == 0 {
			latencyMs = 1 // Ensure minimum 1ms for display
		}

		finalAction := explicitAction
		if finalAction == "" {
			finalAction = inferAction(method)
		}
		// Combine action with resourceType (e.g., "create workload")
		// Skip combining for login/logout as they are standalone actions
		if resourceType != "" && finalAction != "login" && finalAction != "logout" {
			finalAction = finalAction + " " + resourceType
		}

		userId, _ := c.Get(common.UserId)
		userName, _ := c.Get(common.UserName)
		userType, _ := c.Get(common.UserType)

		userIdStr := toStringValue(userId)
		userNameStr := toStringValue(userName)
		userTypeStr := toStringValue(userType)

		// Query K8s for user info if userName or userType is empty (internal calls)
		if userNameStr == "" || userTypeStr == "" {
			if user := getUserFromK8s(c.Request.Context(), userIdStr); user != nil {
				if userNameStr == "" {
					userNameStr = v1.GetUserName(user)
				}
				if userTypeStr == "" {
					userTypeStr = string(user.Spec.Type)
				}
			}
		}

		traceId := c.Writer.Header().Get("X-Trace-Id")
		// Clear invalid traceId (all zeros when no tracing backend)
		if isInvalidTraceId(traceId) {
			traceId = ""
		}
		if fields, ok := c.Get(auditRedactKey); ok {
			requestBody = redactMembers(requestBody, fields.([]string))
		}

		log := &dbclient.AuditLog{
			UserId:         userIdStr,
			UserName:       toNullString(userNameStr),
			UserType:       toNullString(userTypeStr),
			ClientIP:       toNullString(c.ClientIP()),
			HttpMethod:     method,
			RequestPath:    c.Request.URL.Path,
			ResourceType:   toNullString(resourceType),
			Action:         toNullString(finalAction),
			RequestBody:    toNullString(sanitizeBody(requestBody)),
			ResponseStatus: c.Writer.Status(),
			ResponseBody:   toNullString(sanitizeBody(truncateString(bodyWriter.body.String(), maxAuditBodySize))),
			LatencyMs:      sql.NullInt64{Int64: latencyMs, Valid: true},
			TraceId:        toNullString(traceId),
			CreateTime:     pq.NullTime{Time: time.Now().UTC(), Valid: true},
			ActorClientId:  toNullString(c.GetString(common.ActorClientId)),
			TokenJti:       toNullString(c.GetString(common.TokenJti)),
		}

		auditBuffer.send(log)
	}
}

// AuditRead records every request of a route that reads, whatever its method, as
// what was asked without the answer: a data plane read returns logs and metrics
// that do not belong in the audit table. The record keeps the query string with
// the path, and the body of a POST, which is the query (a log search, PromQL), cut
// and redacted as other request bodies are; each request is one row.
// Optional redactFields name JSON members whose string values are redacted in full
// (ops-read "command" may embed --token=… that JSON-key redaction would miss).
func AuditRead(resourceType string, redactFields ...string) gin.HandlerFunc {
	if !commonconfig.IsDBEnable() {
		return func(c *gin.Context) { c.Next() }
	}
	client := dbclient.NewClient()
	if client == nil {
		klog.Warning("audit middleware: database client not initialized")
		return func(c *gin.Context) { c.Next() }
	}
	if auditBuffer == nil {
		auditBuffer = initAuditBuffer(client)
	}
	return auditReadHandler(resourceType, redactFields)
}

func auditReadHandler(resourceType string, redactFields []string) gin.HandlerFunc {
	action := "read " + resourceType
	return func(c *gin.Context) {
		start := time.Now()
		body := peekRequestBody(c.Request)
		if len(redactFields) > 0 {
			body = redactMembers(body, redactFields)
		}
		c.Next()
		recordRead(c, start, action, resourceType, requestPathWithQuery(c.Request.URL), body, c.Writer.Status())
	}
}

// maxAuditPathSize is the size of audit_log.request_path; a longer value would fail its insert, and
// the record would be lost.
const maxAuditPathSize = 512

// requestPathWithQuery is the path and the query string of a read, cut to maxAuditPathSize
// characters.
func requestPathWithQuery(u *url.URL) string {
	p := u.Path
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return cutAuditPath(p)
}

// cutAuditPath cuts a request path to maxAuditPathSize characters.
func cutAuditPath(p string) string {
	if utf8.RuneCountInString(p) <= maxAuditPathSize {
		return p
	}
	return string([]rune(p)[:maxAuditPathSize])
}

// peekRequestBody returns the body of a POST for the audit record, sanitized and cut at
// maxAuditBodySize, and leaves the request's body whole for the handler: only the part it keeps is
// read ahead.
func peekRequestBody(r *http.Request) string {
	if r.Method != http.MethodPost || r.Body == nil {
		return ""
	}
	head, err := io.ReadAll(io.LimitReader(r.Body, maxAuditBodySize+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	if err != nil || len(head) == 0 {
		return ""
	}
	return SanitizeAuditBody(string(head))
}

// auditDelegatedRead records a read request (GET) made with a delegated token.
// Reads are not audited in general, but a party reading a user's data on their
// behalf must leave a trace of who acted for whom. The record is deliberately
// lean: no request or response body, and of the query only the cluster, which selects
// the data that the path names.
func auditDelegatedRead(c *gin.Context, startTime time.Time, status int) {
	path := c.Request.URL.Path
	if cluster := c.Query("cluster"); cluster != "" {
		path += "?cluster=" + url.QueryEscape(cluster)
	}
	recordRead(c, startTime, "read", "", cutAuditPath(path), "", status)
}

// recordRead sends the audit record of one read request to the buffer.
func recordRead(c *gin.Context, startTime time.Time, action, resourceType, requestPath, requestBody string, status int) {
	if auditBuffer == nil {
		return
	}
	latencyMs := time.Since(startTime).Milliseconds()
	if latencyMs == 0 {
		latencyMs = 1
	}
	traceId := c.Writer.Header().Get("X-Trace-Id")
	if isInvalidTraceId(traceId) {
		traceId = ""
	}
	auditBuffer.send(&dbclient.AuditLog{
		UserId:         c.GetString(common.UserId),
		UserName:       toNullString(c.GetString(common.UserName)),
		UserType:       toNullString(c.GetString(common.UserType)),
		ClientIP:       toNullString(c.ClientIP()),
		HttpMethod:     c.Request.Method,
		RequestPath:    requestPath,
		ResourceType:   toNullString(resourceType),
		Action:         toNullString(action),
		RequestBody:    toNullString(requestBody),
		ResponseStatus: status,
		LatencyMs:      sql.NullInt64{Int64: latencyMs, Valid: true},
		TraceId:        toNullString(traceId),
		CreateTime:     pq.NullTime{Time: time.Now().UTC(), Valid: true},
		ActorClientId:  toNullString(c.GetString(common.ActorClientId)),
		TokenJti:       toNullString(c.GetString(common.TokenJti)),
	})
}

// inferAction determines the action from HTTP method
func inferAction(method string) string {
	switch method {
	case http.MethodPost:
		return "create"
	case http.MethodDelete:
		return "delete"
	case http.MethodPatch:
		return "update"
	case http.MethodPut:
		return "replace"
	default:
		return strings.ToLower(method)
	}
}

// isInvalidTraceId checks if traceId is invalid (all zeros when no tracing backend)
func isInvalidTraceId(traceId string) bool {
	if traceId == "" {
		return true
	}
	for _, c := range traceId {
		if c != '0' {
			return false
		}
	}
	return true
}

// jsonStringMember matches a JSON object member whose value is a string: "<key>": "<value>".
// Key and value honour escapes, and a value cut off by truncation (no closing quote) matches too.
var jsonStringMember = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"\s*:\s*"((?:[^"\\]|\\.)*)(?:"|\\?$)`)

// sensitiveKeyName matches a key that names a credential, in any case and as part of a longer
// name (workload env such as ANTHROPIC_API_KEY or AUTH_TOKEN).
var sensitiveKeyName = regexp.MustCompile(
	`(?i)key|token|secret|passw(?:or)?d|credential|authorization|(?:^|[_.\-])(?:pass|pwd|pat|auth)(?:[_.\-]|$)`)

// urlWithPassword matches a URL that carries a password (scheme://user:password@host),
// the user name possibly empty (redis://:password@host).
var urlWithPassword = regexp.MustCompile(`://[^/\s:@]*:[^/\s@]+@`)

// HasURLPassword reports whether a value is, or contains, a URL with a password in it
// (postgres://user:password@host/db). The audit log and the workload env shown to
// callers who are not its owner treat such a value as a credential whatever its name.
func HasURLPassword(value string) bool {
	return urlWithPassword.MatchString(value)
}

// IsCredentialName reports whether a key or environment variable name names a
// credential: it contains key, token, secret, password, passwd, credential or
// authorization, in any case and as part of a longer name (ANTHROPIC_API_KEY,
// AUTH_TOKEN), or has pass, pwd, pat or auth as a segment between _, - or .
// (DB_PASS, MYSQL_PWD, GH_PAT, BASIC_AUTH). The
// audit log and the workload env shown to callers who are not its owner use the
// same judgement.
func IsCredentialName(name string) bool {
	return sensitiveKeyName.MatchString(name)
}

// redactSensitiveJSONMembers replaces the string value of every member whose key, once its JSON
// escapes are decoded (so "API_\u004bEY" counts as API_KEY), names a credential, or whose value
// is a URL with a password in it (DATABASE_URL). The key is kept, so the body stays valid JSON.
func redactSensitiveJSONMembers(body string) string {
	return jsonStringMember.ReplaceAllStringFunc(body, func(member string) string {
		groups := jsonStringMember.FindStringSubmatch(member)
		rawKey, rawValue := groups[1], groups[2]
		key := rawKey
		var decoded string
		if err := json.Unmarshal([]byte(`"`+rawKey+`"`), &decoded); err == nil {
			key = decoded
		}
		value := rawValue
		if err := json.Unmarshal([]byte(`"`+rawValue+`"`), &decoded); err == nil {
			value = decoded
		}
		if !sensitiveKeyName.MatchString(key) && !HasURLPassword(value) && !HasURLPassword(rawValue) {
			return member
		}
		return `"` + rawKey + `": "[REDACTED]"`
	})
}

// sanitizeBody removes sensitive information from request body
func sanitizeBody(body string) string {
	if body == "" {
		return ""
	}

	result := body

	// JSON string values whose key names a credential, in any case and as part
	// of a longer name (workload env such as "ANTHROPIC_API_KEY": "...").
	// The key is kept and the value replaced, so the body stays valid JSON.
	// A value cut off by truncation (no closing quote) is redacted too.
	result = redactSensitiveJSONMembers(result)

	// JSON format: "password": "value". The key is kept, as above, so a member
	// the pass above already redacted is left as it is.
	jsonPatterns := []*regexp.Regexp{
		regexp.MustCompile(`("password"\s*:\s*)"[^"]*"`),
		regexp.MustCompile(`("token"\s*:\s*)"[^"]*"`),
		regexp.MustCompile(`("secret"\s*:\s*)"[^"]*"`),
		regexp.MustCompile(`("apiKey"\s*:\s*)"[^"]*"`),
		regexp.MustCompile(`("api_key"\s*:\s*)"[^"]*"`),
		regexp.MustCompile(`("privateKey"\s*:\s*)"[^"]*(?:"|$)`),
		regexp.MustCompile(`("private_key"\s*:\s*)"[^"]*(?:"|$)`),
		regexp.MustCompile(`("github_app_private_key"\s*:\s*)"[^"]*(?:"|$)`),
	}
	for _, pattern := range jsonPatterns {
		result = pattern.ReplaceAllString(result, `${1}"[REDACTED]"`)
	}

	// Form-urlencoded format: field=value or field=value&
	sensitiveFormFields := `password|token|secret|apiKey|api_key|privateKey|private_key|github_app_private_key`
	formPatterns := []*regexp.Regexp{
		regexp.MustCompile(`(^|&)(` + sensitiveFormFields + `)=[^&]*`),
	}
	for _, pattern := range formPatterns {
		result = pattern.ReplaceAllString(result, `$1$2=[REDACTED]`)
	}

	return result
}

// SanitizeAuditBody prepares a request or response body for the audit log exactly as the middleware does for the
// requests it records: credentials redacted, the body cut at maxAuditBodySize. For records SaFE stores on another
// service's behalf (POST /auditlogs), so those rows hold no more than SaFE's own.
func SanitizeAuditBody(body string) string {
	return sanitizeBody(truncateString(body, maxAuditBodySize))
}

// truncateString truncates a string to the specified maximum length
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "...(truncated)"
}

// toNullString converts an interface{} to sql.NullString
func toNullString(v interface{}) sql.NullString {
	if v == nil {
		return sql.NullString{Valid: false}
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return sql.NullString{Valid: false}
	}
	return sql.NullString{String: s, Valid: true}
}

// toStringValue converts an interface{} to string, returns empty string if nil
func toStringValue(v interface{}) string {
	if v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

// getUserFromK8s queries K8s to get user information by userId
func getUserFromK8s(ctx context.Context, userId string) *v1.User {
	internalAuth := authority.InternalAuthInstance()
	if internalAuth == nil {
		return nil
	}

	user := &v1.User{}
	if err := internalAuth.Get(ctx, client.ObjectKey{Name: userId}, user); err != nil {
		klog.ErrorS(err, "failed to get user from K8s for audit", "userId", userId)
		return nil
	}
	return user
}
