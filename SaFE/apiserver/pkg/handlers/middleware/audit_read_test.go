/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// Every request of a reading route, GET and POST, is recorded as who asked what with which status:
// the query string with the path, the body of a POST, never the answer. The handler still reads the
// whole body, also past what the record keeps.
func TestAReadRouteRecordsWhatEachRequestAskedWithoutTheAnswer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ch := make(chan *dbclient.AuditLog, 10)
	old := auditBuffer
	auditBuffer = &auditLogBuffer{ch: ch}
	t.Cleanup(func() { auditBuffer = old })

	e := gin.New()
	asDebugAgent := func(c *gin.Context) { c.Set(common.UserId, "debug-agent") }
	read := auditReadHandler("dataplane", nil)
	var handled []int
	e.GET("/dataplane/*path", asDebugAgent, read, func(c *gin.Context) { c.String(http.StatusOK, `{"items":["a log line"]}`) })
	e.POST("/dataplane/*path", asDebugAgent, read, func(c *gin.Context) {
		data, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		handled = append(handled, len(data))
		c.Status(http.StatusTooManyRequests)
	})

	search := `{"query":{"term":{"kubernetes.pod_name":"train-a-0"}}}`
	long := `{"query":{"match":{"log":"` + strings.Repeat("x", 2*maxAuditBodySize) + `"}}}`
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/dataplane/v1/workloads?namespace=team-a&user=alice", nil),
		httptest.NewRequest(http.MethodPost, "/dataplane/v1/logs/search?kind=container", strings.NewReader(search)),
		httptest.NewRequest(http.MethodPost, "/dataplane/v1/logs/search", strings.NewReader(long)),
		httptest.NewRequest(http.MethodGet, "/dataplane/v1/events?q="+strings.Repeat("y", 600), nil),
	} {
		e.ServeHTTP(httptest.NewRecorder(), req)
	}
	require.Len(t, ch, 4)
	get, post, big, longPath := <-ch, <-ch, <-ch, <-ch
	require.Equal(t, "debug-agent", get.UserId)
	require.Equal(t, "read dataplane", get.Action.String)
	require.Equal(t, "dataplane", get.ResourceType.String)
	require.Equal(t, http.MethodGet, get.HttpMethod)
	require.Equal(t, "/dataplane/v1/workloads?namespace=team-a&user=alice", get.RequestPath)
	require.Equal(t, http.StatusOK, get.ResponseStatus)
	require.False(t, get.RequestBody.Valid, "a GET has no body")
	require.False(t, get.ResponseBody.Valid, "the answer is not kept")

	require.Equal(t, http.MethodPost, post.HttpMethod)
	require.Equal(t, "/dataplane/v1/logs/search?kind=container", post.RequestPath)
	require.Equal(t, http.StatusTooManyRequests, post.ResponseStatus)
	require.Equal(t, search, post.RequestBody.String, "the query is kept")
	require.False(t, post.ResponseBody.Valid)

	require.Equal(t, []int{len(search), len(long)}, handled, "the handler reads every body whole")
	require.LessOrEqual(t, len(big.RequestBody.String), maxAuditBodySize+len("...(truncated)"))
	require.True(t, strings.HasSuffix(big.RequestBody.String, "...(truncated)"))

	require.Len(t, longPath.RequestPath, maxAuditPathSize)
	require.True(t, strings.HasPrefix(longPath.RequestPath, "/dataplane/v1/events?q=yyy"))
}

// A path of characters past ASCII is cut by character, so the record fits the column.
func TestRequestPathWithQueryCutsByCharacter(t *testing.T) {
	u, err := url.Parse("/dataplane/v1/x")
	require.NoError(t, err)
	u.Path += strings.Repeat("é", 600)
	got := requestPathWithQuery(u)
	require.Equal(t, maxAuditPathSize, utf8.RuneCountInString(got))
	require.True(t, utf8.ValidString(got))
}

func TestAReadRouteWithoutADatabaseOnlyPassesOn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.GET("/x", AuditRead("dataplane"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
}
