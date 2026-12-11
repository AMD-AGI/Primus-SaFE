/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Command policy-migrate moves the low utilization and idle time fields of workspaces, their
// Qos maxRuntime once workload.policy_max_runtime_enable is on, and with --quota their resource
// ceilings and team totals, into Policies bound by PolicyConfigs, and compares the decisions
// before and after.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

func main() {
	apply := flag.Bool("apply", false, "create the policies and configs")
	dryRun := flag.Bool("dry-run", false, "print what --apply would do (the default)")
	compare := flag.Bool("compare", false, "print the workload kinds the legacy fields and the policies decide differently")
	attach := flag.Bool("attach-cluster-default", false,
		"also bind the cluster config's allOf.default in the workspace configs the migration made")
	timeout := flag.Duration("timeout", 5*time.Minute, "give up after this long")
	config := flag.String("config", "/opt/primus-safe/apiserver/config/config.yaml",
		"the apiserver config; workload.policy_max_runtime_enable in it moves the Qos maxRuntime too")
	maxRuntime := flag.String("max-runtime", "", "true or false: overrides workload.policy_max_runtime_enable of --config")
	dropPersonal := flag.Bool("drop-personal-runtime", false,
		"also move the maxRuntime of workspaces where users have their own, dropping those")
	quota := flag.Bool("quota", false,
		"phase b: also move the Qos resource ceilings and team totals and the users' own resource ceilings")
	flag.Parse()
	if *apply && (*dryRun || *compare) {
		fmt.Fprintln(os.Stderr, "--apply cannot be combined with --dry-run or --compare")
		os.Exit(2)
	}
	moveRuntime, err := maxRuntimeEnabled(*config, *maxRuntime)
	if err != nil {
		fmt.Fprintln(os.Stderr, "policy-migrate:", err)
		os.Exit(2)
	}
	opts := migrate.Options{AttachClusterDefault: *attach, MaxRuntime: moveRuntime, DropPersonalRuntime: *dropPersonal,
		Quota: *quota}
	if err := run(*apply, *compare, opts, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "policy-migrate:", err)
		os.Exit(1)
	}
}

// maxRuntimeEnabled loads the config file when it exists, which also tells whether the teams the
// identity service records are in use, and returns workload.policy_max_runtime_enable from it
// unless the flag value overrides it.
func maxRuntimeEnabled(path, override string) (bool, error) {
	if override != "" && override != "true" && override != "false" {
		return false, fmt.Errorf("--max-runtime must be true or false, got %q", override)
	}
	loaded := false
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		if err = commonconfig.LoadConfig(path); err != nil {
			return false, fmt.Errorf("config %s: %v", path, err)
		}
		loaded = true
	}
	if override != "" {
		return override == "true", nil
	}
	return loaded && commonconfig.IsWorkloadPolicyMaxRuntimeEnable(), nil
}

func run(apply, compare bool, opts migrate.Options, timeout time.Duration) error {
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
		diffs, err := migrate.Compare(ctx, c, opts.MaxRuntime, opts.Quota)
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
	diffs, err := migrate.Compare(ctx, c, opts.MaxRuntime, opts.Quota)
	if err != nil {
		return err
	}
	migrate.WriteDifferences(os.Stdout, diffs)
	return nil
}
