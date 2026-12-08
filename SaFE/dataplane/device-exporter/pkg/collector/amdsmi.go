/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// GetGPUStaticInfo returns per-GPU static facts (BDF, serial, model, vram) from
// `amd-smi static --json`.
func GetGPUStaticInfo(ctx context.Context, executor *CommandExecutor) ([]model.GPUInfo, error) {
	output, err := executor.Execute(ctx, "amd-smi", "static", "--json")
	if err != nil {
		return nil, fmt.Errorf("failed to execute amd-smi static: %w", err)
	}

	jsonStr := model.ExtractJSON(string(output))
	if jsonStr == "" {
		return nil, fmt.Errorf("no JSON array found in amd-smi static output")
	}

	var gpus []model.GPUInfo
	if err := json.Unmarshal([]byte(jsonStr), &gpus); err != nil {
		return nil, fmt.Errorf("failed to parse amd-smi static JSON: %w", err)
	}
	if gpus == nil {
		gpus = []model.GPUInfo{}
	}
	return gpus, nil
}
