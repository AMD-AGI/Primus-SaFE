/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"testing"
)

func TestSuiteNames(t *testing.T) {
	if got := SuiteAddonTemplateName("dataplane", "victoriametrics", "1.0.0"); got != "dataplane-victoriametrics.1.0.0" {
		t.Fatalf("template name: got %q", got)
	}
	if got := SuiteAddonName("tw325", "dataplane", "victoriametrics"); got != "tw325.dataplane.victoriametrics" {
		t.Fatalf("addon name: got %q", got)
	}
	// Dashes in cluster and service names no longer make two Addons share a name.
	if SuiteAddonName("tw", "dp", "a-b") == SuiteAddonName("tw-a", "dp", "b") {
		t.Fatal("cluster tw with service a-b and cluster tw-a with service b give the same Addon")
	}
	if SuiteAddonName("c1", "one", "vm") == SuiteAddonName("c1", "two", "vm") {
		t.Fatal("two suites with the same service on one cluster give the same Addon")
	}
}

func TestSuiteServiceIsEnabled(t *testing.T) {
	if !(&SuiteService{}).IsEnabled() {
		t.Fatal("a service without enabled must be enabled")
	}
	disabled := false
	if (&SuiteService{Enabled: &disabled}).IsEnabled() {
		t.Fatal("enabled: false was ignored")
	}
}
