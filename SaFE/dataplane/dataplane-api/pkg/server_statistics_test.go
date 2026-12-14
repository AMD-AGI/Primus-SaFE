/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func statisticsConfig(t *testing.T) *Config {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "primus-safe-dataplane")
	t.Setenv("POD_NAME", "dataplane-api-0")
	cfg, err := LoadConfig(writeConfig(t, fmt.Sprintf(`
server: {port: %d}
postgres: {host: db.example}
victoriametrics: {url: http://vm.example}
statistics: {enabled: true}
`, freePort(t))))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func withInClusterConfig(t *testing.T, f func() (*rest.Config, error)) {
	t.Helper()
	saved := inClusterConfig
	inClusterConfig = f
	t.Cleanup(func() { inClusterConfig = saved })
}

// TestTheStatisticsModuleCampaignsWhileTheServerRuns starts a server with statistics against a
// kube-apiserver that refuses everything: the module keeps campaigning for its Lease, and Stop ends
// the campaign.
func TestTheStatisticsModuleCampaignsWhileTheServerRuns(t *testing.T) {
	var requests atomic.Int64
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`, http.StatusForbidden)
	}))
	t.Cleanup(kube.Close)
	withInClusterConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: kube.URL}, nil })

	s, err := NewServer(statisticsConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.statistics == nil || s.statsDB == nil {
		t.Fatal("statistics enabled, but no module")
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for requests.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if requests.Load() == 0 {
		t.Error("the module never asked for its Lease")
	}
	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("Stop did not end the campaign")
	}
}

func TestNewServerFailsWithoutWhatStatisticsNeeds(t *testing.T) {
	withInClusterConfig(t, func() (*rest.Config, error) { return nil, errors.New("not in a pod") })
	if _, err := NewServer(statisticsConfig(t)); err == nil || !strings.Contains(err.Error(), "in-cluster config: not in a pod") {
		t.Errorf("outside a pod: %v", err)
	}

	withInClusterConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: "http://127.0.0.1:1"}, nil })
	cfg := statisticsConfig(t)
	cfg.Statistics.Namespace = ""
	t.Setenv("POD_NAMESPACE", "")
	if _, err := NewServer(cfg); err == nil || !strings.Contains(err.Error(), "namespace is empty") {
		t.Errorf("no namespace: %v", err)
	}

	cfg = statisticsConfig(t)
	withInClusterConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: "http://[::1"}, nil })
	if _, err := NewServer(cfg); err == nil {
		t.Error("a kube-apiserver address that does not parse was accepted")
	}
}
