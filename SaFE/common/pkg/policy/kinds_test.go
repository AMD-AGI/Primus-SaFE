/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The CRD caps maxRuntime at one entry per runtime scope; a scope added without raising the
// kubebuilder MaxProperties marker would be refused by the API server.
func TestCRDMaxRuntimeHoldsEveryScope(t *testing.T) {
	crd, err := os.ReadFile("../../../charts/primus-safe/crds/amd.com_policies.yaml")
	require.NoError(t, err)
	m := regexp.MustCompile(`(?s)\n\s+maxRuntime:\n.*?\n\s+maxProperties: (\d+)\n`).FindSubmatch(crd)
	require.NotNil(t, m, "maxRuntime.maxProperties in the Policy CRD")
	limit, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)
	assert.Equal(t, len(RuntimeScopes()), limit)
}
