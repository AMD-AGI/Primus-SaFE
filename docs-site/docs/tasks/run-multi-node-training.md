---
sidebar_position: 2
title: Run a multi-node distributed job
---

# Run a multi-node distributed job

Run training across **several nodes** when one node's GPUs aren't enough. This builds on
[Run a single-node training job](/tasks/run-single-node-training) — everything there still
applies; this page covers only the multi-node differences.

## From single node to multi node (web console)

In **Workloads → Training → PyTorch → Create PyTorch Job**, fill in the job as for a single node,
then in **Resources**:

- Set the number of **replicas** (or switch to **nodes** mode) to the number of nodes you want —
  e.g. `4`.
- Request the **full GPU count per replica** (e.g. `8`) so each replica occupies a whole node.

The platform creates one **master** and the rest as **workers**, starts them **together** (gang
scheduling — all-or-nothing, so partial allocations never hold GPUs idle), and places them with
**network locality** for fast collectives. You watch and manage it exactly like a single-node job
on the [workload detail page](/tasks/interact-with-your-job).

## Pin to specific nodes

By default the scheduler chooses nodes. To target particular machines, use **Specified nodes**
with a **node affinity** policy:

- **`required`** — the job runs *only* on the listed nodes (it stays pending until they're free).
- **`preferred`** — the scheduler prefers the listed nodes but may use others. Older scheduler
  versions ignore it for a PyTorchJob, so use `required` when the placement matters.

When you specify nodes, the replica counts follow automatically (for PyTorchJob: master = 1,
workers = the remaining nodes).

## Networking for collectives

Multi-node training depends on fast GPU-to-GPU communication:

- **Host networking** — for full-GPU multi-node jobs the platform enables host networking
  automatically (the API field is `forceHostNetwork`) so RDMA/RoCE traffic isn't slowed by
  overlay networking.
- **RDMA** — jobs request RDMA devices (`rdma/hca`) the same way they request GPUs.
- **NCCL/RCCL settings** — the cluster-wide `NCCL_SOCKET_IFNAME` / `NCCL_IB_HCA` defaults are set
  at install time (see [Install](/getting-started/install)). Override them per job with env vars
  (e.g. `NCCL_DEBUG=INFO`, or a different interface) when a node type differs.

:::note NIC drivers must be in your image
Your container image sometimes needs the **RDMA NIC drivers** installed to use the fabric. For
example, with Broadcom NICs the image must either ship the Broadcom drivers or install them from
its entry point; AI-NIC usage similarly needs the AI-NIC drivers. This is a common step people
forget, and jobs fall back to a slow path (or fail collectives) without it.
:::

:::tip Preheat the image for large jobs
On big multi-node runs (e.g. 32/64/128 nodes), one node can pull the image quickly while the
rest pull slowly — occasionally slow enough that the first pull times out before the others
finish, failing the job. It is uncommon and depends on data-center network speed, but if you hit
it, use the **preheat** toggle when submitting (or preheat ahead of time) so every node has the
image on disk before launch. See [Speed up workload startup](/tasks/speed-up-startup).
:::

## Reliability knobs

Distributed jobs run long, so set these as needed:

| Setting | What it does |
|---------|--------------|
| `priority` | Low / Medium / High — a higher priority is served first. It preempts lower-priority workloads only when the workspace has `enablePreempt` on and has no external capacity. |
| `timeout` | Maximum run time before the job is stopped. |
| `maxRetry` | How many times to auto-retry on failure. The platform does not save or restore checkpoints. Default `0`, which is off; in the console it is the **autoRecovery** switch under **Advanced Options**. |
| `dependencies` | Run only after another workload finishes. |
| `isSupervised` | Hang detection — flags a job that stops making progress even if nothing crashed. |

Automatic fault recovery (a failed node is drained and the job is started again) takes effect only when `maxRetry` is above `0` — it is `0` by default, so turn it on
when you submit. To continue from where it stopped, your program must save checkpoints to workspace
storage and load the latest one when it starts. See [Fault tolerance](/concepts/fault-tolerance).

## Elastic / fault-tolerant variants

For elastic, group-based fault tolerance (groups can fail and recover independently), use
**TorchFT** instead of a plain PyTorchJob — see [Beyond training](/tasks/beyond-training).

<!-- @test
scope: page
mode: behavior
priority: P1
personas: [member]
preconditions: [workspace-with-quota, multiple-ready-nodes]
do: in a workspace with quota, follow "From single node to multi node" to create a PyTorchJob with replicas/nodes = 2 (use a pullable image and a trivial entry point)
expect:
  - the job is accepted (appears in the PyTorch list, not Rejected)
  - on its detail/status it reaches Running with all replicas scheduled together (gang)
cleanup: delete the created workload via its row action
-->
