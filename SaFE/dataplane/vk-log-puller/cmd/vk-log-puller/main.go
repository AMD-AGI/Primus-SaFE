/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Command vk-log-puller follows the container logs of workload Pods on
// virtual-kubelet nodes and ships them to the gateway store route.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/checkpoint"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/puller"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/push"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/spool"
)

const (
	// bufferGaugeEvery is how often the buffer-bytes gauge is refreshed.
	bufferGaugeEvery = 5 * time.Second
	// pushTimeout bounds one request to the store route.
	pushTimeout = 30 * time.Second
	// Every container opens its own log request, so the client-go defaults
	// (5 per second, burst 10) would stall a start with many containers.
	kubeQPS   = 50
	kubeBurst = 100
	// shutdownGrace bounds the stop of the metrics server.
	shutdownGrace = 5 * time.Second
)

func main() {
	klog.InitFlags(nil)
	configPath := flag.String("config", "", "Path to the YAML config file")
	kubeconfig := flag.String("kubeconfig", "", "Path to a kubeconfig file; empty means in-cluster")
	flag.Parse()

	if err := start(*configPath, *kubeconfig); err != nil {
		klog.Exitf("vk-log-puller: %v", err)
	}
}

// start builds the dependencies of run and runs it until SIGTERM or SIGINT.
func start(configPath, kubeconfig string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	rc, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return fmt.Errorf("kubernetes config: %w", err)
	}
	rc.QPS, rc.Burst = kubeQPS, kubeBurst
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.MetricsAddr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return run(ctx, cfg, cs, ln)
}

// newPushClient builds the HTTP client of the pusher. With caFile set it also
// trusts that CA; with insecureSkipVerify set it does not check the server
// certificate.
func newPushClient(cfg *config.Config) (*http.Client, error) {
	tlsCfg := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // opt-in, see config.Config.InsecureSkipVerify
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read caFile: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("caFile %s holds no PEM certificate", cfg.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &http.Client{Timeout: pushTimeout, Transport: tr}, nil
}

// run serves /metrics and /healthz on ln and runs the pusher and the puller
// until ctx ends. The puller then flushes its batches and checkpoints, and run
// returns nil on a clean stop.
func run(ctx context.Context, cfg *config.Config, cs kubernetes.Interface, ln net.Listener) error {
	m := metrics.New(nil)
	// The spool reports dropped batches, not lines, so spool_full counts batches.
	sp, err := spool.Open(cfg.SpoolDir, cfg.SpoolMaxBytes, func(batches int, _ int64) {
		m.AddDropped(metrics.DropSpoolFull, batches)
	})
	if err != nil {
		return fmt.Errorf("open spool: %w", err)
	}
	ck, err := checkpoint.Open(cfg.CheckpointDir)
	if err != nil {
		return fmt.Errorf("open checkpoints: %w", err)
	}
	client, err := newPushClient(cfg)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", m.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			klog.Errorf("metrics server: %v", err)
		}
	}()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	if cfg.InsecureSkipVerify {
		klog.Warning("insecureSkipVerify is set: the store route's server certificate is not verified")
	}
	// One pusher per spool: two Peek callers could see the same batch.
	pusher := push.New(cfg.StoreURL, cfg.TokenFile, client, sp, m)
	p := puller.New(cfg, cs, sp, ck, m)
	p.Notify = pusher.Notify

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pusher.Run(ctx) }()
	go func() {
		defer wg.Done()
		m.SetBufferBytes(sp.Bytes())
		t := time.NewTicker(bufferGaugeEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				m.SetBufferBytes(sp.Bytes())
			case <-ctx.Done():
				return
			}
		}
	}()
	klog.Infof("vk-log-puller started, metrics on %s", ln.Addr())
	err = p.Run(ctx)
	wg.Wait()
	if err == nil {
		klog.Info("vk-log-puller stopped")
	}
	return err
}
