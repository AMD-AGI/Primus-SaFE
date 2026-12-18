# Nodes, OpsJobs and clusters: what an ordinary user can see and cannot do

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/node.md, SaFE/docs/apis/ops-job.md, SaFE/docs/apis/cluster.md
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.

## Answer notes

- An ordinary user has read-only access to nodes and clusters: they can see the nodes of the current workspace (phase, available, message) and the Homepage quota cards; cordon/drain/reboot and the like are system-admin only, so for an abnormal node contact an administrator.
- An OpsJob is a background operations task of the platform; the types an ordinary member can create are limited (dumplog, download, prewarm, exportimage); preflight (Bench), addon and reboot need higher permissions.

## Entries

### [g4-16] How does an ordinary user see node status? How do I read the message when available=false?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/administration/manage-nodes.md:13-28,147-161,258-296; SaFE/docs/apis/node.md:63-195,616-650; SaFE/apis/pkg/apis/amd/v1/node_types.go:203-233; SaFE/apiserver/pkg/handlers/resources/node.go:1296-1330; Web/apps/safe/src/components/layout/BaseMenu.vue:539-544; Web/apps/safe/src/pages/Nodes/index.vue:863-866; Web/apps/safe/src/router/index.ts:267-272
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/

Ordinary user: console System → Nodes (the menu is open to everyone, and the list is limited to the nodes of the currently selected workspace), or GET /api/v1/nodes?workspaceId=... (you can add available=false, brief=true). Each node has phase (Ready, Managing, SSHFailed, HostnameFailed, ManagedFailed, Unmanaging, UnmanagedFailed), available (whether it is schedulable), message (the reason it is unavailable), totalResources/availResources, and the workloads running on it. The values of message (code): "node's status is not ready", "node is not managed", "node is deleting", "node is unschedulable" (cordoned at the Kubernetes level), or "node has taints: ["primus-safe.<id>=..."]". primus-safe.<id> is a taint added automatically after a Node Agent monitor item fails, and the id is the monitor item ID (for example 201 is network, 309 is WekaFS CSI). Resources on an unavailable node count toward abnormalQuota and not availQuota, and the availResources of such a node shows 0. An ordinary user has read-only access to nodes and cannot change them; System → Faults is visible only to system administrators (the read-only role included).

### [g4-17] Can an ordinary user or a workspace administrator cordon / drain a node?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/administration/manage-users.md:191-193; docs-site/docs/administration/manage-nodes.md:224-256,364; SaFE/apiserver/pkg/handlers/resources/node.go:216-232,769-790; SaFE/charts/primus-safe-cr/templates/user/role.yaml:84-87
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/

No, only system-admin can. Cordon adds a NoSchedule taint to the node and drain adds a NoExecute taint (and evicts the current pods); do it with PATCH /api/v1/nodes/{id}, body {"taints":[{"key":...,"value":...,"effect":...}]}, where the key automatically gets the primus-safe. prefix and an empty taints list clears them; in the console it is System → Nodes → Edit. Members and workspace-admin have read-only access to nodes; changing taints, labels, flavor, addresses, retry and deletion are all system-admin permissions (the docs-site manage-users page says so explicitly, and the comment on authorizeNodeChange in the code also says the rule will not match a permission "granted to workspace members"). MCP: in main, node_cordon, node_drain and node_uncordon were removed in #1121, leaving only node_update for changing taints. Whether a drained workload is rescheduled according to maxRetry is marked TODO by docs-site itself.

### [g4-15] The node looks broken; can I reboot it myself?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/ops_job.go:448-463; SaFE/apiserver/pkg/handlers/resources/node.go:216-232; SaFE/charts/primus-safe-cr/templates/user/role.yaml:84-99; Web/apps/safe/src/pages/Nodes/index.vue:283,1087-1092; docs-site/docs/administration/manage-nodes.md:304-320
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/

No. A reboot is an OpsJob of type=reboot, whose creation requires update permission on the node, and among the built-in roles only system-admin has it; workspace-admin cannot either (the default role and workspace-admin have only read on nodes). In the console System → Nodes row actions, a node without workloads shows the Reboot button to all users (that column is not hidden by role), and a non-administrator who clicks it is rejected by the API with 403; this is a mismatch between the UI and the permissions. Steps: first look at the node's phase, available and message (entry g4-16); once you are sure it is a node problem, contact a system-admin (for channels see entry g4-20 in 16-help-channels.md). The administrator's way: System → Nodes → Reboot (the console shows Reboot only for nodes without workloads; if there are any, use Stop workloads first), use GET /api/v1/opsjobs/{jobId} to see Pending/Running/Succeeded/Failed, and GET /api/v1/nodes/{id}/reboot/logs for history. The docs-site administrator page describes the procedure but does not say who can do it.

### [g4-14] What is an OpsJob? Which ones can an ordinary user create, and which can they see?
Mark: code | docs-site: not covered | contains [unconfirmed] sentence (see body)
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/ops-job.md:1-14,185-215,221-243,369-385; SaFE/apiserver/pkg/handlers/resources/ops_job.go:306-346; SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-168,157-158; SaFE/apiserver/pkg/handlers/authority/access_controller.go:273-320; docs-site/docs/administration/manage-nodes.md:304-320
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/

An OpsJob is a background operations task of the platform (addon installation, node preflight, image save, reboot, etc.); POST /api/v1/opsjobs creates one, GET /opsjobs and /opsjobs/{id} query (requires the database to be enabled), POST /opsjobs/{id}/stop stops one, and DELETE deletes one. Types and who can create them (by the default `default` role): dumplog (download the whole workload log; the download on the Logs page is this): workspace members, who must be able to read that workload, and the platform must have OpenSearch and S3 enabled; download (Datasync pulls external data into workspace storage): members, who must be able to read the chosen secret, and the platform must have a download image configured; prewarm (Preheat on the Images page, pre-pulls an image onto all nodes of the workspace): members of that workspace; exportimage (Save Image): the workload's owner or someone with update permission; preflight (Bench): requires both opsjob/preflight create permission and workload/privileged, so only workspace-admin, an important user of that workspace, and system-admin, and an ordinary member gets 403; addon: requires addontemplate create permission, so only the workspace-admin of that workspace or system-admin; reboot: requires update permission on the node, so only system-admin. Viewing: members can list/get the preflight/download/dumplog jobs of their workspace ([unconfirmed: inferred from code, not run] the list must carry type and workspaceId, otherwise under the owner rule you can see only your own). Console entries: Artifacts → Bench (workspace level), Datasync, Images; System → Bench is the cluster-level entry for system-admin. docs-site covers only one OpsJob example, reboot, on the administrator page.

### [g4-18] Can an ordinary user see the cluster status? What can they see?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/routers.go:141-147; SaFE/apiserver/pkg/handlers/resources/cluster.go:206-248,269-280; SaFE/charts/primus-safe-cr/templates/user/role.yaml:100-108; SaFE/docs/apis/cluster.md:86-200; Web/apps/safe/src/router/index.ts:70-74,267-272; Web/apps/safe/src/pages/Homepage/index.vue:466-482

Part of it. The console has no Clusters page for ordinary users (System → Clusters, Faults, Usage, Flavors and Storage are all reachable only by system administrators, the read-only role included). An ordinary user can see: 1) the Homepage Available/Abnormal/Used quota cards and the "Cluster Health" node card (node count, available, abnormal and used for the current workspace); 2) System → Nodes (the nodes of the current workspace, see entry g4-16); 3) the API GET /api/v1/clusters and /clusters/{id}: the default role has read permission on cluster, and the response returns phase (Ready, Creating, Failed, Deleting), isProtected, isControlPlane, creationTime, etc.; infrastructure fields such as endpoint, secret id, pod subnet and node list are cleared for non-administrators. A self-read user with no role cannot read it. There is no public status page; which channel carries cluster fault or maintenance notices is not documented (see entry g4-20 in 16-help-channels.md). Docs vs code: SaFE/docs/apis/cluster.md writes list and detail as "No (Public endpoint)", while the code requires login (see the end of this file).

## Docs vs code differences

(Answer from code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.)

- Whether the cluster API needs login: SaFE/docs/apis/cluster.md:92,140 says "Authentication Required: No (Public endpoint)"; the code requires login and cluster read permission (resources/routers.go:141-147, resources/cluster.go:206-248), and non-administrators do not see the endpoint, secret id or subnets.
- The console System → Nodes also shows non-administrators the Reboot (node without workloads) and Stop workloads row actions (Web/apps/safe/src/pages/Nodes/index.vue:283,1087-1092), but reboot requires update permission on the node, which only system-admin has, so a non-administrator who clicks it gets 403.
- docs-site administration/manage-users.md:191-193 lists "change taints, labels, flavor, addresses, retry, delete" as system-admin permissions and does not list reboot; reboot is also system-admin only (resources/ops_job.go:448-463), so the docs omit it.
- Bench entry: docs-site administration/preflight-and-monitoring.md:17 says "System → Bench" (administrator); the console also has Artifacts → Bench (/preflight/ws, reachable by all members, and the Create Bench button is not hidden by role), but creating a preflight requires workload/privileged, so an ordinary member who submits gets 403.
