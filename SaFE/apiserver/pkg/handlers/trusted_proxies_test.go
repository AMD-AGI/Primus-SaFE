/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clientIPOf returns the client address the engine of the API server reports for a request
// from peer that carries the given forwarding headers.
func clientIPOf(t *testing.T, peer string, headers map[string]string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine, err := newEngine()
	require.NoError(t, err)
	engine.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = peer
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	return w.Body.String()
}

func TestClientIPTrustsListedProxiesOnly(t *testing.T) {
	const key = "server.trusted_proxies"
	tests := []struct {
		name    string
		proxies any
		peer    string
		headers map[string]string
		want    string
	}{
		{"unset: the peer, X-Forwarded-For ignored", nil, "203.0.113.9:4711",
			map[string]string{"X-Forwarded-For": "198.51.100.77"}, "203.0.113.9"},
		{"unset: the peer, X-Real-IP ignored", nil, "203.0.113.9:4711",
			map[string]string{"X-Real-IP": "198.51.100.77"}, "203.0.113.9"},
		{"empty list: the peer", []string{}, "203.0.113.9:4711",
			map[string]string{"X-Forwarded-For": "198.51.100.77"}, "203.0.113.9"},
		{"peer not listed: the peer", []string{"10.0.0.0/8"}, "203.0.113.9:4711",
			map[string]string{"X-Forwarded-For": "198.51.100.77"}, "203.0.113.9"},
		{"listed proxy: the address it appended", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			map[string]string{"X-Forwarded-For": "192.0.2.5"}, "192.0.2.5"},
		{"listed proxy: an address the client sent is not taken", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			map[string]string{"X-Forwarded-For": "198.51.100.77, 192.0.2.5"}, "192.0.2.5"},
		{"listed proxies in a chain", []string{"10.0.0.0/8", "172.16.0.1"}, "10.1.2.3:4711",
			map[string]string{"X-Forwarded-For": "198.51.100.77, 192.0.2.5, 172.16.0.1"}, "192.0.2.5"},
		{"comma separated scalar", "10.0.0.0/8, 172.16.0.1", "172.16.0.1:4711",
			map[string]string{"X-Forwarded-For": "192.0.2.5"}, "192.0.2.5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Set(key, tt.proxies)
			t.Cleanup(func() { viper.Set(key, nil) })
			assert.Equal(t, tt.want, clientIPOf(t, tt.peer, tt.headers))
		})
	}
}

func TestNewEngineRefusesBadTrustedProxy(t *testing.T) {
	const key = "server.trusted_proxies"
	viper.Set(key, []string{"10.0.0.0/8", "gateway"})
	t.Cleanup(func() { viper.Set(key, nil) })
	_, err := newEngine()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server.trusted_proxies")
}
