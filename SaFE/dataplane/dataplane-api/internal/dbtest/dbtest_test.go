/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dbtest

import (
	"strings"
	"testing"
)

func TestOpenGivesEachTestAMigratedSchemaOfItsOwn(t *testing.T) {
	a, b := Open(t), Open(t)
	var sa, sb string
	if err := a.QueryRow(`SELECT current_schema()`).Scan(&sa); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRow(`SELECT current_schema()`).Scan(&sb); err != nil {
		t.Fatal(err)
	}
	if sa == sb || !strings.HasPrefix(sa, "dpapi_test_") {
		t.Errorf("schemas %q and %q", sa, sb)
	}
	var ok bool
	if err := a.QueryRow(`SELECT to_regclass('workload_instances') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		t.Errorf("workload_instances in %s: %v, %v", sa, ok, err)
	}
}

func TestWithSearchPathKeepsTheDSNForm(t *testing.T) {
	got, err := withSearchPath("postgres://u@h:5432/db?sslmode=disable", "s1")
	if err != nil || !strings.Contains(got, "search_path=s1") || !strings.HasPrefix(got, "postgres://") {
		t.Errorf("URL form = %q, %v", got, err)
	}
	if got, _ := withSearchPath("host=h dbname=db", "s1"); got != "host=h dbname=db search_path=s1" {
		t.Errorf("keyword form = %q", got)
	}
	if _, err := withSearchPath("postgres://u@h:bad/db", "s1"); err == nil {
		t.Error("an unparseable URL was accepted")
	}
}
