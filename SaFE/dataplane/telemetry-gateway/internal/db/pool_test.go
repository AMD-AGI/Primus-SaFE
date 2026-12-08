/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package db

import (
	"os"
	"testing"
)

func TestOpenFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	if _, err := Open(Config{DSN: "host=127.0.0.1 port=1 sslmode=disable"}); err == nil {
		t.Fatal("Open succeeded without a database")
	}
}

func TestOpenOwnsAndClosesThePool(t *testing.T) {
	dsn := os.Getenv("DATAPLANE_TEST_DSN")
	if dsn == "" {
		t.Skip("DATAPLANE_TEST_DSN not set; skipping database-backed test")
	}
	p, err := Open(Config{DSN: dsn, MaxOpenConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Owned() || p.Ping() != nil || p.Stats().MaxOpenConnections != 2 || p.DB() == nil {
		t.Errorf("pool owned=%v stats=%+v", p.Owned(), p.Stats())
	}
	p.Close()
	if p.Ping() == nil {
		t.Error("the pool still answers after Close")
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := Config{DSN: "host=localhost"}.withDefaults()
	if cfg.MaxOpenConns != 10 || cfg.MaxIdleConns != 3 {
		t.Fatalf("unexpected defaults: open=%d idle=%d", cfg.MaxOpenConns, cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime != defaultConnMaxLifetime {
		t.Fatalf("unexpected conn max lifetime: %v", cfg.ConnMaxLifetime)
	}
}

func TestAttachDoesNotOwnPool(t *testing.T) {
	p := Attach(nil)
	if p.Owned() {
		t.Fatal("attached pool must not be owned")
	}
	p.Close() // no-op
}

func TestOwnedPoolClose(t *testing.T) {
	p := &Pool{owned: true}
	p.Close() // nil sql is safe
}
