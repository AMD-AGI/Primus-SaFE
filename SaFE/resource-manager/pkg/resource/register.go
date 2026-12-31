/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

var (
	defaultWorkspaceOption = WorkspaceReconcilerOption{
		nodeWait: 30 * time.Second,
		// Long enough that a target busy with another node action, or a resource-manager
		// restart, does not cut a migration short; short enough that a node released for a
		// migration nobody can complete comes back into service the same day.
		migrateTimeout: v1.DefaultNodeMigrateTimeout,
	}
	defaultFaultOption = FaultReconcilerOption{
		maxRetryCount: 30,
		processWait:   1 * time.Second,
	}
)

// SetupControllers initializes and registers all resource controllers with the controller manager.
func SetupControllers(ctx context.Context, mgr manager.Manager) error {
	if err := SetupClusterController(mgr); err != nil {
		return fmt.Errorf("failed to set up cluster controller: %v", err)
	}
	if err := SetupClusterAdoptController(mgr); err != nil {
		return fmt.Errorf("failed to set up cluster adopt controller: %v", err)
	}
	if err := SetupNodeController(mgr); err != nil {
		return fmt.Errorf("failed to set up node controller: %v", err)
	}
	if err := SetupNodeK8sController(ctx, mgr); err != nil {
		return fmt.Errorf("failed to set up k8s-node controller: %v", err)
	}
	if err := SetupWorkspaceController(mgr, &defaultWorkspaceOption); err != nil {
		return fmt.Errorf("failed to set up workspace controller: %v", err)
	}
	if err := SetupWorkspaceRBACController(mgr); err != nil {
		return fmt.Errorf("failed to set up workspace rbac controller: %v", err)
	}
	if err := SetupFaultController(mgr, &defaultFaultOption); err != nil {
		return fmt.Errorf("failed to set up fault controller: %v", err)
	}
	if err := SetupAddonController(mgr); err != nil {
		return fmt.Errorf("failed to set up addon controller: %+v", err)
	}
	if err := SetupAddonTemplateController(mgr); err != nil {
		return fmt.Errorf("failed to set up addon controller: %+v", err)
	}
	if err := SetupAlertRuleController(mgr); err != nil {
		return err
	}
	if err := SetupFaultRuleController(mgr); err != nil {
		return err
	}
	if err := SetupAddonSuiteController(mgr); err != nil {
		return fmt.Errorf("failed to set up addon suite controller: %+v", err)
	}
	if err := SetupStorageClusterController(mgr); err != nil {
		return fmt.Errorf("failed to set up storage cluster controller: %v", err)
	}
	if err := SetupImageImportJobReconciler(mgr); err != nil {
		return fmt.Errorf("failed to set up image import job controller: %v", err)
	}
	if err := SetupSecretController(mgr); err != nil {
		return fmt.Errorf("failed to set up secret controller: %v", err)
	}
	if err := SetupModelController(mgr); err != nil {
		return fmt.Errorf("failed to set up model controller: %v", err)
	}
	if err := SetupGitHubWorkflowController(mgr); err != nil {
		return fmt.Errorf("failed to set up github workflow controller: %v", err)
	}

	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	discovery := robustclient.NewDiscovery(mgr.GetClient(), rc, 30*time.Second)
	discovery.Start(ctx)

	opensearch.InitRobustClient(rc)
	opensearch.InitDataplaneCaller(dataplaneclient.CallerResourceManager)

	if err := SetupDataplaneGrafanaController(mgr, rc); err != nil {
		return fmt.Errorf("failed to set up dataplane grafana controller: %v", err)
	}
	if err := SetupWorkloadRobustSyncer(mgr, rc); err != nil {
		return fmt.Errorf("failed to set up workload robust syncer: %v", err)
	}
	if err := SetupNodeRobustSyncer(mgr, rc); err != nil {
		return fmt.Errorf("failed to set up node robust syncer: %v", err)
	}
	// One informer per data-plane cluster on its GPUUtilization objects, on the client factory the
	// cluster controller keeps for it, shared by the usage collector and the statistics sync.
	clusterClients := commonutils.NewObjectManagerSingleton()
	gpuReader := gpuutilization.NewReader(gpuutilization.FromFactories(func(cluster string) (*commonclient.ClientFactory, error) {
		return commonutils.GetK8sClientFactory(clusterClients, cluster)
	}))
	var connectUsageStore func() workspaceUsageStore
	var connectStatsStore func() statsStore
	if commonconfig.IsDBEnable() {
		connectUsageStore = func() workspaceUsageStore {
			if db := dbclient.NewClient(); db != nil {
				return db
			}
			return nil
		}
		connectStatsStore = func() statsStore {
			if db := dbclient.NewClient(); db != nil {
				return db
			}
			return nil
		}
	}
	if err := SetupWorkspaceUsageCollector(mgr, rc, gpuReader, connectUsageStore); err != nil {
		return fmt.Errorf("failed to set up workspace usage collector: %v", err)
	}
	if err := SetupStatsSyncer(mgr, gpuReader, connectStatsStore); err != nil {
		return fmt.Errorf("failed to set up statistics sync: %v", err)
	}
	var connectAccessStore func() workspaceAccessStore
	if commonconfig.IsDBEnable() {
		connectAccessStore = func() workspaceAccessStore {
			if db := dbclient.NewClient(); db != nil {
				return db
			}
			return nil
		}
	}
	if err := SetupWorkspaceAccessCloser(mgr, connectAccessStore); err != nil {
		return fmt.Errorf("failed to set up workspace access closer: %v", err)
	}

	return nil
}
