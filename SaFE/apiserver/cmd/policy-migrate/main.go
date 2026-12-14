/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Command policy-migrate moves the low utilization and idle time fields of workspaces, and their
// Qos maxRuntime with --max-runtime, into Policies bound by PolicyConfigs, and compares the
// decisions before and after. With --quota it moves the Qos of workspaces and the users' own
// ceilings instead; the Qos is no longer read once they are moved.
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
	maxRuntime := flag.Bool("max-runtime", false, "also move the Qos maxRuntime of workspaces")
	dropPersonal := flag.Bool("drop-personal-runtime", false,
		"also move the maxRuntime of workspaces where users have their own, dropping those")
	quota := flag.Bool("quota", false,
		"move the Qos resource and timeout ceilings, the users' own and the team totals, into tiers instead")
	flag.Parse()
	if *apply && (*dryRun || *compare) {
		fmt.Fprintln(os.Stderr, "--apply cannot be combined with --dry-run or --compare")
		os.Exit(2)
	}
	opts := migrate.Options{AttachClusterDefault: *attach, MaxRuntime: *maxRuntime, DropPersonalRuntime: *dropPersonal}
	if err := run(*apply, *compare, *quota, opts, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "policy-migrate:", err)
		os.Exit(1)
	}
}

func run(apply, compare, quota bool, opts migrate.Options, timeout time.Duration) error {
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
	if quota {
		return runQuota(ctx, c, apply, compare, opts.MaxRuntime)
	}
	if compare {
		diffs, err := migrate.Compare(ctx, c, opts.MaxRuntime)
		if err != nil {
			return err
		}
		migrate.WriteDifferences(os.Stdout, diffs)
		return nil
	}
	plan, err := migrate.NewPlan(ctx, c, opts)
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
	diffs, err := migrate.Compare(ctx, c, opts.MaxRuntime)
	if err != nil {
		return err
	}
	migrate.WriteDifferences(os.Stdout, diffs)
	return nil
}

// runQuota prints the Qos migration and the ceilings it changes, or applies it and prints the
// ceilings that differ after.
func runQuota(ctx context.Context, c client.Client, apply, compare, policyRuntime bool) error {
	if compare {
		diffs, err := migrate.CompareQuota(ctx, c, nil, policyRuntime)
		if err != nil {
			return err
		}
		migrate.WriteDifferences(os.Stdout, diffs)
		return nil
	}
	plan, err := migrate.NewQuotaPlan(ctx, c, nil)
	if err != nil {
		return err
	}
	if !apply {
		plan.Write(os.Stdout)
		diffs, err := migrate.CompareQuota(ctx, c, plan, policyRuntime)
		if err != nil {
			return err
		}
		migrate.WriteDifferences(os.Stdout, diffs)
		return nil
	}
	failures := plan.Apply(ctx, c)
	plan.Write(os.Stdout)
	if failures > 0 {
		return fmt.Errorf("%d workspaces failed", failures)
	}
	diffs, err := migrate.CompareQuota(ctx, c, nil, policyRuntime)
	if err != nil {
		return err
	}
	migrate.WriteDifferences(os.Stdout, diffs)
	return nil
}
