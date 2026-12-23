/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ops_job

import (
	"context"
	"fmt"
	"slices"

	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// credentialParams are the parameters of an ops job that hold a credential.
var credentialParams = []string{v1.ParameterModelApiKey, v1.ParameterJudgeApiKey}

// WithoutCredentials returns a copy of the parameters with the value of each credential redacted.
func WithoutCredentials(params []v1.Parameter) []v1.Parameter {
	result := slices.Clone(params)
	for i := range result {
		if slices.Contains(credentialParams, result[i].Name) && result[i].Value != "" {
			result[i].Value = "[REDACTED]"
		}
	}
	return result
}

// CleanupJobRelatedResource cleans up all resources related to a specific OpsJob.
// This function deletes all workloads and faults that are labeled with the given opsJobId.
func CleanupJobRelatedResource(ctx context.Context, cli client.Client, opsJobId string) error {
	labelSelector := labels.SelectorFromSet(map[string]string{v1.OpsJobIdLabel: opsJobId})

	workloadList := &v1.WorkloadList{}
	if err := cli.List(ctx, workloadList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		return err
	}
	for _, workload := range workloadList.Items {
		if err := cli.Delete(ctx, &workload); err != nil {
			klog.ErrorS(err, "failed to delete workload")
		}
	}

	faultList := &v1.FaultList{}
	if err := cli.List(ctx, faultList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		return err
	}
	for _, fault := range faultList.Items {
		if err := cli.Delete(ctx, &fault); err != nil {
			klog.ErrorS(err, "failed to delete fault")
		}
	}
	return nil
}

// GetRequiredParameter retrieves the specified parameter from the job and returns an error if not found
func GetRequiredParameter(job *v1.OpsJob, paramName string) (*v1.Parameter, error) {
	param := job.GetParameter(paramName)
	if param == nil {
		return nil, commonerrors.NewBadRequest(
			fmt.Sprintf("%s must be specified in the job.", paramName))
	}
	return param, nil
}
