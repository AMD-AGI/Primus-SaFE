/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadDriDevices builds a fake /dev/dri/by-path directory of symlinks and
// verifies BDF -> card/render path resolution.
func TestLoadDriDevices(t *testing.T) {
	byPath := t.TempDir()
	links := map[string]string{
		"pci-0000:c1:00.0-card":   "../card1",
		"pci-0000:c1:00.0-render": "../renderD129",
		"pci-0000:d1:00.0-card":   "../card2",
		"platform-something-card": "../card9", // ignored: not pci-BDF
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(byPath, name)); err != nil {
			t.Fatalf("symlink %s: %v", name, err)
		}
	}

	got := loadDriDevices(byPath)

	c1 := got["0000:c1:00.0"]
	if c1 == nil {
		t.Fatalf("missing 0000:c1:00.0 entry")
	}
	if c1.Card != "/dev/dri/card1" {
		t.Errorf("card path = %q, want /dev/dri/card1", c1.Card)
	}
	if c1.CardID != 1 {
		t.Errorf("card id = %d, want 1", c1.CardID)
	}
	if c1.Render != "/dev/dri/renderD129" {
		t.Errorf("render path = %q, want /dev/dri/renderD129", c1.Render)
	}

	if d1 := got["0000:d1:00.0"]; d1 == nil || d1.Card != "/dev/dri/card2" {
		t.Errorf("missing/incorrect 0000:d1:00.0 entry: %+v", d1)
	}

	if len(got) != 2 {
		t.Errorf("expected 2 pci devices, got %d", len(got))
	}
}
