# Task failures, exit code 137/OOM, preemption re-queue, node faults and automatic retry

Source: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/fault-tolerance/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API doc: SaFE/docs/apis/workload.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.

## Answer notes

- Order for finding the failure reason: K8sFailed/AdminFailed in the Timeline (including details) → the Pods tab and logs → pods[].containers[].reason/exitCode in the API. The console Pods table does not show exitCode or container reason.
- 137 only means SIGKILL, not OOM; it is OOM only when containers[].reason is OOMKilled (an eviction or a manual stop also gives 137).
- Automatic retry is off by default: the API default of maxRetry is 0 and the console auto retry switch is off by default; without it, a node fault just leaves the task Failed. For automatic recovery, enable it when you submit the workload (or raise `maxRetry` with a PATCH before the failure), and write checkpoints to workspace storage.

## Entries

### [g4-08] My task Failed. How do I see the failure reason?
Mark: code | docs-site: not covered | contains an unconfirmed sentence (see [unconfirmed] in the body)
Source: Primus-SaFE@a852724ed: SaFE/job-manager/pkg/syncer/job_handler.go:235-238,402-425,865-904; SaFE/common/pkg/workload/failure_message.go:16,34-39; SaFE/docs/apis/workload.md:541,689-710; Web/apps/safe/src/pages/Training/index.vue:150-171; Web/apps/safe/src/pages/Training/TrainingDetail.vue:143-145; Web/apps/safe/src/components/Workload/WorkloadTimeline.vue:1-22; Web/apps/safe/src/components/Workload/WorkloadPodsTable.vue; Web/apps/safe/src/services/request.ts:201-204

Console: 1) Detail page → Timeline tab, find the K8sFailed or AdminFailed row (it shows reason: message). When Failed, the workload's message is taken from that condition of the current dispatch, usually followed by ", details: [{pod, node, message, container:{name, reason, message, exitCode}}]", listing at most 3 failed pods; with no details at all it reads 'Workload failed; no failure details were reported.'. 2) The Pods tab shows each pod's phase and node, and Logs shows the live tail log; the Logs tab (needs the logging feature enabled) can search historical logs and, with S3 enabled, download them. 3) In lists such as PyTorchJob, a Failed row has a ⚠ icon 'Root Cause Analysis' that opens /training/root-cause, with the pages Analysis Steps, Root Cause, Problem Description, Analysis Findings and Full Report; that service is not in this repository, and whether it is deployed depends on the deployment [unconfirmed]. API: GET /api/v1/workloads/{id} returns message, conditions[], pods[].failedMessage, pods[].containers[].reason/exitCode/message. The console Pods table does not show exitCode or container reason; to see them use the details in the Timeline or the API. docs-site only covers the two kinds OOM/NCCL and has nothing on how to read a failure reason.

### [g4-09] What do exit code 137 / OOMKilled mean? What should I change?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apis/pkg/apis/amd/v1/workload_types.go:431,439-456; SaFE/docs/apis/workload.md:705-710; docs-site/docs/troubleshooting.md:33-39; skills/primus-safe/references/troubleshooting.md:15
Doc: https://amd-agi.github.io/Primus-SaFE/troubleshooting/

To tell whether it is OOM, look at whether pods[].containers[].reason is OOMKilled; this is the only field that explicitly says OOM (the code comment states this). 137 only means SIGKILL and is not equal to OOM: an eviction or a manual stop also gives 137; the pod-level reasons Evicted, Preempted and NodeLost, which name kills decided above the container, are written in the pod-level failedMessage. Other reasons: Error plus a non-zero exit code means the application itself reported an error (read the logs); DeadlineExceeded is a timeout reported by the kubelet; ContainerCannotRun means the container could not start. Once OOM is confirmed: increase the workload's memory, and if the data loading (multi-process dataloader) fails, increase sharedMemory (this is what docs-site says). Note: the troubleshooting reference of skills/primus-safe treats "137 / OOMKilled" together as OOM, which does not match the code comment; go by the code comment (see the end of this file).

### [g4-10] My task was suddenly "preempted" or re-queued while running. What happened and how do I avoid it?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/workspace.md:91-94; SaFE/job-manager/pkg/scheduler/preempt.go:37-105; SaFE/job-manager/pkg/failover/failover.go:103-131,324-340; SaFE/job-manager/pkg/syncer/job_handler.go:660-690; SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-90,169-247; SaFE/docs/apis/workload.md:1188
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

When the workspace has enablePreempt on, a higher-priority workload that does not fit preempts running workloads of strictly lower priority in the same workspace (priority 0 low / 1 medium / 2 high), and it acts only if the preempted workloads' resources plus the remaining amount are enough. A preempted task gets AdminFailover in the Timeline with message 'the workload is preempted', its phase goes back to Pending, and AdminScheduling 'the workload is re-scheduling' appears, after which it queues and is scheduled again; preemption is not limited by the maxRetry count (it does not end as Failed because retries ran out). Therefore checkpoints must be written to workspace storage so that it can resume from the last progress. An ordinary member can only submit low and medium priority (high priority needs workspace-admin or an important user of that workspace), so a medium-priority task can preempt low-priority ones but cannot get high priority itself. To be preempted less: use a priority not lower than the other side (needs authorization), avoid the peak hours of a workspace that has preemption on, or ask the administrator to turn enablePreempt off. docs-site mentions preemption only in one sentence on the workspace concept page and does not say how a user can recognize it.

### [g4-11] What happens to my task when a node fails? Does it rerun automatically?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/fault-tolerance.md:27-60; docs-site/docs/tasks/interact-with-your-job.md:14-19; docs-site/docs/troubleshooting.md:41-45; SaFE/docs/apis/workload.md:376; SaFE/job-manager/pkg/failover/failover.go:103-131,160-165; SaFE/webhooks/pkg/workload_webhook.go:989-997; Web/apps/safe/src/pages/Training/Components/AddDialog.vue:309-325,651; Web/apps/safe/src/router/index.ts:267-272
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/fault-tolerance/ https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/troubleshooting/

The Node Agent health check fails → a Fault is created and the node gets a primus-safe.<monitor item ID> taint → Job Manager fails over the tasks on that node: within the maxRetry budget they are rescheduled to healthy nodes (phase goes back to Pending, and AdminScheduling 'the workload is re-scheduling' appears in the Timeline), and training resumes from the latest checkpoint (the checkpoint must be written to workspace storage, not a pod-local path). How to recognize it: AdminFailover appears in the Timeline with a message like 'the node <node> has fault primus-safe.<id>, detail: ...'; in GET workload, dispatchCount>1 and nodesHistory records the nodes used before. Key limit: the API default of maxRetry is 0, and the auto retry switch in the console create form is also off by default; when turned on, maxRetry defaults to 5 with an upper limit of 50; when maxRetry is 0 or dispatchCount exceeds maxRetry there is no failover, and after a node fault the task ends as an ordinary failure, so automatic recovery has to be turned on when you submit (or `maxRetry` raised with a PATCH before the failure). Authoring dev boxes have retry, failover and hang detection off by default. Ordinary users cannot see System → Faults (system administrators only, the read-only role included) and can only infer from the message in their own tasks and the node list.

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Automatic fault recovery: docs-site tasks/run-multi-node-training.md:75-77 says that automatic fault recovery is built in, and concepts/fault-tolerance.md:27-35 says failover happens within the maxRetry budget; but the API default of maxRetry is 0 (SaFE/docs/apis/workload.md:376), isDisableFailover turns failover off directly when maxRetry<=0 (SaFE/job-manager/pkg/failover/failover.go:117-131), and the console auto retry switch is off by default. The docs do not state this default.
- Exit code 137: skills/primus-safe/references/troubleshooting.md:15 treats "137 / OOMKilled" as OOM; the comment at SaFE/apis/pkg/apis/amd/v1/workload_types.go:443-452 says explicitly that 137 is any SIGKILL and OOM is determined only by containers[].reason. Go by the code comment.
- The docs-site troubleshooting.md Failed section has only OOM/NCCL; it has nothing on how to read a failure reason, exit codes, preemption, eviction or image pull failures (a documentation gap).
