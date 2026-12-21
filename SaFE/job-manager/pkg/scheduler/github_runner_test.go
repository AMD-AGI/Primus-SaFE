/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// TestExternalRunnerCleanup exercises deletion with an isolated GitHub App and a local API.
func TestExternalRunnerCleanup(t *testing.T) {
	const configKey = "cicd.github_runner_cleanup_secrets"
	viper.Set(configKey, map[string]string{"org": "cleanup", "org/repo": "cleanup", "org/busy": "cleanup"})
	t.Cleanup(func() { viper.Set(configKey, nil) })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cleanup", Namespace: common.PrimusSafeNamespace},
		Data: map[string][]byte{
			"github_app_id":              []byte("123"),
			"github_app_installation_id": []byte("456"),
			"github_app_private_key":     pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		},
	}
	r := &SchedulerReconciler{Client: fake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(secret).Build()}
	w := schedWorkload("pool")
	w.UID = "uid-123"
	w.Spec.Kind = common.CICDGithubRunnerKind
	w.Spec.Env = map[string]string{common.GithubConfigUrl: "https://github.com/Org/"}
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 2}}
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	now := metav1.Now()
	w.DeletionTimestamp = &now

	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls = append(calls, req.Method+" "+req.URL.RequestURI())
		if req.URL.Path == "/app/installations/456/access_tokens" && req.Method == http.MethodPost &&
			strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
			fmt.Fprint(out, `{"token":"test-installation"}`)
			return
		}
		if req.Header.Get("Authorization") != "Bearer test-installation" {
			t.Error("missing installation authorization")
		}
		switch req.Method {
		case http.MethodGet:
			if strings.HasPrefix(req.URL.Path, "/repos/org/busy/") {
				fmt.Fprint(out, `{"runners":[
					{"id":5,"name":"pool-2","status":"online","busy":false,"labels":[{"name":"safe-workload-uid-123"}]},
					{"id":6,"name":"pool-3","status":"offline","busy":true,"labels":[{"name":"safe-workload-uid-123"}]}
				]}`)
				return
			}
			if req.URL.Query().Get("page") == "2" {
				fmt.Fprint(out, `{"total_count":101,"runners":[{"id":3,"name":"pool-10","status":"offline","labels":[{"name":"safe-workload-uid-123"}]}]}`)
				return
			}
			fmt.Fprint(out, `{"total_count":101,"runners":[`+strings.Repeat(`{},`, 96)+`
				{"id":1,"name":"pool-0","status":"offline","labels":[{"name":"safe-workload-uid-123"}]},
				{"id":2,"name":"pool-1","status":"offline","labels":[{"name":"safe-workload-old"}]},
				{"id":7,"name":"pool-other-0","status":"offline","labels":[{"name":"safe-workload-uid-123"}]},
				{"id":4,"name":"other-0","status":"offline","labels":[{"name":"safe-workload-uid-123"}]}
			]}`)
		case http.MethodDelete:
			if strings.HasPrefix(req.URL.Path, "/repos/") {
				out.WriteHeader(http.StatusNoContent)
				return
			}
			out.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request: %s", req.Method)
		}
	}))
	defer server.Close()
	for _, change := range []func(*v1.Workload){
		func(x *v1.Workload) { x.DeletionTimestamp = nil },
		func(x *v1.Workload) { x.UID = "" },
		func(x *v1.Workload) { x.Status.ExternalExecution = nil },
		func(x *v1.Workload) { x.Spec.Kind = common.CICDEphemeralRunnerKind },
		func(x *v1.Workload) { x.Spec.Env[common.GithubConfigUrl] = "https://github.com/org/other" },
		func(x *v1.Workload) { x.Spec.Env[common.GithubConfigUrl] = "https://other.test/org" },
	} {
		other := w.DeepCopy()
		change(other)
		require.False(t, r.reconcileRunnerCleanup(t.Context(), other, server.URL))
	}
	require.Empty(t, calls)
	for _, scope := range []string{"orgs/org", "repos/org/repo"} {
		if scope == "repos/org/repo" {
			w.Spec.Env[common.GithubConfigUrl] = "https://github.com/org/repo"
			w.Spec.Resources[0].Replica = 0
		}
		calls = nil
		require.False(t, r.reconcileRunnerCleanup(t.Context(), w, server.URL))
		path := "/" + scope + "/actions/runners"
		require.Equal(t, []string{"POST /app/installations/456/access_tokens", "GET " + path + "?per_page=100&page=1",
			"GET " + path + "?per_page=100&page=2", "DELETE " + path + "/1", "DELETE " + path + "/3"}, calls)
	}

	// Active runners remain registered.
	w.Spec.Env[common.GithubConfigUrl] = "https://github.com/org/busy"
	calls = nil
	require.True(t, r.reconcileRunnerCleanup(t.Context(), w, server.URL))
	require.Len(t, calls, 2)
}

// TestRunnerCleanupRetryWindow gives cleanup a persistent retry window after pod termination.
func TestRunnerCleanupRetryWindow(t *testing.T) {
	const configKey = "cicd.github_runner_cleanup_secrets"
	viper.Set(configKey, map[string]string{"org": "missing"})
	t.Cleanup(func() { viper.Set(configKey, nil) })
	w := schedWorkload("pool")
	w.UID = "uid-123"
	w.Finalizers = []string{"test.example/cleanup"}
	w.Spec.Kind = common.CICDGithubRunnerKind
	w.Spec.Env = map[string]string{common.GithubConfigUrl: "https://github.com/org"}
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 1}}
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	old := metav1.NewTime(time.Now().Add(-time.Hour))
	w.DeletionTimestamp = &old
	r := &SchedulerReconciler{Client: fake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()}
	const key = v1.WorkloadPrefix + "runner-cleanup-started-at"
	require.True(t, r.reconcileRunnerCleanup(t.Context(), w, ""))
	stored := new(v1.Workload)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(w), stored))
	start, err := time.Parse(time.RFC3339, stored.Annotations[key])
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), start, 5*time.Second)
	stored.Annotations[key] = time.Now().Add(-4 * time.Minute).UTC().Format(time.RFC3339)
	require.True(t, r.reconcileRunnerCleanup(t.Context(), stored, ""))
	stored.Annotations[key] = time.Now().Add(-6 * time.Minute).UTC().Format(time.RFC3339)
	require.False(t, r.reconcileRunnerCleanup(t.Context(), stored, ""))
}
