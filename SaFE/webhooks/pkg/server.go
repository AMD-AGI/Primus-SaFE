/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/klogr"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonklog "github.com/AMD-AIG-AIMA/SAFE/common/pkg/klog"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/netutil"
)

var scheme = runtime.NewScheme()

// init initializes the runtime scheme with required API types.
func init() {
	utilruntime.Must(clientscheme.AddToScheme(scheme))
	utilruntime.Must(v1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// Server represents the webhook server managing admission webhooks.
type Server struct {
	opts        *Options
	ctrlManager manager.Manager
	isInited    bool
}

// NewServer creates a new Server instance.
func NewServer() (*Server, error) {
	s := &Server{
		opts: &Options{},
	}
	if err := s.init(); err != nil {
		return nil, err
	}
	return s, nil
}

// init performs server initialization including flags, logs, config, and webhooks setup.
func (s *Server) init() error {
	var err error
	if err = s.opts.InitFlags(); err != nil {
		klog.ErrorS(err, "failed to initialize flags")
		return err
	}
	if err = s.initLogs(); err != nil {
		klog.ErrorS(err, "failed to initialize logs")
		return err
	}
	if err = s.initConfig(); err != nil {
		klog.ErrorS(err, "failed to initialize config")
		return err
	}
	if err = s.newCtrlManager(); err != nil {
		klog.ErrorS(err, "failed to initialize controller manager")
		return err
	}
	setUpWebhooks(s.ctrlManager, s.ctrlManager.GetWebhookServer())
	s.isInited = true
	return nil
}

// Start starts the server and begins processing requests.
func (s *Server) Start() {
	if !s.isInited {
		klog.Errorf("Please init webhooks server first")
		return
	}
	ctx := ctrlruntime.SetupSignalHandler()
	klog.Infof("start webhooks server")

	go func() {
		if err := s.ctrlManager.Start(ctx); err != nil {
			klog.ErrorS(err, "failed to start webhooks server")
			os.Exit(-1)
		}
	}()

	if !s.ctrlManager.GetCache().WaitForCacheSync(ctx) {
		klog.Errorf("failed to WaitForCacheSync")
		os.Exit(-1)
	}
	<-ctx.Done()
	s.Stop()
}

// Stop gracefully stops the server.
func (s *Server) Stop() {
	klog.Infof("webhooks server stopped")
	klog.Flush()
}

// initLogs initializes logging configuration and sets up the controller runtime logger.
func (s *Server) initLogs() error {
	if err := commonklog.Init(s.opts.LogfilePath, s.opts.LogFileSize); err != nil {
		return err
	}
	ctrlruntime.SetLogger(klogr.NewWithOptions())
	return nil
}

// initConfig loads and validates the server configuration from the specified file path.
func (s *Server) initConfig() error {
	fullPath, err := filepath.Abs(s.opts.Config)
	if err != nil {
		return err
	}
	if err = commonconfig.LoadConfig(fullPath); err != nil {
		return fmt.Errorf("config path: %s, err: %v", fullPath, err)
	}
	// The node predicates live in the apis package, which cannot read configuration itself.
	// Without this the deployment's freshness bound is loaded and then ignored.
	v1.SetExternalObservationMaxAge(commonconfig.GetExternalObservationMaxAge())
	return nil
}

// newCtrlManager creates and configures the controller manager with webhook server and health checks.
func (s *Server) newCtrlManager() error {
	cfg, err := commonclient.GetRestConfigInCluster()
	if err != nil {
		return err
	}
	localIp, err := netutil.GetLocalIp()
	if err != nil {
		return fmt.Errorf("failed to get localip, %s", err.Error())
	}
	if commonconfig.GetServerPort() <= 0 {
		return fmt.Errorf("the server port is not defined")
	}
	healthProbeAddress := ""
	if commonconfig.IsHealthCheckEnabled() {
		if commonconfig.GetHealthCheckPort() <= 0 {
			return fmt.Errorf("the healthcheck port is not defined")
		}
		healthProbeAddress = fmt.Sprintf("%s:%d", localIp, commonconfig.GetHealthCheckPort())
	}
	metricsBindAddress := "0"
	if commonconfig.IsMetricsEnabled() {
		metricsBindAddress = fmt.Sprintf("%s:%d", localIp, commonconfig.GetMetricsPort())
	}
	opts := manager.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsBindAddress,
		},
		LeaderElection:             commonconfig.IsLeaderElectionEnable(),
		LeaderElectionResourceLock: resourcelock.LeasesResourceLock,
		LeaderElectionNamespace:    common.PrimusSafeNamespace,
		LeaderElectionID:           "primus-safe-webhooks",
		HealthProbeBindAddress:     healthProbeAddress,
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:     localIp,
			Port:     commonconfig.GetServerPort(),
			CertDir:  s.opts.CertDir,
			KeyName:  os.Getenv("KEY_NAME"),
			CertName: os.Getenv("CERT_NAME"),
		}),
	}
	s.ctrlManager, err = manager.New(cfg, opts)
	if err != nil {
		return err
	}
	if commonconfig.IsHealthCheckEnabled() {
		if err = s.ctrlManager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
			return fmt.Errorf("failed to set up health check: %v", err)
		}
		if err = s.ctrlManager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
			return fmt.Errorf("failed to set up ready check: %v", err)
		}
	}
	return nil
}

// setUpWebhooks registers all admission webhooks with the webhook server.
func setUpWebhooks(mgr manager.Manager, server webhook.Server) {
	decoder := admission.NewDecoder(mgr.GetScheme())
	AddClusterWebhook(mgr, &server, decoder)
	AddNodeWebhook(mgr, &server, decoder)
	AddNodeFlavorWebhook(mgr, &server, decoder)
	AddStorageClusterWebhook(mgr, &server, decoder)
	AddFaultWebhook(mgr, &server, decoder)
	AddWorkspaceWebhook(mgr, &server, decoder)
	AddWorkloadWebhook(mgr, &server, decoder)
	AddResourceTemplateWebhook(mgr, &server, decoder)
	AddAddOnTemplateWebhook(mgr, &server, decoder)
	AddAddonSuiteWebhook(mgr, &server, decoder)
	AddAlertWebhooks(mgr, &server, decoder)
	AddAddonWebhook(mgr, &server, decoder)
	AddOpsJobWebhook(mgr, &server, decoder)
	AddUserWebhook(mgr, &server, decoder)
	AddRoleWebhook(mgr, &server, decoder)
	AddPolicyWebhook(mgr, &server, decoder)
}
