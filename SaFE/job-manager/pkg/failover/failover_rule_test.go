/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package failover

import (
	"context"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// Failover knows the fault of a FaultRule by the checks in it, and starts once, however often the fault is written.
func TestAFaultOfARuleStartsFailoverOnce(t *testing.T) {
	r := &FailoverReconciler{failoverConfigs: commonutils.NewObjectManager()}
	addFailoverConfig(&corev1.ConfigMap{Data: map[string]string{"a": `{"id":"009"}`, "b": `{"id":"NotReady"}`}}, r.failoverConfigs)
	started := 0
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(r), "handleFaultEventImpl",
		func(*FailoverReconciler, context.Context, *v1.Fault, v1.RequestWorkQueue) { started++ })
	fault := func(source, id string, phase v1.FaultPhase, checks ...string) *v1.Fault {
		return &v1.Fault{Spec: v1.FaultSpec{Source: source, MonitorId: id, CheckIds: checks, Node: &v1.FaultNode{AdminName: "n1"}}, Status: v1.FaultStatus{Phase: phase}}
	}
	h := r.handleFaultEvent()
	for _, tc := range []struct {
		name     string
		old, new *v1.Fault
		want     int
	}{
		{"handled", fault("rule", "gpu-link-error", "", "009"), fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "009"), 1},
		{"written again", fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "009"), fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "009"), 0},
		{"a check joins", fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "010"), fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "010", "009"), 1},
		{"another check", fault("rule", "gpu-link-error", "", "010"), fault("rule", "gpu-link-error", v1.FaultPhaseSucceeded, "010"), 0},
		{"a node that is not ready", fault("rule", "NotReady", ""), fault("rule", "NotReady", v1.FaultPhaseSucceeded), 1},
		{"a fault of the ConfigMap, as before", fault("", "NotReady", v1.FaultPhaseSucceeded), fault("", "NotReady", v1.FaultPhaseSucceeded), 1},
	} {
		started = 0
		h.Update(context.Background(), event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}, nil)
		assert.Equal(t, started, tc.want, tc.name)
	}
}
