# Workload types and creation (including creating an Authoring dev box)

Source: https://amd-agi.github.io/Primus-SaFE/concepts/workload-types/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/node-flavor.md, SaFE/docs/apis/workload.md
Source: code paths inside entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer ("inferred from code, not confirmed"); never state it as fact.

## Answer notes

- User asks "how do I create / what types can I create": first confirm the current workspace's scopes (Train, Infer, Authoring, CICD, Ray, Sandbox). Without the matching scope there is no menu entry; the workspace admin must enable it.
- Authoring is a single-node, single-pod dev box: replica is always 1, the entry command is fixed by the platform to `tail -f /dev/null`, no entryPoints needed (anything entered is ignored).
- Creating through an MCP client is a write operation: use workspace_list and flavor_list to get real IDs, do not set privileged, hostpath or priority=2 on your own, state the object before writing and wait for user confirmation.
- The upper bound for resource values is the single-node available amount, not the workspace remainder; for the workspace remainder see 11a-quota.md.

## Entries

### [g1-12] Which workload types can the SaFE console create? Why is there no RayJob or Authoring in my menu?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/components/layout/BaseMenu.vue:255-266,330-391,414-435; Web/apps/safe/src/router/index.ts:88-146; SaFE/common/pkg/policy/kinds.go:15-34; SaFE/apis/pkg/apis/amd/v1/workspace_types.go:42-47; Web/apps/safe/src/pages/Infer/Components/AddDialog.vue:41; docs-site/docs/concepts/workload-types.md:12-21,68-71; docs-site/docs/concepts/workspace.md:66
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workload-types/ https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

The console Workloads menu follows the current workspace's scopes [code]: Training (Train scope) includes PyTorch, TorchFT, Monarch; RayJob requires the Ray scope; Infer (Infer scope) includes Deployment (the create form offers Deployment or StatefulSet), Infera, Atom, SGLangRouter; Authoring (Authoring scope); Sandbox (Sandbox scope); CICD (CICD scope). An entry whose scope is missing is not shown; the workspace admin has to enable it. The kind-to-scope mapping is in code: PyTorchJob, TorchFT, MonarchJob belong to Train; RayJob to Ray; Deployment, StatefulSet, Dynamo/Infera/Atom/SGLangRouter to Infer; Authoring; AutoscalingRunnerSet/GithubRunner to CICD; Sandbox. The API also supports DynamoDeployment (there is a /dynamo route but no menu item) [code]. The docs-site workload-types page lists only six kinds (PyTorchJob, TorchFT, Deployment, StatefulSet, Authoring, AutoscalingRunnerSet) and, in a 'Not yet covered' quote block, names RayJob, MonarchJob, DynamoDeployment, InferaDeployment and the Sandbox scope as not yet documented; Atom, SGLangRouter and the Ray scope are absent from the docs-site entirely; the workspace page lists only four scopes, Train/Infer/Authoring/CICD [doc].

### [g1-01] How do I create an Authoring dev box in the SaFE console? Which behaviors are fixed by the platform?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:12-49; docs-site/docs/concepts/workload-types.md:23-28; SaFE/webhooks/pkg/workload_webhook.go:558-568,1806-1812; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:77-79,493-496,544; SaFE/charts/primus-safe/templates/configmap/authoring_template.yaml:32,38-41,62
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/concepts/workload-types/

Prerequisite: the current workspace's scopes include Authoring; otherwise there is no Authoring menu and the workspace admin has to enable it [doc]. Steps: Workloads -> Authoring -> Create Authoring; fill name, image, resources (cpu, gpu, memory, ephemeralStorage) and submit; once Running, connect with WebShell or SSH [doc]. Console validation of name: starts with a lowercase letter, only a-z, 0-9, -, must not end with -, at most 44 characters [code]. Platform-fixed behavior (the user cannot change it) [code]: replica is always 1 and only the first item of resources is used; the entry command is forced to `tail -f /dev/null` and any entryPoints entered are ignored; maxRetry=0, no failover, no hang detection, no dependencies; when nodes are pinned (required) at most 1 node is allowed, otherwise the request is rejected. Underneath it is a single-Master PyTorchJob whose main container is named `pytorch` (visible in the SSH command).

### [g1-03] How do I fill CPU, GPU and memory when creating an Authoring? Can I choose a GPU model (flavor)? What are the limits?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/workspace.md:73-87; SaFE/docs/apis/node-flavor.md:226-243; SaFE/docs/apis/workload.md:366-370; SaFE/webhooks/pkg/workload_webhook.go:406-430; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:150-175,483-491,651-652
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

You cannot choose a flavor: a workspace is bound to exactly one node flavor, which the admin defines and selects when creating the workspace; flavors cannot be mixed within a workspace [doc]. Authoring is always one node and one pod, so cpu/gpu/memory/ephemeralStorage are per-pod requests and cannot exceed what one node has available: the console placeholder hints (for example cpu 1 to N, gpu 0 to M) come from `GET /api/v1/nodeflavors/{id}/avail`, which is a single-node available value, not the workspace's remaining quota; for the workspace remainder look at the workspace's availQuota [doc + code]. In the form, memory and ephemeralStorage are always in Gi and there is no sharedMemory input; in the API, resources[].sharedMemory defaults to half of memory when omitted [code]. In the API cpu, memory and replica are required, gpu may be omitted, and ephemeralStorage defaults to 50Gi when omitted [doc]. Creation is rejected when it exceeds the personal/team resource limits set by the admin (policy-related, see entries g3-09 and g4-04 in 11b-personal-policy.md).

### [g1-04] Can an Authoring be pinned to a node, or avoid a problematic node?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:62-148,277-285,465-473,546-554; SaFE/webhooks/pkg/workload_webhook.go:1806-1812; SaFE/docs/apis/workload.md:379-381,1186

Yes [code]. The Resource section of the console create form has two modes, replicas and nodes: in replicas mode you can fill excludedNodes (excluded nodes, a hard constraint by default); in nodes mode you must pick exactly 1 node (submitted as specifiedNodes, nodesAffinity defaults to required, only 1 node can be chosen, picking several is rejected by the webhook). Under Advanced Options nodesAffinity can be switched between Required (strict) and Preferred (best effort). API fields: specifiedNodes, excludedNodes, nodesAffinity (required/preferred; defaults to required when only specifiedNodes is given). Once nodes are pinned, replica can no longer be changed. The Resume and Clone forms can reuse the nodes used last time. The docs-site explains required/preferred only on PyTorchJob-related pages; node selection for Authoring is not documented. With required (or unset) affinity, a node name that is not in the cluster gets 400 at create, preheat and resume ('the specified node X is not in cluster Y: remove it or choose a node that is in the cluster'); under the same affinity, specifiedNodes and the kubernetes.io/hostname label, when both are given, must share a node (preferred affinity gets neither check); a node that cannot be looked up (timeout or read error) is not refused [code, f785cf15: SaFE/apiserver/pkg/handlers/resources/workload_required_nodes.go:247-290].

### [g1-05] What is the minimum request body to create an Authoring via the API or an MCP client (`workload_create`)?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:8-81,358-375,1166-1181; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:27-30,100-155; SaFE/webhooks/pkg/workload_webhook.go:558-568,2750; SaFE/common/pkg/utils/utils.go:23-27

POST /api/v1/workloads, minimum: displayName, workspaceId (workspace is also accepted; workspaceId wins when both are given), groupVersionKind {kind: 'Authoring', version: 'v1'}, one resources item {cpu, memory, replica: 1}, plus gpu and ephemeralStorage as needed, and images with one image (the API doc says images is optional, while the MCP tool schema lists images as required) [doc]. entryPoints need not be filled; the MCP description states Authoring does not need it, and the platform overrides it to `tail -f /dev/null` anyway. priority defaults to 0 (low) when omitted; do not set privileged, hostpath or priority=2 on your own, ordinary users get 403. First use workspace_list and flavor_list to get real IDs and confirm the workspace scopes include Authoring (otherwise the error is 'The workspace only supports [...] and does not support Authoring'). Creation returns {workloadId}; the ID is generated from displayName plus a random suffix. The API doc has no Authoring request example (only PyTorchJob, Deployment, CICD, TorchFT, RayJob, MonarchJob) [code]. The optional `dockerInPod` (MCP `docker_in_pod`) defaults to false and cannot be changed after creation: turn it on at creation to use docker inside (03a) [doc].

## Docs vs code differences (answer from the code and say so; items tagged [unconfirmed] need confirmation by the SaFE maintainers)

- The docs-site workload-types page lists only six kinds (PyTorchJob, TorchFT, Deployment, StatefulSet, Authoring, AutoscalingRunnerSet) and names RayJob, MonarchJob, DynamoDeployment, InferaDeployment and the Sandbox scope as "not yet documented"; the workspace page lists only four scopes, Train/Infer/Authoring/CICD, while the code also has Ray and Sandbox (SaFE/apis/pkg/apis/amd/v1/workspace_types.go:42-47). Answer according to g1-12. [doc vs code]
- The kind enum of the MCP `workload_create` has no MonarchJob, Atom or SGLangRouter (SaFE/apiserver/pkg/mcp/tools/tools_workload.go:27-30), while the API doc lists MonarchJob (SaFE/docs/apis/workload.md:362): an MCP client cannot create a MonarchJob through `workload_create`. images is optional in the API doc but required in the MCP tool schema. [code]
- The API doc SaFE/docs/apis/workload.md:948-968 describes `POST /api/v1/workloads/clone`, which is not in the routes on origin/main (SaFE/apiserver/pkg/handlers/resources/routers.go:25-48); the console's Clone just pre-fills the Create form with the original config. [doc vs code]
