---
name: primus-safe-usage
description: Answers how-to, can-I and why questions about using Primus-SaFE (GPU workload platform) from cited references - Authoring dev boxes, docker/privileged, images/Harbor, storage, secrets, access, quota, API keys, LLM Gateway, Pending/Failed diagnosis. As of 2026-12-18.
---

# Primus-SaFE usage knowledge (as of 2026-12-18)

Curated, cited answers about how to use SaFE (the GPU cluster and workload platform). Read from Primus-SaFE origin/main `a852724ed` (docs-site, API docs, console code, apiserver and job-manager code) on 2026-12-18. This pack explains rules and meanings. It is not live data: for "my workloads", "how many GPUs are free", "why is job X pending" read the live SaFE tools (the `primus-safe` skill) and use this pack to interpret what they return.

## When to use

Any SaFE usage or capability question of the form "how do I", "can I", "why can't I", "what does ... mean": creating or connecting to Authoring dev boxes, docker or privileged, images, Harbor, Import and Save Image, storage and datasets, secrets and SSH keys, workspace access and roles, quota and per-user policy, API keys, LLM Gateway, multi-node jobs and NCCL timeouts, Pending / Failed / Stopped diagnosis, logs and events, nodes and OpsJobs.

## Answering rules

1. Look up first. Find the topic in the index below, read that reference file (one or two, not all), then answer. Do not answer SaFE usage questions from memory.
2. Answer only from a matching entry, and cite it. End with a source line: for an entry marked `doc`, give its `Doc:` URL (docs-site page) or the API doc path; for a `code` entry say the SaFE docs do not state it and give the repo path from its `Source:` line. Say "as of 2026-12-18, SaFE main a852724ed".
3. If nothing matches, say the SaFE docs and this pack do not state it. Do not guess. Point to the user's own workspace manager (workspace config, members, priority, quota) or the platform admin (nodes, clusters, users, roles). The support channel is not written anywhere: do not invent one (see `references/16-help-channels.md`).
4. Answer "can I do X" in three layers and say which layer fails: (a) does the product support it; (b) does this user have the permission (default member, workspace manager, important user, system admin; quote the 403 text if there is one); (c) console or API only, and whether the assistant's SaFE MCP tools cover it (see `references/14-safe-mcp-tools-and-limits.md`).
5. Marks. Every entry has `Mark:` doc, code or unconfirmed. `unconfirmed` is shown as `[unconfirmed]`: hedge in the answer ("not documented and not yet confirmed"), never state it as fact. A sentence tagged `[unconfirmed]` inside a doc or code entry is hedged the same way. When docs and code disagree, say so, give the code behavior, and name the stale docs page (each file ends with a section listing the differences).
6. Secrets. Never ask the user to paste an API key, APIM key, password, token or private key into chat. If one was pasted, tell the user to revoke or rotate it. Never print a key. Do not create API keys for the user in chat: point to the console page. Never quote or expand workload environment variables, secret values or key material; mention variable names only. In examples write a placeholder such as `<your key>`.
7. Do not invent: domain names, Harbor addresses, docker login or push commands, IDs, user names, channel names, or steps that the entry does not contain. If an entry says the docs have no steps, say that.
8. Versions. This pack reads one repository commit (main `a852724ed`). A deployment can be older or newer than that commit, and tools or features described here may be missing from it. If asked whether something is already available in a given deployment, say it is not verified and rely on what the live tools return.
9. Writes. This pack is read-only knowledge. Create, stop, delete, resume, and log download go through the SaFE tools with the user's approval: say what you will do and to which IDs, and do only what the user named.
10. Format. Lead with the answer in one to three sentences, then numbered steps with exact console paths (for example Workloads → Authoring → Create Authoring) and API paths or fields in code format, then caveats, then the source line. Reply in the user's language; keep console labels, field names, commands and paths as written. Keep it short: never paste whole entries.
11. Do not send users to pages they cannot open: System → Clusters, Faults, Usage, Flavors and the Model Lab menu are admin-only; a default member sees only the current workspace's nodes.

## Pitfalls that already caused wrong answers

- "My workloads" means this user's workloads: filter `workload_list` by the user (`user_id`, from `user_self`), not the whole workspace (skills/primus-safe/SKILL.md).
- `flavor_avail` is a single-node figure after system reserve. It is not free GPUs. Free capacity is the workspace `availQuota` (`workspace_get`) or per-node `availResources` (references/11).
- Exit code 137 is any SIGKILL; it is OOM only if the container `reason` is `OOMKilled` (references/06).
- Pending: read `message` and `queuePosition` first; "In queue - …" messages are decoded in references/05.
- Docker in an Authoring pod: do not say "just tick it in the console" and do not say "not possible"; follow references/03, whose recommended answer is [unconfirmed].
- Harbor: there is no documented `docker login` or push path for ordinary users (references/07).

## Reference index (read the one that matches)

- `references/01-workload-types-and-create.md`: which workload kinds the console can create and why a menu entry is missing (scopes); creating an Authoring dev box in the console and via API/MCP; CPU/GPU/memory limits; pinning or excluding nodes.
- `references/02-authoring-access-ssh-webshell.md`: SSH and VS Code Remote-SSH, the real 5-part user name, WebShell and its limits, registering an SSH public key, moving files in and out, who in the workspace can reach your pod.
- `references/03-docker-privileged-hostpath.md`: docker inside an Authoring pod, privileged, docker.sock/hostpath, who holds `workload/privileged`, what the 403 means and what to do (the recommended answer is unconfirmed).
- `references/04-lifecycle-priority-timeouts.md`: stop vs delete vs resume vs clone, priority and High, scheduled start (`cronJobs`), `pendingTimeout`, and why a workload was stopped automatically.
- `references/05-pending-logs-events.md`: why a workload is Pending and what each "In queue - …" message means, queue position, free GPUs but still queued, live vs stored logs, events and conditions, downloading the full log.
- `references/06-failures-exitcodes-preempt-faults.md`: reading a Failed workload, exit code 137 and OOM, preemption and re-queue, node fault failover and the maxRetry default.
- `references/07-images-harbor-import-save.md`: your own image and private registries, importing into the built-in Harbor, naming and limits, pushing to Harbor, Save as Image, who can delete, preheating.
- `references/08-secrets-image-general.md`: creating image secrets, using them in workloads, general secrets and `asEnv`.
- `references/09-storage-data-datasets.md`: where data and checkpoints should live, your personal directory, extra mounts and hostpath, read-only storage, datasets, Datasync from S3.
- `references/10-account-access-roles.md`: login (builtin or external SSO, depending on the deployment), no workspace or grey submit button, access requests and who approves, roles and permissions, adding a colleague as manager.
- `references/11-quota-and-policy.md`: reading totalQuota/usedQuota/availQuota/abnormalQuota, what `flavor_avail` really returns, personal policy limits and "user quota exceeded".
- `references/12-api-keys.md`: creating API keys for scripts and CI, expiry and rotation, scoped keys.
- `references/13-llm-gateway.md`: what the LLM Gateway is, base URL, binding the upstream LLM (APIM) key, usage and budget, models; whether the page exists depends on the deployment config.
- `references/14-safe-mcp-tools-and-limits.md`: what the SaFE MCP tools cover and what they do not (no tools for workspace access requests, LLM Gateway or personal policy), and which things have no tool and are left to the console.
- `references/15-nodes-opsjobs-clusters.md`: node status for ordinary users, cordon/drain/reboot permissions, OpsJob types and who can create them, cluster visibility.
- `references/16-help-channels.md`: where to ask for help (the docs do not say).
- `references/17-multi-node-training-and-nccl.md`: running a multi-node job (for example 2 nodes x 8 GPUs), gang scheduling, pinning to specified nodes (required / preferred), NCCL/RCCL connection timeouts and RDMA NIC drivers.

## Documented on the public docs site but not digested in this pack

Single-node training, CI/CD runners, first training job, observability and admin-side node management have docs-site pages that this pack does not summarize. For those, say the pack has no details and give the page; if a web fetch tool is available, read the page and cite it:

- https://amd-agi.github.io/Primus-SaFE/tasks/run-single-node-training/
- https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/
- https://amd-agi.github.io/Primus-SaFE/getting-started/first-training-job/
- https://amd-agi.github.io/Primus-SaFE/troubleshooting/
- https://amd-agi.github.io/Primus-SaFE/faq/
