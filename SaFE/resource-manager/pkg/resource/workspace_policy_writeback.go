/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"

	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

// WorkspacePolicyWriteBack keeps the legacy low utilization and idle time fields of a workspace
// that has its own WorkloadPolicyConfig equal to what applies to it, so the workspace API reads
// the same values and a rollback keeps them. Scopes that cannot be expressed per scope are
// removed from the fields.
type WorkspacePolicyWriteBack struct {
	client.Client
}

// SetupWorkspacePolicyWriteBack registers the write-back with the manager.
func SetupWorkspacePolicyWriteBack(mgr manager.Manager) error {
	r := &WorkspacePolicyWriteBack{Client: mgr.GetClient()}
	return ctrlruntime.NewControllerManagedBy(mgr).
		Named("workspace-policy-writeback").
		For(&v1.Workspace{}).
		Watches(&v1.WorkloadPolicyConfig{}, handler.EnqueueRequestsFromMapFunc(configWorkspace)).
		Watches(&v1.WorkloadPolicy{}, handler.EnqueueRequestsFromMapFunc(r.policyWorkspaces)).
		Complete(r)
}

// configWorkspace maps a workspace config to its workspace.
func configWorkspace(_ context.Context, obj client.Object) []reconcile.Request {
	cfg, ok := obj.(*v1.WorkloadPolicyConfig)
	if !ok || cfg.Spec.Target.Kind != v1.WorkloadPolicyTargetWorkspace {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: cfg.Spec.Target.Name}}}
}

// policyWorkspaces maps a policy to the workspaces whose configs bind it.
func (r *WorkspacePolicyWriteBack) policyWorkspaces(ctx context.Context, obj client.Object) []reconcile.Request {
	configs := &v1.WorkloadPolicyConfigList{}
	if err := r.List(ctx, configs); err != nil {
		klog.ErrorS(err, "[policy-writeback] failed to list WorkloadPolicyConfigs", "policy", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range configs.Items {
		if configs.Items[i].References(obj.GetName()) {
			requests = append(requests, configWorkspace(ctx, &configs.Items[i])...)
		}
	}
	return requests
}

// Reconcile writes back the fields of one workspace.
func (r *WorkspacePolicyWriteBack) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		e, err := commonpolicy.Load(ctx, r.Client, req.Name)
		if err != nil {
			return err
		}
		if e.Source != commonpolicy.SourceWorkspace || !e.Workspace.GetDeletionTimestamp().IsZero() {
			return nil
		}
		ws := e.Workspace.DeepCopy()
		changed, conflicts := migrate.WriteBack(ws, e)
		if !changed {
			return nil
		}
		if err = r.Update(ctx, ws); err != nil {
			return err
		}
		klog.InfoS("[policy-writeback] wrote back the legacy fields", "workspace", ws.Name, "unexpressed", conflicts)
		return nil
	})
	if err != nil {
		metrics.WorkspacePolicyWriteBackFailuresTotal.Inc()
		klog.ErrorS(err, "[policy-writeback] failed to write back the legacy fields", "workspace", req.Name)
	}
	return ctrlruntime.Result{}, err
}
