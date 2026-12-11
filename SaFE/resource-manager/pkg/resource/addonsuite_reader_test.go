/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The suite is read from the API server, not from the cache: one the API server no longer has is not reconciled,
// whatever the cache still holds.
func TestSuiteReconcileReadsTheSuiteFromTheAPIServer(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	scheme, err := genMockScheme()
	require.NoError(t, err)
	st.r.apiReader = ctrlfake.NewClientBuilder().WithScheme(scheme).Build()

	res, err := st.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "dataplane"}})
	require.NoError(t, err, "a suite the API server does not have is not found, which is not an error")
	require.Zero(t, res)
	require.Empty(t, st.suite().Status.Clusters, "the suite the cache still holds is left alone")
	require.Empty(t, st.addonNames())
}
