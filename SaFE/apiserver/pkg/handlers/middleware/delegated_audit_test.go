/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// delegatedChain builds a real Authorize + Audit chain in external mode. The
// authenticator is a fake RFC 7662 introspection server that answers "alice, acted for by
// svc-bot" for the token "delegated" and "alice" for "direct".
func delegatedChain(t *testing.T) (*gin.Engine, chan *dbclient.AuditLog) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		token := r.PostForm.Get("token")
		answer := map[string]any{"active": token != "", "sub": "alice-id", "username": "alice", "aud": "safe-apiserver"}
		if token == "delegated" {
			answer["act"] = map[string]any{"client_id": "svc-bot"}
			answer["scope"] = "safe.api"
			answer["jti"] = "jti-7"
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(rev.Close)
	viper.Set("auth.mode", "external")
	secretFile := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("secret"), 0o600))
	viper.Set("auth.authenticators", []map[string]any{{"type": "introspection", "url": rev.URL, "client_id": "svc-safe", "client_secret_file": secretFile, "audience": "safe-apiserver"}})
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	// The roles as the chart ships them: the user these requests are made as holds the default role, and the
	// gate every authenticated route starts with reads what that role grants.
	require.NoError(t, authority.InitExternalAuth(fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).Build()))

	ch := make(chan *dbclient.AuditLog, 10)
	old := auditBuffer
	auditBuffer = &auditLogBuffer{ch: ch}
	t.Cleanup(func() {
		// Local accounts authenticate through the builtin entry.
		viper.Set("auth.mode", "external")
		viper.Set("auth.authenticators", []map[string]any{{"type": "builtin"}})
		require.NoError(t, authority.InitExternalAuth(nil))
		auditBuffer = old
	})

	e := gin.New()
	api := e.Group("/api/v1", Authorize())
	api.GET("/workloads", func(c *gin.Context) { c.Status(http.StatusOK) })
	api.POST("/workloads", auditHandler("workload", ""), func(c *gin.Context) { c.Status(http.StatusCreated) })
	api.GET("/secrets", func(c *gin.Context) { c.Status(http.StatusOK) })
	return e, ch
}

func call(e *gin.Engine, method, path, token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	e.ServeHTTP(w, req)
	return w
}

func TestDelegatedGetIsAudited(t *testing.T) {
	e, ch := delegatedChain(t)
	require.Equal(t, http.StatusOK, call(e, http.MethodGet, "/api/v1/workloads", "delegated").Code)
	select {
	case row := <-ch:
		require.Equal(t, "alice-id", row.UserId, "the audited user is the one acted for")
		require.Equal(t, "svc-bot", row.ActorClientId.String, "and the party that acted is recorded")
		require.Equal(t, "jti-7", row.TokenJti.String)
		require.Equal(t, authority.UserTypeDelegated, row.UserType.String)
		require.Equal(t, http.MethodGet, row.HttpMethod)
		require.Equal(t, "/api/v1/workloads", row.RequestPath)
		require.Equal(t, 200, row.ResponseStatus)
		require.False(t, row.RequestBody.Valid, "reads are recorded without bodies")
		require.False(t, row.ResponseBody.Valid)
	default:
		t.Fatal("a GET made with a delegated token left no audit row")
	}
}

// TestDelegatedLogSearchIsAudited covers the reads of a workload's logs, which are a POST: one record without the body
// for a delegated token, and none for a direct login.
func TestDelegatedLogSearchIsAudited(t *testing.T) {
	e, ch := delegatedChain(t)
	for _, route := range []string{"/logs", "/events", "/logs/:doc/context"} {
		e.POST("/api/v1/workloads/:name"+route, Authorize(), func(c *gin.Context) { c.Status(http.StatusOK) })
	}
	for _, path := range []string{"/api/v1/workloads/w1/logs", "/api/v1/workloads/w1/events", "/api/v1/workloads/w1/logs/d1/context"} {
		require.Equal(t, http.StatusOK, call(e, http.MethodPost, path, "delegated").Code, path)
		require.Len(t, ch, 1, path)
		row := <-ch
		require.Equal(t, path, row.RequestPath)
		require.Equal(t, "read", row.Action.String)
		require.Equal(t, "alice-id", row.UserId)
		require.Equal(t, "svc-bot", row.ActorClientId.String)
		require.Equal(t, "jti-7", row.TokenJti.String)
		require.False(t, row.RequestBody.Valid, "reads are recorded without bodies")
		require.Equal(t, http.StatusOK, call(e, http.MethodPost, path, "direct").Code, path)
		require.Len(t, ch, 0, path)
	}
}

func TestDelegatedWriteCarriesActor(t *testing.T) {
	e, ch := delegatedChain(t)
	require.Equal(t, http.StatusCreated, call(e, http.MethodPost, "/api/v1/workloads", "delegated").Code)
	row := <-ch
	require.Equal(t, "alice-id", row.UserId)
	require.Equal(t, "svc-bot", row.ActorClientId.String)
	require.Equal(t, "jti-7", row.TokenJti.String)
	require.Len(t, ch, 0, "one request, one row")
}

func TestRefusedDelegatedRequestReachesNoHandler(t *testing.T) {
	e, ch := delegatedChain(t)
	require.Equal(t, http.StatusForbidden, call(e, http.MethodGet, "/api/v1/secrets", "delegated").Code)
	require.Len(t, ch, 0)
}

func TestDirectRequestsAreNotTaggedAsActed(t *testing.T) {
	e, ch := delegatedChain(t)
	// A direct read is not audited; a direct write is, without an actor.
	require.Equal(t, http.StatusOK, call(e, http.MethodGet, "/api/v1/workloads", "direct").Code)
	require.Len(t, ch, 0)
	require.Equal(t, http.StatusCreated, call(e, http.MethodPost, "/api/v1/workloads", "direct").Code)
	row := <-ch
	require.Equal(t, "alice-id", row.UserId)
	require.False(t, row.ActorClientId.Valid)
	require.False(t, row.TokenJti.Valid)
	require.Equal(t, authority.UserTypeExternal, row.UserType.String)
}

// TestDelegatedGetThatPanicsIsAudited covers a read that ends in a panic: before the answer starts, and after a part of
// it is sent, which is how the reverse proxy ends a read whose client goes away.
func TestDelegatedGetThatPanicsIsAudited(t *testing.T) {
	e, ch := delegatedChain(t)
	api := e.Group("/panics", gin.RecoveryWithWriter(io.Discard), Authorize())
	api.GET("/before", func(*gin.Context) { panic("no answer") })
	api.GET("/after", func(c *gin.Context) {
		c.String(http.StatusOK, "part")
		panic(http.ErrAbortHandler)
	})
	for path, status := range map[string]int{"/panics/before": http.StatusInternalServerError, "/panics/after": http.StatusOK} {
		require.Equal(t, status, call(e, http.MethodGet, path, "delegated").Code)
		select {
		case row := <-ch:
			require.Equal(t, path, row.RequestPath)
			require.Equal(t, status, row.ResponseStatus, path)
			require.Equal(t, "svc-bot", row.ActorClientId.String)
		default:
			t.Fatal("no audit record for " + path)
		}
	}
}

// TestDelegatedGetAuditPath checks the recorded path: of the query only the cluster, and no more than the column holds.
func TestDelegatedGetAuditPath(t *testing.T) {
	e, ch := delegatedChain(t)
	e.GET("/lens/*path", Authorize(), func(c *gin.Context) { c.Status(http.StatusOK) })
	long := "/lens/" + strings.Repeat("a", 2*maxAuditPathSize)
	for target, want := range map[string]string{
		"/lens/v1/nodes?cluster=c%261&query=private": "/lens/v1/nodes?cluster=c%261",
		"/lens/v1/nodes?query=private":               "/lens/v1/nodes",
		long:                                         long[:maxAuditPathSize],
	} {
		require.Equal(t, http.StatusOK, call(e, http.MethodGet, target, "delegated").Code)
		select {
		case row := <-ch:
			require.Equal(t, want, row.RequestPath)
		default:
			t.Fatal("no audit record for " + target)
		}
	}
}

// TestHandlersAuthenticateThroughAuthorize keeps every route group on Authorize, which records the reads made with a
// delegated token. The email relay is exempt: it refuses a delegated token.
func TestHandlersAuthenticateThroughAuthorize(t *testing.T) {
	exempt := []string{"authority", "middleware", "email-relay-handlers"}
	files, err := filepath.Glob(filepath.Join("..", "*", "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || slices.Contains(exempt, filepath.Base(filepath.Dir(file))) {
			continue
		}
		source, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NotContains(t, string(source), "authority.AuthenticateRequest(", "%s: use middleware.Authorize", file)
	}
}

// TestLLMGatewayWritesAreAudited checks that each write route of the LLM gateway management API carries the audit
// middleware, and that a record of a binding holds neither the bound key nor the virtual key of the answer.
func TestLLMGatewayWritesAreAudited(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "llm-gateway", "handler.go"))
	require.NoError(t, err)
	writes := regexp.MustCompile(`mgmt\.(?:POST|PUT|PATCH|DELETE|Any)\(.*`).FindAllString(string(source), -1)
	require.NotEmpty(t, writes)
	for _, route := range writes {
		require.Contains(t, route, "middleware.Audit", route)
	}

	e, ch := delegatedChain(t)
	redacting := func(c *gin.Context) { c.Set(auditRedactKey, []string{"apim_key"}) }
	e.POST("/binding", redacting, auditHandler("llm-binding", "create"), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"user_email": "alice@example.com", "virtual_key": "V1RTUAL"})
	})
	for _, body := range []string{`{"apim_key":"S3CRET"}`, `{"apim_key":["S3CRET"]}`, `S3CRET`} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/binding", strings.NewReader(body)))
		require.Contains(t, w.Body.String(), "V1RTUAL")
		row := <-ch
		require.Equal(t, "create llm-binding", row.Action.String)
		require.NotContains(t, row.RequestBody.String, "S3CRET", body)
		require.Contains(t, row.ResponseBody.String, "alice@example.com")
		require.NotContains(t, row.ResponseBody.String, "V1RTUAL")
	}
}
