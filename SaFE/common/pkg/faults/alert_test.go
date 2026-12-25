/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestAlertMonitorId(t *testing.T) {
	assert.Equal(t, "gpu-hang", RuleOfMonitorId(AlertMonitorId("gpu-hang")))
	for _, id := range []string{"501", "NotReady", ""} {
		assert.Empty(t, RuleOfMonitorId(id))
	}
	// The longest name a rule with a fault block may have makes a taint key that is not cut, so two rules never share one.
	key := GenerateTaintKey(AlertMonitorId(strings.Repeat("a", v1.MaxFaultRuleName)))
	assert.Len(t, key, 63)
	assert.True(t, strings.HasSuffix(key, strings.Repeat("a", v1.MaxFaultRuleName)))
}

func TestDetail(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC))
	f := &v1.Fault{Spec: v1.FaultSpec{Source: v1.FaultSourceAlert, NotIsolatedReason: v1.FaultStopped, StoppedBy: "admin", StoppedAt: &at},
		Status: v1.FaultStatus{Alerts: []v1.FaultAlert{{ID: "c1.aa", StartsAt: at}}, AlertCount: 1}}
	d := DecodeDetail(EncodeDetail(f))
	assert.Equal(t, "Stopped", d.NotIsolatedReason)
	assert.Equal(t, "admin", d.StoppedBy)
	assert.Equal(t, "c1.aa", d.Alerts[0].ID)
	assert.True(t, d.StoppedAt.Equal(&at))

	assert.Empty(t, EncodeDetail(&v1.Fault{Spec: v1.FaultSpec{MonitorId: "001"}}))
	assert.Equal(t, Detail{}, DecodeDetail(""))
	assert.Equal(t, Detail{}, DecodeDetail(`{"alertCount": "x"`))
}
