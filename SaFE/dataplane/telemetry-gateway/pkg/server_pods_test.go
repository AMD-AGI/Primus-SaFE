/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"

	shareddb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/db"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/pods"
)

type noOwners struct{}

func (noOwners) Get(_ context.Context, _, kind, _, name string) (*metav1.PartialObjectMetadata, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: kind}, name)
}

// With the Pod informer enabled the server runs it and serves its metrics.
func TestServerRunsThePodInformer(t *testing.T) {
	db := dbtest.Scratch(t)
	cfg := testServerConfig(t)
	cfg.Pods.Enabled = true
	s := newServer(cfg, shareddb.Attach(db))
	s.newPods = func(store pods.Writer, index pods.Index, opts pods.Options) (*pods.Watcher, error) {
		return pods.New(fake.NewClientset(), pods.NewOwnerResolver(noOwners{}, time.Hour), store, index, opts), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "telemetry_gateway_pod_writes_total") {
		t.Errorf("GET /metrics = %d\n%s", rec.Code, rec.Body.String())
	}
	cancel()
	s.Stop()
}

func TestServerStartFailsWhenThePodInformerDoes(t *testing.T) {
	db := dbtest.Scratch(t)
	cfg := testServerConfig(t)
	cfg.Pods.Enabled = true
	s := newServer(cfg, shareddb.Attach(db))
	s.newPods = func(pods.Writer, pods.Index, pods.Options) (*pods.Watcher, error) {
		return nil, errors.New("not in a cluster")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err == nil || !strings.Contains(err.Error(), "Pod informer") {
		t.Fatalf("error %v", err)
	}
	cancel()
	s.wg.Wait()
}
