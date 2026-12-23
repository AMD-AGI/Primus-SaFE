/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package github

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNewMetricsCollector checks construction without a store.
func TestNewMetricsCollector(t *testing.T) {
	c := NewMetricsCollector(nil)
	assert.NotNil(t, c)
}
