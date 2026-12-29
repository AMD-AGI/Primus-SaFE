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
	"time"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

func clusterTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		clusterList(),
		clusterGet(),
		clusterCreate(),
		clusterUpdate(),
		clusterDelete(),
		clusterManageNodes(),
		clusterLogs(),
		clusterGPUStats(),
		clusterStorageNodes(),
		clusterOpsRead(),
	}
}

func clusterOpsRead() *mcpserver.MCPTool {
	return restTool("cluster_ops_read",
		"Run a read-only command on a cluster's data-plane master over SSH (kubectl get/describe/logs/top, autopilot). "+
			"Autopilot on crusoe lives in namespace autopilot: prefer kubectl -n autopilot logs deploy/autopilot-provisioner|gateway|... --tail=200. "+
			"--follow and -o yaml|json are refused, and describe leaves environment variables out. "+
			"Only a trusted operations-agent client that acts for a system administrator may call this; prefer before node_ops_read.",
		map[string]any{
			"cluster_id":      prop("string", "Cluster ID"),
			"command":         prop("string", "Allowlisted master command, e.g. kubectl -n autopilot logs deploy/autopilot-provisioner --tail=200"),
			"timeout_seconds": prop("integer", "Timeout in seconds, 1–60, default 30"),
		},
		restCall{method: http.MethodPost, path: "/clusters/%s/ops-read", pathArgs: []string{"cluster_id"},
			required: []string{"command"},
			timeout:  70 * time.Second, // covers server max of 60s plus hop overhead
			body:     []bodyField{{"command", "command"}, {"timeout_seconds", "timeoutSeconds"}}})
}

func clusterGPUStats() *mcpserver.MCPTool {
	return restTool("cluster_gpu_stats",
		"Get the hourly GPU statistics of a cluster (allocation and utilization) by cluster, workspace, namespace, node or workload. "+
			"System administrators read every dimension; other users read the dimensions workspace, namespace and workload of a workspace they can read, "+
			"which they have to name. Keep the time range short: every hour of every item is one record.",
		map[string]any{
			"cluster_id":      prop("string", "Cluster ID"),
			"dimension":       propEnum("string", "What the statistics are grouped by", []string{"cluster", "workspace", "namespace", "node", "workload"}),
			"start_time":      prop("string", "Start of the time range, RFC 3339, e.g. 2026-11-03T08:00:00Z"),
			"end_time":        prop("string", "End of the time range, same format"),
			"workspace_id":    prop("string", "Only this workspace, for the dimension workspace"),
			"namespace":       prop("string", "Only this namespace, which is a workspace ID, for the dimensions namespace and workload"),
			"node_id":         prop("string", "Only this node, for the dimension node"),
			"workload_id":     prop("string", "Only this workload, for the dimension workload"),
			"page":            prop("integer", "Page number, from 1"),
			"page_size":       prop("integer", "Records per page, default 50, at most 10000"),
			"order_by":        prop("string", "Sort field: utilization or allocated_gpu_count, default the hour"),
			"order_direction": propEnum("string", "Sort order, default desc", []string{"desc", "asc"}),
		},
		restCall{method: http.MethodGet, path: "/clusters/%s/gpu-aggregation/%s/hourly-stats", pathArgs: []string{"cluster_id", "dimension"},
			required: []string{"start_time", "end_time"},
			query: []bodyField{{"start_time", "start_time"}, {"end_time", "end_time"}, {"workspace_id", "workspace"}, {"namespace", "namespace"},
				{"node_id", "node"}, {"workload_id", "workload_name"}, {"page", "page"}, {"page_size", "page_size"},
				{"order_by", "order_by"}, {"order_direction", "order_direction"}}})
}

func clusterStorageNodes() *mcpserver.MCPTool {
	return restTool("cluster_storage_nodes",
		"List the nodes of a cluster with their data disks: how many each has, how many a storage cluster uses and which one. "+
			"System administrators only by default.",
		map[string]any{"cluster_id": prop("string", "Cluster ID")},
		restCall{method: http.MethodGet, path: "/clusters/%s/storagenodes", pathArgs: []string{"cluster_id"}})
}

// clusterCreateFields are the arguments of cluster_create and their REST fields.
var clusterCreateFields = []bodyField{
	{"name", "name"},
	{"nodes", "nodes"},
	{"ssh_secret_id", "sshSecretId"},
	{"kube_spray_image", "kubeSprayImage"},
	{"kube_pods_subnet", "kubePodsSubnet"},
	{"kube_service_address", "kubeServiceAddress"},
	{"kube_version", "kubernetesVersion"},
	{"description", "description"},
	{"kube_network_plugin", "kubeNetworkPlugin"},
	{"kube_api_server_args", "kubeApiServerArgs"},
	{"labels", "labels"},
	{"is_protected", "isProtected"},
	{"is_control_plane", "isControlPlane"},
	{"kubelet_max_pods", "kubeletMaxPods"},
	{"node_local_dns_ip", "nodeLocalDNSIP"},
	{"adopt", "adopt"},
	{"control_plane_ips", "controlPlaneIps"},
	{"apiserver_port", "apiserverPort"},
	{"apiserver_server_name", "apiserverServerName"},
	{"node_template_id", "nodeTemplateId"},
}

// clusterInstallArgs are the arguments cluster_create cannot do without when it installs Kubernetes.
var clusterInstallArgs = []string{"name", "ssh_secret_id", "nodes", "kube_spray_image", "kube_pods_subnet", "kube_service_address", "kube_version", "node_local_dns_ip"}

// checkClusterCreateArgs returns an error that names the arguments cluster_create misses. A
// cluster is adopted by its registered control plane nodes, or by their IPs, which takes the
// SSH secret to read the kubeconfig with.
func checkClusterCreateArgs(p map[string]any) error {
	required, purpose := clusterInstallArgs, "to install a cluster"
	if adopt, _ := getBool(p, "adopt"); adopt {
		required, purpose = []string{"name"}, "to adopt a cluster"
		if !given(p, "nodes") {
			if !given(p, "control_plane_ips") {
				return fmt.Errorf("nodes or control_plane_ips required %s", purpose)
			}
			required = append(required, "ssh_secret_id")
		}
	}
	var missing []string
	for _, arg := range required {
		if !given(p, arg) {
			missing = append(missing, arg)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s required %s", strings.Join(missing, ", "), purpose)
	}
	return nil
}

func clusterList() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_list",
		Description: "List all available clusters. Must call this tool to get cluster_id before creating a workspace.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			return APICall(ctx, http.MethodGet, "/clusters", nil)
		},
	}
}

func clusterGet() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_get",
		Description: "Get detailed information of a specific cluster, including endpoint, node list, Kubernetes version, etc.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cluster_id": prop("string", "Cluster ID"),
			},
			"required": []string{"cluster_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodGet, fmt.Sprintf("/clusters/%s", url.PathEscape(getStr(p, "cluster_id"))), nil)
		},
	}
}

func clusterCreate() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "cluster_create",
		Description: "Create a new Kubernetes cluster, or with adopt register one that runs already. " +
			"Installing needs nodes, kube_spray_image, kube_pods_subnet, kube_service_address, kube_version and node_local_dns_ip, with ssh_secret_id; " +
			"adopting needs the control plane instead, as nodes that are registered already or as control_plane_ips with ssh_secret_id.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":                 prop("string", "Cluster name (unique identifier)"),
				"nodes":                propArray("Control plane node ID list", map[string]any{"type": "string"}),
				"ssh_secret_id":        prop("string", "ID of the SSH secret used to log in to the nodes"),
				"kube_spray_image":     prop("string", "KubeSpray image address"),
				"kube_pods_subnet":     prop("string", "Pod subnet, e.g. '10.0.0.0/16'"),
				"kube_service_address": prop("string", "Service address range, e.g. '10.96.0.0/16'"),
				"kube_version":         prop("string", "Kubernetes version, e.g. '1.32.5'"),
				"node_local_dns_ip":    prop("string", "NodeLocal DNS IP, e.g. '169.254.25.10'"),
				"description":          prop("string", "Cluster description (optional)"),
				"kube_network_plugin":  propEnum("string", "Network plugin, default 'flannel'", []string{"flannel", "calico", "cilium"}),
				"kube_api_server_args": propObject("API Server extra arguments (optional)"),
				"labels":               propObject("Cluster labels (optional)"),
				"is_protected":         prop("boolean", "Whether to protect the cluster, default false"),

				"is_control_plane":      prop("boolean", "Whether the cluster is the control plane of the platform, default false; not with adopt"),
				"kubelet_max_pods":      prop("integer", "Maximum number of pods on each node (optional)"),
				"adopt":                 prop("boolean", "Register a cluster whose Kubernetes runs already instead of installing one, default false"),
				"control_plane_ips":     propArray("adopt only: IPs of the control plane nodes, from which the kubeconfig is read over SSH; not needed with nodes", map[string]any{"type": "string"}),
				"apiserver_port":        prop("integer", "adopt only: port of the Kubernetes API server, default 6443"),
				"apiserver_server_name": prop("string", "adopt only: TLS server name sent to the Kubernetes API server (optional)"),
				"node_template_id":      prop("string", "adopt only: node template whose addons are installed on the nodes, default none"),
			},
			"required": []string{"name"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			if err := checkClusterCreateArgs(p); err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodPost, "/clusters", restBody(p, clusterCreateFields))
		},
	}
}

func clusterUpdate() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_update",
		Description: "Update cluster configuration. Omitted fields are left unchanged.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cluster_id":       prop("string", "Cluster ID"),
				"is_protected":     prop("boolean", "Whether to protect the cluster"),
				"is_control_plane": prop("boolean", "Whether the cluster is a control plane"),
				"labels":           propObject("User-defined labels"),
				"kube_spray_image": prop("string", "KubeSpray image address"),
				"kube_version":     prop("string", "Kubernetes version, e.g. '1.35.4'"),
				"kubelet_max_pods": prop("integer", "Maximum number of pods on each node. A change can run the KubeSpray upgrade over every node of the cluster"),
			},
			"required": []string{"cluster_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "cluster_id")
			body := map[string]any{}
			if v, ok := p["is_protected"]; ok {
				body["isProtected"] = v
			}
			if v, ok := p["is_control_plane"]; ok {
				body["isControlPlane"] = v
			}
			if v, ok := p["labels"]; ok {
				body["labels"] = v
			}
			if v := getStr(p, "kube_spray_image"); v != "" {
				body["kubeSprayImage"] = v
			}
			if v := getStr(p, "kube_version"); v != "" {
				body["kubernetesVersion"] = v
			}
			if v := p["kubelet_max_pods"]; v != nil {
				body["kubeletMaxPods"] = v
			}
			return APICall(ctx, http.MethodPatch, fmt.Sprintf("/clusters/%s", url.PathEscape(id)), body)
		},
	}
}

func clusterDelete() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_delete",
		Description: "Delete a cluster. Note: cluster must not be protected and have no running workloads",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cluster_id": prop("string", "Cluster ID"),
			},
			"required": []string{"cluster_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodDelete, fmt.Sprintf("/clusters/%s", url.PathEscape(getStr(p, "cluster_id"))), nil)
		},
	}
}

func clusterManageNodes() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_manage_nodes",
		Description: "Manage cluster nodes (add or remove nodes)",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cluster_id": prop("string", "Cluster ID"),
				"node_ids":   propArray("Node ID list", map[string]any{"type": "string"}),
				"action":     propEnum("string", "Action type", []string{"add", "remove"}),
				"force": prop("boolean", "For remove: take a node out of its workspace first even while workloads still run on it, default false (such a request is refused). "+
					"The node leaves the cluster, so what runs on it does not survive"),
			},
			"required": []string{"cluster_id", "node_ids", "action"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "cluster_id")
			return APICall(ctx, http.MethodPost, fmt.Sprintf("/clusters/%s/nodes", url.PathEscape(id)), restBody(p, processNodesFields))
		},
	}
}

func clusterLogs() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "cluster_logs",
		Description: "Get cluster creation/operation logs",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cluster_id":    prop("string", "Cluster ID"),
				"tail_lines":    prop("integer", "Return last N lines of logs, default 1000"),
				"since_seconds": prop("integer", "Return logs from last N seconds (optional)"),
			},
			"required": []string{"cluster_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "cluster_id")
			q := url.Values{}
			setQuery(q, p, "tail_lines", "tailLines")
			setQuery(q, p, "since_seconds", "sinceSeconds")
			qs := ""
			if len(q) > 0 {
				qs = "?" + q.Encode()
			}
			return APICall(ctx, http.MethodGet, fmt.Sprintf("/clusters/%s/logs%s", url.PathEscape(id), qs), nil)
		},
	}
}
