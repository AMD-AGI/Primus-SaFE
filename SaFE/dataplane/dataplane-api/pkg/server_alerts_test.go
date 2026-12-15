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
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func alertsConfig(t *testing.T, intake int) *Config {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "primus-safe-dataplane")
	t.Setenv("ALERT_AGENT_TOKEN", " token ")
	cfg, err := LoadConfig(writeConfig(t, fmt.Sprintf(`
server: {port: %d}
postgres: {host: db.example}
alerts: {enabled: true, intake_port: %d, max_objects: 10, stale_after: 5m}
`, freePort(t), intake)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestAlertsConfig(t *testing.T) {
	cfg := alertsConfig(t, 18082)
	m := cfg.Alerts.moduleConfig()
	if m.Namespace != "primus-safe-dataplane" || m.AgentToken != "token" || m.MaxObjects != 10 || m.StaleAfter != 5*time.Minute ||
		m.ResolvedTTL != 24*time.Hour || m.Retention != 180*24*time.Hour {
		t.Errorf("module config %+v", m)
	}
	for name, yaml := range map[string]string{
		"intake on the server port": "server: {port: 18080}\npostgres: {host: db}\nalerts: {enabled: true, intake_port: 18080}",
		"intake on the prometheus port": "server: {port: 18080, prometheus_port: 18081}\npostgres: {host: db}\n" +
			"alerts: {enabled: true, intake_port: 18081}",
		"no database":     "postgres: {host: ''}\nalerts: {enabled: true}",
		"no kube qps":     "postgres: {host: db}\nalerts: {enabled: true, kube_qps: -1}",
		"sweep too slow":  "postgres: {host: db}\nalerts: {enabled: true, sweep_interval: 10m}",
		"no intake port":  "postgres: {host: db}\nalerts: {enabled: true, intake_port: 0}",
		"intake too high": "postgres: {host: db}\nalerts: {enabled: true, intake_port: 70000}",
	} {
		if _, err := LoadConfig(writeConfig(t, yaml)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := LoadConfig(writeConfig(t, "postgres: {host: ''}\nalerts: {enabled: false, intake_port: 0}")); err != nil {
		t.Errorf("alerts off: %v", err)
	}
	pg := DefaultConfig().Postgres
	if !strings.Contains(pg.AlertsDSN(), "application_name='dataplane-api-alerts'") || strings.Contains(pg.AlertsDSN(), "read_only") {
		t.Errorf("alerts DSN %s", pg.AlertsDSN())
	}
}

// The alerts module serves its intake on a listener of its own while the server runs, against a
// kube-apiserver that refuses everything, and Stop ends it.
func TestTheAlertsModuleServesItsIntake(t *testing.T) {
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`, http.StatusForbidden)
	}))
	t.Cleanup(kube.Close)
	withInClusterConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: kube.URL}, nil })

	intake := freePort(t)
	s, err := NewServer(alertsConfig(t, intake))
	if err != nil {
		t.Fatal(err)
	}
	if s.alerts == nil || s.alertsDB == nil || len(s.servers()) != 2 || s.intake.Addr != fmt.Sprintf(":%d", intake) {
		t.Fatalf("alerts enabled, but module %v, %d servers", s.alerts, len(s.servers()))
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", intake))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("intake /healthz: %d", resp.StatusCode)
	}
	resp, err = http.Get(fmt.Sprintf("http://127.0.0.1:%d/dataplane/v1/retention", intake))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("the intake serves the read interface: %d", resp.StatusCode)
	}
	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("Stop did not end the alerts module")
	}
}

func TestNewServerFailsWithoutWhatAlertsNeed(t *testing.T) {
	withInClusterConfig(t, func() (*rest.Config, error) { return nil, errors.New("not in a pod") })
	if _, err := NewServer(alertsConfig(t, freePort(t))); err == nil || !strings.Contains(err.Error(), "alerts: in-cluster config") {
		t.Errorf("outside a pod: %v", err)
	}
	withInClusterConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: "http://127.0.0.1:1"}, nil })
	cfg := alertsConfig(t, freePort(t))
	t.Setenv("POD_NAMESPACE", "")
	if _, err := NewServer(cfg); err == nil || !strings.Contains(err.Error(), "no namespace") {
		t.Errorf("no namespace: %v", err)
	}
}
