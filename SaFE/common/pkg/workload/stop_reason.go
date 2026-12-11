/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"context"

	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

// StopReasonManual is the stop reason recorded for a workload that a user stops or deletes.
const StopReasonManual = "manual"

// RecordManualStop records on a workload that a user stops that it was stopped by hand, and the id of that user, so
// that the removal of its pods can state both. A workload that has already ended was not stopped by the user, and
// gets nothing. The first reason recorded is kept, and the write is guarded by the resource version of the
// workload. An empty user id records the reason alone.
func RecordManualStop(ctx context.Context, cli client.Client, workload *v1.Workload, userId string) error {
	if workload.IsEnd() || v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation) != "" {
		return nil
	}
	annotations := map[string]string{v1.WorkloadStopReasonAnnotation: StopReasonManual}
	if userId != "" {
		annotations[v1.WorkloadStoppedByAnnotation] = userId
	}
	patch := map[string]any{"metadata": map[string]any{
		"resourceVersion": workload.ResourceVersion,
		"annotations":     annotations,
	}}
	return cli.Patch(ctx, workload, client.RawPatch(apitypes.MergePatchType, jsonutils.MarshalSilently(patch)))
}
