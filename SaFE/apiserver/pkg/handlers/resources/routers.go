/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/middleware"
	"github.com/gin-gonic/gin"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

// InitCustomRouters initializes and registers all custom API routes with the Gin engine.
// Write operations have audit middleware added individually for clarity.
func InitCustomRouters(e *gin.Engine, h *Handler) {
	authGroup := e.Group(common.PrimusRouterCustomRootPath, middleware.Authorize(), middleware.Preprocess())
	{
		// ==================== Workloads ====================
		workloads := authGroup.Group("/workloads")
		{
			workloads.POST("", middleware.Audit("workload"), h.CreateWorkload)
			workloads.POST("/delete", middleware.Audit("workload", "delete"), h.DeleteWorkloads)
			workloads.POST("/stop", middleware.Audit("workload", "stop"), h.StopWorkloads)
			workloads.POST(fmt.Sprintf("/:%s/stop", common.Name), middleware.Audit("workload", "stop"), h.StopWorkload)
			workloads.POST(fmt.Sprintf("/:%s/resume", common.Name), middleware.Audit("workload", "resume"), h.ResumeWorkload)
			workloads.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("workload"), h.DeleteWorkload)
			workloads.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("workload"), h.PatchWorkload)
			workloads.GET("", h.ListWorkload)
			workloads.GET(fmt.Sprintf("/:%s", common.Name), h.GetWorkload)
			workloads.GET(fmt.Sprintf("/:%s/pending-reason", common.Name), h.GetWorkloadPendingReason)
			workloads.GET(fmt.Sprintf("/:%s/service", common.Name), h.GetWorkloadService)
			workloads.GET(fmt.Sprintf("/:%s/pods/:%s/logs", common.Name, common.PodId), h.GetWorkloadPodLog)
			workloads.GET(fmt.Sprintf("/:%s/pods/:%s/containers", common.Name, common.PodId), h.GetWorkloadPodContainers)

			// POST but read-only (log query uses POST for complex body)
			workloads.POST(fmt.Sprintf("/:%s/logs", common.Name), h.GetWorkloadLog)
			workloads.POST(fmt.Sprintf("/:%s/logs/:%s/context", common.Name, view.DocId), h.GetWorkloadLogContext)
			workloads.POST(fmt.Sprintf("/:%s/logs/download", common.Name), h.DownloadWorkloadLog)
			workloads.POST(fmt.Sprintf("/:%s/events", common.Name), h.GetWorkloadEvent)
			workloads.POST(fmt.Sprintf("/:%s/arclogs", common.Name), h.GetCICDArcLog)
		}

		// ==================== Secrets ====================
		secrets := authGroup.Group("/secrets")
		{
			// The body's params are the secret's values, under names of the user's choice for a general secret.
			secrets.POST("", middleware.AuditRedacting("secret", "", "params"), h.CreateSecret)
			secrets.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("secret"), h.DeleteSecret)
			secrets.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.AuditRedacting("secret", "", "params"), h.PatchSecret)
			secrets.GET("", h.ListSecret)
			secrets.GET(fmt.Sprintf("/:%s", common.Name), h.GetSecret)
		}

		// ==================== Faults ====================
		faults := authGroup.Group("/faults")
		{
			faults.POST(fmt.Sprintf("/:%s/stop", common.Name), middleware.Audit("fault", "stop"), h.StopFault)
			faults.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("fault"), h.DeleteFault)
			faults.GET("", h.ListFault)
			faults.GET("/summary", h.SummarizeFault)
			faults.GET(fmt.Sprintf("/:%s", common.Name), h.GetFault)
		}

		// ==================== Node Templates ====================
		nodeTemplates := authGroup.Group("/nodetemplates")
		{
			nodeTemplates.POST("", middleware.Audit("nodetemplate"), h.CreateNodeTemplate)
			nodeTemplates.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("nodetemplate"), h.DeleteNodeTemplate)
			nodeTemplates.GET("", h.ListNodeTemplate)
		}

		// ==================== Nodes ====================
		nodes := authGroup.Group("/nodes")
		{
			nodes.POST("", middleware.Audit("node"), h.CreateNode)
			nodes.POST("/delete", middleware.Audit("node", "delete"), h.DeleteNodes)
			nodes.POST("/retry", middleware.Audit("node", "retry"), h.RetryNodes)
			nodes.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("node"), h.DeleteNode)
			nodes.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("node"), h.PatchNode)
			nodes.GET(fmt.Sprintf("/:%s/logs", common.Name), h.GetNodePodLog)
			nodes.GET(fmt.Sprintf("/:%s/reboot/logs", common.Name), h.ListNodeRebootLog)
			nodes.GET(fmt.Sprintf("/:%s/observability", common.Name), h.GetNodeObservability)
			nodes.POST(fmt.Sprintf("/:%s/ops-read", common.Name), middleware.AuditRead("node-ops-read", "command"), h.NodeOpsRead)
			nodes.GET("", h.ListNode)
			nodes.GET(fmt.Sprintf("/:%s", common.Name), h.GetNode)
			nodes.GET("/export", h.ExportNode)
		}

		// ==================== Workspaces ====================
		workspaces := authGroup.Group("/workspaces")
		{
			workspaces.POST("", middleware.Audit("workspace"), h.CreateWorkspace)
			workspaces.POST(fmt.Sprintf("/:%s/nodes", common.Name), middleware.Audit("workspace", "process-nodes"), h.ProcessWorkspaceNodes)
			workspaces.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("workspace"), h.DeleteWorkspace)
			workspaces.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("workspace"), h.PatchWorkspace)
			workspaces.GET(fmt.Sprintf("/:%s", common.Name), h.GetWorkspace)
			workspaces.GET(fmt.Sprintf("/:%s/effective-policy", common.Name), h.GetEffectivePolicy)
			workspaces.GET("", h.ListWorkspace)
			workspaces.PUT(fmt.Sprintf("/:%s/teams", common.Name), middleware.Audit("workspace", "teams"), h.UpdateWorkspaceTeams)
			workspaces.GET(fmt.Sprintf("/:%s/members", common.Name), h.ListWorkspaceMembers)
			workspaces.GET(fmt.Sprintf("/:%s/member-policies", common.Name), h.ListMemberPolicies)
			workspaces.POST(fmt.Sprintf("/:%s/member-policies/batch", common.Name),
				middleware.Audit("workspace", "member-policy"), h.BatchMemberPolicies)
			workspaces.PUT(fmt.Sprintf("/:%s/members/:%s/policy", common.Name, memberParam),
				middleware.Audit("workspace", "member-policy"), h.PutMemberPolicy)
			workspaces.PUT(fmt.Sprintf("/:%s/tiers", common.Name),
				middleware.Audit("workspace", "tiers"), h.PutWorkspaceTiers)
			workspaces.PUT(fmt.Sprintf("/:%s/members/:%s/important", common.Name, memberParam),
				middleware.Audit("workspace", "important-user"), h.SetWorkspaceImportantUser)
			workspaces.DELETE(fmt.Sprintf("/:%s/members/:%s/important", common.Name, memberParam),
				middleware.Audit("workspace", "important-user"), h.UnsetWorkspaceImportantUser)
			workspaces.GET("/catalog", h.ListWorkspaceCatalog)
		}

		// ==================== Workspace Access Requests ====================
		accessRequests := authGroup.Group("/workspace-access-requests")
		{
			accessRequests.POST("", middleware.Audit("workspace-access-request"), h.CreateWorkspaceAccessRequest)
			accessRequests.GET("", h.ListWorkspaceAccessRequests)
			accessRequests.GET(fmt.Sprintf("/:%s", common.Name), h.GetWorkspaceAccessRequest)
			accessRequests.POST(fmt.Sprintf("/:%s/approve", common.Name),
				middleware.Audit("workspace-access-request", "approve"), h.ApproveWorkspaceAccessRequest)
			accessRequests.POST(fmt.Sprintf("/:%s/reject", common.Name),
				middleware.Audit("workspace-access-request", "reject"), h.RejectWorkspaceAccessRequest)
			accessRequests.POST(fmt.Sprintf("/:%s/cancel", common.Name),
				middleware.Audit("workspace-access-request", "cancel"), h.CancelWorkspaceAccessRequest)
		}

		// ==================== Teams ====================
		// Teams live in the identity service; these routes serve the workspaces bound to them.
		teams := authGroup.Group("/teams")
		{
			teams.PUT(fmt.Sprintf("/:%s/workspaces", common.Name), middleware.Audit("team", "workspaces"), h.UpdateTeamWorkspaces)
			teams.GET(fmt.Sprintf("/:%s/workspaces", common.Name), h.ListTeamWorkspaces)
			teams.GET("", h.ListTeams)
			teams.GET(fmt.Sprintf("/:%s/members", common.Name), h.ListTeamMembers)
		}

		// ==================== Clusters ====================
		clusters := authGroup.Group("/clusters")
		{
			// Cluster list/detail expose control-plane endpoints, node IPs, subnets
			// and secret IDs, so they require authentication (previously public).
			clusters.GET("", h.ListCluster)
			clusters.GET(fmt.Sprintf("/:%s", common.Name), h.GetCluster)
			clusters.POST("", middleware.Audit("cluster"), h.CreateCluster)
			clusters.POST(fmt.Sprintf("/:%s/nodes", common.Name), middleware.Audit("cluster", "process-nodes"), h.ProcessClusterNodes)
			clusters.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("cluster"), h.DeleteCluster)
			clusters.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("cluster"), h.PatchCluster)
			clusters.GET(fmt.Sprintf("/:%s/logs", common.Name), h.GetClusterPodLog)
			clusters.GET(fmt.Sprintf("/:%s/addons", common.Name), h.ListAddon)
			clusters.POST(fmt.Sprintf("/:%s/addons", common.Name), middleware.AuditRedacting("addon", "", "values"), h.CreateAddon)
			clusters.DELETE(fmt.Sprintf("/:%s/addons/:%s", common.Name, common.AddonName), middleware.Audit("addon"), h.DeleteAddon)
			clusters.PATCH(fmt.Sprintf("/:%s/addons/:%s", common.Name, common.AddonName), middleware.AuditRedacting("addon", "", "values"), h.PatchAddon)
			clusters.GET(fmt.Sprintf("/:%s/addons/:%s", common.Name, common.AddonName), h.GetAddon)
			clusters.GET(fmt.Sprintf("/:%s/dataplane/v1/*%s", common.Name, dataplanePathParam), middleware.AuditRead("dataplane"), h.ProxyDataplane)
			clusters.POST(fmt.Sprintf("/:%s/dataplane/v1/*%s", common.Name, dataplanePathParam), middleware.AuditRead("dataplane"), h.ProxyDataplane)
			clusters.GET(fmt.Sprintf("/:%s/gpu-aggregation/:%s/hourly-stats", common.Name, gpuDimensionParam), h.GetGPUHourlyStats)
			clusters.GET(fmt.Sprintf("/:%s/storagenodes", common.Name), h.ListStorageNode)
			clusters.POST(fmt.Sprintf("/:%s/ops-read", common.Name), middleware.AuditRead("cluster-ops-read", "command"), h.ClusterOpsRead)
		}

		// ==================== Storage Clusters ====================
		storageClusters := authGroup.Group("/storageclusters")
		{
			storageClusters.POST("", middleware.Audit("storagecluster"), h.CreateStorageCluster)
			storageClusters.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("storagecluster"), h.DeleteStorageCluster)
			storageClusters.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("storagecluster"), h.PatchStorageCluster)
			storageClusters.GET("", h.ListStorageCluster)
			storageClusters.GET(fmt.Sprintf("/:%s", common.Name), h.GetStorageCluster)
		}

		// ==================== Node Flavors ====================
		nodeFlavors := authGroup.Group("/nodeflavors")
		{
			nodeFlavors.POST("", middleware.Audit("nodeflavor"), h.CreateNodeFlavor)
			nodeFlavors.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("nodeflavor"), h.DeleteNodeFlavor)
			nodeFlavors.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("nodeflavor"), h.PatchNodeFlavor)
			nodeFlavors.GET("", h.ListNodeFlavor)
			nodeFlavors.GET(fmt.Sprintf("/:%s", common.Name), h.GetNodeFlavor)
			nodeFlavors.GET(fmt.Sprintf("/:%s/avail", common.Name), h.GetNodeFlavorAvail)
		}

		// ==================== Ops Jobs ====================
		opsJobs := authGroup.Group("/opsjobs")
		{
			opsJobs.POST("", middleware.Audit("opsjob"), h.CreateOpsJob)
			opsJobs.POST(fmt.Sprintf("/:%s/stop", common.Name), middleware.Audit("opsjob", "stop"), h.StopOpsJob)
			opsJobs.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("opsjob"), h.DeleteOpsJob)
			opsJobs.GET("", h.ListOpsJob)
			opsJobs.GET(fmt.Sprintf("/:%s", common.Name), h.GetOpsJob)
		}

		// ==================== Policies ====================
		policies := authGroup.Group("/policies")
		{
			policies.GET("", h.ListPolicy)
			policies.GET(fmt.Sprintf("/:%s", common.Name), h.GetPolicy)
			policies.GET(fmt.Sprintf("/:%s/references", common.Name), h.GetPolicyReferences)
			policies.PUT(fmt.Sprintf("/:%s", common.Name), middleware.Audit("policy"), h.PutPolicy)
			policies.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("policy"), h.DeletePolicy)
		}
		policyConfigs := authGroup.Group("/policyconfigs")
		{
			policyConfigs.GET("", h.ListPolicyConfig)
			policyConfigs.GET(fmt.Sprintf("/:%s", common.Name), h.GetPolicyConfig)
			policyConfigs.PUT(fmt.Sprintf("/:%s", common.Name), middleware.Audit("policyconfig"), h.PutPolicyConfig)
			policyConfigs.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("policyconfig"), h.DeletePolicyConfig)
			policyConfigs.POST(fmt.Sprintf("/:%s/bindings", common.Name),
				middleware.Audit("policyconfig", "bind"), h.BindPolicy)
			policyConfigs.DELETE(fmt.Sprintf("/:%s/bindings", common.Name),
				middleware.Audit("policyconfig", "unbind"), h.UnbindPolicy)
		}
		policyAudits := authGroup.Group("/policy-audits")
		{
			policyAudits.GET("", h.ListPolicyAudit)
			policyAudits.GET(fmt.Sprintf("/:%s", common.Name), h.GetPolicyAudit)
		}

		// ==================== Users ====================
		// Creating and deleting accounts is served here when auth.mode is builtin.
		// External mode leaves both to the identity service. Patching a user, and this list of the
		// workspaces a user can use, stay on this apiserver in both modes.
		users := authGroup.Group("/users")
		{
			if commonconfig.GetAuthMode() == commonconfig.AuthModeBuiltin {
				users.DELETE(fmt.Sprintf("/:%s", common.Name), middleware.Audit("user"), h.DeleteUser)
			}
			users.PATCH(fmt.Sprintf("/:%s", common.Name), middleware.Audit("user"), h.PatchUser)
			users.GET("", h.ListUser)
			users.GET(fmt.Sprintf("/:%s", common.Name), h.GetUser)
			users.GET("/self/workspaces", h.GetSelfWorkspaces)
			users.GET(fmt.Sprintf("/:%s/workspaces", common.Name), h.GetUserWorkspaces)
			users.GET(fmt.Sprintf("/:%s/settings", common.Name), h.GetUserSettings)
			users.PUT(fmt.Sprintf("/:%s/settings", common.Name), middleware.Audit("user-settings"), h.UpdateUserSettings)
		}

		// ==================== Public Keys ====================
		publicKeys := authGroup.Group("/publickeys")
		{
			publicKeys.POST("", middleware.Audit("publickey"), h.CreatePublicKey)
			publicKeys.DELETE("/:id", middleware.Audit("publickey"), h.DeletePublicKey)
			publicKeys.PATCH("/:id/status", middleware.Audit("publickey"), h.SetPublicKeyStatus)
			publicKeys.PATCH("/:id/description", middleware.Audit("publickey"), h.SetPublicKeyDescription)
			publicKeys.GET("", h.ListPublicKeys)
		}

		// ==================== API Keys ====================
		// Builtin mode serves create, list, delete, and the current key on this apiserver.
		// External mode refuses creation and leaves new keys to the identity service. Listing
		// and deletion stay here so a key issued before the switch can still be revoked.
		apiKeys := authGroup.Group("/apikeys")
		{
			apiKeys.POST("", middleware.Audit("apikey"), h.CreateApiKey)
			apiKeys.DELETE("/:id", middleware.Audit("apikey"), h.DeleteApiKey)
			apiKeys.GET("", h.ListApiKey)
			apiKeys.GET("/current", h.GetCurrentApiKey)
		}

		// ==================== Persistent Volumes ====================
		persistentvolumes := authGroup.Group("/persistentvolumes")
		{
			persistentvolumes.GET("", h.ListPersistentVolume)
		}

		authGroup.GET("/addontemplates", h.ListAddonTemplate)
		authGroup.GET(fmt.Sprintf("/addontemplates/:%s", common.Name), h.GetAddonTemplate)

		// ==================== Addon Suites ====================
		// Suites are written by platform administrators outside the console; the console reads them and retries.
		authGroup.GET("/addonsuites", h.ListAddonSuite)
		authGroup.GET(fmt.Sprintf("/addonsuites/:%s", common.Name), h.GetAddonSuite)
		authGroup.POST(fmt.Sprintf("/addonsuites/:%s/retry", common.Name), middleware.Audit("addonsuite", "retry"), h.RetryAddonSuite)

		// ==================== Alert Center ====================
		// Rules, channels, templates and delivery records are for system administrators only; read-only
		// administrators may read them.
		byName := fmt.Sprintf("/:%s", common.Name)
		// The alerts are read from the data planes and filtered by what the user may see.
		alerts := authGroup.Group("/alerts")
		{
			alerts.GET("", h.ListAlert)
			alerts.GET("/summary", h.SummarizeAlert)
			alerts.GET(byName, h.GetAlert)
		}
		alertRules := authGroup.Group("/alert-rules")
		{
			alertRules.GET("", h.ListAlertRule)
			alertRules.GET(byName, h.GetAlertRule)
			alertRules.POST("", middleware.Audit("alertrule", "create"), h.CreateAlertRule)
			alertRules.POST("/validate", h.ValidateAlertRule)
			alertRules.PUT(byName, middleware.Audit("alertrule", "update"), h.UpdateAlertRule)
			alertRules.PUT(byName+"/overrides", middleware.Audit("alertrule", "override"), h.UpdateAlertRuleOverrides)
			alertRules.DELETE(byName, middleware.Audit("alertrule", "delete"), h.DeleteAlertRule)
		}
		faultRules := authGroup.Group("/fault-rules")
		{
			faultRules.GET("", h.ListFaultRule)
			faultRules.GET("/options", h.GetFaultRuleOptions)
			faultRules.GET(byName, h.GetFaultRule)
			faultRules.POST("", middleware.Audit("faultrule", "create"), h.CreateFaultRule)
			faultRules.POST("/validate", h.ValidateFaultRule)
			faultRules.PUT(byName, middleware.Audit("faultrule", "update"), h.UpdateFaultRule)
			faultRules.PUT(byName+"/overrides", middleware.Audit("faultrule", "override"), h.UpdateFaultRuleOverrides)
			faultRules.DELETE(byName, middleware.Audit("faultrule", "delete"), h.DeleteFaultRule)
		}
		alertSilences := authGroup.Group("/alert-silences")
		{
			alertSilences.GET("", h.ListAlertSilence)
			alertSilences.POST("", middleware.Audit("alertsilence", "create"), h.CreateAlertSilence)
			alertSilences.POST(byName+"/expire", middleware.Audit("alertsilence", "expire"), h.ExpireAlertSilence)
			alertSilences.DELETE(byName, middleware.Audit("alertsilence", "delete"), h.DeleteAlertSilence)
		}
		channels := authGroup.Group("/notification-channels")
		{
			channels.GET("", h.ListNotificationChannel)
			channels.GET(byName, h.GetNotificationChannel)
			// The body's url is the channel's address, credential included.
			channels.POST("", middleware.AuditRedacting("notificationchannel", "create", "url"), h.CreateNotificationChannel)
			channels.PUT(byName, middleware.AuditRedacting("notificationchannel", "update", "url"), h.UpdateNotificationChannel)
			channels.DELETE(byName, middleware.Audit("notificationchannel", "delete"), h.DeleteNotificationChannel)
			channels.POST(byName+"/test", middleware.Audit("notificationchannel", "test"), h.TestNotificationChannel)
		}
		templates := authGroup.Group("/notification-templates")
		{
			templates.GET("", h.ListNotificationTemplate)
			templates.GET(byName, h.GetNotificationTemplate)
			templates.POST("", middleware.Audit("notificationtemplate", "create"), h.CreateNotificationTemplate)
			templates.POST("/preview", h.PreviewNotificationTemplate)
			templates.PUT(byName, middleware.Audit("notificationtemplate", "update"), h.UpdateNotificationTemplate)
			templates.DELETE(byName, middleware.Audit("notificationtemplate", "delete"), h.DeleteNotificationTemplate)
		}
		authGroup.GET("/notification-deliveries", h.ListNotificationDelivery)

		// ==================== Service Logs (read-only, POST for complex query body) ====================
		authGroup.POST(fmt.Sprintf("/service/:%s/logs", common.Name), h.GetServiceLog)

		// ==================== Audit Logs (read-only) ====================
		authGroup.GET("/auditlogs", h.ListAuditLog)

		// ==================== Resource Usage (read-only) ====================
		usageGroup := authGroup.Group("/usage")
		{
			usageGroup.GET("/clusters", h.ListUsageClusters)
			usageGroup.GET(fmt.Sprintf("/clusters/:%s/workspaces", common.Name), h.ListUsageWorkspaces)
			usageGroup.GET(fmt.Sprintf("/workspaces/:%s", common.Name), h.GetUsageWorkspace)
		}

		// ==================== Logout ====================
		authGroup.POST("/logout", middleware.Audit("auth", "logout"), h.Logout)
	}

	// Public routes without authentication
	noAuthGroup := e.Group(common.PrimusRouterCustomRootPath, middleware.Preprocess())
	{
		if commonconfig.GetAuthMode() == commonconfig.AuthModeBuiltin {
			noAuthGroup.POST("/login", middleware.Audit("auth", "login"), h.Login)
			noAuthGroup.POST("/users", middleware.Audit("user", "register"), h.CreateUser)
		}
		noAuthGroup.GET("/envs", h.GetEnvs)
		noAuthGroup.POST("/auth/verify", authority.VerifyToken)
		// Operations other SaFE services perform for a user (e.g. API keys, served by the identity service) are
		// reported here; the handler admits only the internal service token.
		noAuthGroup.POST("/auditlogs", h.CreateAuditLog)
	}
}
