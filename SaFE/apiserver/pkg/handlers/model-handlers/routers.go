/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model_handlers

import (
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/middleware"
	"github.com/gin-gonic/gin"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// InitInferenceRouters initializes and registers all model, dataset, evaluation and training API routes with the Gin engine.
// It sets up authenticated routes requiring authorization and preprocessing.
// Write operations are audited with appropriate resourceTypes.
func InitInferenceRouters(e *gin.Engine, h *Handler) {
	// Model API requires authentication and preprocessing.
	group := e.Group(common.PrimusRouterCustomRootPath, middleware.Authorize(), middleware.Preprocess())
	// For the routes that answer about the workloads of every user.
	others := middleware.RequireOthersWorkloads()
	{
		// Model management with audit
		group.POST("playground/models", middleware.Audit("model"), h.CreateModel)
		group.PATCH("playground/models/:id", middleware.Audit("model"), h.PatchModel)
		group.DELETE("playground/models/:id", middleware.Audit("model"), h.DeleteModel)
		group.POST("playground/models/:id/retry", middleware.Audit("model", "retry"), h.RetryModel)
		group.GET("playground/models", h.ListModels)
		group.GET("playground/models/:id", h.GetModel)
		group.GET("playground/models/:id/workloads", others, h.GetModelWorkloads)
		group.GET("playground/models/:id/workload-config", h.GetWorkloadConfig)
		group.GET("playground/models/:id/sft-config", h.GetSftConfig)

		// Dataset routes (only registered if S3 is enabled)
		if h.IsDatasetEnabled() {
			group.POST("datasets", middleware.Audit("dataset"), h.CreateDataset)
			group.POST("datasets/import-hf", middleware.Audit("dataset", "import"), h.ImportDatasetFromHF)
			group.DELETE("datasets/:id", middleware.Audit("dataset"), h.DeleteDataset)
			group.GET("datasets/types", h.ListDatasetTypes)
			group.GET("datasets", h.ListDatasets)
			group.GET("datasets/:id", h.GetDataset)
			group.GET("datasets/:id/files/*path", h.GetDatasetFile)
		}

		// Evaluation routes
		// Note: Benchmark datasets are now in the dataset table, use GET /datasets?datasetType=evaluation
		// Note: Create evaluation task via OpsJob API: POST /api/v1/opsjobs with type=evaluation
		group.GET("evaluations/available-services", h.ListAvailableEvalServices) // List models/services for evaluation
		group.GET("evaluations/tasks", others, h.ListEvaluationTasks)            // List evaluation tasks
		group.GET("evaluations/tasks/:id", others, h.GetEvaluationTask)          // Get task details
		group.DELETE("evaluations/tasks/:id", others, h.DeleteEvaluationTask)    // Delete/cancel task
		group.POST("evaluations/tasks/:id/stop", others, h.StopEvaluationTask)   // Stop running task
		group.GET("evaluations/tasks/:id/report", others, h.GetEvaluationReport) // Get evaluation report

		// SFT Training routes (List/Get/Stop/Delete reuse Training page)
		group.POST("sft/jobs", middleware.Audit("sft"), h.CreateSftJob)

		// RL Training routes (verl GRPO/PPO via RayJob)
		group.GET("playground/models/:id/rl-config", h.GetRlConfig)
		group.POST("rl/jobs", middleware.Audit("rl"), h.CreateRlJob)

		// PostTrain routes
		group.GET("posttrain/runs", others, h.ListPosttrainRuns)
		group.GET("posttrain/runs/:id", others, h.GetPosttrainRun)
		group.GET("posttrain/runs/:id/metrics", others, h.GetPosttrainRunMetrics)
		group.DELETE("posttrain/runs/:id", others, middleware.Audit("posttrain"), h.DeletePosttrainRun)
	}
}
