# Logs: live vs stored, and downloading the full log

Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/node.md, SaFE/docs/apis/log.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/05a-pending-reasons.md, references/05b-events-and-conditions.md

## Answer notes

- Live pod logs and stored logs are two different things: after the pod is deleted or the workload is stopped only the stored logs can be queried (the cluster must have OpenSearch enabled). The console has no tab for Kubernetes events; they are available only through the API/MCP.
- Downloading the full log is a write operation (it creates a dumplog OpsJob): explain first and wait for confirmation; never paste a key into chat.

## Entries

### [g1-18] How do I see a workload's logs? What is the difference between live logs and stored logs? Can I still see them after the pod is gone?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:148-157; SaFE/docs/apis/workload.md:970-1008; SaFE/docs/apis/log.md:7-84; SaFE/apiserver/pkg/handlers/resources/workload.go:60,999-1026,1629-1640; SaFE/apiserver/pkg/handlers/resources/log.go:88-110; SaFE/common/pkg/config/config.go:258-260; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:566-604,738-790; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:95-113; skills/primus-safe/SKILL.md:40-50
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Two kinds [doc + code]: (1) Live pod logs: on the Pods tab of the detail page click the logs of a pod, `GET /api/v1/workloads/{id}/pods/{podId}/logs`, with parameters tailLines (default 1000), sinceSeconds, container (default: the main container); available only while the pod exists: after Stop the underlying object is deleted at once, and a workload that ends naturally is deleted after ttlSecondsAfterFinished (default 60 seconds), after which only stored logs can be used. (2) Stored logs: the Logs tab of the detail page (shown only when the cluster has OpenSearch enabled), `POST /api/v1/workloads/{id}/logs`, filtered by time range, keywords (multiple keywords are AND), podNames, nodeNames, dispatchCount (which run); offset must be below 10000, the default limit is 100, and the default order is ascending by time; they can still be queried after the pod is deleted and after the workload is stopped. Members of the same workspace can read the logs of other people's workloads (see entry g1-11 in 02b-ssh-keys-and-visibility.md). The MCP counterparts are `workload_pod_logs` (tail_lines of 100 to 200 recommended) and `workload_logs` (default newest first, unlike the REST default of ascending; `truncated: true` means truncated, so narrow the time window or page); for the whole log use g1-19. When a stored-log read goes through the cluster's data plane and it is busy, the answer is 429 Primus.00053 (retry later); when it cannot be read, 503 Primus.00052: neither means "no logs" (a refused request is still 400/404) [code, f785cf15: SaFE/apiserver/pkg/handlers/resources/log.go:119-127]. docs-site only says that the detail page can show each pod's logs and does not distinguish the two kinds.

### [g1-19] How do I download a workload's full log file?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/components/Workload/LogTerminal.vue:83-95,223-225; Web/apps/safe/src/composables/useLogTable.ts:66-90,273-300; Web/apps/safe/src/services/workload/index.ts:35-38; SaFE/apiserver/pkg/handlers/resources/log.go:63-77,524-576,582; SaFE/apiserver/pkg/handlers/resources/view/log_view.go:31-35; SaFE/apiserver/pkg/handlers/resources/backend.go:33-35; skills/primus-safe/SKILL.md:60-66; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:603-632; SaFE/charts/primus-safe-cr/templates/user/role.yaml:59-61,160-167; docs-site/docs/tasks/interact-with-your-job.md:165-173
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Console: the Logs tab of the detail page, the download icon next to the search bar (tooltip 'Download all logs for this workload (not just the search results)'). It creates a `dumplog` OpsJob (timeoutSecond 1800), polls every 5 seconds for at most 30 minutes, and downloads once it has the S3 presigned URL [code]. The button is shown only when the cluster has S3 enabled (enableLogDownload), [code]. API: `POST /api/v1/workloads/{id}/logs/download`, body `{}` (optional timeoutSecond, default 900); it creates or reuses a dumplog OpsJob named `down-{workloadId}`, waits synchronously for it to finish, and then returns a 303 redirect to the S3 presigned URL, so the client must `curl -L -o {file} -H 'Authorization: Bearer {key}' -H 'Content-Type: application/json' -d '{}' {SAFE_URL}/api/v1/workloads/{id}/logs/download`, and it may take several minutes [code + doc]. The cluster needs both OpenSearch and S3 enabled, otherwise it fails with 'the logging function is not enabled' or 'the S3 function is not enabled'; permission: the REST endpoint only checks get on that workload, and the console goes through POST /opsjobs, which needs create on opsjob/dumplog, which the default role already has, so a member of the same workspace is enough. This is a write operation (it creates an OpsJob), so an assistant should ask for confirmation first [code]. 'Get results out' on docs-site is still a TODO and does not have this.

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- 'Get results out' on docs-site is still a TODO (tasks/interact-with-your-job.md:165-173), so the full log download is not in the docs.
