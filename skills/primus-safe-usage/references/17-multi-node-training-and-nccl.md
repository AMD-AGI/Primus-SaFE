# Multi-node training (e.g. 2 nodes x 8 GPUs), pinning nodes, and NCCL/RCCL connection problems

Source: https://amd-agi.github.io/Primus-SaFE/tasks/run-multi-node-training/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.
This file is an excerpt of two docs-site pages (run-multi-node-training, and the OOM/NCCL section of troubleshooting); entry ids use own-NN.

## Answer notes

- Multi-node jobs use gang scheduling (all or nothing): the job starts only when all replicas fit at the same time; if they do not fit, the whole job stays Pending and does not grab part of the GPUs first.
- To pin nodes use Specified nodes plus node affinity: required runs only on the listed nodes and waits while a node is not free (until its `pendingTimeout`, if one is set); preferred currently has no effect on a PyTorchJob, so use required to pin nodes.
- When NCCL/RCCL cannot connect, first check whether the NIC and RDMA device names match the cluster defaults, then whether the image contains the RDMA NIC driver; do not make up specific NIC or device names.

## Entries

### [own-01] How do I run multi-node distributed training (e.g. 2 nodes x 8 GPUs)? Can I pin it to specific nodes?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/run-multi-node-training.md:12-35,64-78; SaFE/docs/apis/workload.md:380-382; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/run-multi-node-training/

Console: Workloads → Training → PyTorch → Create PyTorch Job; fill it in as for a single-node job, then in Resources set replicas to the number of nodes (or switch to nodes mode) and have each replica request the GPU count of a whole node (e.g. 8), so that each replica occupies one whole node. The platform creates 1 master and the rest are workers, all started together (gang scheduling, all or nothing, so you never end up with only part allocated and idle GPUs), and placed close together according to the network topology [doc]. Pinning nodes: by default the scheduler picks the nodes; to specify machines use Specified nodes plus the node affinity policy: `required` runs only on the listed nodes (it stays Pending if a node is not free), `preferred` currently has no effect on a PyTorchJob with the default scheduler image (the docs-site says older scheduler versions ignore it): PyTorchJobs are scheduled by kube-scheduler-plugins, whose node-affinity scoring is disabled, so only `required` is enforced (excludedNodes in preferred mode and retrying on the original nodes are ineffective too); main added preferred handling to TopologyIPSort (#1082), which the default scheduler image does not include yet [code; the deployed scheduler version was not checked]; with required, a node name that is not in the cluster gets 400 at creation instead of staying Pending [code, f785cf15: SaFE/apiserver/pkg/handlers/resources/workload_required_nodes.go:247-290]; once nodes are specified the replica count follows automatically (PyTorchJob: master 1, workers the remaining node count) [doc]. The API fields are `specifiedNodes` and `nodesAffinity` (required / preferred) [doc]. Workload fields related to reliability are `priority`, `timeout`, `maxRetry` (automatic retry, to be used together with checkpoints), `dependencies` and `isSupervised` (hang detection) [doc]. Automatic fault recovery takes effect only when `maxRetry` is above 0; it is 0 by default, so turn it on when you submit; see entry g4-11 in 06-failures-exitcodes-preempt-faults.md [doc]. For elastic, per-group fault tolerance use TorchFT (docs-site tasks/beyond-training, not excerpted in this package) [doc].

### [own-02] A multi-node job fails with an NCCL/RCCL connection timeout; what should I check?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/troubleshooting.md:37-45; docs-site/docs/tasks/run-multi-node-training.md:37-62; skills/primus-safe/references/troubleshooting.md:17
Doc: https://amd-agi.github.io/Primus-SaFE/troubleshooting/ https://amd-agi.github.io/Primus-SaFE/tasks/run-multi-node-training/

A common cause is that the NIC or RDMA device names do not match the cluster defaults [doc]. Check `NCCL_SOCKET_IFNAME` and `NCCL_IB_HCA` (the cluster-level defaults are set at installation time); when machine types differ, override them per job in the job's env, and add `NCCL_DEBUG=INFO` when you need details [doc]. The image sometimes has to install an RDMA NIC driver before the high-speed network can be used: for example with a Broadcom NIC the image must ship the driver or install it in the entrypoint script, and the same holds for AI-NIC; if it is missed, traffic falls back to a slow path or collectives fail, and this is a step that is often forgotten [doc]. For multi-node jobs that use full GPUs the platform automatically enables host network (API field `forceHostNetwork`) and requests the RDMA device `rdma/hca` just as it requests GPUs [doc]. Very large jobs (e.g. 32/64/128 nodes) occasionally fail because image pull speeds differ greatly between nodes and the first pull times out; tick preheat at submission or preheat in advance (see entry g2-19 in 07b-save-image-and-preheat.md) [doc]. When troubleshooting, look at the workload detail and the pod logs first (see 05c-logs.md) before changing configuration; the specific NIC and device names depend on the machine type, are not in this package, and must not be made up in an answer.

## Docs vs code differences

(Answer from code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.)

- docs-site tasks/run-multi-node-training says `preferred` favors the listed nodes and that older scheduler versions ignore it for a PyTorchJob; with the default scheduler image it currently has no effect (see entry own-01).
