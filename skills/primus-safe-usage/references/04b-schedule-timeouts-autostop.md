# Scheduled start, queue timeout and automatic stop

Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API doc: SaFE/docs/apis/workload.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/04a-lifecycle-and-priority.md

## Answer notes

- For "it was stopped automatically", first read the message of AdminStopped in the Timeline (conditions[] in the API), then match it to the stop reason: timeout, pending_timeout, low_utilization, owner_cascade, manual.
- cronJobs and pendingTimeout are not on docs-site, only in the API doc field table. The console has no pendingTimeout field. In the console only some forms have schedulerTime, so a scheduled start for Authoring is possible only through the API.

## Entries

### [g1-13] Can a workload be started on a schedule? Can Authoring be given a scheduled start?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:57-62,375,401-402,851-852,1191; SaFE/webhooks/pkg/workload_webhook.go:1115-1122,2755-2788; SaFE/utils/pkg/timeutil/util.go:44-53; SaFE/job-manager/pkg/scheduler/scheduler.go:670-676; SaFE/job-manager/pkg/scheduler/scheduler_utils.go:14; SaFE/job-manager/pkg/scheduler/ttl_controller.go:229-246; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:75-81; Web/apps/safe/src/pages/Training/Components/AddDialog.vue:372-395,830-832

Yes, with the field `cronJobs: [{schedule, action: 'start'}]` [doc]. schedule is an RFC3339 millisecond time in UTC (for example 2026-12-30T16:04:00.000Z) and is truncated to the minute; it must be in the future and no more than one year ahead, otherwise 400 'Invalid schedulerTime ... must be within one year in the future'; action currently has only start, and defaults to start when omitted [code]. Until the time arrives the workload stays Pending and the queue reason reads 'In queue - waiting for scheduled start time'; at that time it is only allowed to start being scheduled, and it still queues for quota afterwards, so an on-time start is not guaranteed [code]. pendingTimeout counts from the scheduled start time (if that is later than the creation time). After creation, `PATCH /api/v1/workloads/{id}` can change cronJobs; the full array must be sent, and it only makes sense for a workload that has not been scheduled yet [doc + code]. Console: the PyTorch, TorchFT, RayJob and Monarch create forms have a schedulerTime picker (local time is converted to UTC; past times cannot be chosen); the Authoring and Deployment forms do not, so a scheduled start for Authoring is possible only through the API, and the MCP parameter name is `cron_jobs` [code]. cronJobs does not appear anywhere on docs-site; only the API doc has the field table.

### [g1-14] Can a workload be stopped automatically after queuing too long? How is pendingTimeout set and counted?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:375,845,1157,1191; SaFE/apis/pkg/apis/amd/v1/workload_types.go:533-557; SaFE/job-manager/pkg/scheduler/ttl_controller.go:205-216,229-246; SaFE/webhooks/pkg/workload_webhook.go:1425-1430; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:247-258

The field `pendingTimeout` (seconds) is the longest a workload may wait in the queue; 0 or omitted means no limit, and it cannot be negative [doc]. It counts from the workload creation time, or from the latest scheduled start time (cronJobs start) if that is later, until the workload starts running [doc + code]. If it is still Pending at that point, the platform stops and removes it: phase becomes Stopped, the stop reason is pending_timeout, and the AdminStopped condition reads 'the workload has been pending longer than its pending timeout'; a workload that is still waiting in the queue has no pod yet, so there are no pod events to read (one admitted but still Pending has Pending pods) [doc + code]. It can be changed only while Pending: `PATCH /api/v1/workloads/{id}` with body `{"pendingTimeout": 1800}` (sending the same value as the current one is accepted in any phase) [doc]. No extra grant is needed; any user who can create can set it; the console create and edit dialogs have no pendingTimeout field: set it through the API (at creation, or PATCH while Pending) or the MCP argument `pending_timeout` [code, f785cf15]. Do not confuse it with the run-time `timeout`: timeout counts from when the workload starts running, excludes queuing, is filled from the workspace policy's run-time limit when omitted, and going over that limit needs the `workload/long-runtime` grant [doc]. docs-site has no pendingTimeout.

### [g1-17] My Authoring was stopped automatically after a while. What happened, how do I confirm the reason, and how do I avoid it?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:374,844,1161; docs-site/docs/concepts/workspace.md:93-97; SaFE/job-manager/pkg/utils/utils.go:135-140; SaFE/job-manager/pkg/scheduler/ttl_controller.go:195-216; SaFE/webhooks/pkg/workload_webhook.go:1199-1217; SaFE/apiserver/pkg/handlers/resources/workload.go:775-812,897-920; SaFE/charts/primus-safe-cr/templates/user/role.yaml:179-193; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:108-110
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

First check whether the phase is Stopped, then on the Timeline tab of the detail page read the message and reason of the `AdminStopped` condition, which says who stopped it or why [doc + code]. The reasons for which the platform stops automatically (stop reason) [code]: timeout (the run time is up: if no timeout was given at creation it is filled with the limit your workspace policy gives you, for example the docs give 168 hours for Authoring); pending_timeout (queued too long); low_utilization (hit the workspace low-utilization policy); owner_cascade (the owner workload it belongs to ended); manual (someone stopped it by hand; who is recorded). To avoid it: extend within the limit through totalTimeout in Edit or PATCH timeout; going over the limit needs `workload/long-runtime` (held by workspace-admin and system-admin); a low-utilization exemption needs `workload/low-util-exempt` (likewise only workspace-admin and system-admin); to change the policy, ask the workspace manager. docs-site only mentions an optional max runtime and idle time on the workspace page; it does not say how to confirm the reason or what to do.

### [g4-12] I did not stop the task, so why is the status Stopped? When does the platform stop things automatically?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:1157-1161,1189-1191; SaFE/job-manager/pkg/scheduler/ttl_controller.go:196-212; SaFE/job-manager/pkg/scheduler/low_util_controller.go:650-700; SaFE/job-manager/pkg/scheduler/scheduler.go:1244-1246; Web/apps/safe/src/pages/Settings/index.vue:44-66; docs-site/docs/concepts/workspace.md:95-97; SaFE/apiserver/pkg/handlers/resources/view/workspace_view.go:53-54
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

Stopped can be a user action or a platform action; read the message of the AdminStopped condition in the Timeline (conditions[] in the API). The platform stops in these cases: 1) Run timeout: 'the workload has timed out'; timeout counts from startTime, queue time does not count, and when it is unset or 0 the policy's max runtime is used. 2) Queue timeout: see g4-05. 3) Low GPU utilization reclaim: an AdminLowUtilization condition appears first, with content like 'low GPU utilization below X% for {window}: mode ..., observed max ...; the workload will be stopped at {time} if it stays idle' (the owner is notified; a dry-run policy only warns and does not stop); if it is still idle at that time it is stopped with 'stopped for ...' and deleted. 4) Owner ended: child workloads stop together with the owner, with message 'owner workload "{id}" ended; cascading stop on child ...'. The max runtime, Idle timeout and low-utilization checks that apply to you are under Settings → My policies (see entry g4-04 in 11b-personal-policy.md). Settings → Notifications can turn on email notifications (Running/Succeeded/Failed/Stopped). Docs vs code: the docs-site workspace page still writes Max runtime and Idle time as workspace fields, while main has changed them to be decided by policy (see the end of this file).

Merge note: the content of g4-05 duplicates entries in this file and has been merged; see the sources in each entry of this file.

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Workspace Max runtime / Idle time: docs-site concepts/workspace.md:95-97, administration/manage-access-and-quota.md:22,33 and SaFE/docs/apis/workspace.md:53,72 still write them as workspace fields; main (#1077, #1100, 2026-12-15) removed the workspace idleTime/lowUtilization/qos, sending those keys returns 400, and the run-time limit and idle reclaim come only from policy (Settings → My policies). Whether a given deployment already includes #1100 depends on its deployed version; in an answer say "in the current version this is decided by policy; the docs are to be updated".
