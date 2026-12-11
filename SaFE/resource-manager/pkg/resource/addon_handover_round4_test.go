/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// The suite purges the data of a release only when the service's Addon owns it: it recorded the release, or its
// first install ran helm and failed. A release it refused to take over keeps its volume claims, as it keeps the
// release itself.
func TestSuitePurgesOnlyTheDataOfAReleaseTheAddonOwns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status v1.HelmRepositoryStatus
		purged []string
	}{
		{name: "recorded", status: v1.HelmRepositoryStatus{Version: 3, Status: v1.AddonDeployed},
			purged: []string{"c1/primus-safe-dataplane/postgres"}},
		{name: "its own failed first install", status: v1.HelmRepositoryStatus{Status: releaseInstallFailed},
			purged: []string{"c1/primus-safe-dataplane/postgres"}},
		{name: "not taken over", status: v1.HelmRepositoryStatus{Status: releaseNotTakenOver}},
		{name: "an install that never got to helm", status: v1.HelmRepositoryStatus{Description: "cluster unreachable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suite := testSuite("c1")
			suite.Annotations = map[string]string{v1.AddonSuitePurgeDataAnnotation: "c1/postgres"}
			st := newSuiteTest(t, suiteCluster("c1"), suite)
			st.installAll()
			st.setAddonStatus("c1.dataplane.postgres", func(a *v1.Addon) {
				status := tc.status
				a.Status.Phase = v1.AddonError
				a.Status.AddonSourceStatus.HelmRepositoryStatus = &status
			})
			require.NoError(t, st.r.Delete(context.Background(), st.suite()))
			for i := 0; i < 4; i++ {
				st.reconcile()
			}
			assert.Empty(t, st.addonNames())
			assert.Equal(t, tc.purged, st.prober.purged)
		})
	}
}

// A service whose Addon runs its release in another namespace than the suite names fails, and its Addon is left as
// it is, rather than pointed at the new values while its release stays in the old namespace; setting the namespace
// back clears the failure.
func TestSuiteFailsAServiceWhoseAddonRunsInAnotherNamespace(t *testing.T) {
	st := newSuiteTest(t, suiteCluster("c1"), testSuite("c1"))
	st.installAll()
	st.update(func(s *v1.AddonSuite) {
		s.Spec.Services[0].Namespace = "databases"
		s.Spec.Services[0].Values = "replicas: 2\n"
	})
	st.reconcile()
	status := serviceStatus(st.suite(), "c1", "postgres")
	require.NotNil(t, status)
	assert.Equal(t, v1.SuiteServiceFailed, status.Phase)
	assert.Equal(t, v1.SuiteServiceNamespaceMoved, status.Reason)
	assert.Contains(t, status.Message, "namespace "+v1.DefaultDataplaneNamespace+", not databases")
	h := st.addon("c1.dataplane.postgres").Spec.AddonSource.HelmRepository
	assert.Equal(t, v1.DefaultDataplaneNamespace, h.Namespace)
	assert.NotEqual(t, "replicas: 2\n", h.Values, "the Addon is not updated")

	st.update(func(s *v1.AddonSuite) { s.Spec.Services[0].Namespace = "" })
	st.installAll()
	assert.Equal(t, "replicas: 2\n", st.addon("c1.dataplane.postgres").Spec.AddonSource.HelmRepository.Values)
}

func TestSameHelmValues(t *testing.T) {
	parsed, err := parseHelmValues("replicas: 2\nimage:\n  tag: v1\n")
	require.NoError(t, err)
	deployed := map[string]interface{}{"image": map[string]interface{}{"tag": "v1"}, "replicas": float64(2)}
	assert.True(t, sameHelmValues(deployed, parsed), "a number read back by helm equals the one parsed from YAML")
	assert.False(t, sameHelmValues(map[string]interface{}{"replicas": 3}, parsed))
	empty, err := parseHelmValues("")
	require.NoError(t, err)
	assert.True(t, sameHelmValues(nil, empty), "no values are empty values")
	assert.False(t, sameHelmValues(nil, parsed))
	assert.False(t, sameHelmValues(map[string]interface{}{"bad": func() {}}, parsed), "values that do not encode differ")
}
