# Stop, delete, resume, clone and priority

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/run-single-node-training/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/workspace/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API doc: SaFE/docs/apis/workload.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/04b-schedule-timeouts-autostop.md

## Answer notes

- Stop/Delete remove the pod. The container-local filesystem (outside mounted volumes) is lost; only workspace storage and images saved with Save as Image are kept. Save before stopping.

## Entries

### [g1-16] What is the difference between stop, delete, resume and clone? Who can do them? Is the Authoring environment still there after a stop?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/workload.go:493-612,2375-2412; SaFE/apiserver/pkg/handlers/resources/routers.go:25-48; SaFE/charts/primus-safe-cr/templates/user/role.yaml:51-83,169-193; SaFE/docs/apis/workload.md:865-1000,1100-1120; Web/apps/safe/src/composables/useWorkloadResumePermission.ts:16-18,53-62; Web/apps/safe/src/pages/Authoring/index.vue:706-790; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:379-383; docs-site/docs/tasks/interact-with-your-job.md:57-59
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Stop (`POST /api/v1/workloads/{id}/stop`): the phase becomes Stopped, the underlying Workload object and the pods are deleted, and the record stays in the list (logs can be viewed; Resume or Clone is possible). Delete (`DELETE /api/v1/workloads/{id}`): likewise stops and deletes the pods first, then marks isDeleted in the database, and the workload disappears from the list. Both need the delete permission on that workload: with the default role only the owner can stop or delete their own; a workspace-admin can handle everyone's in that workspace, a system-admin all of them. For batches use `POST /api/v1/workloads/stop` and `/delete`; stopping an already finished workload again is a no-op [code]. Resume (`POST /api/v1/workloads/{id}/resume`, requires the database to be enabled): recreates the workload with the same workload ID and the original owner; the request body is the same as Create, and the image and resources can be changed. The console enables it only when the workload is Stopped, Failed or Succeeded and you are the owner, the workspace-admin of that workspace, or a system-admin; clicking within 10 seconds after the stop shows a prompt to wait [code]. Clone is the console prefilling a new Create form with the original config; it is not a separate backend endpoint. A running Authoring can basically only have description and totalTimeout changed in the console Edit; only one waiting in the queue (queuePosition greater than 0) can have resources and image changed. To change the image or resources, Stop and then Resume or Clone [code]. Stop and Delete remove the pod, so the container-local filesystem (outside mounted volumes) is lost; only workspace storage and images saved with Save as Image are kept, so use Save as Image on the Images tab of the detail page before stopping [code; the pod deletion implies this]. `POST /workloads/clone` in item #9 of the API doc does not exist in the routes of origin/main. The Resume flow on docs-site is a TODO. A resume takes the default for every argument left out: an MCP `workload_resume` without `docker_in_pod` resumes with no Docker endpoint. Send back what `workload_get` returns, and take what it does not return (labels, annotations, workspace_storage_read_only and others) from the original create; a pinned node that is no longer in the cluster gets 400 [code, f785cf15: SaFE/apiserver/pkg/mcp/tools/tools_workload.go:644-655].

### [g1-15] How is priority set? Who can use High? Does a higher priority always jump the queue?
Mark: doc | docs-site: not covered | contains an unconfirmed sentence (see [unconfirmed] in the body)
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/run-single-node-training.md:30,98; docs-site/docs/administration/manage-users.md:183-190; docs-site/docs/concepts/workspace.md:89-94; SaFE/docs/apis/workload.md:373,1188; SaFE/apiserver/pkg/handlers/resources/workload.go:233-241,698-707; SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-83,169-211,213-247; Web/apps/safe/src/stores/workspace.ts:107-121; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:42-48,427; SaFE/job-manager/pkg/scheduler/preempt.go:67-100; SaFE/job-manager/pkg/failover/failover.go:107-135
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/run-single-node-training/ https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ https://amd-agi.github.io/Primus-SaFE/concepts/workspace/

priority 0=Low, 1=Medium, 2=High; the API default when omitted is 0; the console form defaults to Medium for ordinary users and to High for system-admin and workspace-admin [doc + code]. Creating or changing to a priority needs the matching grant: the default role has only low and med; High (`workload/high-priority`) is held by the workspace-admin of that workspace, members flagged as important users, and system-admin; without it the API returns 403 'The user({name}) is not allowed to create workload/high-priority, workspace: [{ws}]', and in the console the dropdown does not show High for users without the grant [code]. High does not always jump the queue: it preempts lower-priority workloads only when the workspace has `enablePreempt` on and the lower-priority workloads in the same workspace plus the idle resources are enough; a preempted workload goes through the failover flow (the data-plane objects are deleted, 'the workload is preempted' is recorded, it is rescheduled) and is not limited by maxRetry; Authoring has failover disabled, and what exactly happens when it is preempted was not verified [unconfirmed]. For the queue policy, fifo is strict first-come-first-served and balance runs whatever fits, but both respect priority [doc + code]. docs-site only says 'higher priorities may need permission' and that administrators can use the highest priority; it does not mention important users [doc].

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- The Resume flow on docs-site is a TODO (tasks/interact-with-your-job.md:57-59); for `POST /workloads/clone` see "Docs vs code differences" in file 01.
- priority: docs-site only says "higher priorities may need permission" and that administrators can use the highest priority, and does not mention important users (docs-site administration/manage-users.md:183-190); in role.yaml the important user holds high-priority.
