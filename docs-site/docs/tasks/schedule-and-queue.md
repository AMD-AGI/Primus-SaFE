---
sidebar_position: 9
title: Schedule a start and limit time in the queue
---

# Schedule a start and limit time in the queue

A workload that cannot start right away waits in its workspace's queue, in the `Pending` phase.
This page shows how to choose **when a workload may start** (`cronJobs`), how to cap **how long it
may wait** (`pendingTimeout`), how to read **why it is still pending**, and how to find out why the
platform **stopped a dev box** and bring it back. The examples use an
[Authoring dev box](/tasks/interact-with-your-job); the same fields work for other workload types
where noted.

<!-- @test
scope: page
mode: verify
priority: P2
personas: [member]
targets: [console]
preconditions: [running-cluster, workspace-with-authoring-scope]
do: open the create forms named in "Start at a chosen time" and "Limit how long a workload may wait", expand Advanced Options, and submit nothing
expect:
  - the Create Authoring form has neither a pendingTimeout nor a schedulerTime field under Advanced Options
  - the Create PyTorch Job form has schedulerTime under Advanced Options and no pendingTimeout field
cleanup: close both forms without submitting
-->

## Four timers, four different jobs

| Setting | Counted from | When it is reached | Default |
|---------|--------------|--------------------|---------|
| `cronJobs` (action `start`) | Not a duration: a UTC time point | The workload may enter scheduling. It still has to queue for quota. | Not set: the workload queues at once |
| `pendingTimeout` | Creation, or the scheduled start if that is later, until the workload starts | The workload is stopped (stop reason `pending_timeout`) | `0`: no limit |
| `timeout` | The moment the workload starts: the first time it is `Running`. Time spent queued or starting its pods does not count. | The workload is stopped (stop reason `timeout`) | Filled from the maximum runtime your policy allows, if there is one |
| `ttlSecondsAfterFinished` | The end of the workload | The finished workload is cleaned up | `60` seconds |

`pendingTimeout` is about waiting, `timeout` is about running, and `ttlSecondsAfterFinished` is
only about cleanup after the workload has ended. The three durations are in seconds.

## Start at a chosen time

Set `cronJobs` to hold a workload in the queue until a time you choose, for example to start a dev
box before your day begins.

```json
"cronJobs": [ { "schedule": "<start-time-utc>", "action": "start" } ]
```

- **`schedule`** is a time point in **UTC**, written like `YYYY-MM-DDTHH:MM:00.000Z`. Seconds are
  cut off, so the start is always a whole minute. `YYYY-MM-DDTHH:MM:SSZ` and the same text without
  the trailing `Z` are read as UTC too. A time zone offset such as `+08:00` and cron expressions
  such as `0 3 * * *` are rejected with `400`.
- **`action`** is `start`, the only action. If you leave it empty it becomes `start`.
- The time must be **in the future and less than one year ahead**. Otherwise the request fails
  with `400`:

  ```text
  Invalid schedulerTime(<schedule>) of request, it must be within one year in the future, currentTime: <utc-now>
  ```

  Because the minute is rounded down first, a time inside the current minute is also in the past.
  Choose a time at least a couple of minutes ahead.
- An empty `schedule` fails with `CronJob schedule is empty`.

### From the console

The create forms for **PyTorch**, **TorchFT**, **RayJob** and **Monarch** (under **Workloads →
Training**) have a **schedulerTime** date-time picker. The **Authoring** form has no such picker:
to schedule a dev box, use the API below.

1. Go to **Workloads → Training → PyTorch** and click **Create PyTorch Job**. Fill in the form as
   in [Run a single-node training job](/tasks/run-single-node-training).
2. Expand **Advanced Options** and pick a date and time in **schedulerTime**. The picker uses
   your browser's time zone and converts the choice to UTC when you submit. It offers only times
   from now to one year ahead.
3. **Submit.** The job stays `Pending` until that time.

<!-- @test
mode: behavior
priority: P2
personas: [member]
preconditions: [running-cluster, workspace-with-quota]
do: follow "From the console" with a small image and entry point, and a schedulerTime a few minutes ahead
expect:
  - the job is Pending after submit
  - on the job's detail page, hovering the Pending tag shows "In queue - waiting for scheduled start time"
cleanup: stop and delete the job
-->

### From the API

Send `cronJobs` with the create request. This example starts a dev box two hours from now; it
builds the time with GNU `date` so no date is hard-coded (on macOS use
`date -u -v+2H +%Y-%m-%dT%H:%M:00.000Z`).

```bash
START=$(date -u -d '+2 hours' +%Y-%m-%dT%H:%M:00.000Z)

curl -X POST https://<your-console>/api/v1/workloads \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "displayName": "morning-dev-box",
    "workspaceId": "<workspace-id>",
    "groupVersionKind": { "kind": "Authoring", "version": "v1" },
    "images": ["harbor.example.com/ai/pytorch:2.0"],
    "resources": [{ "cpu": "16", "gpu": "1", "memory": "128Gi", "ephemeralStorage": "100Gi", "replica": 1 }],
    "priority": 1,
    "cronJobs": [ { "schedule": "'"$START"'", "action": "start" } ]
  }'
```

The response holds the `workloadId`.

To change the start time before the workload is first scheduled, `PATCH` it. Send the **complete**
`cronJobs` array, not only the entry you change:

```bash
curl -X PATCH https://<your-console>/api/v1/workloads/<workload-id> \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{ "cronJobs": [ { "schedule": "<new-start-time-utc>", "action": "start" } ] }'
```

The one-year check applies only until the workload has been scheduled once.

<!-- @test todo:
  - "Scheduling a dev box is API only (the Authoring form has no schedulerTime picker). Add a behavior test when a console path exists, or when the run may call the API as ground truth."
-->

### While it waits

- The phase is `Pending` and the message is `In queue - waiting for scheduled start time`. Hover
  over the **Pending** tag on the detail page, or look at the **AdminScheduling** entry in the
  **Timeline** tab.
- A workload that waits for its start time does **not** hold up other workloads in the queue.
- At the start time the workload is only **allowed** to be scheduled. It still needs free quota
  and a place in the queue, so it can start later than the time you set.
- A `pendingTimeout` is counted from the start time if that is later than creation, so waiting
  for the start time never uses it up.

## Limit how long a workload may wait

`pendingTimeout` is the longest time, **in seconds**, that a workload may wait to start: the time
in the queue, and the time after it is dispatched while its pods are not running yet (placement
on a node, image pull). `0` or leaving it out means no limit; it cannot be negative. There is no
platform default.

The wait ends when the workload starts, that is, the first time it is `Running`. From then on only
`timeout` applies, counted from that moment.

If the workload has not started when the time is up, the platform **stops it and removes it**
from the cluster. Use it for work that is useless if it cannot start soon.

### Set it

The console has no `pendingTimeout` field. Set it through the API: add it to the create request,
for example `"pendingTimeout": 3600`.

### Change it

You can change it **only before the workload starts**. Sending the value the workload
already has is accepted in any phase.

```bash
curl -X PATCH https://<your-console>/api/v1/workloads/<workload-id> \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{ "pendingTimeout": 1800 }'
```

After the workload has started this fails with `400` and
`pendingTimeout can only be changed before the workload starts`.

Until the workload starts, `GET /api/v1/workloads/<workload-id>` also returns `pendingTimeout`
when one is set.

### What happens at the deadline

The workload ends in the `Stopped` phase. A workload that was still waiting in the queue has no pod yet, so there are no pod
events to look at. Confirm the cause in the workload's **Timeline** tab: the **AdminStopped**
entry says

```text
the workload has been pending longer than its pending timeout
```

The same entry is in `conditions` of `GET /api/v1/workloads/<workload-id>`. To try again, submit
the workload again (or resume a dev box, see
[below](#why-was-my-dev-box-stopped-and-how-to-get-it-back)) through the API with a longer
`pendingTimeout`.

<!-- @test todo:
  - "pendingTimeout is API only (no console field). Add a behavior test when a console path exists: a dev box with a small pendingTimeout in a workspace with no free quota ends Stopped with the AdminStopped message above, after showing its queue position and Pending Cause Analysis."
-->

## See why a workload is Pending

### In the console

Open the workload's detail page (**Workloads → Authoring**, then click the name):

- Beside the **Pending** tag you see **position in queue:N**. **Hover** over the tag to read the
  scheduler's message, for example `In queue - insufficient resources, no gpu available`.
- Click the **info icon** (tooltip **Pending Cause Analysis**) for a one-sentence cause. **Show
  details** adds further lines. The same icon is on `Pending` rows of the Authoring list.
- The **Timeline** tab keeps the latest message in the **AdminScheduling** entry. When the
  workload is admitted, an **AdminScheduled** entry (`the workload is scheduled`) follows, the
  queue position goes back to 0 and the message is cleared.

If a workload is still `Pending` **after** it has been admitted, it has no queue position. It is
waiting at the pod level, for example for an image pull or for a node. The info icon then
collects the facts from the workload's pods and events.

### Over the API

```bash
# phase, message, queuePosition, conditions
curl https://<your-console>/api/v1/workloads/<workload-id> \
  -H "Authorization: Bearer <token>"

# a one-sentence cause
curl https://<your-console>/api/v1/workloads/<workload-id>/pending-reason \
  -H "Authorization: Bearer <token>"
```

```json
{
  "reason": "In queue - insufficient resources, no gpu available",
  "detail": "…"
}
```

A cause that the platform has to summarize from pod evidence or a user quota hold is written by a
model behind the platform's [LLM gateway](/tasks/use-llm-gateway). That call is billed to
your own gateway key, which is created for you if you have none, without a spending limit (see
[usage and budget](/tasks/use-llm-gateway#see-your-usage-and-budget)). This applies to the info icon
in the console too.

`reason` is the core cause. `detail` holds further lines and is left out when there are none.
`reason` is empty if the workload is not `Pending` (or no longer exists); a `NotReady` Deployment,
StatefulSet or runner set is explained too. The call needs only permission to view the workload,
so any member of the workspace can make it. For a workload that has pods, `reason` and `detail`
may be a short generated summary of the pod evidence.

### What the `In queue` messages mean

| Message | What it means | What to do |
|---------|---------------|------------|
| `In queue - insufficient resources, no gpu available` (`gpu` can also be `cpu`, `memory` or another resource) | The workspace's free quota cannot hold your whole request (all replicas together). | Wait for running workloads to end, lower the request, or ask a workspace admin for more nodes. |
| `In queue - insufficient resources, no gpu available. Blocked by earlier 2 workloads, like <workload-id>` | The same wait, and you are first in line. That many workloads of the workspace were already admitted but are still `Pending`, and their resources count as used. The message names one of them. | Look at the named workload: it has to start or end before yours can. |
| `In queue - waiting for earlier or higher priority workloads` | Other workloads are ahead of you. The queue is ordered by priority (High first), then creation time. A workload re-queued after a failover goes ahead of both, and a workload whose dependencies have not ended goes after one whose dependencies have. | Wait. If you may use a higher [priority](#priority), raise it. |
| `In queue - waiting for scheduled start time` | `cronJobs` holds the workload until its start time (UTC). | Wait, or change the time (see [Start at a chosen time](#start-at-a-chosen-time)). |
| `In queue - dependent workloads not yet complete` | Workloads listed in `dependencies` have not ended. Authoring ignores `dependencies`. | Wait for them, or remove the dependency. |
| `In queue - user quota exceeded: …` | A personal or team limit on your workloads in this workspace, not the workspace's free quota. See [below](#user-quota-exceeded). | Free up your own workloads or ask for a higher limit. |
| `In queue - user quota check failed: …` | A stored limit is not a valid value. Only this workload waits. | Ask a workspace admin to correct your limit. |
| `In queue - source workload still running` | The workspace is linked to a source workload that has not ended. | Ask a workspace admin which workload that is. |

:::note Workspaces that get nodes on demand
If the workspace gets its nodes from an external capacity provider, you may also see
`In queue - waiting for scale-up`, `In queue - waiting for capacity service`,
`In queue - external capacity unavailable` and
`In queue - capacity reservation expired, retrying`. These are waits the platform retries by
itself. `In queue - not authorized by external capacity` needs an admin. A message that starts
with `Rejected -` is final and the workload fails with it, for example
`Rejected - external budget does not include required resource - <resource>`: the request names a
resource the workspace's external budget does not declare, so change the request and submit
again. Ask your admin whether your workspace works this way.
:::

### User quota exceeded

Besides the workspace's free quota, a **policy** can cap the total CPU, memory and GPU that **one
user**, or **one team**, may hold in a workspace. There are two cases, and both use the message
`In queue - user quota exceeded`.

**1. Rejected when you submit (`400`).** A single request that is already larger than your limit
or your team's total is refused at once, and the workload is not created. The message counts only
the new request, so it reads `used 0`:

```text
In queue - user quota exceeded: gpu used 0 + request 16 > limit 8 (user <user-id>, workspace <workspace-id>)
```

For a team total, the part in brackets is `team <team-name>, workspace <workspace-id>`. A request
that needs more nodes than the per-workload node limit is refused the same way:

```text
the workload needs more than <N> nodes of node flavor <flavor>; Policy <policy> allows at most <N> nodes per workload
```

Lower the request until it fits, or ask for a higher limit.

**2. Waiting in the queue.** The request fits the limit on its own, but your other workloads in
the workspace already use part of it:

```text
In queue - user quota exceeded: gpu used 8 + request 8 > limit 8 (user <user-id>, workspace <workspace-id>)
```

`used` counts your running and already admitted workloads in that workspace, plus, as a rule,
your queued workloads that rank ahead of this one. For a team total it counts all members of the team. The
workload starts when enough of those end or are stopped, and the platform checks again about every
30 seconds, so a raised limit takes effect without a resubmit. A workload held this way does not
block other users.

To see your limits, open your user card in the navigation, click **Settings**, and read the
**My policies** card. Choose the workspace and the workload kind. It shows the GPU, CPU and memory
caps for all your workloads, team totals, **Max runtime**, **Nodes per workload** and the policies
that matched. The API equivalent is
`GET /api/v1/workspaces/<workspace-id>/effective-policy?workloadKind=Authoring`; you can query
yourself, and a workspace manager can query any member. Only a **workspace admin** or a **system
admin** can change a member's limits.

## Priority

`priority` is `0` Low, `1` Medium or `2` High. In the console, the **priority** field of the create
form offers the values you may use. It starts at Medium, or at High for workspace admins and system
admins. Over the API, leaving `priority` out means `0` (Low).

- **Low and Medium** are open to every member of a workspace.
- **High** needs the `workload/high-priority` grant. It is held by **workspace admins** (in the
  workspaces they manage), by members marked as **important users** of that workspace, and by
  **system admins**. Without it the request fails with `403`:

  ```text
  The user(<name>) is not allowed to create workload/high-priority, workspace: [<workspace-id>]
  ```

  In the console, **High** is not listed for users without the grant. A workspace admin or system
  admin marks an important user on the workspace's **Members** tab (the **Important user**
  switch, under **Workspaces**), or with
  `PUT /api/v1/workspaces/<workspace-id>/members/<user-id>/important`.

**High does not always jump the queue.** It orders the queue: higher priority is served first,
then the earlier workload. A High workload takes resources from running workloads only if the
workspace has **`enablePreempt`** turned on and the lower-priority workloads, plus the free
resources, are enough to hold it. Ask a workspace admin whether preemption is on. A preempted
workload shows **AdminFailover** (`the workload is preempted`) in its Timeline, goes back to
`Pending`, and is queued again (**AdminScheduling**, `the workload is re-scheduling`). Preemption
does not use up `maxRetry`. A workspace that runs on external capacity **never preempts**: there,
High priority only orders the queue.

:::note Preemption and dev boxes
Dev boxes run with failover switched off. Keep work you cannot lose on workspace storage, not in
the container.
:::

The workspace's **queue policy** decides how a blocked workload affects the ones behind it: with
`fifo` (the default) a workload that cannot be placed holds up everyone after it, and with `balance`
any workload that fits may start, while a higher-priority workload that does not fit still holds
back lower-priority ones.

## Why was my dev box stopped, and how to get it back

First check the phase: `Stopped` means the platform, or someone with access, stopped it. Then open
the workload's **Timeline** tab and read the **AdminStopped** entry. Its message says why. The same
entry is in `conditions` of `GET /api/v1/workloads/<workload-id>`.

| Stop reason | **AdminStopped** message | Why |
|-------------|--------------------------|-----|
| `timeout` | `the workload has timed out` | The `timeout` was reached. It is counted from the start of the run. If you did not set one, it was filled from the maximum runtime your policy allows. |
| `pending_timeout` | `the workload has been pending longer than its pending timeout` | It waited to start, in the queue or with its pods not running yet, longer than `pendingTimeout` (see above). |
| `low_utilization` | `stopped for low GPU utilization below <X>% for <window>: mode <mode>, observed max <Y>%` | A low-utilization policy applies to you and the GPUs stayed idle. An **AdminLowUtilization** entry in the Timeline warned about it first and named the time it would stop. A policy in dry-run mode only warns. |
| `owner_cascade` | `owner workload "<id>" ended; cascading stop on child "<id>"` | The workload was created with an owner workload (`ownerId`), and the owner ended. |
| `manual` | `the workload is stopped by <user-name>` | You, or a workspace admin or system admin, stopped it. |

### Extend or avoid the stop

- **Run time.** Open the workload, click **Edit**, and raise **totalTimeout** (seconds) under
  **Advanced Options**; or `PATCH` `timeout`. The new value is still counted from the start of the
  run, so a value that is already reached stops the workload at once. A value above your maximum
  runtime is refused with `403` unless you hold the `workload/long-runtime` grant (workspace
  admins and system admins do). Your maximum is **Max runtime** in **Settings → My policies**.
- **Time to start.** `PATCH` `pendingTimeout` (a larger value, or `0`) before the workload
  starts; the console has no field for it.
- **Low utilization.** In **My policies**, **Low utilization reclaim** shows whether a check
  applies to you. A workspace admin or system admin can exempt a workload (the
  `workload/low-util-exempt` grant, `lowUtilizationExempt` on `PATCH`).
- **Be told.** Under **Settings → Notifications**, turn on **Email Notifications** to get an email
  when a workload changes status, `Stopped` included.

### Resume a stopped dev box

**Resume** creates the workload again under the **same workload ID**, as a new submission: it
queues again, and the limits above apply again. A stopped workload's pod is removed, so only your
workspace storage and images you saved with **Save as Image** survive.

1. In **Workloads → Authoring**, click **Resume** in the row of the stopped dev box. A form opens
   with the previous settings: change the image or resources if you need to, then submit.
   Alternatively, click the **Resume** icon on the detail page and confirm; that creates the new
   workload with the same configuration. The console sends no `pendingTimeout` in either case, so
   to resume with a queue limit, use the API.
2. If you click within 10 seconds of the stop, the console asks you to wait; try again after that.

Resume is available when the phase is `Stopped`, `Failed` or `Succeeded`, to the **owner** of the
workload, to **workspace admins** of its workspace and to **system admins**. It needs the
platform's database to be enabled; otherwise the API returns `DB is not enabled`. The detail page
of a PyTorch, TorchFT or RayJob workload has no **Resume** button: use **Clone** to submit it again.

<!-- @test todo:
  - "Document and test the Resume flow end to end: stop a dev box, wait 10 seconds, click Resume, and see it queue again. Needs a database enabled environment, and the Authoring Resume form to be walked once by hand."
-->

## Related pages

- [Develop & interact with your jobs](/tasks/interact-with-your-job) for dev boxes, WebShell and
  SSH.
- [Workspace](/concepts/workspace) for queue policy and preemption.
- [Manage access & quota](/administration/manage-access-and-quota) for how a workspace's quota is
  set.
- [Troubleshooting](/troubleshooting) for a job that stays `Pending`.
