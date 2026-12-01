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
	if got := SuiteAddonName("tw325", "victoriametrics"); got != "tw325-victoriametrics" {
		t.Fatalf("addon name: got %q", got)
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
