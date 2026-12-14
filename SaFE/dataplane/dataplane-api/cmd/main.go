/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg"
	"k8s.io/klog/v2"
)

var (
	configPath = flag.String("config", "/etc/dataplane-api/config.yaml", "Path to config file")
	version    = flag.Bool("version", false, "Print version and exit")
)

func main() {
	klog.InitFlags(nil)
	flag.Parse()

	if *version {
		fmt.Println("dataplane-api version " + pkg.Version)
		os.Exit(0)
	}

	cfg, err := pkg.LoadConfig(*configPath)
	if err != nil {
		klog.Fatalf("Failed to load config: %v", err)
	}

	server, err := pkg.NewServer(cfg)
	if err != nil {
		klog.Fatalf("Failed to create server: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := server.Start(ctx); err != nil {
		klog.Fatalf("Failed to start server: %v", err)
	}

	klog.Infof("dataplane-api started (version=%s, port=%d)", pkg.Version, cfg.Server.Port)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh

	klog.Infof("Received signal %v, shutting down...", sig)
	server.Stop()
	cancel()
}
