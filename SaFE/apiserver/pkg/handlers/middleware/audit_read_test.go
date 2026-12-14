/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// Every request of a reading route, GET and POST, is recorded as who read what with which status,
// without the request or the answer.
func TestAReadRouteRecordsEachRequestWithoutBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ch := make(chan *dbclient.AuditLog, 10)
	old := auditBuffer
	auditBuffer = &auditLogBuffer{ch: ch}
	t.Cleanup(func() { auditBuffer = old })

	e := gin.New()
	asDebugAgent := func(c *gin.Context) { c.Set(common.UserId, "debug-agent") }
	read := auditReadHandler("dataplane")
	e.GET("/dataplane/*path", asDebugAgent, read, func(c *gin.Context) { c.String(http.StatusOK, `{"items":["a log line"]}`) })
	e.POST("/dataplane/*path", asDebugAgent, read, func(c *gin.Context) { c.Status(http.StatusTooManyRequests) })

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/dataplane/v1/workloads", nil),
		httptest.NewRequest(http.MethodPost, "/dataplane/v1/logs/search", strings.NewReader(`{"query":"secret"}`)),
	} {
		e.ServeHTTP(httptest.NewRecorder(), req)
	}
	require.Len(t, ch, 2)
	get, post := <-ch, <-ch
	require.Equal(t, "debug-agent", get.UserId)
	require.Equal(t, "read dataplane", get.Action.String)
	require.Equal(t, "dataplane", get.ResourceType.String)
	require.Equal(t, http.MethodGet, get.HttpMethod)
	require.Equal(t, "/dataplane/v1/workloads", get.RequestPath)
	require.Equal(t, http.StatusOK, get.ResponseStatus)
	require.False(t, get.ResponseBody.Valid, "the answer is not kept")
	require.Equal(t, http.MethodPost, post.HttpMethod)
	require.Equal(t, http.StatusTooManyRequests, post.ResponseStatus)
	require.False(t, post.RequestBody.Valid, "the query is not kept")
}

func TestAReadRouteWithoutADatabaseOnlyPassesOn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.GET("/x", AuditRead("dataplane"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
}
