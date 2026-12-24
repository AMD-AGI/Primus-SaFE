/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package lenscompat

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestNewHandler(t *testing.T) {
	h := NewHandler(robustclient.NewClient(robustclient.DefaultClientConfig()), nil)
	if h == nil || h.proxies == nil {
		t.Fatal("expected initialized handler")
	}
}

func TestRegister(t *testing.T) {
	// Nil robust client: routes are skipped.
	engine := gin.New()
	NewHandler(nil, nil).Register(engine)
	if len(engine.Routes()) != 0 {
		t.Errorf("expected no routes for nil client, got %d", len(engine.Routes()))
	}

	// Non-nil client: catch-all route registered.
	engine2 := gin.New()
	NewHandler(robustclient.NewClient(robustclient.DefaultClientConfig()), nil).Register(engine2)
	if len(engine2.Routes()) == 0 {
		t.Error("expected routes to be registered for non-nil client")
	}
}

// An isolated user is refused before anything is forwarded; another user is not.
func TestIsolatedUserIsRefused(t *testing.T) {
	calls := 0
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer backend.Close()
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	rc.RegisterClusterWithToken("c1", backend.URL, "robust/c1-token", func() string { return "c1-token" })
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	user := func(name string, role v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: []v1.UserRole{role}}}
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(user("isolated", v1.IsolatedUserRole), user("member", v1.DefaultRole)).Build()
	h := NewHandler(rc, &authority.AccessController{Client: cli})
	engine := gin.New()
	engine.Any(Prefix+"/*path", func(c *gin.Context) { c.Set(common.UserId, c.GetHeader("X-Test-User")) }, h.refuseIsolated, h.proxy)
	srv := httptest.NewServer(engine)
	defer srv.Close()
	for name, want := range map[string]struct{ status, calls int }{"isolated": {http.StatusForbidden, 0}, "member": {http.StatusOK, 1}} {
		for _, path := range []string{"/workloads", "/nodes/n1"} {
			calls = 0
			req, _ := http.NewRequest(http.MethodGet, srv.URL+Prefix+path+"?cluster=c1", nil)
			req.Header.Set("X-Test-User", name)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != want.status || calls != want.calls {
				t.Errorf("%s %s: status %d, %d calls", name, path, resp.StatusCode, calls)
			}
		}
	}
}

func TestProxy(t *testing.T) {
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	h := NewHandler(rc, nil)

	var backendHeaders http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/workloads" {
			t.Errorf("backend got path %q, want /api/v1/workloads", r.URL.Path)
		}
		backendHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()
	rc.RegisterClusterWithToken("c1", backend.URL, "robust/c1-token", func() string { return "c1-token" })

	// Drive the handler through a real engine so the ResponseWriter is fully
	// initialized (ReverseProxy requires http.CloseNotifier support).
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(common.UserId, "u1")
		c.Set(common.UserName, "alice")
		c.Next()
	})
	engine.Any(Prefix+"/*path", h.proxy)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	// Missing cluster query parameter -> 400.
	resp, err := http.Get(srv.URL + "/lens/v1/workloads")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing cluster: status = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	// Cluster not registered -> error (robust addon not installed).
	resp2, err := http.Get(srv.URL + "/lens/v1/workloads?cluster=unknown")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	if resp2.StatusCode == http.StatusOK {
		t.Errorf("unknown cluster: expected error status, got %d", resp2.StatusCode)
	}
	resp2.Body.Close()

	// Registered cluster -> request is proxied with the cluster token instead of SaFE credentials.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/lens/v1/workloads?cluster=c1", nil)
	req.Header.Set("Cookie", "Token=safe-session")
	req.Header.Set("Authorization", "Bearer safe-key")
	req.Header.Set(robustclient.ServiceTokenHeader, "forged")
	resp3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	if resp3.StatusCode != http.StatusOK {
		t.Errorf("proxy: status = %d, want 200", resp3.StatusCode)
	}
	resp3.Body.Close()
	if got := backendHeaders.Get(robustclient.ServiceTokenHeader); got != "c1-token" {
		t.Errorf("backend service token = %q, want c1-token", got)
	}
	if backendHeaders.Get("Cookie") != "" || backendHeaders.Get("Authorization") != "" {
		t.Errorf("SaFE credentials reached the backend: cookie=%q authorization=%q",
			backendHeaders.Get("Cookie"), backendHeaders.Get("Authorization"))
	}
	if got := backendHeaders.Get(common.UserId); got != "u1" {
		t.Errorf("backend user id = %q, want u1", got)
	}

	// Writes and routes outside the allowlist -> 403, never forwarded.
	backendHeaders = nil
	resp4, err := http.Post(srv.URL+"/lens/v1/workloads?cluster=c1", "application/json", nil)
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	if resp4.StatusCode != http.StatusForbidden {
		t.Errorf("write: status = %d, want 403", resp4.StatusCode)
	}
	resp4.Body.Close()
	resp5, err := http.Get(srv.URL + "/lens/v1/management/clusters?cluster=c1")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	if resp5.StatusCode != http.StatusForbidden {
		t.Errorf("unlisted route: status = %d, want 403", resp5.StatusCode)
	}
	resp5.Body.Close()
	if backendHeaders != nil {
		t.Error("a refused request reached the backend")
	}
}

func TestProxyWithoutClusterToken(t *testing.T) {
	rc := robustclient.NewClient(robustclient.ClientConfig{})
	h := NewHandler(rc, nil)
	var token string
	seen := false
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, token = true, r.Header.Get(robustclient.ServiceTokenHeader)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	rc.RegisterCluster("c1", backend.URL)
	engine := gin.New()
	engine.Any(Prefix+"/*path", h.proxy)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/lens/v1/nodes?cluster=c1", nil)
	req.Header.Set(robustclient.ServiceTokenHeader, "forged")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	resp.Body.Close()
	if !seen || token != "" {
		t.Errorf("backend seen=%v token=%q, want a forwarded request without a token", seen, token)
	}
}

func TestIsReadOnlyRoute(t *testing.T) {
	cases := []struct {
		method, rest string
		want         bool
	}{
		{http.MethodGet, "/workloads", true},
		{http.MethodHead, "/workloads", true},
		{http.MethodGet, "/workloads/", true},
		{http.MethodGet, "/workloads/uid-1/gpuMetrics", true},
		{http.MethodGet, "/gpu-aggregation/workloads/hourly-stats", true},
		{http.MethodGet, "/github-workflow-metrics/runs/1/jobs/2/steps/3/logs", true},
		{http.MethodGet, "/tracelens/sessions/s1/ui/", true},
		{http.MethodGet, "/tracelens/sessions/s1/ui/assets/app.js", true},
		{http.MethodPost, "/workloads", false},
		{http.MethodDelete, "/alerts/a1", false},
		{http.MethodGet, "/workloads/uid-1/unknown", false},
		{http.MethodGet, "/management/clusters", false},
		{http.MethodGet, "/agent/storage/conversations", false},
		{http.MethodGet, "/workloads/../management/clusters", false},
		{http.MethodGet, "//workloads", false},
		{http.MethodGet, "", false},
		{http.MethodGet, "/", false},
	}
	for _, tc := range cases {
		if got := isReadOnlyRoute(tc.method, tc.rest); got != tc.want {
			t.Errorf("isReadOnlyRoute(%s, %q) = %v, want %v", tc.method, tc.rest, got, tc.want)
		}
	}
}

func TestGetOrCreateProxy(t *testing.T) {
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	h := NewHandler(rc, nil)
	rc.RegisterCluster("c1", "http://example.com")

	p1, err := h.getOrCreateProxy(rc.ForCluster("c1"), "c1")
	if err != nil || p1 == nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Second call returns the cached instance.
	p2, err := h.getOrCreateProxy(rc.ForCluster("c1"), "c1")
	if err != nil || p2 != p1 {
		t.Errorf("expected cached proxy instance")
	}

	// A new CA for the same URL gets a new proxy.
	backend := httptest.NewTLSServer(http.NotFoundHandler())
	defer backend.Close()
	if err := rc.RegisterClusterWithCA("c1", "http://example.com", "", nil, "robust/ca", backendCA(backend)); err != nil {
		t.Fatalf("register with CA: %v", err)
	}
	p3, err := h.getOrCreateProxy(rc.ForCluster("c1"), "c1")
	if err != nil || p3 == p1 {
		t.Errorf("expected a new proxy after the CA changed")
	}

	// Invalid URL -> parse error.
	rc.RegisterCluster("bad", "http://[::1]:namedport")
	if _, err := h.getOrCreateProxy(rc.ForCluster("bad"), "bad"); err == nil {
		t.Error("expected parse error for invalid URL")
	}
}

// A Robust API whose certificate chains to the cluster's own CA is reached.
func TestProxyTrustsClusterCA(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	rc := robustclient.NewClient(robustclient.ClientConfig{})
	if err := rc.RegisterClusterWithCA("c1", backend.URL, "", nil, "robust/ca", backendCA(backend)); err != nil {
		t.Fatalf("register with CA: %v", err)
	}
	engine := gin.New()
	engine.Any(Prefix+"/*path", NewHandler(rc, nil).proxy)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/lens/v1/nodes?cluster=c1")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func backendCA(backend *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw})
}

func TestSingleJoiningSlash(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"/api/v1/", "/gpu", "/api/v1/gpu"},
		{"/api/v1", "gpu", "/api/v1/gpu"},
		{"/api/v1", "/gpu", "/api/v1/gpu"},
		{"/api/v1/", "gpu", "/api/v1/gpu"},
	}
	for _, tc := range cases {
		if got := singleJoiningSlash(tc.a, tc.b); got != tc.want {
			t.Errorf("singleJoiningSlash(%q,%q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
