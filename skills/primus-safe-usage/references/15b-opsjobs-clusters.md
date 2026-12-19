# OpsJobs and clusters: what an ordinary user can see and create

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/node.md, SaFE/docs/apis/ops-job.md, SaFE/docs/apis/cluster.md
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.
Related: references/15a-nodes.md

## Answer notes

- An OpsJob is a background operations task of the platform; the types an ordinary member can create are limited (dumplog, download, prewarm, exportimage); preflight (Bench), addon and reboot need higher permissions.

## Entries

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
- Bench entry: docs-site administration/preflight-and-monitoring.md:17 says "System → Bench" (administrator); the console also has Artifacts → Bench (/preflight/ws, reachable by all members, and the Create Bench button is not hidden by role), but creating a preflight requires workload/privileged, so an ordinary member who submits gets 403.
