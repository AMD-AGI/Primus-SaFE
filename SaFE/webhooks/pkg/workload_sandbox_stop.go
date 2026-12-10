/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// mutateSandboxStop settles the stop reason that the sandbox control plane writes on its Workload. An E2B kill
// writes the manual stop reason before it deletes the Workload; the user who stopped it is the sandbox's user,
// the Workload's own, taken from the Workload before the request, so the control plane cannot name anyone else.
// A stop reason recorded earlier is kept with its user, and any other reason names no user.
// oldWorkload is nil on create.
func mutateSandboxStop(oldWorkload, workload *v1.Workload) {
	if oldWorkload != nil {
		if reason := v1.GetAnnotation(oldWorkload, v1.WorkloadStopReasonAnnotation); reason != "" {
			v1.SetAnnotation(workload, v1.WorkloadStopReasonAnnotation, reason)
			setOrRemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation,
				v1.GetAnnotation(oldWorkload, v1.WorkloadStoppedByAnnotation))
			return
		}
	}
	if v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation) != commonworkload.StopReasonManual {
		v1.RemoveAnnotation(workload, v1.WorkloadStoppedByAnnotation)
		return
	}
	owner := workload
	if oldWorkload != nil {
		owner = oldWorkload
	}
	user := v1.GetUserName(owner)
	if user == "" {
		user = v1.GetUserId(owner)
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
