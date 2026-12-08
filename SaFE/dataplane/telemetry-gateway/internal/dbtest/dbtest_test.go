/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dbtest

import "testing"

func TestWithParams(t *testing.T) {
	for _, c := range []struct{ dsn, user, want string }{
		{"host=db user=u sslmode=disable", "", "host=db user=u sslmode=disable search_path=s1"},
		{"host=db user=u sslmode=disable", "owner", "host=db user=u sslmode=disable user=owner search_path=s1"},
		{"postgres://u@db:5432/d?sslmode=disable", "", "postgres://u@db:5432/d?search_path=s1&sslmode=disable"},
		{"postgres://u@db:5432/d?sslmode=disable", "owner", "postgres://owner@db:5432/d?search_path=s1&sslmode=disable"},
	} {
		if got, err := withParams(c.dsn, "s1", c.user); err != nil || got != c.want {
			t.Errorf("withParams(%q, %q) = %q, %v; want %q", c.dsn, c.user, got, err, c.want)
		}
	}
	if _, err := withParams("postgres://u@db:bad-port/d", "s1", ""); err == nil {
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
