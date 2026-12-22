# SaFE tool and field reference

The SaFE MCP tools (see SKILL.md) take snake_case arguments; the REST API behind them uses camelCase fields, shown in parentheses where they differ. Errors come back as the HTTP status plus SaFE's `errorCode` (404 NotFound, 401/403 auth) and, for a client error (4xx) whose body has one, the apiserver's one-line reason for the refusal (`errorMessage`, at most 300 characters); the message of any other status, a server error's included, is not passed on, and neither the code nor the message is if the error body is over 64 KiB. List tools take `offset` (default 0) and `limit`.

## Read tools
- `user_self`: the caller (`roles`, `workspaces`, `managedWorkspaces`). `apikey_current`: the key in use, not the user.
- `cluster_list`, `cluster_get`, `cluster_logs`.
- `workspace_list`, `workspace_get`: `flavorId`, `scopes`, `currentNodeCount`, `targetNodeCount`, `phase`, `queuePolicy`, `enablePreempt`.
- `flavor_list`, `flavor_get`, `flavor_avail` (what one node of that flavor offers: its capacity minus the configured reserves, a per-node figure and not free resources; the workspace's remaining quota is `availQuota` of `workspace_get`).
- `workload_list` filters: `workspace_id`, `cluster_id`, `user_id` (the caller's own workloads: the id from `user_self`; without it the list is not limited to the caller's own workloads, other users' included), `user_name` (fuzzy), `phase` and `kind` (comma separated for several), `workload_id` (fuzzy), `description` (fuzzy), `since` / `until` (creation time, UTC RFC 3339), `scale_runner_set`, `scale_runner_id`, `env_key`, `env_value`, `sort_by`, `order`, `limit`, `offset`.
- `workload_get`: adds `images`, `entryPoints` (Base64), `conditions`, `pods`, `nodes`, `env`.
- `workload_pending_reason`: `{reason}`, one sentence for a Pending workload or a NotReady service, empty in any other phase. `workload_service`: `port`, `type`, `clusterIp`, `internalDomain`, `externalDomain`.
- `workload_pod_containers`, `workload_pod_logs` (`tail_lines`, `container`, `since_seconds`).
- `workload_logs` and `workload_events` (read-only searches): `since` / `until` (UTC RFC 3339), `limit` (default 100 / 50, at most 200), `offset`, `order` (default `desc`). `workload_logs` also takes `keywords`, `pod_names`, `node_names`, `dispatch_count` and returns `{total, returned, truncated, lines:[{time, message, pod, node, stream, dispatch_count}]}`; long lines are cut and the result is capped in size. `truncated` is true when lines were left out, a message was cut, or more lines matched than returned; `total` is only a lower bound when `totalIsLowerBound` is true. With `include_ids` every line also has `id`.
- `workload_log_context` (`doc_id`, `since`, `limit` per side, default 20, at most 100, and the `pod_names`, `node_names`, `dispatch_count` of the search the line came from): the lines before and after one line, oldest first, each with `line`, its distance from that line (negative before, positive after). `doc_id` and `since` are the `id` and `time` of a `workload_logs` line.
- `workload_arc_logs` (`since`, `until`, `limit`, `offset`, `order`): the runner controller's log about an AutoscalingRunnerSet or EphemeralRunner workload, as a list of results shaped like the one of `workload_logs`.
- `node_list` filters: `workspace_id`, `cluster_id`, `flavor_id`, `node_id`, `phase`, `available`, `brief`, `limit`. `node_get`, `node_status`, `node_reboot_logs`, `node_pod_logs` (the node agent's log: the last `tail_lines` lines, newest last), `node_export`.
- `opsjob_list` filters: `cluster_id`, `workspace_id`, `user_name`, `phase`, `type`, `job_name`, `since`, `until`. `opsjob_get`.
- `secret_list` (`type`, `workspace_id`): id, name, type, workspaces, owner; never a value.
- `apikey_list`.
- `workload_logs_download` is NOT read-only: it creates a log-dump OpsJob and waits for it. Use `workload_logs` to read logs in chat.

## Write tools (each needs the user's approval)
- `workload_create`. Core arguments: `display_name`, `workspace_id`, `kind` (PyTorchJob, TorchFT, Deployment, StatefulSet, Authoring, RayJob, DynamoDeployment, InferaDeployment, Sandbox, AutoscalingRunnerSet, GithubRunner), `images[]`, `resources[] {replica, cpu, gpu, memory, sharedMemory, ephemeralStorage, ephemeralStorageLimit}`, `entry_points[]` (Base64, index-aligned with `resources`), `priority`, `max_retry`, `timeout`, `pending_timeout`, `env`, `is_tolerate_all`. Look up valid workspace and flavor IDs first.
  - Placement: `specified_nodes`, `excluded_nodes`, `nodes_affinity` (required / preferred), `customer_labels`, `force_host_network`.
  - Storage and secrets: `use_workspace_storage`, `workspace_storage_read_only`, `hostpath[]`, `secrets[] {id, type, asEnv}`.
  - Serving: `service`, `liveness`, `readiness`; `dynamo_options` / `infera_options` `{backendFramework, kvTransferBackend, serviceRoles[], multinodeRoles[]}` (`idleRoles[]` for Infera).
  - Scheduling and metadata: `dependencies[]`, `cron_jobs[] {schedule, action}` (`schedule` is a UTC time to the minute, `action` is `start`: the workload is held until then), `ttl_seconds_after_finished`, `preheat`, `is_supervised`, `workload_id`, `owner_id`, `labels`, `annotations`, `description`.
  - Arguments that need a grant or a system administrator: `privileged`, `low_utilization_exempt`, `user_entity {id, name}`, `user_dir_mounts`.
  - `docker_in_pod`: the pods get a Docker endpoint (`DOCKER_HOST`); the image brings its own Docker CLI or SDK. No grant in a workspace with external capacity, where it runs and pulls images but refuses `docker build`, privileged containers, user-defined networks and bind mounts of paths outside the pod's volumes; elsewhere it needs `workload/privileged` (`workload/cicd-privileged` for CI/CD kinds). A `Sandbox` with egress control cannot use it. It cannot be changed after creation.
- `workload_update` (`workload_id` plus only what changes): `priority`, `images[]`, `entry_points[]`, `resources[]`, `env`, `description`, `timeout`, `pending_timeout`, `max_retry`, `service`, `cron_jobs[]`, `low_utilization_exempt`. Lists and objects replace the old value whole.
- `workload_resume` (`workload_id` plus the arguments of `workload_create`): creates the stopped workload again under its ID. Pass the settings `workload_get` returns; an argument left out takes its default, so without `docker_in_pod` the workload resumes with no Docker endpoint. For an `EphemeralRunner` or `UnifiedJob` whose `env` names a scale set (`SCALE_RUNNER_SET_ID`): if that scale set resolves in the same workspace and cluster, its Docker in Pod setting applies, whatever `docker_in_pod` says; if it does not, `docker_in_pod` applies, and a resume that leaves it out is refused.
  - `workload_get` does not return `labels`, `annotations`, `owner_id`, `workspace_storage_read_only`, `user_dir_mounts`, `dynamo_options` and `infera_options`, and returns `pending_timeout` only while the workload is pending: take these from the arguments the workload was created with.
  - `kind` also takes `UnifiedJob` and `EphemeralRunner`, the kinds of the jobs a scale set starts.
  - An entry of `cron_jobs` must lie in the future: leave out one whose time has passed.
  - An `AutoscalingRunnerSet` or `GithubRunner` does not keep its GitHub credential: pass it again in `env`, as `GITHUB_PAT` or `RUNNER_TOKEN`.
- `workload_stop`, `workload_delete`, `workload_batch_stop`, `workload_batch_delete` (`workload_ids`).
- `node_update` (labels, taints, flavor; `taints` replaces the whole list), `node_reboot`, `node_create`, `node_delete`; `workspace_manage_nodes` (add/remove nodes), `workspace_update`, `workspace_scale`, `workspace_create`, `workspace_delete`; `cluster_create`, `cluster_update`, `cluster_manage_nodes`, `cluster_delete`.
- `opsjob_create` (types such as addon, preflight, reboot, dumplog), `opsjob_stop`, `opsjob_delete`.
- `apikey_create`, `apikey_delete`.
