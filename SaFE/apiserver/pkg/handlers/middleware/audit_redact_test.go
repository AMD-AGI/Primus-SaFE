/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// A route that names members to redact stores its request body without their values, the handler still reading
// the whole body; other routes keep such a member.
func TestAuditRedactingStoresTheBodyWithoutTheNamedMembers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ch := make(chan *dbclient.AuditLog, 10)
	old := auditBuffer
	auditBuffer = &auditLogBuffer{ch: ch}
	t.Cleanup(func() { auditBuffer = old })

	const body = `{"name":"ops","type":"teams","url":"https://hooks.example/webhookb2/T0KEN?sig=S3CRET\"x"}`
	var read string
	e := gin.New()
	redacting := func(c *gin.Context) { c.Set(auditRedactKey, []string{"url"}) }
	e.POST("/channels", redacting, auditHandler("notificationchannel", "create"), func(c *gin.Context) {
		b, _ := io.ReadAll(c.Request.Body)
		read = string(b)
		c.Status(http.StatusOK)
	})
	e.POST("/other", auditHandler("other", "create"), func(c *gin.Context) { c.Status(http.StatusOK) })

	for path, wantURL := range map[string]bool{"/channels": false, "/other": true} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
		row := <-ch
		require.Equal(t, wantURL, strings.Contains(row.RequestBody.String, "T0KEN"), "%s: %s", path, row.RequestBody.String)
		require.Contains(t, row.RequestBody.String, `"name":"ops"`)
	}
	require.Equal(t, body, read, "the handler reads the whole body")
	require.NotNil(t, AuditRedacting("notificationchannel", "create", "url"))
}

// The parameters of a secret are left out whole, whatever their names.
func TestRedactMembers_SecretParams(t *testing.T) {
	require.Equal(t, `{"name":"s","params":"[REDACTED]"}`, redactMembers(`{"name":"s","params":[{"config":"VkFMVUU="}]}`, []string{"params"}))
}

// The members are matched as the handlers' decoder matches them, in any case, escaped or nested; a body that is not
// a JSON object, or that was cut, is not stored.
func TestRedactMembers(t *testing.T) {
	for body, want := range map[string]string{
		`{"URL":"https://x/T0KEN"}`:             `{"URL":"[REDACTED]"}`,
		`{"Url":"https://x/T0KEN","n":1}`:       `{"Url":"[REDACTED]","n":1}`,
		`{"\u0075rl":"https://x/T0KEN"}`:        `{"url":"[REDACTED]"}`,
		`{"a":{"url":["https://x/T0KEN"]}}`:     `{"a":{"url":"[REDACTED]"}}`,
		`{"url":["https://x/T0KEN"]}`:           `{"url":"[REDACTED]"}`,
		`["https://x/T0KEN"]`:                   `"[REDACTED: not a JSON object]"`,
		`{"url":"https://x/T0KEN...(truncated)`: `"[REDACTED: not a JSON object]"`,
		``:                                      ``,
	} {
		got := redactMembers(body, []string{"url"})
		require.Equal(t, want, got, body)
		require.NotContains(t, got, "T0KEN", body)
	}
}
