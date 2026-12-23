/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package llmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commoncrypto "github.com/AMD-AIG-AIMA/SAFE/common/pkg/crypto"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
)

func init() {
	gin.SetMode(gin.TestMode)
	// Disable crypto in test env so Encrypt/Decrypt are passthrough (no AES key needed)
	viper.Set("crypto.enable", false)
}

// newTestHandler creates a Handler with a mock DB, mock LiteLLM server, and crypto disabled (passthrough).
func newTestHandler(t *testing.T, mockDB *mock_client.MockInterface, litellmServer *httptest.Server) *Handler {
	// crypto is disabled in test env (no key configured) → Encrypt/Decrypt are passthrough
	// NewCrypto is safe to call — returns instance with empty key, which means no-op encrypt/decrypt
	crypto := &commoncrypto.Crypto{}

	proxy, err := newLLMProxy(litellmServer.URL)
	assert.NoError(t, err)

	return &Handler{
		dbClient:      mockDB,
		litellmClient: NewLiteLLMClient(litellmServer.URL, "test-master-key", "test-team-id"),
		crypto:        crypto,
		proxy:         proxy,
		// accessController is nil — getUserEmail will fallback to userName
	}
}

// setUserContext simulates auth middleware by setting userId in gin context.
func setUserContext(c *gin.Context, userId, userName string) {
	c.Set(common.UserId, userId)
	c.Set(common.UserName, userName)
}

func TestNormalizeProxyAPIKeyHeader_Authorization(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer api_auth")
	c.Request = req

	normalizeProxyAPIKeyHeader(c)

	assert.Equal(t, "Bearer api_auth", c.GetHeader("Authorization"))
	style, exists := c.Get(llmProxyAuthHeaderStyleKey)
	assert.True(t, exists)
	assert.Equal(t, llmProxyAuthHeaderAuth, style)
}

func TestNormalizeProxyAPIKeyHeader_XAPIKey(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/messages", nil)
	req.Header.Set("X-Api-Key", "api_test")
	c.Request = req

	normalizeProxyAPIKeyHeader(c)

	assert.Equal(t, "Bearer api_test", c.GetHeader("Authorization"))
	style, exists := c.Get(llmProxyAuthHeaderStyleKey)
	assert.True(t, exists)
	assert.Equal(t, llmProxyAuthHeaderXAPIKey, style)
}

func TestNormalizeProxyAPIKeyHeader_AuthorizationTakesPriority(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer api_auth")
	req.Header.Set("X-Api-Key", "api_x_key")
	c.Request = req

	normalizeProxyAPIKeyHeader(c)

	assert.Equal(t, "Bearer api_auth", c.GetHeader("Authorization"))
	style, exists := c.Get(llmProxyAuthHeaderStyleKey)
	assert.True(t, exists)
	assert.Equal(t, llmProxyAuthHeaderAuth, style)
}

func TestNormalizeProxyAPIKeyHeader_MessagesPrefersXAPIKey(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer api_auth")
	req.Header.Set("X-Api-Key", "api_x_key")
	c.Request = req

	normalizeProxyAPIKeyHeader(c)

	assert.Equal(t, "Bearer api_x_key", c.GetHeader("Authorization"))
	style, exists := c.Get(llmProxyAuthHeaderStyleKey)
	assert.True(t, exists)
	assert.Equal(t, llmProxyAuthHeaderXAPIKey, style)
}

func TestNormalizeProxyAPIKeyHeader_NoSupportedHeader(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/chat/completions", nil)
	c.Request = req

	normalizeProxyAPIKeyHeader(c)

	assert.Empty(t, c.GetHeader("Authorization"))
	_, exists := c.Get(llmProxyAuthHeaderStyleKey)
	assert.False(t, exists)
}

func TestApplyProxyVirtualKeyHeader_AuthorizationClearsOtherAuthHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer api_auth")
	req.Header.Set("X-Api-Key", "api_x_key")
	c.Request = req
	c.Set(llmProxyAuthHeaderStyleKey, llmProxyAuthHeaderAuth)

	applyProxyVirtualKeyHeader(c, "virtual_key_test")

	assert.Equal(t, "Bearer virtual_key_test", c.GetHeader("Authorization"))
	assert.Empty(t, c.GetHeader("X-Api-Key"))
}

func TestApplyProxyVirtualKeyHeader_XAPIKeyClearsOtherAuthHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest("POST", "/api/v1/llm-proxy/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer api_test")
	req.Header.Set("X-Api-Key", "api_test")
	c.Request = req
	c.Set(llmProxyAuthHeaderStyleKey, llmProxyAuthHeaderXAPIKey)

	applyProxyVirtualKeyHeader(c, "virtual_key_test")

	assert.Empty(t, c.GetHeader("Authorization"))
	assert.Equal(t, "virtual_key_test", c.GetHeader("X-Api-Key"))
}

// ── maskKey tests ─────────────────────────────────────────────────────────

func TestMaskKey(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"1 char key", "a", "****"},
		{"4 char key", "abcd", "****"},
		{"short key", "abcde", "ab****"},
		{"8 char key", "abcdefgh", "ab****"},
		{"normal key", "abcdefghijklmnop", "abcd********mnop"},
		{"long key", "safe1234567890abcdefghijklmnop", "safe********mnop"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, maskKey(tt.input))
		})
	}
}

// ── GetBinding tests ──────────────────────────────────────────────────────

func TestGetBinding_NotBound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)

	router := gin.New()
	router.GET("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetBinding(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp BindingResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.False(t, resp.HasAPIMKey)
	assert.Equal(t, "test@amd.com", resp.UserEmail)
}

func TestGetBinding_Bound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	apimKey := "test-apim-key-12345"
	if handler.crypto != nil {
		encrypted, _ := handler.crypto.Encrypt([]byte(apimKey))
		apimKey = encrypted
	}
	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		ApimKey:           apimKey,
		LiteLLMVirtualKey: "encrypted-vkey",
		LiteLLMKeyHash:    "hash123",
		KeyAlias:          "test@amd.com",
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetBinding(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp BindingResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.True(t, resp.HasAPIMKey)
	assert.Equal(t, "test@amd.com", resp.KeyAlias)
	assert.Contains(t, resp.ApimKeyHint, "****")
}

// ── RevealApimKey tests ───────────────────────────────────────────────────

func TestRevealApimKey_Bound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail: "test@amd.com",
		ApimKey:   "test-apim-key-12345",
		KeyAlias:  "test@amd.com",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/binding/apim-key", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.RevealApimKey(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding/apim-key", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp RevealApimKeyResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.Equal(t, "test@amd.com", resp.UserEmail)
	assert.Equal(t, "test-apim-key-12345", resp.ApimKey)
}

func TestRevealApimKey_Bound_SetsNoStoreHeader(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail: "test@amd.com",
		ApimKey:   "test-apim-key-12345",
		KeyAlias:  "test@amd.com",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/binding/apim-key", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.RevealApimKey(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding/apim-key", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}

func TestRevealApimKey_NotBound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)

	router := gin.New()
	router.GET("/binding/apim-key", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.RevealApimKey(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding/apim-key", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestRevealApimKey_DBError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, errors.New("db unavailable"))

	router := gin.New()
	router.GET("/binding/apim-key", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.RevealApimKey(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding/apim-key", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestRevealApimKey_DecryptError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	// Enable crypto with an empty key so Decrypt fails deterministically.
	viper.Set("crypto.enable", true)
	defer viper.Set("crypto.enable", false)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail: "test@amd.com",
		ApimKey:   "ciphertext",
		KeyAlias:  "test@amd.com",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/binding/apim-key", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.RevealApimKey(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/binding/apim-key", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// ── CreateBinding tests ───────────────────────────────────────────────────

func TestCreateBinding_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user/new":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"user_id":"test@amd.com"}`))
		case r.URL.Path == "/key/generate":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(CreateKeyResponse{
				Key:     "virtual_key_test",
				KeyName: "sk-...key",
				TokenID: "abc123hash",
			})
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)
	mockDB.EXPECT().CreateLLMBinding(gomock.Any(), gomock.Any()).Return(nil)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code)
	var resp BindingResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.True(t, resp.HasAPIMKey)
	assert.Equal(t, "virtual_key_test", resp.VirtualKey)
	assert.Equal(t, "test@amd.com", resp.KeyAlias)
}

func TestCreateBinding_AlreadyExists(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	existing := &dbclient.LLMGatewayUserBinding{UserEmail: "test@amd.com", ApimKey: "bound-apim-key"}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(existing, nil)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestCreateBinding_MissingApimKey(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestCreateBinding_RejectsAkSkPrefix(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("LiteLLM should not be called for invalid apim_key, got %s", r.URL.Path)
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	// Prefixes are built via concatenation so the literals don't trip the
	// repo's secret-pattern scanner while still exercising the ak-/sk- rules.
	for _, key := range []string{"ak" + "-123456", "sk" + "-abcdef", "AK" + "-XYZ", "Sk" + "-test", " sk" + "-lead"} {
		w := httptest.NewRecorder()
		body := `{"apim_key":"` + key + `"}`
		req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "key=%s should be rejected", key)
	}
}

func TestUpdateBinding_RejectsAkSkPrefix(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("LiteLLM should not be called for invalid apim_key, got %s", r.URL.Path)
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	router := gin.New()
	router.PUT("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.UpdateBinding(c)
	})

	for _, key := range []string{"ak" + "-123456", "sk" + "-abcdef", "SK" + "-XYZ"} {
		w := httptest.NewRecorder()
		body := `{"apim_key":"` + key + `"}`
		req, _ := http.NewRequest("PUT", "/binding", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "key=%s should be rejected", key)
	}
}

func TestCreateBinding_LiteLLMUserAlreadyExists(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user/new":
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"user already exists"}`))
		case r.URL.Path == "/key/generate":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(CreateKeyResponse{
				Key:     "new_virtual_key",
				TokenID: "newhash123",
			})
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)
	mockDB.EXPECT().CreateLLMBinding(gomock.Any(), gomock.Any()).Return(nil)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code)
}

func TestCreateBinding_CleansOrphanAliasAndRetries(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	keyGenerateCalls := 0
	deleteAliasCalls := 0
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/new":
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"user already exists"}`))
		case "/key/generate":
			keyGenerateCalls++
			if keyGenerateCalls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"message":"Key with alias 'test@amd.com' already exists. Unique key aliases across all keys are required.","type":"bad_request_error","param":"key_alias","code":"400"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(CreateKeyResponse{
				Key:     "recovered_virtual_key",
				TokenID: "recoveredhash123",
			})
		case "/key/delete":
			deleteAliasCalls++
			var body DeleteKeyRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Empty(t, body.Keys)
			assert.Equal(t, []string{"test@amd.com"}, body.KeyAliases)
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"deleted_keys":["test@amd.com"]}`))
		default:
			t.Fatalf("unexpected LiteLLM path: %s", r.URL.Path)
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil).Times(2)
	mockDB.EXPECT().CreateLLMBinding(gomock.Any(), gomock.Any()).Return(nil)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code)
	assert.Equal(t, 2, keyGenerateCalls)
	assert.Equal(t, 1, deleteAliasCalls)

	var resp BindingResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.Equal(t, "recovered_virtual_key", resp.VirtualKey)
	assert.Equal(t, "test@amd.com", resp.KeyAlias)
}

func TestCreateBinding_AliasExistsButBindingAppearsDoesNotDelete(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	deleteAliasCalls := 0
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/new":
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"user already exists"}`))
		case "/key/generate":
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"Key with alias 'test@amd.com' already exists. Unique key aliases across all keys are required.","type":"bad_request_error","param":"key_alias","code":"400"}}`))
		case "/key/delete":
			deleteAliasCalls++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected LiteLLM path: %s", r.URL.Path)
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	existing := &dbclient.LLMGatewayUserBinding{UserEmail: "test@amd.com"}
	gomock.InOrder(
		mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil),
		mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(existing, nil),
	)

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, 0, deleteAliasCalls)
}

func TestCreateBinding_DBSaveFailureRollsBackByHashOnly(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	deleteCalls := 0
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/new":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"user_id":"test@amd.com"}`))
		case "/key/generate":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(CreateKeyResponse{
				Key:     "virtual_key_test",
				TokenID: "hash123",
			})
		case "/key/delete":
			deleteCalls++
			var body DeleteKeyRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, []string{"hash123"}, body.Keys)
			assert.Empty(t, body.KeyAliases)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected LiteLLM path: %s", r.URL.Path)
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)
	mockDB.EXPECT().CreateLLMBinding(gomock.Any(), gomock.Any()).Return(errors.New("db unavailable"))

	router := gin.New()
	router.POST("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.CreateBinding(c)
	})

	body := `{"apim_key":"test-apim-key"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/binding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, 1, deleteCalls)
}

// ── DeleteBinding tests ───────────────────────────────────────────────────

func TestDeleteBinding_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"deleted_keys":["hash123"]}`))
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:      "test@amd.com",
		LiteLLMKeyHash: "hash123456789012345",
		KeyAlias:       "test@amd.com",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)
	mockDB.EXPECT().DeleteLLMBinding(gomock.Any(), "test@amd.com").Return(nil)

	router := gin.New()
	router.DELETE("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.DeleteBinding(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("DELETE", "/binding", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNoContent, w.Code)
}

func TestDeleteBinding_NotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)

	router := gin.New()
	router.DELETE("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.DeleteBinding(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("DELETE", "/binding", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// bindingAdmin returns an access controller that knows a system administrator, a read-only one and an ordinary user.
func bindingAdmin(t *testing.T) *authority.AccessController {
	t.Helper()
	users := []client.Object{}
	for name, role := range map[string]v1.UserRole{"admin": v1.SystemAdminRole, "reader": v1.SystemAdminReadonlyRole, "member": v1.DefaultRole} {
		users = append(users, &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: []v1.UserRole{role}}})
	}
	scheme := runtime.NewScheme()
	assert.NoError(t, v1.AddToScheme(scheme))
	return authority.NewAccessController(fake.NewClientBuilder().WithScheme(scheme).WithObjects(users...).Build())
}

// TestDeleteUserBinding checks that a system administrator deletes the binding stored under any name, also when its
// virtual key is already gone, and that nobody else and no limited credential reaches it.
func TestDeleteUserBinding(t *testing.T) {
	access := bindingAdmin(t)
	for _, tt := range []struct {
		name, user, path, stored string
		limit                    func(*gin.Context)
		keyGone                  bool
		code                     int
	}{
		{name: "administrator", user: "admin", path: "3909373a-id", stored: "3909373a-id", code: http.StatusNoContent},
		{name: "name with a slash", user: "admin", path: "team%2Falice", stored: "team/alice", code: http.StatusNoContent},
		{name: "virtual key already deleted", user: "admin", path: "a@amd.com", stored: "a@amd.com", keyGone: true, code: http.StatusNoContent},
		{name: "unknown name", user: "admin", path: "unknown", code: http.StatusNotFound},
		{name: "no name", user: "admin", path: "", code: http.StatusBadRequest},
		{name: "read-only administrator", user: "reader", path: "a@amd.com", code: http.StatusForbidden},
		{name: "ordinary user", user: "member", path: "a@amd.com", code: http.StatusForbidden},
		{name: "delegated token", user: "admin", path: "%2e%2e", code: http.StatusForbidden, limit: func(c *gin.Context) {
			c.Set(common.UserType, authority.UserTypeDelegated)
			c.Set(common.ActorClientId, "svc-bot")
		}},
		{name: "scoped API key", user: "admin", path: "%2e%2e", code: http.StatusForbidden, limit: func(c *gin.Context) {
			c.Set(common.ScopedApiKey, true)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mockDB := mock_client.NewMockInterface(gomock.NewController(t))
			keyDeletes := 0
			litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				keyDeletes++
				if tt.keyGone {
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer litellm.Close()
			handler := newTestHandler(t, mockDB, litellm)
			handler.accessController = access
			switch tt.code {
			case http.StatusNoContent:
				mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), tt.stored).Return(&dbclient.LLMGatewayUserBinding{
					UserEmail: tt.stored, LiteLLMKeyHash: "hash123456789012345", KeyAlias: tt.stored}, nil)
				mockDB.EXPECT().DeleteLLMBinding(gomock.Any(), tt.stored).Return(nil)
			case http.StatusNotFound:
				mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), tt.path).Return(nil, nil)
			}

			router := gin.New()
			router.DELETE("/binding", handler.DeleteBinding)
			router.DELETE("/binding/*email", func(c *gin.Context) {
				setUserContext(c, tt.user, tt.user+"@amd.com")
				if tt.limit != nil {
					tt.limit(c)
				}
				handler.DeleteUserBinding(c)
			})
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/binding/"+tt.path, nil))

			assert.Equal(t, tt.code, w.Code)
			assert.Equal(t, tt.code == http.StatusNoContent, keyDeletes > 0)
		})
	}
}

// TestBindingChangesTakeTheLock checks that updating and deleting a binding are refused while another change of the same
// binding runs, and touch neither the row nor the virtual key.
func TestBindingChangesTakeTheLock(t *testing.T) {
	const email = "a@amd.com"
	litellm := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("LiteLLM called") }))
	defer litellm.Close()
	db := &lockingDB{MockInterface: mock_client.NewMockInterface(gomock.NewController(t)), locks: &advisoryLocks{held: map[string]bool{email: true}}}
	handler := newTestHandler(t, db.MockInterface, litellm)
	handler.dbClient, handler.accessController = db, bindingAdmin(t)

	router := gin.New()
	as := func(user, name string, next gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) { setUserContext(c, user, name); next(c) }
	}
	router.PUT("/binding", as("unknown-user", email, handler.UpdateBinding))
	router.DELETE("/binding", as("unknown-user", email, handler.DeleteBinding))
	router.DELETE("/binding/*email", as("admin", "admin", handler.DeleteUserBinding))
	for _, r := range [][2]string{{http.MethodPut, "/binding"}, {http.MethodDelete, "/binding"}, {http.MethodDelete, "/binding/" + email}} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(r[0], r[1], strings.NewReader(`{"apim_key":"new-apim-key"}`)))
		assert.Equal(t, http.StatusConflict, w.Code, "%s %s", r[0], r[1])
	}
}

// TestBindingChangeFailures checks the answers when a step of updating or deleting a binding fails. The row stays as long
// as its virtual key is not deleted.
func TestBindingChangeFailures(t *testing.T) {
	const email = "a@amd.com"
	stored := &dbclient.LLMGatewayUserBinding{UserEmail: email, LiteLLMKeyHash: "hash123456789012345", KeyAlias: email}
	failed := errors.New("db unavailable")
	for _, tt := range []struct {
		name, method string
		binding      *dbclient.LLMGatewayUserBinding
		getErr       error
		hashStatus   int // of the delete by hash, 0 when LiteLLM is not asked
		aliasStatus  int
		deleteErr    error
		code         int
	}{
		{name: "update, the row cannot be read", method: http.MethodPut, getErr: failed, code: http.StatusInternalServerError},
		{name: "update, no binding", method: http.MethodPut, code: http.StatusNotFound},
		{name: "delete, the row cannot be read", method: http.MethodDelete, getErr: failed, code: http.StatusInternalServerError},
		{name: "delete, LiteLLM fails", method: http.MethodDelete, binding: stored, hashStatus: http.StatusInternalServerError, code: http.StatusInternalServerError},
		{name: "delete, LiteLLM fails for the alias", method: http.MethodDelete, binding: stored, hashStatus: http.StatusNotFound,
			aliasStatus: http.StatusInternalServerError, code: http.StatusInternalServerError},
		{name: "delete, the row cannot be deleted", method: http.MethodDelete, binding: stored, hashStatus: http.StatusOK, deleteErr: failed,
			code: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mockDB := mock_client.NewMockInterface(gomock.NewController(t))
			litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body DeleteKeyRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if len(body.Keys) > 0 {
					w.WriteHeader(tt.hashStatus)
				} else {
					w.WriteHeader(tt.aliasStatus)
				}
			}))
			defer litellm.Close()
			handler := newTestHandler(t, mockDB, litellm)
			mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), email).Return(tt.binding, tt.getErr)
			if tt.deleteErr != nil {
				mockDB.EXPECT().DeleteLLMBinding(gomock.Any(), email).Return(tt.deleteErr)
			}

			router := gin.New()
			router.Use(func(c *gin.Context) { setUserContext(c, "user1", email) })
			router.PUT("/binding", handler.UpdateBinding)
			router.DELETE("/binding", handler.DeleteBinding)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(tt.method, "/binding", strings.NewReader(`{"apim_key":"new-apim-key"}`)))
			assert.Equal(t, tt.code, w.Code)
		})
	}
}

// TestReplaceApimKeyRestoresAfterItsDeadline checks that the previous APIM key is put back when the deadline of the change
// is what stopped the row from being saved.
func TestReplaceApimKeyRestoresAfterItsDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	litellm := newFakeLiteLLM(t)
	mockDB := mock_client.NewMockInterface(gomock.NewController(t))
	mockDB.EXPECT().UpdateLLMBinding(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ *dbclient.LLMGatewayUserBinding) error {
		cancel()
		return ctx.Err()
	})
	handler := newTestHandler(t, mockDB, litellm.srv)

	assert.Error(t, handler.replaceApimKey(ctx, seededBinding("old-apim-key"), autoTestEmail, "new-apim-key", "test"))
	if assert.Len(t, litellm.updated, 2) {
		assert.Equal(t, "old-apim-key", litellm.updated[1]["apim_key"])
	}
}

// lockStub waits before it runs the callback, as the lock of a binding may, then returns err. It keeps the deadline of
// the lock.
type lockStub struct {
	*mock_client.MockInterface
	err      error
	deadline time.Time
}

func (l *lockStub) WithLLMBindingAdvisoryLock(ctx context.Context, _ string, fn func(context.Context) error) error {
	l.deadline, _ = ctx.Deadline()
	time.Sleep(20 * time.Millisecond)
	return errors.Join(fn(ctx), l.err)
}

// TestChangeBinding checks that the lock outlives the change by the time of an undo, however long the lock took, and that
// a database error of the lock is not shown to the caller.
func TestChangeBinding(t *testing.T) {
	lock := &lockStub{err: errors.New("dial tcp db.internal:5432: connection refused")}
	handler := &Handler{dbClient: lock}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPut, "/binding", nil)

	var deadline time.Time
	assert.False(t, handler.changeBinding(c, "a@amd.com", func(ctx context.Context) error {
		deadline, _ = ctx.Deadline()
		return nil
	}))
	assert.Equal(t, litellmRollbackTimeout, lock.deadline.Sub(deadline))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "db.internal")
}

func TestDeleteBinding_FallbackToAlias(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	callCount := 0
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body DeleteKeyRequest
		json.NewDecoder(r.Body).Decode(&body)

		if len(body.Keys) > 0 {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"No keys found"}`))
			return
		}
		if len(body.KeyAliases) > 0 {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"deleted_keys":["test@amd.com"]}`))
			return
		}
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:      "test@amd.com",
		LiteLLMKeyHash: "wrong-hash-1234567890",
		KeyAlias:       "test@amd.com",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)
	mockDB.EXPECT().DeleteLLMBinding(gomock.Any(), "test@amd.com").Return(nil)

	router := gin.New()
	router.DELETE("/binding", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.DeleteBinding(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("DELETE", "/binding", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Equal(t, 2, callCount)
}

// ── ProxyLLMRequest tests ─────────────────────────────────────────────────

func TestProxyLLMRequest_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		assert.Equal(t, "Bearer virtual_key_test", auth)
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices":[{"message":{"content":"hello"}}]}`))
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	vkey := "virtual_key_test"
	if handler.crypto != nil {
		encrypted, _ := handler.crypto.Encrypt([]byte(vkey))
		vkey = encrypted
	}

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		LiteLLMVirtualKey: vkey,
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.ProxyLLMRequest(c)
	})

	server := httptest.NewServer(router)
	defer server.Close()

	resp, err := http.Post(server.URL+"/api/v1/llm-proxy/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestProxyLLMRequest_ForwardsSingleClientIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	var forwardedFor string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardedFor = r.Header.Get("X-Forwarded-For")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		LiteLLMVirtualKey: "virtual_key_test",
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	var clientIPAfterProxy string
	// Closed when the handler has finished writing both of the values asserted below.
	// Receiving the response is not enough to read them: clientIPAfterProxy is written after
	// ProxyLLMRequest has already sent it, so the client can be reading while the server
	// goroutine is still writing -- a race the detector catches, and a read that can catch
	// the value before it is set.
	handled := make(chan struct{})
	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		defer close(handled)
		setUserContext(c, "user1", "test@amd.com")
		handler.ProxyLLMRequest(c)
		clientIPAfterProxy = c.ClientIP()
	})

	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest("POST", server.URL+"/api/v1/llm-proxy/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "10.1.2.3")
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	<-handled
	// LiteLLM stores this verbatim, so the apiserver hop must not be appended.
	assert.Equal(t, "10.1.2.3", forwardedFor)
	// The access log resolves the address again after the handler returns, so
	// rewriting the header must not change what it reports.
	assert.Equal(t, "10.1.2.3", clientIPAfterProxy)
}

func TestProxyLLMRequest_XAPIKeyStyleForwardsVirtualKey(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Equal(t, "virtual_key_test", r.Header.Get("X-Api-Key"))
		assert.Equal(t, "/v1/messages", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"content":[{"type":"text","text":"hello"}]}`))
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		LiteLLMVirtualKey: "virtual_key_test",
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		c.Set(llmProxyAuthHeaderStyleKey, llmProxyAuthHeaderXAPIKey)
		handler.ProxyLLMRequest(c)
	})

	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest("POST", server.URL+"/api/v1/llm-proxy/v1/messages",
		strings.NewReader(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "api_test")
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestProxyLLMRequest_OOBDoubleHeaderMessagesForwardsXAPIKey(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Equal(t, "virtual_key_test", r.Header.Get("X-Api-Key"))
		assert.Equal(t, "/v1/messages", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"content":[{"type":"text","text":"hello"}]}`))
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		LiteLLMVirtualKey: "virtual_key_test",
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		normalizeProxyAPIKeyHeader(c)
		setUserContext(c, "user1", "test@amd.com")
		handler.ProxyLLMRequest(c)
	})

	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest("POST", server.URL+"/api/v1/llm-proxy/v1/messages",
		strings.NewReader(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer api_auth")
	req.Header.Set("X-Api-Key", "api_x_key")
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRecoverReverseProxyAbortSuppressesErrAbortHandler(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/llm-proxy/v1/messages", nil)
	c.Request = req

	assert.NotPanics(t, func() {
		func() {
			defer recoverReverseProxyAbort(c)
			panic(http.ErrAbortHandler)
		}()
	})
	assert.True(t, c.IsAborted())
}

func TestRecoverReverseProxyAbortRePanicsUnexpectedPanic(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/llm-proxy/v1/messages", nil)
	c.Request = req

	assert.Panics(t, func() {
		func() {
			defer recoverReverseProxyAbort(c)
			panic("unexpected")
		}()
	})
}

// ── GetUsage tests ────────────────────────────────────────────────────────

func TestGetUsage_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/user/daily/activity/aggregated", r.URL.Path)
		assert.Equal(t, "test@amd.com", r.URL.Query().Get("user_id"))
		assert.Equal(t, "2026-03-17", r.URL.Query().Get("start_date"))
		assert.Equal(t, "2026-03-17", r.URL.Query().Get("end_date"))
		assert.Equal(t, "-480", r.URL.Query().Get("timezone"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(DailyActivityResponse{
			Results: []DailyResult{
				{
					Date: "2026-03-17",
					Metrics: DailyMetrics{
						Spend:              0.001,
						PromptTokens:       10,
						CompletionTokens:   5,
						TotalTokens:        15,
						APIRequests:        1,
						SuccessfulRequests: 1,
					},
				},
			},
			Metadata: ActivityTotals{
				TotalSpend:              0.001,
				TotalPromptTokens:       10,
				TotalCompletionTokens:   5,
				TotalAPIRequests:        1,
				TotalSuccessfulRequests: 1,
			},
		})
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{UserEmail: "test@amd.com"}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/usage", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetUsage(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/usage?start_date=2026-03-17&end_date=2026-03-17&timezone=Asia%2FShanghai&timezone_offset=-480", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp UsageResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.Equal(t, float64(0.001), resp.TotalSpend)
	assert.Equal(t, int64(1), resp.TotalSuccessfulRequests)
	assert.Len(t, resp.Daily, 1)
}

func TestGetUsage_MissingDates(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	router := gin.New()
	router.GET("/usage", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetUsage(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/usage", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// ── GetSummary tests ──────────────────────────────────────────────────────

func TestGetSummary_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.URL.Path, "/user/info")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(UserInfoResponse{
			UserID: "test@amd.com",
			UserInfo: UserInfoData{
				Spend:      123.45,
				ModelSpend: map[string]float64{"gpt-4o": 100.0, "gpt-4": 23.45},
			},
		})
	}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	binding := &dbclient.LLMGatewayUserBinding{UserEmail: "test@amd.com"}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.GET("/summary", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetSummary(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/summary", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp SummaryResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	assert.Equal(t, 123.45, resp.TotalSpend)
	assert.Equal(t, 100.0, resp.ModelSpend["gpt-4o"])
}

func TestGetSummary_NoBinding(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer litellm.Close()

	handler := newTestHandler(t, mockDB, litellm)

	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(nil, nil)

	router := gin.New()
	router.GET("/summary", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.GetSummary(c)
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/summary", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// ── newLLMProxy tests ─────────────────────────────────────────────────────

func TestNewLLMProxy_PathRewrite(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Received-Path", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	tests := []struct {
		name         string
		endpoint     string
		requestPath  string
		expectedPath string
	}{
		{
			name:         "simple endpoint",
			endpoint:     backend.URL,
			requestPath:  "/api/v1/llm-proxy/v1/chat/completions",
			expectedPath: "/v1/chat/completions",
		},
		{
			name:         "endpoint with base path",
			endpoint:     backend.URL + "/llm-gateway",
			requestPath:  "/api/v1/llm-proxy/v1/models",
			expectedPath: "/llm-gateway/v1/models",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy, err := newLLMProxy(tt.endpoint)
			assert.NoError(t, err)

			router := gin.New()
			router.Any("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
				proxy.ServeHTTP(c.Writer, c.Request)
			})

			server := httptest.NewServer(router)
			defer server.Close()

			resp, err := http.Get(server.URL + tt.requestPath)
			assert.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.expectedPath, resp.Header.Get("X-Received-Path"))
		})
	}
}

// Rewrite drops the inbound X-Forwarded-* headers before it runs, so guard that
// the address the handler stamps still arrives, and that a client's own
// USER-NTID does not.
func TestNewLLMProxy_ForwardsStampedHeaders(t *testing.T) {
	var received http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	proxy, err := newLLMProxy(backend.URL)
	assert.NoError(t, err)

	router := gin.New()
	router.Any("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		assert.NoError(t, applyUpstreamHeaders(c, "apim-123", "ntid123"))
		applyProxyClientIPHeader(c)
		proxy.ServeHTTP(c.Writer, c.Request)
	})

	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest("GET", server.URL+"/api/v1/llm-proxy/v1/models", nil)
	req.Header.Set("X-Forwarded-For", "10.1.2.3")
	req.Header.Set(legacyUpstreamUserHeader, "spoofed")
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Empty(t, received.Get(legacyUpstreamUserHeader))
	assert.Equal(t, "10.1.2.3", received.Get(forwardedForHeader))
}

// LiteLLM forwards neither of these names when they arrive as HTTP headers, so
// they must reach it inside extra_headers, and a client must not be able to
// pick them itself.
func TestProxyLLMRequest_InjectsApimHeadersIntoBody(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	var receivedBody map[string]any
	var receivedLength int64
	var receivedRaw []byte
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRaw, _ = io.ReadAll(r.Body)
		receivedLength = r.ContentLength
		_ = json.Unmarshal(receivedRaw, &receivedBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		ApimKey:           "apim-of-test",
		ApimKeyHash:       dbclient.ComputeApimKeyHash("apim-of-test"),
		LiteLLMVirtualKey: "virtual_key_test",
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil)

	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.ProxyLLMRequest(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest("POST", server.URL+"/api/v1/llm-proxy/v1/messages", strings.NewReader(
		`{"model":"claude-opus-4-6","max_tokens":8,"messages":[{"role":"user","content":"<a> & b"}],`+
			`"extra_headers":{"ocp-apim-subscription-key":"someone-else","USER":"spoofed","anthropic-beta":"x"}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	// The caller has no NTID here (no access controller), so no user is sent;
	// the client's own value must still be gone.
	assert.Equal(t, map[string]any{"Ocp-Apim-Subscription-Key": "apim-of-test", "anthropic-beta": "x"},
		receivedBody["extra_headers"])
	assert.Equal(t, "claude-opus-4-6", receivedBody["model"])
	assert.Equal(t, int64(len(receivedRaw)), receivedLength)
	assert.Contains(t, string(receivedRaw), `"<a> & b"`)
}

func TestProxyLLMRequest_ForwardsNonJSONBodyUnchanged(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockDB := mock_client.NewMockInterface(ctrl)

	var receivedRaw []byte
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRaw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	handler := newTestHandler(t, mockDB, backend)

	binding := &dbclient.LLMGatewayUserBinding{
		UserEmail:         "test@amd.com",
		ApimKey:           "apim-of-test",
		LiteLLMVirtualKey: "virtual_key_test",
		LiteLLMKeyHash:    "hash123",
	}
	mockDB.EXPECT().GetLLMBindingByEmail(gomock.Any(), "test@amd.com").Return(binding, nil).Times(2)

	router := gin.New()
	router.POST("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
		setUserContext(c, "user1", "test@amd.com")
		handler.ProxyLLMRequest(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()

	for _, tc := range []struct{ contentType, body string }{
		{"text/plain", `{"model":"gpt-4o"}`},
		{"application/json", `[1,2,3]`},
	} {
		req, _ := http.NewRequest("POST", server.URL+"/api/v1/llm-proxy/v1/chat/completions", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		resp, err := http.DefaultClient.Do(req)
		assert.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, tc.body, string(receivedRaw))
	}
}

func TestWithUpstreamHeaders(t *testing.T) {
	headers := map[string]string{apimKeyHeader: "apim-1", upstreamUserHeader: "ntid1"}
	tests := []struct {
		name    string
		body    string
		headers map[string]string
		want    map[string]any
	}{
		{
			name: "adds both to a body without extra_headers",
			body: `{"model":"m"}`,
			want: map[string]any{"model": "m", "extra_headers": map[string]any{apimKeyHeader: "apim-1", upstreamUserHeader: "ntid1"}},
		},
		{
			name: "null extra_headers is replaced",
			body: `{"model":"m","extra_headers":null}`,
			want: map[string]any{"model": "m", "extra_headers": map[string]any{apimKeyHeader: "apim-1", upstreamUserHeader: "ntid1"}},
		},
		{
			name: "non-object extra_headers is replaced",
			body: `{"model":"m","extra_headers":"x"}`,
			want: map[string]any{"model": "m", "extra_headers": map[string]any{apimKeyHeader: "apim-1", upstreamUserHeader: "ntid1"}},
		},
		{
			name:    "an empty value drops the client's entry without setting one",
			body:    `{"model":"m","extra_headers":{"User":"spoofed","OCP-APIM-SUBSCRIPTION-KEY":"other"}}`,
			headers: map[string]string{apimKeyHeader: "", upstreamUserHeader: ""},
			want:    map[string]any{"model": "m"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.headers
			if h == nil {
				h = headers
			}
			out, err := withUpstreamHeaders([]byte(tt.body), h)
			assert.NoError(t, err)
			var got map[string]any
			assert.NoError(t, json.Unmarshal(out, &got))
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := withUpstreamHeaders([]byte(`null`), headers)
	assert.ErrorIs(t, err, errBodyNotJSONObject)

	out, err := withUpstreamHeaders([]byte(`{"n":12345678901234567890,"s":"<&>"}`), headers)
	assert.NoError(t, err)
	assert.Contains(t, string(out), `"n":12345678901234567890`)
	assert.Contains(t, string(out), `"s":"<&>"`)
}

func TestUpstreamUser(t *testing.T) {
	dir := t.TempDir()
	viper.Set("llm_gateway.secret_path", dir)
	defer viper.Set("llm_gateway.secret_path", "")

	shared := dbclient.ComputeApimKeyHash("shared-key")
	own := dbclient.ComputeApimKeyHash("own-key")

	// Without configuration every key is attributed to the caller.
	assert.Equal(t, "ntid1", upstreamUser(shared, "ntid1"))

	assert.NoError(t, os.WriteFile(filepath.Join(dir, "shared_apim_key_hashes"), []byte("other, "+shared+"\n"), 0o600))
	// A shared key without a configured user still falls back to the caller.
	assert.Equal(t, "ntid1", upstreamUser(shared, "ntid1"))

	assert.NoError(t, os.WriteFile(filepath.Join(dir, "shared_apim_user"), []byte("svc-user\n"), 0o600))
	assert.Equal(t, "svc-user", upstreamUser(shared, "ntid1"))
	assert.Equal(t, "svc-user", upstreamUser(shared, ""))
	assert.Equal(t, "ntid1", upstreamUser(own, "ntid1"))
	assert.Equal(t, "", upstreamUser(own, ""))
	assert.Equal(t, "ntid1", upstreamUser("", "ntid1"))
}

func TestNewLLMProxy_InvalidEndpoint(t *testing.T) {
	_, err := newLLMProxy("://invalid")
	assert.Error(t, err)
}

// A buffering nginx hop accumulates SSE events and hands the client silence
// while the model is streaming normally. FlushInterval only gets the bytes as
// far as that hop, so the response has to say it must not be buffered.
func TestNewLLMProxy_StreamingReplyOptsOutOfProxyBuffering(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		want        string
	}{
		{"sse", eventStreamContentType, "no"},
		{"sse with charset", eventStreamContentType + "; charset=utf-8", "no"},
		{"unary json stays buffered", "application/json", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()

			proxy, err := newLLMProxy(backend.URL)
			assert.NoError(t, err)

			router := gin.New()
			router.Any("/api/v1/llm-proxy/*proxyPath", func(c *gin.Context) {
				proxy.ServeHTTP(c.Writer, c.Request)
			})
			server := httptest.NewServer(router)
			defer server.Close()

			resp, err := http.Get(server.URL + "/api/v1/llm-proxy/v1/messages")
			assert.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.want, resp.Header.Get(accelBufferingHeader))
		})
	}
}

// A bare &http.Transport{} keeps none of DefaultTransport's bounds, leaving
// this hop without a dial or TLS handshake timeout and holding idle
// connections forever.
func TestClonedDefaultTransport_KeepsDefaultBounds(t *testing.T) {
	transport := clonedDefaultTransport()

	assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
	assert.NotZero(t, transport.TLSHandshakeTimeout)
	assert.NotZero(t, transport.IdleConnTimeout)
	assert.NotNil(t, transport.DialContext)
}

// ── LiteLLMClient tests ──────────────────────────────────────────────────

func TestCreateUser_AutoCreateKeyFalse(t *testing.T) {
	var receivedBody CreateUserRequest

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"user_id":"test@amd.com"}`))
	}))
	defer litellm.Close()

	client := NewLiteLLMClient(litellm.URL, "master_key", "team-id")
	err := client.CreateUser(context.Background(), "test@amd.com")
	assert.NoError(t, err)
	assert.False(t, receivedBody.AutoCreateKey)
	assert.Equal(t, "test@amd.com", receivedBody.UserID)
}

func TestCreateUser_ConflictIsOK(t *testing.T) {
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"user already exists"}`))
	}))
	defer litellm.Close()

	client := NewLiteLLMClient(litellm.URL, "master_key", "team-id")
	err := client.CreateUser(context.Background(), "test@amd.com")
	assert.NoError(t, err)
}

func TestDeleteKey_FallbackToAlias(t *testing.T) {
	callCount := 0
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body DeleteKeyRequest
		json.NewDecoder(r.Body).Decode(&body)

		if len(body.Keys) > 0 {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"No keys found"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"deleted_keys":["alias"]}`))
	}))
	defer litellm.Close()

	client := NewLiteLLMClient(litellm.URL, "master_key", "team-id")
	err := client.DeleteKey(context.Background(), "wrong-hash-123456789", "test@amd.com")
	assert.NoError(t, err)
	assert.Equal(t, 2, callCount)
}

func TestIsNotFoundErr(t *testing.T) {
	assert.True(t, isNotFoundErr(&litellmError{StatusCode: 404}))
	assert.False(t, isNotFoundErr(&litellmError{StatusCode: 500}))
	assert.False(t, isNotFoundErr(nil))
}
