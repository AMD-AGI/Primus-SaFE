/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package handlers

import (
	"context"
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
func clientIPOf(t *testing.T, peer string, headers http.Header) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine, err := newEngine()
	require.NoError(t, err)
	engine.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = peer
	req.Header = headers.Clone()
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
		headers http.Header
		want    string
	}{
		{"unset: the peer, X-Forwarded-For ignored", nil, "203.0.113.9:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77"}}, "203.0.113.9"},
		{"unset: the peer, X-Real-IP ignored", nil, "203.0.113.9:4711",
			http.Header{"X-Real-Ip": {"198.51.100.77"}}, "203.0.113.9"},
		{"empty list: the peer", []string{}, "203.0.113.9:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77"}}, "203.0.113.9"},
		{"peer not listed: the peer", []string{"10.0.0.0/8"}, "203.0.113.9:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77"}}, "203.0.113.9"},
		{"listed proxy: the address it appended", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			http.Header{"X-Forwarded-For": {"192.0.2.5"}}, "192.0.2.5"},
		{"listed proxy: an address the client sent is not taken", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77, 192.0.2.5"}}, "192.0.2.5"},
		{"listed proxies in a chain", []string{"10.0.0.0/8", "172.16.0.1"}, "10.1.2.3:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77, 192.0.2.5, 172.16.0.1"}}, "192.0.2.5"},
		{"chain with a hop that is not listed: that hop", []string{"10.244.2.20"}, "10.244.2.20:4711",
			http.Header{"X-Forwarded-For": {"192.0.2.5, 10.244.1.10"}}, "10.244.1.10"},
		{"X-Forwarded-For in two lines: read as one chain", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			http.Header{"X-Forwarded-For": {"198.51.100.77", "192.0.2.5"}}, "192.0.2.5"},
		{"listed proxy: X-Real-IP", []string{"10.0.0.0/8"}, "10.1.2.3:4711",
			http.Header{"X-Real-Ip": {"192.0.2.5"}}, "192.0.2.5"},
		{"comma separated scalar", "10.0.0.0/8, 172.16.0.1", "172.16.0.1:4711",
			http.Header{"X-Forwarded-For": {"192.0.2.5"}}, "192.0.2.5"},
		{"IPv4-mapped entry: the IPv4 proxy", []string{"::ffff:10.1.2.3"}, "10.1.2.3:4711",
			http.Header{"X-Forwarded-For": {"192.0.2.5"}}, "192.0.2.5"},
		{"IPv4-mapped entry: an IPv6 peer is not listed", []string{"::ffff:10.1.2.3"}, "[::1]:4711",
			http.Header{"X-Forwarded-For": {"192.0.2.5"}}, "::1"},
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
	for name, proxies := range map[string]any{
		"an entry that is not an address": []string{"10.0.0.0/8", "gateway"},
		"a blank entry in a list":         []string{"10.0.0.0/8", ""},
		"a blank entry in a string":       "10.0.0.0/8,,10.1.2.3",
	} {
		t.Run(name, func(t *testing.T) {
			viper.Set(key, proxies)
			t.Cleanup(func() { viper.Set(key, nil) })
			_, err := newEngine()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "server.trusted_proxies")
		})
	}
}

func TestInitHttpHandlersRefusesBadTrustedProxy(t *testing.T) {
	const key = "server.trusted_proxies"
	viper.Set(key, []string{"10.0.0.0/33"})
	t.Cleanup(func() { viper.Set(key, nil) })
	_, err := InitHttpHandlers(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server.trusted_proxies")
}
