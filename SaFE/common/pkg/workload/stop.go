/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
)

// stopKinds maps a stop reason SaFE records on a workload to the kind dataplane-api reports for it.
// A reason not listed is its own kind.
var stopKinds = map[string]string{
	"manual":          dataplaneclient.StopManual,
	"timeout":         dataplaneclient.StopTimeout,
	"low_utilization": dataplaneclient.StopLowUtilization,
	"owner_cascade":   dataplaneclient.StopOwnerEnded,
	"unspecified":     dataplaneclient.StopUnspecified,
}

// platformStopKinds are the kinds SaFE decides by itself; their actor is the platform.
var platformStopKinds = map[string]bool{
	dataplaneclient.StopTimeout:        true,
	dataplaneclient.StopLowUtilization: true,
	dataplaneclient.StopOwnerEnded:     true,
	dataplaneclient.StopUnspecified:    true,
}

// StopFromWorkload returns the stop of a workload as its own record tells it, for a workload whose
// pods carry no stop event. It reads the stop-reason and stopped-by annotations and the AdminStopped
// condition of a live Workload.
func StopFromWorkload(workload *v1.Workload) *dataplaneclient.Stop {
	if workload == nil {
		return nil
	}
	var endTime *time.Time
	if workload.Status.EndTime != nil {
		endTime = &workload.Status.EndTime.Time
	}
	return StopFromRecord(v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation),
		v1.GetAnnotation(workload, v1.WorkloadStoppedByAnnotation), workload.Status.Conditions, endTime)
}

// StopFromRecord returns the stop of a workload from its stored stop reason, the user who stopped it,
// its conditions and its end time. Kind comes from the stop reason, or is unspecified when only an
// AdminStopped condition says it was stopped. Actor is user:<user id> for a manual stop with a known
// user, platform for the stops SaFE decides, empty otherwise. Time and Message are the AdminStopped
// condition's; Time falls back to the end time. It returns nil when nothing says the workload was stopped.
func StopFromRecord(stopReason, stoppedBy string, conditions []metav1.Condition, endTime *time.Time) *dataplaneclient.Stop {
	cond := meta.FindStatusCondition(conditions, string(v1.AdminStopped))
	if cond != nil && cond.Status != metav1.ConditionTrue {
		cond = nil
	}
	if stopReason == "" && cond == nil {
		return nil
	}
	stop := &dataplaneclient.Stop{Kind: dataplaneclient.StopUnspecified}
	if stopReason != "" {
		stop.Kind = stopReason
		if kind, ok := stopKinds[stopReason]; ok {
			stop.Kind = kind
		}
	}
	switch {
	case stop.Kind == dataplaneclient.StopManual && stoppedBy != "":
		stop.Actor = "user:" + stoppedBy
	case stopReason != "" && platformStopKinds[stop.Kind]:
		stop.Actor = "platform"
	}
	if cond != nil {
		stop.Message = cond.Message
		if !cond.LastTransitionTime.IsZero() {
			t := cond.LastTransitionTime.UTC()
			stop.Time = &t
		}
	}
	if stop.Time == nil && endTime != nil && !endTime.IsZero() {
		t := endTime.UTC()
		stop.Time = &t
	}
	return stop
}
