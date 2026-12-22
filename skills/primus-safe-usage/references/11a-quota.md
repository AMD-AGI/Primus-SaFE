# Quota: how to read availQuota, and what flavor_avail really means

Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workspace.md, SaFE/docs/apis/node.md, SaFE/docs/apis/node-flavor.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.
Related: references/11b-personal-policy.md

## Answer notes

- "How many GPUs are left / will 2x8 GPUs fit": use the workspace's availQuota (workspace_get). A multi-node job is gang-scheduled and all replicas must fit at once: when the workspace has its own nodes, enough in total does not mean it fits, so check the per-node availResources too. In an external workspace, the nodes' availResources do not tell you; availQuota there is the budget minus what the workloads are charged. A request above it does not start: it waits in the queue, or is rejected when the budget does not list a requested resource at all. A request within it can still wait until the external provider has capacity, so say that it fits the budget, not that it will start (see entry g4-06 in 05a-pending-reasons.md).
- Do not use flavor_avail to answer "how many are left": it is the single-node flavor minus the system reservation, unrelated to usage (the MCP tool description "still free" is misleading).

## Entries

### [g3-07] How do a workspace's totalQuota / usedQuota / availQuota / abnormalQuota read? How many GPUs does my workspace have left?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/workspace.go:877-927; SaFE/docs/apis/workspace.md:286-289,566-578; SaFE/apiserver/pkg/handlers/resources/node.go:1286-1336; SaFE/docs/apis/node.md:182; SaFE/charts/primus-safe-cr/templates/user/role.yaml:84-99; Web/apps/safe/src/pages/Homepage/index.vue:262-297; docs-site/docs/concepts/workspace.md:73-87; docs-site/docs/administration/manage-nodes.md:163-177
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/

In a workspace with its own nodes: totalQuota = number of nodes × node flavor; usedQuota = what running workloads occupy; abnormalQuota = resources on unhealthy nodes (always empty in an external workspace); availQuota is not simply total − used − abnormal, but: for each node in the workspace that is "available and whose flavor matches the workspace", take (node allocatable − system reservation − in-use amount on the node), clamp each node separately to no less than 0, then sum (so it is never negative, and equals the sum of the nodes' `availResources`). In an external workspace, whose capacity comes from an external provider on demand, totalQuota is the workspace's budget and availQuota is the budget minus what its workloads are charged (`resources/workspace.go:886-927`); the value may be reduced by resources the pool holds. The node count there only says which nodes are held now and has no target, so do not compute quota from it. Where to look: the console home page, Workspace Usage and the quota chart (that chart computes Used as total − avail − abnormal, which counts the system reservation into Used and does not exactly equal the API's usedQuota); `GET /api/v1/workspaces/{id}` (readable by a member); MCP `workspace_get`; per node, the `availResources` of `GET /api/v1/nodes?workspaceId={id}`. A multi-node job needs all replicas to fit at once; with the workspace's own nodes, enough in total does not mean it fits, so look at the per-node headroom. Quota is shared at workspace level; for personal limits see entry g3-09. To change the quota of a workspace with its own nodes, a system administrator adds or removes nodes in the System → Workspaces → Nodes panel; users ask a manager or the platform administrators. The quota of an external workspace is its budget, which does not change with the node count: ask the platform administrators to change the budget.

### [g3-08] Do the 8 GPUs returned by flavor_avail (`/nodeflavors/{id}/avail`) mean 8 GPUs that are free right now?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/node_flavor.go:241-262; SaFE/apiserver/pkg/mcp/tools/tools_flavor.go:60-63; SaFE/docs/apis/node-flavor.md:226-243

No. It returns the allocatable amount of a single node of that node flavor after the system reservation is deducted; it is determined only by the flavor spec and system configuration and does not change with any workload's usage (for example an 8-GPU flavor is always `amd.com/gpu: 8`). The MCP tool `flavor_avail` is described as "resources still free for a node flavor", which is easy to read as free capacity; that is misleading. To answer "how many GPUs are left / will 2×8 GPUs fit", use the workspace's `availQuota` (`workspace_get`, g3-07) or, when the workspace has its own nodes, the per-node `availResources`. The two are different things: `flavor_avail` returns a fixed per-node figure, while the workspace's availQuota is read live from the workspace and changes with other people's workloads; always answer from the live reading.

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- availQuota algorithm: docs-site concepts/workspace.md:80 says total − used − abnormal; SaFE/docs/apis/workspace.md:287,566-578 and the code resources/workspace.go:877-927 say "the sum over the available nodes of (allocatable − system reservation − in-use amount, clamped to 0 per node)", and the console home page quota chart again derives Used as total − avail − abnormal (Web/apps/safe/src/pages/Homepage/index.vue:293). Follow the code; the docs-site formula does not hold when there is a system reservation or a node is over-used. An external workspace uses neither: its availQuota is the budget minus what its workloads are charged. docs-site manage-access-and-quota.md:34 still lists "how to read totalQuota/usedQuota/availQuota/abnormalQuota" as not covered, while workspace.md:73-87 already has a table, so the two pages disagree with each other.
- flavor_avail: the MCP tool description is "resources still free for a node flavor" (SaFE/apiserver/pkg/mcp/tools/tools_flavor.go:62), while the implementation returns the single-node flavor minus the system reservation (resources/node_flavor.go:243-262); the wording of the API doc node-flavor.md:228 is also vague.
