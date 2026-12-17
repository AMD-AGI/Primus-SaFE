/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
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

// When the status written after an upgrade was applied on c1 is lost, the next reconcile still sees c1 ready at the
// old version. The Addon's recorded release says it is being upgraded, so c1 is not taken for ready and the upgrade
// does not go on to c2.
func TestSuiteDoesNotTakeAnUpgradeWhoseStatusWasLostForReady(t *testing.T) {
	suite := testSuite("c1", "c2")
	suite.Spec.Rollout = &v1.SuiteRollout{Order: []string{"c1", "c2"}}
	st := newSuiteTest(t, suiteCluster("c1"), suiteCluster("c2"), suite)
	st.installAll()
	st.update(func(s *v1.AddonSuite) { s.Spec.Services[1].Chart.Version = "1.1.0" })

	fresh := st.r.Client
	failed := false
	st.r.Client = interceptor.NewClient(fresh.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch,
			opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*v1.AddonSuite); ok && !failed {
				failed = true
				return errors.New("the apiserver is unavailable")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	_, err := st.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "dataplane"}})
	require.Error(t, err)
	require.True(t, failed)
	st.r.Client = fresh
	require.Equal(t, "dataplane-victoriametrics.1.1.0", st.addon("c1.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name,
		"the upgrade was applied on c1")
	require.Equal(t, v1.SuiteServiceReady, serviceStatus(st.suite(), "c1", "victoriametrics").Phase, "the status says otherwise")

	st.reconcile()
	vm := serviceStatus(st.suite(), "c1", "victoriametrics")
	assert.Equal(t, v1.SuiteServiceInstalling, vm.Phase, "the upgrade on c1 was taken for ready: %+v", vm)
	assert.Equal(t, "dataplane-victoriametrics.1.0.0", st.addon("c2.dataplane.victoriametrics").Spec.AddonSource.HelmRepository.Template.Name,
		"the upgrade went on to c2 before c1 was done")
}
