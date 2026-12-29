---
name: primus-safe
description: Primus-SaFE (GPU cluster platform on Kubernetes) product knowledge and operations. Use to answer questions about workspaces, workloads, nodes, flavors, opsjobs, API keys, and to list, inspect, troubleshoot or operate them through the SaFE MCP tools.
---

# Primus-SaFE

SaFE manages GPU clusters (Kubernetes + ROCm): it schedules workloads onto workspaces, manages nodes, and records faults. Answer from live data; never guess IDs.

## How to reach SaFE

Use the SaFE MCP tools (streamable HTTP endpoint `<SAFE_URL>/api/v1/safe-mcp/mcp`, header `Authorization: Bearer <the user's own SaFE API key>`; `GET .../safe-mcp/mcp/info` lists the tool names). Reads and writes alike go through these tools, so nothing in SaFE needs a shell, a script or a sandbox. Every call runs as the owner of the key, with that user's permissions.

- If the tools are not available in this session, say so and give the endpoint; do not fall back to curl.
- Never print the API key or write it to a file. When inspecting workloads or pods, never expand or quote environment variables, secrets or tokens; summarize env only by variable names when needed.
- Arguments are snake_case (`workload_id`, `workspace_id`, `cluster_id`, `phase`, `limit`). List tools take `limit` / `offset` and return `{"totalCount":N,"items":[...]}`.

## Concepts

- **Cluster**: a Kubernetes cluster managed by SaFE. `clusterId`.
- **Workspace**: a quota/queue unit inside a cluster: a set of nodes of one flavor, a queue policy, `scopes` (Train, Infer, Authoring, CICD, Sandbox) that say which workload kinds it accepts, and mounted volumes. Users submit workloads into a workspace. `workspaceId`.
- **Workload**: the unit of work. `groupVersionKind.kind`: PyTorchJob (distributed training), TorchFT (fault-tolerant training), Deployment / StatefulSet (serving), Authoring (interactive dev box), AutoscalingRunnerSet (CI runners), Sandbox. Phases: Pending, Running, Succeeded, Failed, Stopped (Updating / NotReady for services). `priority` 0 low / 1 medium / 2 high.
- **Node**: a machine in a cluster, belonging to at most one workspace. `phase` Ready or a failure phase (SSHFailed, ManagedFailed, ...); `available=false` plus a `message` means unschedulable (taints, health-check failure).
- **Flavor** (node flavor): a hardware shape (CPU, memory, GPU product and count, disks, RDMA). A workspace uses one flavor.
- **OpsJob**: an administrative job run by the platform: addon, preflight, reboot, dumplog, exportimage, and similar. Has its own phase and outputs.
- **API key**: per-user credential (`ak-...`); `apikey_current` describes the key in use. The key value is shown only at creation.

## Which tool answers what

| Question | Tool |
|---|---|
| Who am I, my roles and workspaces | `user_self` |
| Workspaces (filter: `cluster_id`) | `workspace_list`, `workspace_get` |
| Flavors; what one node of a flavor offers (per node, not free resources: a workspace's remaining quota is `availQuota` of `workspace_get`) | `flavor_list`, `flavor_get`, `flavor_avail` |
| Workloads (filters: `workspace_id`, `phase`, `kind`, `user_id`, `user_name`, `cluster_id`, `workload_id`, `since`, `until`, `limit`; "my workloads" is `user_id` from `user_self`, without it the list is not limited to the caller's own workloads, other users' included) | `workload_list` |
| One workload (conditions, pods, nodes) | `workload_get` |
| Why a workload is Pending or NotReady, in one sentence | `workload_pending_reason` |
| The Service of a workload (port, addresses inside and outside the cluster) | `workload_service` |
| Workload events (scheduling, image pulls, restarts) | `workload_events` |
| Live pod logs; the containers of a pod | `workload_pod_logs` (pass `tail_lines`, 100 to 200 is enough), `workload_pod_containers` |
| Stored workload logs, also after the pod is gone | `workload_logs` (filters: `keywords`, `pod_names`, `dispatch_count`, `since`, `until`) |
| The lines around one stored log line | `workload_log_context` (`doc_id` and `since` from a `workload_logs` line read with `include_ids`) |
| What the runner controller logged about a CI/CD workload | `workload_arc_logs` |
| Nodes (filters: `workspace_id`, `cluster_id`, `flavor_id`, `phase`, `available`, `brief`) | `node_list`, `node_get`, `node_status`, `node_reboot_logs`, `node_pod_logs`, `node_ops_read` |
| The faults recorded for a node (filters: `node_id`, `cluster_id`, `only_open`); a taint set by hand has none, `node_get` shows it | `fault_list`, `node_get` |
| Clusters | `cluster_list`, `cluster_get`, `cluster_logs`, `cluster_ops_read` |
| Hourly GPU allocation and utilization of a cluster, workspace, node or workload; the data disks of its nodes | `cluster_gpu_stats`, `cluster_storage_nodes` |
| Addons (Helm releases) of a cluster and their health | `addon_list`, `addon_get` |
| Who can use a workspace; which workspaces accept access requests | `workspace_members`, `workspace_catalog` |
| The limits that apply to a user in a workspace; the tiers and personal limits of its members | `workspace_effective_policy`, `workspace_member_policies` |
| Another user: ID by name or email, record, workspaces, settings | `user_list`, `user_get`, `user_workspaces`, `user_settings_get` |
| OpsJobs (filters: `phase`, `type`, `workspace_id`) | `opsjob_list`, `opsjob_get` |
| Image-pull and SSH secrets (names only, never values) | `secret_list`, `secret_get` |
| Stored logs of the SaFE services themselves (system administrators) | `service_logs` |
| My API keys | `apikey_list`, `apikey_current` |

`workload_logs` and `workload_events` return a bounded amount, newest first unless you pass `order` asc; `node_pod_logs` returns the last `tail_lines` lines of the node agent's log in log order, newest last. `truncated: true` means entries were left out, text was cut, or more matched than came back. For `workload_logs` and `workload_events`, narrow with `since` / `until` or page with `offset`; `workload_logs` also takes `keywords` and `pod_names`. `workload_arc_logs` is bounded and paged the same way; `workload_log_context` returns up to `limit` lines on each side of a line. For `node_pod_logs`, ask for a recent window (`since_seconds`) or fewer lines; it has no paging.

## Changing things

Writes are tools too: `workload_create`, `workload_update`, `workload_stop`, `workload_resume`, `workload_delete`, `workload_batch_stop`, `workload_batch_delete`; `workspace_create`, `workspace_update`, `workspace_scale`, `workspace_manage_nodes`, `workspace_delete`; `workspace_update_teams`, `workspace_set_tiers`, `workspace_set_member_policy`, `workspace_batch_member_policies`, `workspace_set_important_user`; `node_create`, `node_update`, `node_reboot`, `node_retry`, `node_delete`, `node_batch_delete`; `fault_stop`, `fault_delete`; `cluster_create`, `cluster_update`, `cluster_manage_nodes`, `cluster_delete`; `addon_create`, `addon_update`, `addon_delete`; `opsjob_create`, `opsjob_stop`, `opsjob_delete`; `secret_create`, `secret_update`, `secret_delete`; `user_update`, `user_settings_update`; `apikey_create`, `apikey_delete`. Field reference in `references/api-cheatsheet.md`.

- Call `cluster_list`, `flavor_list` and `workspace_list` before creating a workspace or workload, and use the IDs they return.
- Every write needs the user's approval. A host that holds write tools shows an approval card; in one that does not, ask in chat and wait for a yes. Either way say in one line what you are about to do and to which IDs. If the user denies, nothing was done: say so.
- Never remove, stop or reboot more than what the user named.

## The whole log as a file (the one case that needs the sandbox)

`workload_logs` is for reading in chat. Only when the user wants the complete log of a workload as a file, make the sandbox download it (it creates a log-dump OpsJob and can take minutes, so confirm first). `SAFE_URL` (base URL, no trailing slash) and `SAFE_API_KEY` (the user's own key) are normally in the sandbox environment; ask the user for the URL if it is not, and never print the key:

```
curl -L -o <file> -H "Authorization: Bearer $SAFE_API_KEY" -H 'Content-Type: application/json' -d '{}' "$SAFE_URL/api/v1/workloads/<id>/logs/download"
```

## Troubleshooting (short form; details in `references/troubleshooting.md`)

1. `workload_get`: read `phase`, top-level `message`, `conditions`, `pods[].containers[].reason/exitCode`, `queuePosition`.
2. Pending: `workload_pending_reason` gives the cause in one sentence; `message` says why (in queue, no capacity, gang placement impossible, workspace has no available nodes). Check `node_list` with `workspace_id` and `available=false`, and `flavor_avail`; `workload_events` shows what the scheduler said.
3. Failed: exit code and reason from the pod; then `workload_pod_logs` (live) or `workload_logs` (stored).
4. Image pull errors: `workload_events` and the pod container `reason` (ErrImagePull, ImagePullBackOff): wrong image name/tag, missing registry secret (`secret_list`), registry unreachable.
5. Node unhealthy: `node_get` for `phase`, `available`, `message` (taints from failed health checks); recent `opsjob_list` of type reboot/preflight for that node; `node_pod_logs` for the node agent.

Report what the data shows, name the likely cause, then suggest the fix; do not change anything the user did not ask for.
