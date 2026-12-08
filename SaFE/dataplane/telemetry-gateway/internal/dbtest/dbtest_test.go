/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dbtest

import "testing"

func TestWithSearchPath(t *testing.T) {
	for dsn, want := range map[string]string{
		"host=db user=u sslmode=disable":         "host=db user=u sslmode=disable search_path=s1",
		"postgres://u@db:5432/d?sslmode=disable": "postgres://u@db:5432/d?search_path=s1&sslmode=disable",
	} {
		if got, err := withSearchPath(dsn, "s1"); err != nil || got != want {
			t.Errorf("withSearchPath(%q) = %q, %v; want %q", dsn, got, err, want)
		}
	}
	if _, err := withSearchPath("postgres://u@db:bad-port/d", "s1"); err == nil {
		t.Error("a malformed URL was accepted")
	}
}

func TestOpenGivesAMigratedSchemaOfItsOwn(t *testing.T) {
	a, b := Open(t), Open(t)
	if _, err := a.Exec(`INSERT INTO nodes (node_name) VALUES ('only-in-a')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows seen from another test's schema: %d, %v", n, err)
	}
}
