---
sidebar_position: 2
title: Manage access & quota
---

# Manage access & quota

How to hand out the credentials a workspace's members need, and control how much compute a
workspace can use. The underlying model lives in [Workspace](/concepts/workspace).

Adding teammates and granting them workspace access is covered separately in
[Add users & assign access](/administration/manage-users).

## Set quota for a workspace

A workspace's quota is **number of nodes × its node flavor**. As an admin you control it by:

- Binding the workspace to a **node flavor** (the per-node CPU/GPU/memory profile).
- Setting the node count, and adding/removing specific nodes — see
  [Manage nodes](/administration/manage-nodes).
- Choosing the **scopes** the workspace allows (`Train`, `Infer`, `Authoring`, `CICD`, `Ray`,
  `Sandbox`), the **queue policy** (`fifo`/`balance`), and whether **preemption** is enabled.

Resource ceilings, **max runtime** and **idle time** are not workspace settings: they come from
**policies** (the workspace detail's **Policies** tab for administrators; **Settings → My
policies** shows what applies to you). The workspace create and update requests refuse a value for `idleTime`
or `lowUtilization` with `400`.

In the console, all of these are set on the **Workspaces** create/edit form (**System →
Workspaces**).

<!-- screenshot: System → Workspaces → create/edit form (flavor, nodes, scopes, quota) — add image -->


> **Not yet covered (capture so we don't lose it):**
> - [ ] Concrete create/update workspace payload showing `flavorId`, `replica`, `scopes`,
>       `queuePolicy`, `enablePreempt`.
> - [ ] How to read `totalQuota` / `usedQuota` / `availQuota` / `abnormalQuota`: see
>       [Workspace → Quota and node flavor](/concepts/workspace#quota-and-node-flavor).

## API keys (for scripts, CI, agents)

API keys authenticate automation without a login session. Each key:

- Starts with `ak-` and is used as `Authorization: Bearer ak-...`.
- Has a TTL of 1–366 days, and an optional **IP whitelist** (IPs or CIDRs).
- Inherits the creating user's permissions.

In the console, go to **API Keys → Create**, set a name, a TTL (1–366 days), and an optional IP
allowlist. The key value is shown **once** at creation — copy it then. The equivalent API call:

```bash
curl -X POST https://<your-console>/api/v1/apikeys \
  -H "Authorization: Bearer <user-token>" \
  -H "Content-Type: application/json" \
  -d '{ "name": "ci-cd-pipeline", "ttlDays": 90, "whitelist": ["10.0.0.0/8"] }'
```

:::warning
The `apiKey` value is displayed **only once**, at creation. Store it securely — it cannot be
retrieved again (only a masked `keyHint` is shown afterward).
:::

<!-- @test
scope: page
mode: behavior
priority: P1
personas: [member]
preconditions: [running-cluster]
do: in the console open API Keys > Create and create a key with a short TTL (do not print the key value)
expect:
  - the new key appears in the API Keys list, shown only as a masked hint (not the full secret)
cleanup: delete the created API key
-->

## SSH public keys (to shell into pods)

Register an SSH **public** key to enable passwordless SSH into your workloads / dev boxes
(OpenSSH RSA, ECDSA, or Ed25519). In the console, go to **Artifacts → Secrets → Create** and choose
the type **SSH Key**: it opens the public-key form (a **Label** of up to 50 characters and the
**Public Key**). Through the API:

```bash
curl -X POST https://<your-console>/api/v1/publickeys \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{ "description": "my-laptop", "publicKey": "ssh-ed25519 AAAA..." }'
```

The key is stored with its `description` (the console's **Label**) and the key itself; a `name` in
the request is accepted but not stored. The server does not check the key format when you register
it; the SSH gateway parses it when you connect. You can register multiple keys and enable/disable
each one. See
[Interact with your job → SSH](/tasks/interact-with-your-job) for the connection command.

## Registry secret (to pull private images)

To run images from a private registry, create an **image** secret and bind it to the
workspace (in the console: **Secrets → Create**, type **image**). Image-type secrets become the
pod's `imagePullSecrets`. Passwords are Base64 encoded (`echo -n 'pw' | base64`):

<!-- screenshot: Secrets → Create dialog, type=image (empty form) — add image -->


```bash
curl -X POST https://<your-console>/api/v1/secrets \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "harbor-secret",
    "type": "image",
    "workspaceIds": ["prod-cluster-ai-team"],
    "params": [{ "server": "harbor.example.com", "username": "admin", "password": "<base64-pw>" }]
  }'
```

Secret types are `image` (registry auth), `ssh` (node login), and `general` (free-form
key/value, e.g. a `github_token`). A workspace-admin can bind a secret to a workspace so all
members can use it.

> **Not yet covered (capture so we don't lose it):**
> - [ ] **Audit logs** (`/api/v1/auditlogs`, admin-only) — who did what, for
>       security/compliance.
