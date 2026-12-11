/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// mutateSandboxStop settles the stop reason that the sandbox control plane writes on its Workload, so that it can
// record a stop only as the user's own. An E2B kill writes the manual stop reason before it deletes the Workload;
// the user who stopped it is the sandbox's user, the Workload's own, taken from the Workload before the request,
// so the control plane cannot name anyone else. It is recorded by id, as the apiserver records a stop, and by name
// only when the Workload has no user id. Any other reason the control plane writes is dropped, so it cannot make a
// stop read as SaFE's, and so is one on create, which as the first reason recorded would be kept over a later stop
// by SaFE. A stop reason recorded earlier is kept with its user. oldWorkload is nil on create.
func mutateSandboxStop(oldWorkload, workload *v1.Workload) {
	if oldWorkload == nil {
		v1.RemoveAnnotation(workload, v1.WorkloadStopReasonAnnotation)
		v1.RemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation)
		return
	}
	if reason := v1.GetAnnotation(oldWorkload, v1.WorkloadStopReasonAnnotation); reason != "" {
		v1.SetAnnotation(workload, v1.WorkloadStopReasonAnnotation, reason)
		setOrRemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation,
			v1.GetAnnotation(oldWorkload, v1.WorkloadStoppedByAnnotation))
		return
	}
	if v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation) != commonworkload.StopReasonManual {
		v1.RemoveAnnotation(workload, v1.WorkloadStopReasonAnnotation)
		v1.RemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation)
		return
	}
	user := v1.GetUserId(oldWorkload)
	if user == "" {
		user = v1.GetUserName(oldWorkload)
	}
	setOrRemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation, user)
}

// setOrRemoveAnnotation sets the annotation, or removes it when the value is empty.
func setOrRemoveAnnotation(workload *v1.Workload, key, value string) {
	if value == "" {
		v1.RemoveAnnotation(workload, key)
		return
	}
	v1.SetAnnotation(workload, key, value)
}
