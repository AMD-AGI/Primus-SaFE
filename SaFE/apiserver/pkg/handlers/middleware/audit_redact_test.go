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

// A route that names members to redact stores its request body without their values, escaped quotes and a
// truncated value included; the handler still reads the whole body. Other routes keep such a member.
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
	require.Equal(t, `{"url":"[REDACTED]"}`, redactMembers(`{"url":"https://cut-off`, []string{"url"})+"}")
	require.NotNil(t, AuditRedacting("notificationchannel", "create", "url"))
}
