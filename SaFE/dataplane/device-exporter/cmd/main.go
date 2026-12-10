/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/collector"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/gpumem"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/sink"
)

func main() {
	port := flag.String("port", getEnvOrDefault("DEVICE_EXPORTER_PORT", defaultPort), "health/readiness port")
	bindInterval := flag.Int("binding-interval", getEnvOrDefaultInt("DEVICE_EXPORTER_BINDING_INTERVAL", 15), "pod-device snapshot interval in seconds")
	invInterval := flag.Int("inventory-interval", getEnvOrDefaultInt("DEVICE_EXPORTER_INVENTORY_INTERVAL", 60), "device inventory refresh interval in seconds")
	mountInterval := flag.Int("mount-interval", getEnvOrDefaultInt("DEVICE_EXPORTER_MOUNT_INTERVAL", 300), "mount snapshot interval in seconds")
	gpuMemInterval := flag.Int("gpu-memory-interval", getEnvOrDefaultInt("DEVICE_EXPORTER_GPU_MEMORY_INTERVAL", 15), "GPU memory per container interval in seconds")
	logLevel := flag.String("log-level", getEnvOrDefault("DEVICE_EXPORTER_LOG_LEVEL", "info"), "log level (debug, info, warn, error)")
	flag.Parse()

	setupLogging(*logLevel)

	cfg := collector.DefaultConfig()
	cfg.BindingInterval = intervalSeconds("binding-interval", *bindInterval, 15)
	cfg.InventoryInterval = intervalSeconds("inventory-interval", *invInterval, 60)
	cfg.MountInterval = intervalSeconds("mount-interval", *mountInterval, 300)
	cfg.GPUMemoryInterval = intervalSeconds("gpu-memory-interval", *gpuMemInterval, 15)

	nodeName := resolveNodeName()

	// Use the telemetry-gateway gRPC sink when an endpoint is configured;
	// otherwise log-only (useful for local/dry runs).
	var deviceSink sink.Sink = sink.LogSink{}
	gatewayEndpoint := os.Getenv("DEVICE_EXPORTER_GATEWAY_ENDPOINT")
	if gatewayEndpoint != "" {
		gs, err := sink.NewGRPCSink(gatewayEndpoint, nodeName, 15*time.Second)
		if err != nil {
			slog.Error("failed to create gRPC sink, falling back to log sink", "error", err)
		} else {
			defer gs.Close()
			deviceSink = gs
		}
	}

	c := collector.New(cfg, deviceSink)

	slog.Info("device-exporter starting",
		"node", c.NodeName(),
		"port", *port,
		"mode", cfg.Mode,
		"inventory_interval", cfg.InventoryInterval.String(),
		"binding_interval", cfg.BindingInterval.String(),
		"cri_endpoint", cfg.CRIEndpoint,
		"docker_socket", cfg.DockerSocket,
		"spur_plugin_enabled", cfg.SpurPluginEnabled,
		"spur_spool_dir", cfg.SpurSpoolDir,
		"dri_by_path", cfg.DriByPath,
		"gateway_endpoint", gatewayEndpoint,
		"use_nsenter", c.GetExecutor().IsNsenterEnabled(),
		"gpu_memory_enabled", c.GPUMemory() != nil,
		"gpu_memory_interval", cfg.GPUMemoryInterval.String(),
		"kfd_root", cfg.KFDRoot,
		"proc_root", cfg.ProcRoot,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := c.Start(ctx); err != nil {
			// Exit so the kubelet restarts the pod: the HTTP server would keep it ready while nothing is collected.
			slog.Error("collector stopped with error", "error", err)
			os.Exit(1)
		}
	}()

	mux := newMux(c.GPUMemory())

	server := &http.Server{
		Addr:         ":" + *port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigCh
		slog.Info("received shutdown signal", "signal", sig.String())
		cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	slog.Info("starting HTTP server", "addr", server.Addr)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
	slog.Info("device-exporter stopped")
}

// newMux serves the probes, and on /metrics the GPU memory per container when it is on (nothing otherwise).
func newMux(gpuMemory *gpumem.Store) *http.ServeMux {
	reg := prometheus.NewRegistry()
	if gpuMemory != nil {
		reg.MustRegister(gpuMemory)
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError}))
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Ready"))
	})
	return mux
}

func setupLogging(level string) {
	var logLevel slog.Level
	switch level {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}
	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	slog.SetDefault(slog.New(handler))
}

func resolveNodeName() string {
	if name := os.Getenv("NODE_NAME"); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil {
		return host
	}
	return "unknown"
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// defaultPort is the health port. 9402 is network-exporter's on the hosts where both run on the host network.
const defaultPort = "9403"

// intervalSeconds turns an interval flag into a duration. A ticker panics on an interval that is not positive, so
// such a value falls back to the default.
func intervalSeconds(name string, seconds, def int) time.Duration {
	if seconds <= 0 {
		slog.Warn("interval must be positive, using the default", "flag", name, "value", seconds, "default", def)
		seconds = def
	}
	return time.Duration(seconds) * time.Second
}

func getEnvOrDefaultInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
