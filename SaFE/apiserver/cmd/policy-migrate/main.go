/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Command policy-migrate moves the low utilization and idle time fields of workspaces into
// WorkloadPolicies bound by WorkloadPolicyConfigs, and compares the decisions before and after.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

func main() {
	apply := flag.Bool("apply", false, "create the policies and configs")
	dryRun := flag.Bool("dry-run", false, "print what --apply would do (the default)")
	compare := flag.Bool("compare", false, "print the workload kinds the legacy fields and the policies decide differently")
	attach := flag.Bool("attach-cluster-default", false,
		"also bind the cluster config's allOf.default in the workspace configs the migration made")
	timeout := flag.Duration("timeout", 5*time.Minute, "give up after this long")
	flag.Parse()
	if *apply && (*dryRun || *compare) {
		fmt.Fprintln(os.Stderr, "--apply cannot be combined with --dry-run or --compare")
		os.Exit(2)
	}
	if err := run(*apply, *compare, *attach, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "policy-migrate:", err)
		os.Exit(1)
	}
}

func run(apply, compare, attach bool, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	if compare {
		diffs, err := migrate.Compare(ctx, c)
		if err != nil {
			return err
		}
		migrate.WriteDifferences(os.Stdout, diffs)
		return nil
	}
	plan, err := migrate.NewPlan(ctx, c, migrate.Options{AttachClusterDefault: attach})
	if err != nil {
		return err
	}
	if !apply {
		plan.Write(os.Stdout)
		return nil
	}
	failures := plan.Apply(ctx, c)
	plan.Write(os.Stdout)
	if failures > 0 {
		return fmt.Errorf("%d workspaces failed", failures)
	}
	diffs, err := migrate.Compare(ctx, c)
	if err != nil {
		return err
	}
	migrate.WriteDifferences(os.Stdout, diffs)
	return nil
}
