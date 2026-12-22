// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

func workloadTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		workloadList(), workloadGet(), workloadCreate(), workloadUpdate(), workloadStop(),
		workloadBatchStop(), workloadDelete(), workloadBatchDelete(), workloadPodLogs(), workloadLogsDownload(),
		workloadResume(), workloadEvents(), workloadLogs(), workloadPodContainers(),
		workloadPendingReason(), workloadService(), workloadLogContext(), workloadArcLogs(),
	}
}

// workloadKinds are the kinds workload_create accepts.
var workloadKinds = []string{
	"PyTorchJob", "Deployment", "StatefulSet", "Authoring", "TorchFT", "RayJob", "AutoscalingRunnerSet", "GithubRunner",
	"DynamoDeployment", "InferaDeployment", "Sandbox",
}

func workloadResourceItemSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"cpu":              prop("string", "CPU cores, e.g. '4'"),
			"memory":           prop("string", "Memory size, e.g. '256Gi'"),
			"gpu":              prop("string", "Number of GPUs"),
			"replica":          prop("integer", "Number of replicas"),
			"ephemeralStorage": prop("string", "Ephemeral storage size, e.g. '50Gi'"),
			"sharedMemory":     prop("string", "Shared memory size, e.g. '64Gi'"),
			"ephemeralStorageLimit": prop("string", "Ephemeral storage limit, e.g. '100Gi', not smaller than ephemeralStorage. "+
				"Default: ephemeralStorage"),
		},
		"required": []string{"cpu", "memory", "replica"},
	}
}

// workloadHealthCheckSchema describes a liveness or readiness probe.
func workloadHealthCheckSchema(desc string) map[string]any {
	return propObject(map[string]any{
		"path":                prop("string", "HTTP path of the probe"),
		"port":                prop("integer", "Port of the probe"),
		"initialDelaySeconds": prop("integer", "Seconds before the first probe, default 600"),
		"periodSeconds":       prop("integer", "Seconds between probes, default 3"),
		"failureThreshold":    prop("integer", "Failed probes before the check fails, default 3"),
		"timeoutSeconds":      prop("integer", "Seconds one probe may take, default 1"),
	}, desc)
}

// workloadServiceSchema describes the Service of a workload.
func workloadServiceSchema(desc string) map[string]any {
	return propObject(map[string]any{
		"name":           prop("string", "Service name, default the workload ID"),
		"protocol":       prop("string", "Protocol: TCP or UDP, default TCP"),
		"port":           prop("integer", "Service port, default targetPort"),
		"nodePort":       prop("integer", "Port on the node (NodePort only)"),
		"targetPort":     prop("integer", "Container port"),
		"serviceType":    propEnum("string", "Service type", []string{"ClusterIP", "NodePort"}),
		"extraSelectors": propObject(map[string]any{}, "Pod labels added to the selector, to reach only some of the pods"),
		"extends":        propObject(map[string]any{}, "Rolling update settings: maxUnavailable and maxSurge, default 25% each"),
	}, desc)
}

// workloadCronJobsSchema describes the scheduled actions of a workload.
func workloadCronJobsSchema(desc string) map[string]any {
	return propArray(propObject(map[string]any{
		"schedule": prop("string", "A UTC time to the minute, such as '2026-12-30T16:04:00.000Z'. For start: in the future, within one year"),
		"action":   propEnum("string", "What happens at that time. start holds the workload until then and starts it. Default start", []string{"start"}),
	}, ""), desc)
}

// workloadRolesSchema describes dynamo_options or infera_options. idle adds the roles that
// deploy without a serving engine.
func workloadRolesSchema(desc string, idle bool) map[string]any {
	props := map[string]any{
		"backendFramework":  prop("string", "Backend framework: sglang, vllm or trtllm. Default: the cluster default, sglang"),
		"kvTransferBackend": prop("string", "KV-cache transfer plane: nixl, mori or mooncake. Used when serviceRoles holds prefill and decode"),
		"serviceRoles": propArray(prop("string", ""), "Role of each entry of resources, same length: frontend, worker, prefill, decode, planner, epp. "+
			"Default: inferred from the number of resources"),
		"multinodeRoles": propArray(prop("string", ""), "Roles of serviceRoles that run across several nodes; the replica of such a role is its node count"),
	}
	if idle {
		props["idleRoles"] = propArray(prop("string", ""), "Roles of serviceRoles whose pods start without a serving engine and have no readiness probe")
	}
	return propObject(props, desc)
}

func workloadCreateSchema() map[string]any {
	secretsItem := propObject(map[string]any{
		"id":    prop("string", ""),
		"type":  propEnum("string", "", []string{"image", "general", "ssh"}),
		"asEnv": prop("boolean", "Also expose the keys of a general secret to every container as environment variables, default false"),
	}, "")
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"display_name":    prop("string", "Workload display name"),
			"workspace_id":    prop("string", "Workspace ID"),
			"kind":            propEnum("string", "Workload type", workloadKinds),
			"images":          propArray(prop("string", ""), "Container image URLs array. Length should match resources array."),
			"resources":       propArray(workloadResourceItemSchema(), "Resources array. For PyTorchJob: [master, worker]. For TorchFT: [lighthouse, worker]. For RayJob: [head, worker_group_1, worker_group_2(optional)], head replica must be 1."),
			"entry_points":    propArray(prop("string", ""), "Startup commands (Base64 encoded) array. Length should match resources array. Not required for Authoring type. For RayJob: these are node initialization scripts (e.g. init-head.sh, init-worker.sh), NOT the training entrypoint (use env.RAY_JOB_ENTRYPOINT for that)."),
			"description":     prop("string", "Workload description"),
			"priority":        prop("integer", "Priority level (0-2), default 0"),
			"timeout":         prop("integer", "Maximum run time in seconds, counted from the start of the workload (its startTime, the first time it is Running); the time it waits to start does not count. A workload that reaches it is stopped and removed. Unset or 0 takes the runtime limit of the workspace policy, and means no timeout only when the policy sets no limit"),
			"pending_timeout": prop("integer", "Maximum time in seconds the workload may wait to start: queued, or dispatched with its pods not running yet (node placement, image pull). Counted from the creation, or from the scheduled start time, until the workload is Running for the first time; timeout applies from then on. A workload that has not started when it is reached is stopped and removed. Default 0 (disabled)"),
			"max_retry":       prop("integer", "Maximum retry count, default 0"),
			"env":             propObject(map[string]any{}, "Environment variables as key-value pairs. For RayJob: RAY_JOB_ENTRYPOINT is required (the main training command submitted to Ray cluster, e.g. 'bash my-train-job.sh')."),
			"specified_nodes": propArray(prop("string", ""), "List of node IDs to run on"),
			"excluded_nodes":  propArray(prop("string", ""), "List of node IDs to exclude"),
			"nodes_affinity": propEnum("string", "How strictly specified_nodes and excluded_nodes apply: required or preferred. "+
				"Default: required when specified_nodes is given", []string{"required", "preferred"}),
			"is_supervised":              prop("boolean", "Enable monitoring, default false"),
			"ttl_seconds_after_finished": prop("integer", "TTL after completion in seconds, default 60"),
			"customer_labels":            propObject(map[string]any{}, "Custom labels as key-value pairs"),
			"secrets":                    propArray(secretsItem, "List of secrets"),
			"is_tolerate_all":            prop("boolean", "Tolerate all node taints, default false"),
			"preheat":                    prop("boolean", "Pre-pull image, default false"),
			"liveness":                   workloadHealthCheckSchema("Liveness probe configuration (Deployment/StatefulSet only)"),
			"readiness":                  workloadHealthCheckSchema("Readiness probe configuration (Deployment/StatefulSet only)"),
			"service":                    workloadServiceSchema("Service configuration (Deployment/StatefulSet only)"),
			"workload_id":                prop("string", "Workload ID to use instead of one generated from display_name"),
			"owner_id":                   prop("string", "ID of the workload that owns this one"),
			"labels":                     propObject(map[string]any{}, "Labels as key-value pairs. Keys must not start with 'primus-safe.'"),
			"annotations":                propObject(map[string]any{}, "Annotations as key-value pairs. Keys must not start with 'primus-safe.'"),
			"privileged":                 prop("boolean", "Run in privileged mode, default false. Requires the workload/privileged grant"),
			"user_entity": propObject(map[string]any{
				"id":   prop("string", "User ID"),
				"name": prop("string", "User name"),
			}, "Create the workload as this user. Ignored unless the caller is a system administrator"),
			"use_workspace_storage":       prop("boolean", "Mount the workspace storage, default true"),
			"workspace_storage_read_only": prop("boolean", "Mount every workspace volume read-only, default false"),
			"force_host_network":          prop("boolean", "Use the host network. Default: only a multi-node workload that takes every GPU of its nodes does"),
			"hostpath":                    propArray(prop("string", ""), "Host paths to mount, in addition to the workspace volumes. A path the workspace does not declare requires the workload/privileged grant"),
			"dependencies":                propArray(prop("string", ""), "IDs of workloads that must succeed before this one starts"),
			"cron_jobs":                   workloadCronJobsSchema("Scheduled actions"),
			"dynamo_options":              workloadRolesSchema("Role layout (DynamoDeployment only)", false),
			"infera_options":              workloadRolesSchema("Role layout (InferaDeployment only)", true),
			"low_utilization_exempt":      prop("boolean", "Keep the workload out of its workspace's low utilization policy. Requires the workload/low-util-exempt grant"),
			"user_dir_mounts":             prop("boolean", "false mounts the hostpath volumes of an external workload whole. System administrators only"),
			"docker_in_pod": prop("boolean", "Give the workload's pods a Docker endpoint, exported to the main container as DOCKER_HOST, default false. "+
				"The image brings its own Docker CLI or SDK. It cannot be changed after creation. "+
				"A Sandbox with egress control cannot use it. "+
				"In a workspace with external capacity: the node's per-pod socket at /var/run/docker.sock, no grant; it runs and pulls images, "+
				"and refuses docker build, privileged containers, user-defined networks and bind mounts of paths outside the pod's volumes. "+
				"Elsewhere: a Docker daemon sidecar in the pod (needs Kubernetes 1.29 or later), "+
				"at unix:///var/run/dind/docker.sock (/var/run/docker.sock for a CI/CD runner), "+
				"which requires the workload/privileged grant, or workload/cicd-privileged for a CI/CD kind"),
		},
		"required": []string{"display_name", "workspace_id", "kind", "images", "resources"},
	}
}

func buildWorkloadCreateBody(p map[string]any) (map[string]any, error) {
	if getStr(p, "display_name") == "" || getStr(p, "workspace_id") == "" || getStr(p, "kind") == "" {
		return nil, fmt.Errorf("display_name, workspace_id, and kind are required")
	}
	imgs, ok := p["images"].([]any)
	if !ok || len(imgs) == 0 {
		return nil, fmt.Errorf("images is required")
	}
	res, ok := p["resources"].([]any)
	if !ok || len(res) == 0 {
		return nil, fmt.Errorf("resources is required")
	}
	kind := getStr(p, "kind")
	body := map[string]any{
		"displayName": getStr(p, "display_name"),
		"workspaceId": getStr(p, "workspace_id"),
		"groupVersionKind": map[string]any{
			"group":   "",
			"version": "v1",
			"kind":    kind,
		},
		"images":    p["images"],
		"resources": p["resources"],
	}
	if v := getStr(p, "description"); v != "" {
		body["description"] = v
	}
	if _, ok := p["priority"]; ok {
		if n, ok := getInt(p, "priority"); ok {
			body["priority"] = n
		}
	}
	if _, ok := p["timeout"]; ok {
		if n, ok := getInt(p, "timeout"); ok {
			body["timeout"] = n
		}
	}
	if _, ok := p["pending_timeout"]; ok {
		if n, ok := getInt(p, "pending_timeout"); ok {
			body["pendingTimeout"] = n
		}
	}
	if _, ok := p["max_retry"]; ok {
		if n, ok := getInt(p, "max_retry"); ok {
			body["maxRetry"] = n
		}
	}
	if env, ok := p["env"]; ok && env != nil {
		body["env"] = env
	}
	if sn, ok := p["specified_nodes"]; ok && sn != nil {
		body["specifiedNodes"] = sn
	}
	if en, ok := p["excluded_nodes"]; ok && en != nil {
		body["excludedNodes"] = en
	}
	if b, ok := getBool(p, "is_supervised"); ok {
		body["isSupervised"] = b
	}
	if _, ok := p["ttl_seconds_after_finished"]; ok {
		if n, ok := getInt(p, "ttl_seconds_after_finished"); ok {
			body["ttlSecondsAfterFinished"] = n
		}
	}
	if cl, ok := p["customer_labels"]; ok && cl != nil {
		body["customerLabels"] = cl
	}
	if sec, ok := p["secrets"]; ok && sec != nil {
		body["secrets"] = sec
	}
	if b, ok := getBool(p, "is_tolerate_all"); ok {
		body["isTolerateAll"] = b
	}
	if b, ok := getBool(p, "preheat"); ok {
		body["preheat"] = b
	}
	if ep, ok := p["entry_points"]; ok && ep != nil {
		body["entryPoints"] = ep
	}
	if lv, ok := p["liveness"]; ok && lv != nil {
		body["liveness"] = lv
	}
	if rd, ok := p["readiness"]; ok && rd != nil {
		body["readiness"] = rd
	}
	if svc, ok := p["service"]; ok && svc != nil {
		body["service"] = svc
	}
	for field, v := range restBody(p, workloadCreateFields) {
		body[field] = v
	}
	return body, nil
}

// workloadCreateFields are the arguments of workload_create that go into the request body
// as they are given.
var workloadCreateFields = []bodyField{
	{"nodes_affinity", "nodesAffinity"},
	{"workload_id", "workloadId"},
	{"owner_id", "ownerId"},
	{"labels", "labels"},
	{"annotations", "annotations"},
	{"privileged", "privileged"},
	{"user_entity", "userEntity"},
	{"use_workspace_storage", "useWorkspaceStorage"},
	{"workspace_storage_read_only", "workspaceStorageReadOnly"},
	{"force_host_network", "forceHostNetwork"},
	{"hostpath", "hostpath"},
	{"dependencies", "dependencies"},
	{"cron_jobs", "cronJobs"},
	{"dynamo_options", "dynamoOptions"},
	{"infera_options", "inferaOptions"},
	{"low_utilization_exempt", "lowUtilizationExempt"},
	{"user_dir_mounts", "userDirMounts"},
	{"docker_in_pod", "dockerInPod"},
}

func workloadList() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_list",
		Description: "List workloads with optional filters. Use this to query workloads by workspace, cluster, user, status, type, creation time, " +
			"description, environment variable or CI/CD runner. Without user_id the list is not limited to the caller's own workloads: it covers " +
			"the scope asked for (the workspace_id given, or all workspaces for a caller allowed to list across them), other users' included, " +
			"one page at a time (limit, offset). For \"my workloads\" or \"what am I running\", call user_self first and pass its id as user_id.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace_id": prop("string", "Filter by workspace ID"),
				"cluster_id":   prop("string", "Filter by cluster ID"),
				"user_id":      prop("string", "Filter by user ID. For the caller's own workloads, the id from user_self; left out, the list is not limited to the caller's own workloads"),
				"user_name":    prop("string", "Fuzzy match by user name"),
				"phase": prop("string", "Filter by status phase: Succeeded, Failed, Pending, Running, Stopped, Updating, NotReady; "+
					"comma separated for several"),
				"kind": prop("string", "Filter by workload type: "+strings.Join(workloadKinds, ", ")+", UnifiedJob, EphemeralRunner; "+
					"comma separated for several"),
				"workload_id":      prop("string", "Fuzzy match by workload ID"),
				"description":      prop("string", "Fuzzy match by description"),
				"since":            prop("string", "Only workloads created at or after this time, UTC RFC 3339, e.g. 2026-11-03T08:00:00.000Z"),
				"until":            prop("string", "Only workloads created at or before this time, same format"),
				"scale_runner_set": prop("string", "Filter by the runner scale set of CI/CD workloads"),
				"scale_runner_id":  prop("string", "Filter by the GitHub Actions runner ID of CI/CD workloads"),
				"env_key":          prop("string", "Only workloads that have this environment variable"),
				"env_value":        prop("string", "With env_key: only workloads whose variable has exactly this value"),
				"offset":           prop("integer", "Pagination offset, default 0"),
				"limit":            prop("integer", "Number of items per page, default 100"),
				"sort_by":          prop("string", "Sort field, default 'creationTime'"),
				"order":            propEnum("string", "Sort order", []string{"desc", "asc"}),
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			q := url.Values{}
			setQuery(q, p, "workspace_id", "workspaceId")
			setQuery(q, p, "cluster_id", "clusterId")
			setQuery(q, p, "user_id", "userId")
			setQuery(q, p, "phase", "phase")
			setQuery(q, p, "kind", "kind")
			setQuery(q, p, "workload_id", "workloadId")
			setQuery(q, p, "user_name", "userName")
			setQuery(q, p, "description", "description")
			setQuery(q, p, "since", "since")
			setQuery(q, p, "until", "until")
			setQuery(q, p, "scale_runner_set", "scaleRunnerSet")
			setQuery(q, p, "scale_runner_id", "scaleRunnerId")
			setQuery(q, p, "env_key", "envKey")
			setQuery(q, p, "env_value", "envValue")
			setQuery(q, p, "offset", "offset")
			setQuery(q, p, "limit", "limit")
			setQuery(q, p, "sort_by", "sortBy")
			setQuery(q, p, "order", "order")
			suffix := ""
			if len(q) > 0 {
				suffix = "?" + q.Encode()
			}
			return APICall(ctx, http.MethodGet, "/workloads"+suffix, nil)
		},
	}
}

func workloadGet() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_get",
		Description: "Get detailed information of a specific workload by its ID",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			return APICall(ctx, http.MethodGet, "/workloads/"+url.PathEscape(id), nil)
		},
	}
}

func workloadCreate() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_create",
		Description: "Create a new workload. Supports PyTorchJob (distributed training), Deployment (inference), StatefulSet (stateful service), Authoring (development), TorchFT (fault-tolerant training), RayJob (Ray distributed training), DynamoDeployment and InferaDeployment (model serving with service roles), Sandbox, AutoscalingRunnerSet (CI/CD), and GithubRunner (persistent self-hosted runner).",
		InputSchema: workloadCreateSchema(),
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			body, err := buildWorkloadCreateBody(p)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodPost, "/workloads", body)
		},
	}
}

func workloadUpdate() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_update",
		Description: "Update an existing workload. Only specified fields will be updated. Note: array/object fields require complete values.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id":     prop("string", "Workload ID to update"),
				"priority":        prop("integer", "New priority level (0-2)"),
				"images":          propArray(prop("string", ""), "New container image URLs array (must provide complete array)"),
				"entry_points":    propArray(prop("string", ""), "New startup commands (Base64 encoded) array (must provide complete array)"),
				"description":     prop("string", "New description; an empty string clears it"),
				"timeout":         prop("integer", "New maximum run time in seconds, counted from the start of the workload (its startTime), not from this update"),
				"pending_timeout": prop("integer", "New maximum time to start in seconds, counted from the creation or the scheduled start time; 0 disables it. Only a workload that has not started accepts a change"),
				"max_retry":       prop("integer", "New maximum retry count"),
				"env":             propObject(map[string]any{}, "New environment variables (must provide complete object)"),
				"service":         workloadServiceSchema("New service configuration"),
				"resources":       propArray(workloadResourceItemSchema(), "New resources array (must provide complete array)"),
				"cron_jobs":       workloadCronJobsSchema("New scheduled actions (must provide complete array)"),
				"low_utilization_exempt": prop("boolean", "Keep the workload out of its workspace's low utilization policy, or false to end that. "+
					"Requires the workload/low-util-exempt grant"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body := map[string]any{}
			if _, ok := p["priority"]; ok {
				if n, ok := getInt(p, "priority"); ok {
					body["priority"] = n
				}
			}
			if _, ok := p["images"]; ok {
				body["images"] = p["images"]
			}
			if _, ok := p["entry_points"]; ok {
				body["entryPoints"] = p["entry_points"]
			}
			if v, ok := p["description"].(string); ok {
				body["description"] = v
			}
			if _, ok := p["timeout"]; ok {
				if n, ok := getInt(p, "timeout"); ok {
					body["timeout"] = n
				}
			}
			if _, ok := p["pending_timeout"]; ok {
				if n, ok := getInt(p, "pending_timeout"); ok {
					body["pendingTimeout"] = n
				}
			}
			if _, ok := p["max_retry"]; ok {
				if n, ok := getInt(p, "max_retry"); ok {
					body["maxRetry"] = n
				}
			}
			if _, ok := p["env"]; ok {
				body["env"] = p["env"]
			}
			if _, ok := p["service"]; ok {
				body["service"] = p["service"]
			}
			if _, ok := p["resources"]; ok {
				body["resources"] = p["resources"]
			}
			if _, ok := p["cron_jobs"]; ok {
				body["cronJobs"] = p["cron_jobs"]
			}
			if b, ok := getBool(p, "low_utilization_exempt"); ok {
				body["lowUtilizationExempt"] = b
			}
			return APICall(ctx, http.MethodPatch, "/workloads/"+url.PathEscape(id), body)
		},
	}
}

func workloadStop() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_stop",
		Description: "Stop a running workload",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID to stop"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			return APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/stop", nil)
		},
	}
}

func workloadBatchStop() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_batch_stop",
		Description: "Stop multiple running workloads at once",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_ids": propArray(prop("string", ""), "List of workload IDs to stop"),
			},
			"required": []string{"workload_ids"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			ids, ok := p["workload_ids"].([]any)
			if !ok || len(ids) == 0 {
				return nil, fmt.Errorf("workload_ids is required")
			}
			body := map[string]any{"workloadIds": p["workload_ids"]}
			return APICall(ctx, http.MethodPost, "/workloads/stop", body)
		},
	}
}

func workloadDelete() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_delete",
		Description: "Delete a workload by its ID",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID to delete"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			return APICall(ctx, http.MethodDelete, "/workloads/"+url.PathEscape(id), nil)
		},
	}
}

func workloadBatchDelete() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_batch_delete",
		Description: "Delete multiple workloads at once",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_ids": propArray(prop("string", ""), "List of workload IDs to delete"),
			},
			"required": []string{"workload_ids"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			if _, ok := p["workload_ids"].([]any); !ok {
				return nil, fmt.Errorf("workload_ids is required")
			}
			body := map[string]any{"workloadIds": p["workload_ids"]}
			return APICall(ctx, http.MethodPost, "/workloads/delete", body)
		},
	}
}

func workloadPodLogs() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_pod_logs",
		Description: "Get logs from a specific pod of a workload",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id":   prop("string", "Workload ID"),
				"pod_id":        prop("string", "Pod ID"),
				"tail_lines":    prop("integer", "Number of lines to return from the end, default 1000"),
				"container":     prop("string", "Container name (optional, for multi-container pods)"),
				"since_seconds": prop("integer", "Return logs from last N seconds (optional)"),
			},
			"required": []string{"workload_id", "pod_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			wid := getStr(p, "workload_id")
			pid := getStr(p, "pod_id")
			if wid == "" || pid == "" {
				return nil, fmt.Errorf("workload_id and pod_id are required")
			}
			q := url.Values{}
			setQuery(q, p, "tail_lines", "tailLines")
			setQuery(q, p, "container", "container")
			setQuery(q, p, "since_seconds", "sinceSeconds")
			suffix := ""
			if len(q) > 0 {
				suffix = "?" + q.Encode()
			}
			path := "/workloads/" + url.PathEscape(wid) + "/pods/" + url.PathEscape(pid) + "/logs" + suffix
			return APICall(ctx, http.MethodGet, path, nil)
		},
	}
}

func workloadLogsDownload() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_logs_download",
		Description: "Download workload logs to a local file.\n\nHOW TO USE:\n1. Run this curl command directly (recommended):\n   curl -L -o <output_file> \"<api_base_url>/api/v1/workloads/<workload_id>/logs/download\" \\\n     -H \"Content-Type: application/json\" -H \"Authorization: Bearer <token>\" -d '{}'\n   \n   The -L flag follows the HTTP 303 redirect to download the log file directly.\n\n2. Or call this tool to get the presigned S3 URL, then download separately:\n   curl -o <output_file> \"<presigned_url_from_this_tool>\"\n\nNOTES:\n- The download may take several minutes (DumpLog job runs internally)\n- Requires OpenSearch and S3 enabled on the cluster\n- api_base_url is the SaFE API server address (e.g., https://example.primus-safe.amd.com)\n",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id":    prop("string", "Workload ID to download logs for"),
				"timeout_second": prop("integer", "Timeout in seconds for waiting DumpLog job completion (default: 900 = 15 minutes). Set to 0 or omit to use server default."),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body := map[string]any{}
			if _, ok := p["timeout_second"]; ok {
				if n, ok := getInt(p, "timeout_second"); ok {
					body["timeoutSecond"] = n
				}
			}
			return APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/logs/download", body)
		},
	}
}

func workloadResume() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_resume",
		Description: "Resume a workload that was stopped: it is created again under its ID, with its original owner. " +
			"Takes the arguments of workload_create; pass the settings workload_get returns for the workload. " +
			"workload_get does not return labels, annotations, owner_id, workspace_storage_read_only, user_dir_mounts, dynamo_options " +
			"and infera_options, and returns pending_timeout only until the workload starts: " +
			"take these from the arguments the workload was created with. " +
			"An argument left out takes its default, as in a create: without docker_in_pod the workload resumes with no Docker endpoint, " +
			"and without workspace_storage_read_only its workspace volumes are mounted with their own access modes. " +
			"For an EphemeralRunner or UnifiedJob whose env names a scale set (SCALE_RUNNER_SET_ID): if that scale set resolves " +
			"in the same workspace and cluster, its Docker in Pod setting applies, whatever docker_in_pod says; " +
			"if it does not, docker_in_pod applies, and a resume that leaves it out is refused. " +
			"An entry of cron_jobs must lie in the future: leave out one whose time has passed. " +
			"An AutoscalingRunnerSet or GithubRunner does not keep its GitHub credential: " +
			"pass it again in env, as GITHUB_PAT or RUNNER_TOKEN.",
		InputSchema: workloadResumeSchema(),
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body, err := buildWorkloadCreateBody(p)
			if err != nil {
				return nil, err
			}
			delete(body, "workloadId")
			return APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/resume", body)
		},
	}
}

// workloadResumeSchema is the schema of workload_create with workload_id naming the workload
// to resume and kind covering the kinds of the jobs a scale set starts.
func workloadResumeSchema() map[string]any {
	schema := workloadCreateSchema()
	props := schema["properties"].(map[string]any)
	props["workload_id"] = prop("string", "ID of the stopped workload to resume")
	props["kind"] = propEnum("string", "Workload type of the stopped workload",
		append(append([]string{}, workloadKinds...), "UnifiedJob", "EphemeralRunner"))
	schema["required"] = append([]string{"workload_id"}, schema["required"].([]string)...)
	return schema
}

// searchWindow builds the body shared by the log and event searches. Newest first is the
// default: the usual question is what happened last.
func searchWindow(p map[string]any, defaultLimit int) (map[string]any, error) {
	body := map[string]any{"limit": clampedInt(p, "limit", defaultLimit, maxLogLimit)}
	switch order := getStr(p, "order"); order {
	case "":
		body["order"] = "desc"
	case "asc", "desc":
		body["order"] = order
	default:
		return nil, fmt.Errorf("order must be asc or desc, got %q", order)
	}
	for _, k := range []string{"since", "until"} {
		if v := getStr(p, k); v != "" {
			body[k] = v
		}
	}
	if n, ok := getInt(p, "offset"); ok && n > 0 {
		body["offset"] = n
	}
	return body, nil
}

func searchWindowSchema(props map[string]any) map[string]any {
	props["since"] = prop("string", "Start of the time range, UTC RFC 3339, e.g. 2026-11-03T08:00:00.000Z. Default: when the workload was created")
	props["until"] = prop("string", "End of the time range, same format. Default: when the workload ended, or now")
	props["limit"] = prop("integer", fmt.Sprintf("Maximum number of entries, default %d (events %d), at most %d", defaultLogLimit, defaultEventLimit, maxLogLimit))
	props["offset"] = prop("integer", "Entries to skip, for paging, default 0")
	props["order"] = propEnum("string", "Sort order by time, default desc (newest first)", []string{"desc", "asc"})
	return props
}

func workloadEvents() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_events",
		Description: "List the Kubernetes events recorded for a workload (scheduling, image pulls, restarts, evictions). " +
			"Read-only. Newest first unless order is asc; bounded in count and size. `truncated` is true when events were left out, text was cut, " +
			"or more events matched than returned: narrow the time range or page with `offset`.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": searchWindowSchema(map[string]any{
				"workload_id": prop("string", "Workload ID"),
			}),
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body, err := searchWindow(p, defaultEventLimit)
			if err != nil {
				return nil, err
			}
			out, err := APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/events", body)
			if err != nil {
				return nil, err
			}
			offset, _ := body["offset"].(int)
			return boundEventReply(out, offset), nil
		},
	}
}

func workloadLogs() *mcpserver.MCPTool {
	props := searchWindowSchema(map[string]any{
		"workload_id":    prop("string", "Workload ID"),
		"keywords":       propArray(prop("string", ""), "Only lines containing all of these words"),
		"pod_names":      prop("string", "Only these pods, comma separated"),
		"node_names":     prop("string", "Only pods on these nodes, comma separated (ignored when pod_names is set)"),
		"dispatch_count": prop("integer", "Only the run with this dispatch count (a retried workload runs more than once)"),
		"include_ids":    prop("boolean", "Add `id` to every line, the doc_id that workload_log_context takes, default false"),
	})
	return &mcpserver.MCPTool{
		Name: "workload_logs",
		Description: "Search the stored logs of a workload. They are kept after the pods are gone, so use this when workload_pod_logs " +
			"has no pod to read. Read-only. Returns {total, returned, truncated, lines:[{time, message, pod, node, stream, dispatch_count}]} (total is only a lower bound when totalIsLowerBound is true; " +
			"each line also has `id` with include_ids), " +
			"newest first unless order is asc, bounded in count and size. `truncated` is true when lines were left out, a message was cut, " +
			"or more lines matched than returned: narrow with keywords, pod_names or a time range, or page with `offset`. " +
			"This does not produce a file: to download the whole log use workload_logs_download.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body, err := searchWindow(p, defaultLogLimit)
			if err != nil {
				return nil, err
			}
			if kw, ok := p["keywords"].([]any); ok && len(kw) > 0 {
				body["keywords"] = kw
			}
			if v := strings.TrimSpace(getStr(p, "pod_names")); v != "" {
				body["podNames"] = v
			}
			if v := strings.TrimSpace(getStr(p, "node_names")); v != "" {
				body["nodeNames"] = v
			}
			if n, ok := getInt(p, "dispatch_count"); ok && n > 0 {
				body["dispatchCount"] = n
			}
			out, err := APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/logs", body)
			if err != nil {
				return nil, err
			}
			offset, _ := body["offset"].(int)
			withIDs, _ := getBool(p, "include_ids")
			return compactLogReply(out, offset, withIDs), nil
		},
	}
}

func workloadPodContainers() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "workload_pod_containers",
		Description: "List the container names of a pod of a workload, to pick the `container` argument of workload_pod_logs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID"),
				"pod_id":      prop("string", "Pod ID"),
			},
			"required": []string{"workload_id", "pod_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			wid := getStr(p, "workload_id")
			pid := getStr(p, "pod_id")
			if wid == "" || pid == "" {
				return nil, fmt.Errorf("workload_id and pod_id are required")
			}
			return APICall(ctx, http.MethodGet, "/workloads/"+url.PathEscape(wid)+"/pods/"+url.PathEscape(pid)+"/containers", nil)
		},
	}
}

func workloadPendingReason() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_pending_reason",
		Description: "Explain why a workload is Pending, or why a serving workload (Deployment, StatefulSet and the like) is NotReady. " +
			"Read-only. Returns {reason, detail}: reason is one sentence with the core cause, empty in any other phase; " +
			"detail holds further lines when there are any.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			return APICall(ctx, http.MethodGet, "/workloads/"+url.PathEscape(id)+"/pending-reason", nil)
		},
	}
}

func workloadService() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_service",
		Description: "Get the Service of a workload that has one: its port, type, cluster IP, the address inside the cluster " +
			"(internalDomain) and the URL from outside (externalDomain, empty when it is not exposed). Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id": prop("string", "Workload ID"),
			},
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			return APICall(ctx, http.MethodGet, "/workloads/"+url.PathEscape(id)+"/service", nil)
		},
	}
}

func workloadLogContext() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_log_context",
		Description: "Read the stored log lines around one line of a workload: up to `limit` lines before it and `limit` lines after it. " +
			"Take `doc_id` and `since` from a line of workload_logs called with include_ids (its `id` and `time`), and pass the pod_names, " +
			"node_names and dispatch_count that search used, so the context stays in the same pods. Read-only. " +
			"Returns {total, returned, truncated, lines:[{id, line, time, message, pod, node, stream, dispatch_count}]}, oldest first; " +
			"`line` counts from the line asked about, negative before it and positive after it, and that line itself is not repeated. " +
			"Bounded in count and size: `truncated` is true when a message was cut or lines were left out, the farthest ones first.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workload_id":    prop("string", "Workload ID"),
				"doc_id":         prop("string", "Document ID of the line: the `id` of a workload_logs line"),
				"since":          prop("string", "Time of the line: the `time` of that workload_logs line, UTC RFC 3339"),
				"limit":          prop("integer", fmt.Sprintf("Lines on each side, default %d, at most %d", defaultContextLines, maxContextLines)),
				"pod_names":      prop("string", "Only these pods, comma separated"),
				"node_names":     prop("string", "Only pods on these nodes, comma separated (ignored when pod_names is set)"),
				"dispatch_count": prop("integer", "Only the run with this dispatch count"),
			},
			"required": []string{"workload_id", "doc_id", "since"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			docID := getStr(p, "doc_id")
			since := getStr(p, "since")
			if id == "" || docID == "" || since == "" {
				return nil, fmt.Errorf("workload_id, doc_id and since are required")
			}
			body := map[string]any{"since": since, "limit": clampedInt(p, "limit", defaultContextLines, maxContextLines)}
			if v := strings.TrimSpace(getStr(p, "pod_names")); v != "" {
				body["podNames"] = v
			}
			if v := strings.TrimSpace(getStr(p, "node_names")); v != "" {
				body["nodeNames"] = v
			}
			if n, ok := getInt(p, "dispatch_count"); ok && n > 0 {
				body["dispatchCount"] = n
			}
			out, err := APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/logs/"+url.PathEscape(docID)+"/context", body)
			if err != nil {
				return nil, err
			}
			return compactContextReply(out), nil
		},
	}
}

func workloadArcLogs() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workload_arc_logs",
		Description: "Search the log of the Actions Runner Controller for the lines about a CI/CD workload (AutoscalingRunnerSet or EphemeralRunner): " +
			"why a runner set was not created or a runner did not start. Read-only. Returns a list with one result per search the workload needs " +
			"(one for a runner set; two for an ephemeral runner, by its runner and by its scale set), each " +
			"{total, returned, truncated, lines:[{time, message, pod, node, stream}]}, newest first unless order is asc, bounded in count and size. " +
			"`truncated` is true when lines were left out, a message was cut, or more lines matched than returned: narrow the time range or page with `offset`.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": searchWindowSchema(map[string]any{
				"workload_id": prop("string", "Workload ID"),
			}),
			"required": []string{"workload_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "workload_id")
			if id == "" {
				return nil, fmt.Errorf("workload_id is required")
			}
			body, err := searchWindow(p, defaultLogLimit)
			if err != nil {
				return nil, err
			}
			out, err := APICall(ctx, http.MethodPost, "/workloads/"+url.PathEscape(id)+"/arclogs", body)
			if err != nil {
				return nil, err
			}
			offset, _ := body["offset"].(int)
			return compactLogReplies(out, offset), nil
		},
	}
}
