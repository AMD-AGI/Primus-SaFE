/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"google.golang.org/grpc"
	"k8s.io/klog/v2"

	shareddb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/db"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/devices"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/logs"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/logstore"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/migrations"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/pods"
	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/proto"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/topology"
)

// registerLogStore serves POST /api/v1/logs/store when it is configured. The
// offer to the line sinks goes through the logs handler's queue, which drops
// and counts when it is full, so it never delays the response.
func registerLogStore(router gin.IRouter, cfg LogsStoreConfig, logHandler *logs.Handler) {
	var offer logstore.OfferFunc
	if cfg.OfferToSinks && logHandler != nil {
		offer = logHandler.Offer
	}
	logstore.Register(router, cfg.options(), offer)
}

type Server struct {
	config     *Config
	pool       *shareddb.Pool
	cache      *cache.WorkloadCache
	pods       *pods.Watcher
	newPods    func(pods.Writer, pods.Index, pods.Options) (*pods.Watcher, error)
	httpServer *http.Server
	grpcServer *grpc.Server
	wg         sync.WaitGroup
}

func NewServer(cfg *Config) (*Server, error) {
	pool, err := shareddb.Open(shareddb.Config{
		DSN:          cfg.Database.DSN(),
		MaxOpenConns: cfg.Database.MaxOpenConns,
		MaxIdleConns: cfg.Database.MaxIdleConns,
	})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return newServer(cfg, pool), nil
}

func newServer(cfg *Config, pool *shareddb.Pool) *Server {
	wc := cache.NewWorkloadCache(pool.DB(), cfg.Cache.reconcileInterval(cfg.Pods.Enabled))
	wc.SetPollInterval(cfg.Cache.PollInterval)
	wc.EnableBindings(cfg.Cache.bindingConfig())
	wc.EnableNICBindings(cfg.Cache.nicBindingConfig())
	return &Server{
		config:  cfg,
		pool:    pool,
		cache:   wc,
		newPods: pods.NewInCluster,
	}
}

func (s *Server) Start(ctx context.Context) error {
	if err := migrations.Apply(ctx, s.pool.DB()); err != nil {
		return fmt.Errorf("migrate the robust database: %w", err)
	}

	// The Pod informer records SaFE's Pods and feeds the cache's pod index.
	if s.config.Pods.Enabled {
		w, err := s.newPods(pods.NewStore(s.pool.DB()), s.cache, s.config.Pods.options())
		if err != nil {
			return fmt.Errorf("start the Pod informer: %w", err)
		}
		s.pods = w
		s.cache.RefreshWhileUnsynced(w.Synced, cache.RefreshInterval)
	}

	// Start workload cache refresh
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.cache.Start(ctx)
	}()
	if s.pods != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.pods.Run(ctx)
		}()
		klog.Info("Pod informer enabled")
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	// Metrics remote write
	if s.config.Metrics.Enabled {
		mh := metrics.NewHandler(s.cache, s.config.Metrics.handlerOptions())
		r.POST("/api/v1/write", gin.WrapF(mh.HandleRemoteWrite))
		r.GET("/api/v1/metrics/stats", gin.WrapF(mh.HandleStats))
		klog.Info("Metrics handler enabled")
	}

	// Logs receiver
	var logHandler *logs.Handler
	if s.config.Logs.Enabled {
		logHandler = logs.NewHandler(s.cache, s.config.Logs.ForwardURL)
		logHandler.SetRulesURL(s.config.Logs.RulesURL)
		r.POST("/api/v1/logs", gin.WrapF(logHandler.HandleFluentbitLogs))
		r.GET("/api/v1/logs/stats", gin.WrapF(logHandler.HandleStats))
		klog.Info("Logs handler enabled")
	}
	registerLogStore(r, s.config.Logs.Store, logHandler)
	if logHandler != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			logHandler.Run(ctx)
		}()
	}

	// Cache debug endpoints
	r.GET("/api/v1/cache/stats", func(c *gin.Context) {
		stats := s.cache.Stats()
		fmt.Fprintf(c.Writer, "pod_workload: %d\npod_uid_workload: %d\naddress_workload: %d\nnode_device_workload: %d\nnode_workload: %d\njob_workload: %d\nambiguous_nodes: %d\n",
			stats["pod_workload"], stats["pod_uid_workload"], stats["address_workload"], stats["node_device_workload"], stats["node_workload"],
			stats["job_workload"], stats["ambiguous_nodes"])
	})
	r.GET("/metrics", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		cache.WriteBindingMetrics(c.Writer)
		s.cache.WriteCacheMetrics(c.Writer)
		if s.pods != nil {
			s.pods.WriteMetrics(c.Writer)
		}
	})

	// Health
	r.GET("/healthz", func(c *gin.Context) { c.String(200, "ok") })
	r.GET("/readyz", func(c *gin.Context) {
		if err := s.pool.Ping(); err != nil {
			c.String(http.StatusServiceUnavailable, "db not ready")
			return
		}
		c.String(200, "ready")
	})

	addr := fmt.Sprintf(":%d", s.config.Server.Port)
	s.httpServer = &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  s.config.Server.ReadTimeout,
		WriteTimeout: s.config.Server.WriteTimeout,
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		klog.Infof("telemetry-gateway listening on %s", addr)
		if err := s.httpServer.ListenAndServe(); err != http.ErrServerClosed {
			klog.Errorf("HTTP server error: %v", err)
		}
	}()

	// Device entity ingestion (device-exporter -> gRPC -> postgres).
	if s.config.Devices.Enabled {
		if err := s.startDeviceGRPC(); err != nil {
			return err
		}
	}

	// Topology (subject_relation) dependency-graph builder.
	if s.config.Topology.Enabled {
		tb := topology.NewBuilder(s.pool.DB(), s.config.Topology.Interval)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			tb.Start(ctx)
		}()
		klog.Info("Topology builder enabled")
	}

	return nil
}

// startDeviceGRPC launches the DeviceService gRPC server used by device-exporter
// to push device facts and workload_instance_device bindings.
func (s *Server) startDeviceGRPC() error {
	grpcAddr := fmt.Sprintf(":%d", s.config.Devices.Port)
	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("listen device gRPC %s: %w", grpcAddr, err)
	}

	s.grpcServer = grpc.NewServer()
	store := devices.NewStore(s.pool.DB())
	// When a push changes the bindings, rebuild the address->workload join map so metric attribution
	// follows without waiting for the periodic refresh; pushes close together share one rebuild.
	onBindingsChanged := s.cache.RequestAddressReload
	pb.RegisterDeviceServiceServer(s.grpcServer, devices.NewGRPCServer(store, onBindingsChanged))

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		klog.Infof("telemetry-gateway device gRPC listening on %s", grpcAddr)
		if err := s.grpcServer.Serve(lis); err != nil {
			klog.Errorf("device gRPC server error: %v", err)
		}
	}()
	return nil
}

func (s *Server) Stop() {
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.httpServer.Shutdown(ctx)
	}
	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
	}
	if s.pool != nil {
		s.pool.Close()
	}
	s.wg.Wait()
	klog.Info("telemetry-gateway stopped")
}
