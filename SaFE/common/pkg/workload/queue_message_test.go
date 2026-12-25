/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The name goes from a message as the scheduler writes it, and everything else stays.
func TestWithoutBlockerName(t *testing.T) {
	const reason = "In queue - insufficient resources"
	for message, want := range map[string]string{
		reason + BlockedByMessage(2, "train-1.a-x7k2p"):           reason + ". Blocked by earlier 2 workloads",
		reason + BlockedByMessage(12, "w") + ", and retried soon": reason + ". Blocked by earlier 12 workloads, and retried soon",
		reason: reason,
		"":     "",
	} {
		require.Equal(t, want, WithoutBlockerName(message))
	}
}
