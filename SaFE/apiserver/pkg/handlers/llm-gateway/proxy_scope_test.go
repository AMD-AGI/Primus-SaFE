/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package llmgateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	commoncrypto "github.com/AMD-AIG-AIMA/SAFE/common/pkg/crypto"
)

// useScopedKeys turns the external mode on with an identity provider that answers each token
// of scopes as an API key of the same user, limited to those scopes ("" does not limit it).
func useScopedKeys(t *testing.T, scopes map[string]string) {
	t.Helper()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{"active": false}
		if scope, ok := scopes[r.PostFormValue("token")]; ok {
			answer = map[string]any{"active": true, "sub": "u-llm", "username": autoTestEmail, "aud": "safe-apiserver", "token_type": "api_key"}
			if scope != "" {
				answer["scope"] = scope
			}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(idp.Close)
	secret := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secret, []byte("test-client-secret"), 0o600))
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	viper.Set("auth.mode", "external")
	viper.Set("auth.authenticators", []map[string]any{{
		"type": "introspection", "url": idp.URL, "client_id": "safe", "client_secret_file": secret, "audience": "safe-apiserver",
	}})
	t.Cleanup(func() {
		viper.Set("auth.mode", nil)
		viper.Set("auth.authenticators", nil)
		require.NoError(t, authority.InitExternalAuth(nil))
	})
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).Build()
	require.NoError(t, authority.InitExternalAuth(cli))
}

// TestProxyScopeLLM sends requests through the registered routes, the authentication and the
// rewrite of the proxy to a stub gateway. A key limited to safe.llm reaches the gateway with a
// model call, and with no other route, however its path is written; a key without scopes
// reaches the other routes.
func TestProxyScopeLLM(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useScopedKeys(t, map[string]string{"ak-llm": "safe.llm", "ak-read": "safe.read", "ak-plain": ""})
	var mu sync.Mutex
	var reached []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reached = append(reached, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer seed-vkey" && r.Header.Get("X-Api-Key") != "seed-vkey" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(gateway.Close)
	proxy, err := newLLMProxy(gateway.URL)
	require.NoError(t, err)
	router := gin.New()
	InitRoutes(router, &Handler{dbClient: newBindingStore(seededBinding("")).mockDB(gomock.NewController(t)), crypto: &commoncrypto.Crypto{}, proxy: proxy})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	const base = "/api/v1/llm-proxy"
	for _, tt := range []struct {
		name, key, method, path string
		want                    string
	}{
		{"message", "ak-llm", http.MethodPost, base + "/v1/messages", "POST /v1/messages"},
		{"chat completion", "ak-llm", http.MethodPost, base + "/v1/chat/completions", "POST /v1/chat/completions"},
		{"model list", "ak-llm", http.MethodGet, base + "/v1/models", "GET /v1/models"},
		{"files", "ak-llm", http.MethodGet, base + "/v1/files", ""},
		{"agents", "ak-llm", http.MethodGet, base + "/v1/agents", ""},
		{"keys", "ak-llm", http.MethodGet, base + "/key/list", ""},
		{"new key", "ak-llm", http.MethodPost, base + "/key/generate", ""},
		{"dot segments", "ak-llm", http.MethodGet, base + "/v1/models/../../key/list", ""},
		{"escaped dots", "ak-llm", http.MethodGet, base + "/v1/models/%2e%2e/%2e%2e/key/list", ""},
		{"escaped dots and slashes", "ak-llm", http.MethodGet, base + "/v1/models/%2e%2e%2f%2e%2e%2fkey%2flist", ""},
		{"gateway management of SaFE", "ak-llm", http.MethodGet, "/api/v1/llm-gateway/budget", ""},
		{"message with a read key", "ak-read", http.MethodPost, base + "/v1/messages", ""},
		{"files without scopes", "ak-plain", http.MethodGet, base + "/v1/files", "GET /v1/files"},
	} {
		for header, value := range map[string]string{"Authorization": "Bearer " + tt.key, "X-Api-Key": tt.key} {
			if header == "X-Api-Key" && !strings.HasPrefix(tt.path, base) {
				continue
			}
			t.Run(tt.name+" "+header, func(t *testing.T) {
				reached = nil
				req, err := http.NewRequest(tt.method, srv.URL+tt.path, strings.NewReader("{}"))
				require.NoError(t, err)
				req.Header.Set(header, value)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				if tt.want == "" {
					require.Equal(t, http.StatusForbidden, resp.StatusCode)
					require.Contains(t, string(body), "the API key scope does not allow this operation")
					require.Empty(t, reached)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				require.Equal(t, []string{tt.want}, reached)
			})
		}
	}
}
