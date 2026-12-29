# SaFE troubleshooting recipes

Always start from the workload detail: `workload_get`. Fields that matter: `phase`, `message`, `conditions[]` (AdminScheduled, AdminDispatched, K8sRunning, K8sFailed, ...), `pods[]` (`phase`, `adminNodeName`, `containers[].reason`, `containers[].exitCode`), `queuePosition`, `dispatchCount`.

## Workload Pending
1. `message` names the stage: waiting in the queue, waiting for capacity, or not schedulable.
2. Queue: `queuePosition` > 0 means other workloads are ahead in the workspace; priority (0/1/2) and the workspace `queuePolicy` / `enablePreempt` decide order.
3. Capacity: compare requested `resources` (gpu x replica) with the workspace's `availQuota` (`workspace_get`), with `flavor_avail` for the workspace's flavor (one node's capacity, to see whether one replica fits a node) and with `node_list` (`workspace_id`, `available=true`, `brief=true`). A multi-node job needs all replicas placed at once (gang scheduling): reduce replicas or wait.
4. Workspace has `currentNodeCount` 0 or fewer than `targetNodeCount`: nodes are not yet added; an admin has to add them.
5. Nodes unavailable (taints): `node_list` with `workspace_id` and `available=false`, and read each `message`. For a functional test on tainted hardware, a workload may be submitted with `isTolerateAll: true`.
6. The console phase can lag the real pod state; confirm with `pods[].phase`.

## Workload Failed
1. `message` and the `K8sFailed` condition usually include pod, node, container, reason and exit code.
2. Reason `OOMKilled` (`pods[].containers[].reason`): raise `memory` (and `sharedMemory` for data loaders). Exit code 137 alone is not OOM: it is any SIGKILL, so an eviction or a deliberate stop also gives 137; check `reason` and the pod's failed message. Other non-zero codes: the application failed; read the logs.
3. Logs: live pod `workload_pod_logs` with `tail_lines` 200; after the pod is gone use `workload_logs` (add `keywords` such as `error` to cut it down).
4. Multi-node NCCL/RCCL connection errors: network interface or RDMA device names (`NCCL_SOCKET_IFNAME`, `NCCL_IB_HCA`) differ from the cluster default for that node type; set them per job via `env`.
5. `dispatchCount` > 1 or `maxRetry` > 0: the job was retried/failed over; training resumes only from checkpoints written to workspace storage, not pod-local paths.

## Image pull failures
1. Pod container `reason` is ErrImagePull / ImagePullBackOff, or `workload_events` contain "failed to pull image".
2. Check the exact image string in `images[]` (registry, repo, tag; the tag must exist).
3. Private registry: the workspace/user needs an image-pull secret (`secret_list`); see events for "unauthorized".
4. Registry unreachable from the cluster (proxy/DNS/firewall): ask the cluster admin; a different mirror may be needed.

## Node unhealthy / unavailable
1. Prefer `cluster_ops_exec` on the node's cluster (kubectl get/describe nodes, pods, events; autopilot status) before logging into the host.
2. `node_get`: `phase` (Ready vs SSHFailed, ManagedFailed, ...), `available`, `message`.
3. `available=false` with taints: a health check failed (GPU, RDMA, storage monitor) or the node is cordoned/draining or reserved. The taint name identifies the failing monitor.
4. Recent history: `opsjob_list` with `type` reboot / preflight (no node filter: match the node in each job's inputs); `node_reboot_logs`; `node_pod_logs` for the node agent pod. Host-level checks on a managed node: `node_ops_exec` (external nodes are refused).
5. Remedies (admin only, confirm first): keep new workloads off the node with a NoSchedule taint (`node_update`), reboot (opsjob), fix or disable the failing monitor, remove node from workspace.

## Permission errors
401: key missing/expired (`apikey_current`). 403: the user's role or workspace membership does not allow the action; `user_self` shows roles and workspaces.
