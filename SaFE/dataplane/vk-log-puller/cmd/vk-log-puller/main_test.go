/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
)

// logClient is a fake clientset whose GetLogs serves a fixed timestamped
// line: the stock fake returns text without a timestamp.
type logClient struct {
	*fake.Clientset
	body string
}

func (c *logClient) CoreV1() typedcorev1.CoreV1Interface {
	return logCore{CoreV1Interface: c.Clientset.CoreV1(), body: c.body}
}

type logCore struct {
	typedcorev1.CoreV1Interface
	body string
}

func (c logCore) Pods(ns string) typedcorev1.PodInterface {
	return logPods{PodInterface: c.CoreV1Interface.Pods(ns), ns: ns, body: c.body}
}

type logPods struct {
	typedcorev1.PodInterface
	ns, body string
}

func (p logPods) GetLogs(name string, opts *corev1.PodLogOptions) *restclient.Request {
	rc := &fakerest.RESTClient{
		Client: fakerest.CreateHTTPClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(p.body))}, nil
		}),
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		GroupVersion:         corev1.SchemeGroupVersion,
		VersionedAPIPath:     "/api/v1/namespaces/" + p.ns + "/pods/" + name + "/log",
	}
	return rc.Request().VersionedParams(opts, scheme.ParameterCodec)
}

// store records what reaches the fake store route.
type store struct {
	mu    sync.Mutex
	auth  string
	lines string
}

func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.auth, s.lines = r.Header.Get("Authorization"), s.lines+string(b)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *store) got() (auth, lines string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth, s.lines
}

func TestRunShipsVKPodLogWithToken(t *testing.T) {
	st := &store{}
	srv := httptest.NewServer(st)
	defer srv.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		StoreURL:        srv.URL,
		TokenFile:       tokenFile,
		SpoolDir:        filepath.Join(dir, "spool"),
		SpoolMaxBytes:   config.DefaultSpoolMaxBytes,
		CheckpointDir:   filepath.Join(dir, "ck"),
		RateLimitPerSec: config.DefaultRateLimitPerSec,
		BatchMaxLines:   config.DefaultBatchMaxLines,
		BatchMaxWait:    10 * time.Millisecond,
		VKNodeLabel:     config.DefaultVKNodeLabel,
	}
	ts := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cs := &logClient{Clientset: fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vk-1", Labels: map[string]string{"type": "virtual-kubelet"}}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1", Name: "vk-pod", UID: types.UID("uid-a"),
				Labels: map[string]string{doc.WorkloadIDLabel: "wl-7"},
			},
			Spec: corev1.PodSpec{NodeName: "vk-1"},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "main",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}},
		},
	), body: ts.Format(time.RFC3339Nano) + " hello from vk\n"}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, cs, ln) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, lines := st.got(); strings.Contains(lines, "hello from vk") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the log line did not reach the store")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if auth, _ := st.got(); auth != "Bearer s3cret" {
		t.Errorf("Authorization = %q, want the bearer token", auth)
	}
	if _, lines := st.got(); !strings.Contains(lines, "wl-7") {
		t.Errorf("batch lacks the workload id: %s", lines)
	}

	for path, want := range map[string]string{"/healthz": "ok", "/metrics": "vk_log_puller_buffer_bytes"} {
		resp, err := http.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), want) {
			t.Errorf("GET %s = %d %q, want %q", path, resp.StatusCode, b, want)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the context ended")
	}
}

func TestNewPushClientInsecureSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	client, err := newPushClient(&config.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("insecureSkipVerify=true: %v", err)
	}
	_ = resp.Body.Close()

	// The test server's certificate is signed by a CA the client does not trust.
	client, err = newPushClient(&config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("insecureSkipVerify=false: want a certificate error, got none")
	}
	if !strings.Contains(err.Error(), "x509") {
		t.Errorf("insecureSkipVerify=false: error %q is not an x509 error", err)
	}
}

func TestNewPushClientTrustsTheCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := newPushClient(&config.Config{CAFile: ca})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("with the server's CA: %v", err)
	}
	_ = resp.Body.Close()

	notPEM := filepath.Join(dir, "not.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(dir, "missing.pem"), notPEM} {
		if _, err := newPushClient(&config.Config{CAFile: f}); err == nil {
			t.Errorf("caFile %s was accepted", filepath.Base(f))
		}
	}
}
