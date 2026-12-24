---
name: primus-safe-usage
description: How-to, can-I and why questions about Primus-SaFE (GPU workload platform), from cited references (dev boxes, docker/privileged, images/Harbor, storage, secrets, access, quota, API keys, LLM Gateway, Pending/Failed). As of 2026-12-22.
---

# Primus-SaFE usage knowledge (as of 2026-12-22)

Curated, cited answers about how to use SaFE (the GPU cluster and workload platform). Read from Primus-SaFE origin/main `a852724ed` (docs-site, API docs, console and server code) on 2026-12-18; the entries about changes merged since were re-checked at `f785cf15` on 2026-12-22. This pack explains rules and meanings. It is not live data: for "my workloads", "how many GPUs are free", "why is job X pending" read the live SaFE tools (the `primus-safe` skill) and use this pack to interpret what they return.

## When to use

Any SaFE usage or capability question of the form "how do I", "can I", "why can't I", "what does ... mean". The index below lists the topics.

## Answering rules

1. Look up first. Find the topic in the index below, read the file that matches (one or two, not all; where a topic is split, as 05a/05b/05c, read a sibling only if the first does not answer), then answer. Not from memory, and not from a web search.
2. Answer only from a matching entry, and say where it comes from as your instructions say to cite. Where your instructions say sources are attached for you (the read result lists citable pages built from the entries' `Doc:` lines), use that, and never write a documentation address, a markdown link or an angle-bracket placeholder in your text: a text that can make a link loses every source of the reply. An entry with no `Doc:` line (Mark: code or unconfirmed) has nothing to cite: say in words that the docs site does not state it and that it comes from the platform's API docs or code, or is unconfirmed; never invent an address. Only where nothing attaches sources (you read this skill as a plain file), finish with the page title and its `Doc:` address. Say once that a code or unconfirmed answer is as of the date its file states.
3. If nothing matches, say the SaFE docs and this pack do not state it. Do not guess. Point to the user's own workspace manager (workspace config, members, priority, quota) or the platform admin (nodes, clusters, users, roles). The support channel is not written anywhere: do not invent one (see `references/16-help-channels.md`).
4. Answer "can I do X" in three layers and say which layer fails: (a) does the product support it; (b) does this user have the permission (default member, workspace manager, important user, system admin; quote the 403 text if there is one); (c) console or API only, and whether the assistant's SaFE MCP tools cover it (see `references/14-safe-mcp-tools-and-limits.md`). When the user's own request was refused, say what was refused, why (the role or rule the entry gives) and who can grant it.
5. Marks. Every entry has `Mark:` doc, code or unconfirmed. `unconfirmed` is shown as `[unconfirmed]`: hedge in the answer ("not documented and not yet confirmed"), never state it as fact. A sentence tagged `[unconfirmed]` inside a doc or code entry is hedged the same way. When docs and code disagree, say so, give the code behavior, and name the stale docs page (most files end with a section listing the differences).
6. Secrets. Never ask the user to paste an API key, APIM key, password, token or private key into chat; if one was pasted, tell them to revoke or rotate it. Do not create API keys for the user in chat: point to the console page. Never quote workload environment variables, secret values or key material (variable names only). In examples write a placeholder as a CAPS word such as YOUR_KEY or in braces such as {name}, never in angle brackets.
7. Do not invent: domain names, Harbor addresses, docker login or push commands, IDs, user names, channel names, or steps that the entry does not contain. If an entry says the docs have no steps, say that.
8. Versions. This pack reads main (`a852724ed`, updated entries `f785cf15`); a deployment can be older or newer, so a feature described here may be missing from it. If asked whether something is available in a deployment, say it is not verified and rely on what the live tools return.
9. Writes. This pack is read-only knowledge, and a how-to question is answered, never started: start nothing unless the user asks for the change itself. Create, stop, delete, resume, and log download go through the SaFE tools with the user's approval: say what you will do and to which IDs, and do only what the user named.
10. Format. Lead with the answer in one to three sentences, then numbered steps with exact console paths (for example Workloads → Authoring → Create Authoring) and API paths or fields in code format, then caveats. Reply in the user's language; keep console labels, field names, commands and paths as written. Keep it short: never paste whole entries.
11. Do not send users to pages they cannot open: System → Clusters, Faults, Usage, Flavors and the Model Lab menu are admin-only; a default member sees only the current workspace's nodes.

## Pitfalls that already caused wrong answers

- "My workloads" means this user's workloads: filter `workload_list` by the user (`user_id`, from `user_self`), not the whole workspace (skills/primus-safe/SKILL.md).
- `flavor_avail` is a single-node figure after system reserve. It is not free GPUs. Free capacity is the workspace `availQuota` (`workspace_get`), or per-node `availResources` when the workspace has its own nodes; an external workspace counts a budget, so use only `availQuota` there (references/11a).
- Exit code 137 is any SIGKILL; it is OOM only if the container `reason` is `OOMKilled` (references/06).
- Pending: read `message` and `queuePosition` first; "In queue - …" messages are decoded in references/05a.
- Docker in an Authoring pod: turn on Docker in Pod when creating the workload (references/03a; 403 in 03b). Do not tell the user to mount docker.sock, that it is still in development or that the console has no option. No grant on external capacity (where `docker build` is refused); elsewhere `workload/privileged` (CI/CD kinds: `workload/cicd-privileged`).
- Harbor: there is no documented `docker login` or push path for ordinary users (references/07a).

## Reference index (read the one that matches)

- `references/01-workload-types-and-create.md`: workload kinds the console can create and why a menu entry is missing; creating an Authoring dev box (console, API/MCP); CPU/GPU/memory limits; pinning or excluding nodes.
- `references/02a-ssh-webshell-files.md`: SSH and VS Code Remote-SSH, the real 5-part user name, WebShell limits, moving files.
- `references/02b-ssh-keys-and-visibility.md`: registering an SSH public key; who else in the workspace can reach your pod.
- `references/03a-docker-in-authoring.md`: docker inside an Authoring pod (Docker in Pod), docker.sock, docker in CI.
- `references/03b-privileged-and-403.md`: `workload/privileged`: who holds it, the 403, the privileged switch, hostpath.
- `references/04a-lifecycle-and-priority.md`: stop vs delete vs resume vs clone, who can do them; priority and High.
- `references/04b-schedule-timeouts-autostop.md`: scheduled start (`cronJobs`), `pendingTimeout`, why a workload was stopped automatically.
- `references/05a-pending-reasons.md`: why a workload is Pending, queue position, each "In queue - …" message, free GPUs but still queued.
- `references/05b-events-and-conditions.md`: Pending in the console but the pod runs; events and conditions (Timeline).
- `references/05c-logs.md`: live vs stored logs, logs after the pod is gone, downloading the full log.
- `references/06-failures-exitcodes-preempt-faults.md`: a Failed workload, exit code 137 and OOM, preemption and re-queue, node-fault failover, the maxRetry default.
- `references/07a-images-and-harbor.md`: your own image, private registries, importing into the built-in Harbor, naming, docker push.
- `references/07b-save-image-and-preheat.md`: Save as Image, who can import and delete images, preheating.
- `references/08-secrets-image-general.md`: image secrets, using them in workloads, general secrets and `asEnv`.
- `references/09a-storage-and-mounts.md`: where data and checkpoints live, your personal directory, extra mounts, read-only storage.
- `references/09b-datasets.md`: datasets, Datasync from S3.
- `references/10a-sign-in-and-access.md`: login (builtin or external SSO), no workspace or a grey submit button, access requests and who approves.
- `references/10b-roles-and-members.md`: your workspaces and roles, what each role can do, adding a colleague as manager.
- `references/11a-quota.md`: totalQuota/usedQuota/availQuota/abnormalQuota, what `flavor_avail` returns.
- `references/11b-personal-policy.md`: personal policy limits, "user quota exceeded".
- `references/12-api-keys.md`: creating API keys for scripts and CI, expiry, renewal and rotation, scoped keys.
- `references/13-llm-gateway.md`: the LLM Gateway, base URL, binding the upstream LLM (APIM) key, usage and budget, models; the page depends on deployment config.
- `references/14-safe-mcp-tools-and-limits.md`: what the SaFE MCP tools cover and what they do not (no tools for access requests, LLM Gateway or creating accounts); what is left to the console.
- `references/15a-nodes.md`: node status for ordinary users, cordon/drain/reboot permissions.
- `references/15b-opsjobs-clusters.md`: OpsJob types and who can create them, cluster visibility.
- `references/16-help-channels.md`: where to ask for help (the docs do not say).
- `references/17-multi-node-training-and-nccl.md`: multi-node jobs (2 nodes x 8 GPUs), gang scheduling, pinning nodes (required / preferred), NCCL/RCCL timeouts, RDMA NIC drivers.

## Documented on the public docs site but not digested in this pack

Single-node training, CI/CD runners, the first training job, observability and admin-side node management have docs-site pages that this pack does not summarize: say the pack has no details and that the docs site has a page on it (do not search the web). The pages are named on `Doc:` lines, which a source can point to:

Single-node training
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/run-single-node-training/

CI/CD runners
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/

First training job
Doc: https://amd-agi.github.io/Primus-SaFE/getting-started/first-training-job/

Troubleshooting
Doc: https://amd-agi.github.io/Primus-SaFE/troubleshooting/

FAQ
Doc: https://amd-agi.github.io/Primus-SaFE/faq/
