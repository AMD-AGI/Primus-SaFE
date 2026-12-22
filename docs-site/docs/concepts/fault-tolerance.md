---
sidebar_position: 3
title: Fault tolerance & faults
---

# Fault tolerance & faults

At scale, the main cause of low GPU utilization is rarely the job itself. More often a broken node, a flaky link, or a single bad GPU stalls the entire distributed run. Primus-SaFE achieves high **goodput** by detecting these conditions and recovering from them automatically.

## The `Fault` resource

A **`Fault`** is the platform's record of a node problem. It is created automatically, either
from a **Node Agent** report (a failed health check) or from a Kubernetes node-status change.
Each fault carries the node, the reporting monitor, a message, and an **action**:

| Field | Meaning |
|-------|---------|
| `nodeId` | The affected node. |
| `monitorId` | Which Node Agent monitor raised it. |
| `message` | What went wrong (e.g. "network unreachable"). |
| `action` | What the platform did — typically `taint` the node so new work avoids it. |
| `phase` | Fault state. |

Tainting steers scheduling away from the unhealthy node. Resolving (stopping or deleting) a
fault **removes the taint**, returning the node to service.

## Automatic failover & resume

When a node or GPU fails under a running job:

1. The Node Agent detects it and a `Fault` is raised; the node is tainted.
2. The Job Manager **fails over** the workload — it reschedules onto healthy capacity, within
   the workload's `maxRetry` budget.
3. Training **resumes from your most recent checkpoint** if your program saves checkpoints to
   workspace storage and loads the latest one when it starts (the platform does not do this for you).
   Progress since that checkpoint is lost.

:::note Failover is off until `maxRetry` is above 0
`maxRetry` defaults to `0`, and with `0` a workload that loses its node is not failed over: it ends
`Failed`. To enable failover, switch **autoRecovery** on under **Advanced Options** in the Create
form (the retry count then starts at 5 and can go up to 50), or send `maxRetry` between `1` and `50`
through the API. Preemption goes through the same mechanism and is not limited by `maxRetry`;
workspaces with external capacity never preempt. Authoring dev boxes
never retry or fail over.
:::

For workloads that need to keep running *through* failures rather than restart, **TorchFT**
runs elastic replica groups: groups can fail and recover independently, and the job continues
as long as the healthy group count stays within its configured min/max. See
[Workload types](/concepts/workload-types).

## Scheduling that prevents stalls

Two scheduler behaviors keep distributed jobs efficient:

- **Gang scheduling** — all pods of a distributed job start together (or not at all), so GPUs
  aren't held idle waiting for stragglers.
- **Topology-aware placement** — pods are placed to respect network locality, reducing
  cross-rack traffic for collective operations.

## How a node failure plays out

```mermaid
flowchart LR
    NA["Node Agent<br/>health monitors"] -->|failed check| F["Fault created<br/>action: taint"]
    F --> T["Node tainted<br/>(scheduling avoids it)"]
    T --> JM["Job Manager<br/>failover (within maxRetry)"]
    JM --> R["Reschedule on healthy nodes"]
    R --> CK["Resume from last checkpoint"]
```

> **Not yet covered (capture so we don't lose it):**
> - [ ] **Node operations** — cordon / drain / reboot / export and reboot logs. Decide:
>       here or Operations.
> - [ ] **Node Agent monitor catalog** — the full set of GPU / network / system / disk checks
>       and their self-healing. Link to source rather than enumerating, but note it exists.
