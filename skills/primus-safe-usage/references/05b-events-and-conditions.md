# Events, conditions, and a Pending that does not match the pod

Source: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/observability/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/node.md, SaFE/docs/apis/log.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/05a-pending-reasons.md, references/05c-logs.md

## Entries

### [g4-07] The console shows Pending but the pod is actually running; or it was released but stays Pending. How do I investigate?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/troubleshooting.md:12-23,53-57; SaFE/apiserver/pkg/handlers/resources/workload_pending_reason.go:251-285; skills/primus-safe/references/troubleshooting.md:5-24; SaFE/docs/apis/workload.md:120-141; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ https://amd-agi.github.io/Primus-SaFE/tasks/schedule-and-queue/

1) The console phase can lag behind the real pod state; go by the pod phase on the Pods tab of the detail page (pods[].phase in the API) and do not treat it as a failure right away (docs-site troubleshooting). 2) Released already (AdminScheduled/AdminDispatched are in the Timeline) but the pod does not start: the common causes are a tainted or unavailable node, a gang that does not fit, and slow or failed image pulls; first click ⓘ to see reason/detail (it summarizes pod events, controller warnings and job-manager logs), then look at the Pods tab and the available/message on System → Nodes. A workload that is still Pending after it was admitted has no queue position; it is waiting at the pod level (for example for an image pull or a node), and the ⓘ icon collects the facts from its pods and events [doc]. 3) For a functional check only, when the hardware has expected taints, you can submit with isTolerateAll: true; this is not suitable for real tasks. 4) Image problems such as ImagePullBackOff: docs-site does not cover them; only the troubleshooting reference of the primus-safe skill mentions them (look at the pod container reason and events, check the image name/tag, and a private registry needs an image secret).

### [g1-20] How do I see a workload's events? Where is the Pending reason?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/log.md:120-200; SaFE/apiserver/pkg/handlers/resources/log.go:164-187; SaFE/apiserver/pkg/handlers/resources/routers.go:25-48; SaFE/docs/apis/workload.md:1140-1168; Web/apps/safe/src/components/Workload/PendingCauseIcon.vue:39-72; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:108-110; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:694-725; docs-site/docs/troubleshooting.md:12-23; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ https://amd-agi.github.io/Primus-SaFE/tasks/schedule-and-queue/

The console has no separate Events tab [code]: the Timeline tab of the detail page shows the workload's conditions (scheduling, stop reasons, etc.); the icon on a Pending row in a list calls `GET /api/v1/workloads/{id}/pending-reason`, which returns a one-sentence reason (such as 'In queue - insufficient resources, no gpu available') and an optional detail, and the list also shows the queue position queuePosition [doc + code]. Kubernetes events (scheduling, image pulls, restarts, evictions) are available only through the API: `POST /api/v1/workloads/{id}/events`, queried from the k8s-event index of OpenSearch, with the same body as the log query (since, until, offset, limit, order, keywords), and the cluster must have OpenSearch enabled; the MCP counterparts are `workload_events` (newest first, `truncated` as for logs) and `workload_pending_reason` [doc + code]. Whether the pending-reason REST endpoint and the `workload_pending_reason` MCP tool exist in a given deployment depends on the deployed version. When an event read goes through the cluster's data plane and it is busy, the answer is 429 Primus.00053 (retry later); when it cannot be read, 503 Primus.00052: neither means "no events" (a refused request is still 400/404) [code, f785cf15: SaFE/apiserver/pkg/utils/dataplane_error.go:97-130]. A workload that is still waiting in the queue has no pod yet and so no pod events; one that was admitted but is still Pending has Pending pods, and the pending-reason call reads their scheduling events. docs-site has no user-facing description of the events query.

### [g4-13] How do I see a workload's events and conditions to understand the scheduling and failure process?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:728-732; SaFE/docs/apis/log.md:122-175; SaFE/apiserver/pkg/handlers/resources/log.go:164-187; SaFE/apiserver/pkg/handlers/resources/routers.go:46; Web/apps/safe/src/pages/Training/TrainingDetail.vue:121-145; Web/apps/safe/src/components/Workload/WorkloadTimeline.vue:1-47; Web/apps/safe/src/pages/Training/index.vue:571; docs-site/docs/tasks/interact-with-your-job.md:173-176; docs-site/docs/administration/observability.md:22-30; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/administration/observability/ https://amd-agi.github.io/Primus-SaFE/tasks/schedule-and-queue/

Console: the Timeline tab of the detail page is conditions[], and each row shows "time type reason: message". The types are roughly in this order: AdminScheduling (queuing; the message is the queue reason) → AdminScheduled → AdminDispatched → K8sPending → K8sRunning → K8sSucceeded/K8sFailed; there are also AdminFailover (retry, preemption, node fault), AdminStopped (stopped by the platform), AdminLowUtilization, RuntimeExtended, LowUtilizationExempt and so on; reason is mostly run_{n}_times, meaning which dispatch it is. The Pods tab shows each pod's phase and node; Pods → Logs is the live tail log (always available), and the Logs tab appears only when the logging feature is enabled. Kubernetes events: the console has no Events tab (a hint text on the list page mentions events, but the detail page has no such tab). API: POST /api/v1/workloads/{id}/events, based on OpenSearch, needs the logging feature to be enabled, and the body can carry since, until, limit, order, keywords; the MCP tool is called workload_events. docs-site describes the AdminScheduling, AdminScheduled, AdminStopped and preemption AdminFailover entries on the schedule-and-queue page.

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- The console hint text and the page disagree: the hint on the Training list says the detail page shows events (Web/apps/safe/src/pages/Training/index.vue:571), but the detail page actually has only Timeline, Pods, Logs and Grafana, with no Events tab; K8s events are available only through the API or MCP.
