---
sidebar_position: 8
title: Request access to a workspace
---

# Request access to a workspace

You signed in, but the **Workspace** selector in the sidebar is empty, or a create form does
nothing. Every workload belongs to a workspace, so you first need to be in one. This page shows
what a new account starts with, how to request a workspace, who decides, and whom to ask when a
workspace does not take requests. Workspace managers will also find how to add people.

<!-- @test
scope: page
mode: verify
priority: P1
targets: [console]
personas: [member]
preconditions: [running-cluster]
do: sign in as a regular user and open Access > Requests
expect:
  - the sidebar has an Access section with a Requests entry
  - the Requests page has the tabs Workspaces and My Requests
  - the Workspaces tab has the columns Teams, Managers, Description and Access
-->

## What you have after you sign in

A new account starts with whatever the deployment gives every user:

- **An account, created for you.** With single sign-on or an external identity provider the
  platform creates your account the first time you sign in. You do not register, and there is no
  separate SaFE password. With local password accounts you register, or an administrator creates
  the account; see [Add users & assign access](/administration/manage-users).
- **The base roles.** Every user who is not a system administrator holds them. By default that is
  the `default` role: a regular user who can act in the workspaces they belong to. A deployment can
  set the base roles to `self-read` instead, so that a new user holds no access until it is granted.
- **The default workspaces.** You are added to every workspace marked as default, unless the
  deployment turned that off. You are in no other workspace until you are granted it.

What you see tells you which case you are in:

| You see | Your account holds |
|---------|--------------------|
| The console, with **No workspace yet** in the sidebar **Workspace** selector, and **You have no workspace yet** on the **Homepage** and **Quick Start** pages | the `default` role and no workspace |
| A full-page **No access yet**, with your name, e-mail, ID and roles | only `self-read`, or no role that grants more than reading your own record |

An account that holds only `self-read` can read its own record and nothing else. The server
answers every other request made with your account with `403` and the error code `Primus.00051`
(public endpoints that need no sign-in, such as `GET /api/v1/envs`, still answer), except the requests you
need to find a workspace: reading your own record and workspace list, signing out, listing the
workspaces that take requests, and filing, reading and cancelling your own requests. After you are
granted a workspace, click **Check again** on the **No access yet** page. The deployment side of
this setting is in [Add users & assign access](/administration/manage-users#a-new-user-that-holds-no-access-yet).

<!-- @test todo:
  - "The No access yet page needs a deployment whose base roles are self-read; add a contract block (page shows name, e-mail, ID and roles; Check again keeps the page until a workspace is granted) when the test environment provides one."
-->

## Ask for access to a workspace

### Which workspaces you can request

Only a workspace whose **access policy** is `approval` takes requests. The policy has two values,
`closed` (the default for a new workspace) and `approval`, and a system administrator sets it on
the workspace's **Members** tab. A `closed` workspace is not listed and cannot be requested; see
[Closed workspaces and workspaces bound to a team](#closed-workspaces-and-workspaces-bound-to-a-team).

<!-- @test
mode: contract
priority: P1
personas: [member]
preconditions: [running-cluster, workspace-with-approval-policy, workspace-with-closed-policy]
do: open Access > Requests > Workspaces as a user who holds neither workspace
expect:
  - the workspace with policy approval is listed with a Request button
  - the workspace with policy closed is not listed
-->

### Submit a request (console)

1. Open **Access → Requests**. It works even when nothing has been granted to you. The same page
   is behind **Request workspace access** under the **Workspace** selector, on the **Homepage**
   notice, in **Quick Start** (**Get Workspace Access**) and on the **No access yet** page.
2. On the **Workspaces** tab, find the workspace. The columns show its **Teams**, its **Managers**,
   a **Description**, and your **Access**: **Granted** (you already have it), **Pending** (you have
   an open request) or a **Request** button.
3. Click **Request**. Optionally write a **Reason** (up to 1000 characters). If the workspace has
   more than one manager with an e-mail address, choose one under **Send the request to**:
   **Submit** stays disabled until you do. Any direct manager can still approve it.
4. Click **Submit**. The dialog shows an approval link you can send to a manager, and the
   workspace's **Access** column now reads **Pending**.

The request asks for the **member** role only. When it is approved, the workspace and the
`default` role are written to your user record, so the workspace works even when the deployment's
base role is `self-read`. The grant stays until a manager or system administrator removes it. Open
the **Workspace** selector to see the new workspace; the list refreshes when you open it.

<!-- @test
mode: behavior
priority: P1
personas: [member]
preconditions: [running-cluster, workspace-with-approval-policy, member-without-that-workspace]
do: follow "Submit a request (console)" as the member, then follow "Withdraw a request" for the same request
expect:
  - after Submit, the workspace's Access column reads Pending
  - My Requests lists the request with the status Pending
  - after the request is cancelled, My Requests shows Cancelled and the workspace shows the Request button again
cleanup: none, the request is cancelled by the test
-->

### Who decides, and how long it takes

- **Approvers** are the workspace's **direct managers** and every **system administrator**.
  Management that comes only from a team binding or a group mapping does not count. You cannot
  decide your own request, even when you manage the workspace.
- **Notification.** With e-mail notifications set up for the platform, a new request is mailed to
  the one direct manager who has an e-mail address, or to the manager you chose. When the workspace
  has no such manager, it is mailed to the system administrators. A decision is mailed to you if
  your account has an e-mail address. Approvers also see pending requests under
  **Access → Approvals**.
- **One open request per workspace.** Asking for a workspace you already hold, or for one with a
  pending request of yours, is refused with `409`.

Your request is in one of these states:

| Status | Meaning |
|--------|---------|
| Pending | Waiting for a decision. |
| Approved | A manager or system administrator approved it and you hold the workspace. |
| Rejected | An approver declined it. **My Requests** shows who and any comment. |
| Cancelled | You withdrew it. |
| Auto-closed | Nobody decided in time. You can request again. |

Only `Pending` can change; the others are final. A request that stays pending longer than
`workspace_access.pending_ttl` (default 336 hours, two weeks, counted from when you submitted it)
is closed automatically. The check runs once a day, so the close can come up to a day later.

### Withdraw a request

Open **Access → Requests → My Requests**. The table lists each request with its **Workspace**,
**Status**, **Reason**, **Decision** and **Creation Time**; the copy icon beside a workspace copies
its approval link. For a pending request, click the **Cancel request** button in **Actions** (the
request's own page has the same button) and confirm. The status becomes `Cancelled` and the
workspace shows **Request** again. Only a pending request can be cancelled.

### From the API

| Task | Request |
|------|---------|
| List the workspaces that take requests, with your status in each | `GET /api/v1/workspaces/catalog` |
| Request access | `POST /api/v1/workspace-access-requests` |
| List your requests | `GET /api/v1/workspace-access-requests` |
| Withdraw a pending request | `POST /api/v1/workspace-access-requests/<request-id>/cancel` |

```bash
curl -X POST https://<your-console>/api/v1/workspace-access-requests \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{ "workspace": "<workspace-id>", "reason": "Need GPUs for the Q4 training runs" }'
```

`reason` is optional (up to 2000 characters through the API). When the workspace has more than one
direct manager with an e-mail address, also send `notifyManager` with the ID of one of them (the
catalog lists their IDs). A workspace that does not exist or does not take requests answers `403`.

## Closed workspaces and workspaces bound to a team

How you get into a workspace depends on its settings. These are independent, and one workspace can
have several:

| Setting | How you get in |
|---------|----------------|
| Access policy `approval` | You request it, and a manager or system administrator approves (above). |
| Access policy `closed` (the default) | It is not listed and cannot be requested. A workspace manager or a system administrator adds you; see [Add someone to your workspace](#add-someone-to-your-workspace). |
| Marked as a default workspace | You are added to it automatically, unless the deployment turned that off. |
| Bound to an identity team | Members of that team in the identity service get access automatically. |
| Mapped from an identity group | In external mode, the deployment's group mappings can give a workspace to everyone in an identity group. |

Access through a team or a group is computed on every request from your identity and is never
written to your user record, so it ends when you leave the team or group (once your sign-in is next
checked afresh). A team binding with the role `member` gives access; with the role `manager` it
also gives management. A team never gives you a platform role. Only a system administrator changes
a team binding. In builtin mode (`auth.mode: builtin`), bindings can be stored but grant nothing.

A `closed` workspace can be bound to a team, and an `approval` workspace can have teams too. The
**Teams** column lists them, and the request dialog tells you that joining a bound team gives
access and that you should request directly only when no team fits. You join a team in the
identity console, not in SaFE: when the deployment sets its address, team names link to it, and
**My Requests** shows a **Team join requests** link.

To see how you reach each workspace, call `GET /api/v1/users/self/workspaces`. Each workspace
carries `sources`: `direct` (your user record), `team:<id>`, `group:<name>` or `default`.

## Add someone to your workspace

You manage a workspace when it lists you among its managers. To add a person who has signed in:

1. Click **Users** in the sidebar. (System administrators use **System → Users**.) As a manager
   you see all users, including people who hold no workspace yet.
2. Find the person, optionally with **Search by name**.
3. Click the plus icon (**Add to workspace**) at the end of the row. The list offers only
   workspaces you manage that the person is not in yet.
4. Choose the workspace and click **Add**.

After you click **Add**, the person's **Directly Granted Workspaces** column shows the workspace
(the column appears while the workspace selected in the sidebar is one you manage). The minus icon
(**Remove from workspace**) works the same way. A workspace where the person is also
a manager is disabled there; remove that management first. If the person already filed a request,
you can approve it under **Access → Approvals** instead.

The same change through the API names only the workspaces you want to add:

```bash
curl -X PATCH https://<your-console>/api/v1/users/<userId> \
  -H "Authorization: Bearer <manager-token>" \
  -H "Content-Type: application/json" \
  -d '{ "addWorkspaces": ["<workspace-id>"] }'
```

- `addWorkspaces` and `removeWorkspaces` are checked against the workspaces they name: you must be
  a system administrator or manage every one of them. They cannot be combined with `workspaces`,
  and an empty ID, or an ID in both lists, is rejected with `400`.
- When the workspace is new to the person and they lack the `default` role (a `self-read` user,
  for example), the role is added with the workspace, unless the same request sets `roles` or the
  person is a system administrator. The workspace is usable at once.
- The example in [Assign workspace access and roles](/administration/manage-users#assign-workspace-access-and-roles)
  sends `roles` and `workspaces`. `workspaces` replaces the person's whole list, so you would have
  to repeat every workspace they hold, and SaFE checks that you manage each workspace the new list
  adds or drops. Changing `roles` takes a system administrator. As a manager, use `addWorkspaces`.

<!-- @test
mode: behavior
priority: P1
personas: [workspace-manager]
preconditions: [running-cluster, workspace-manager-account, member-without-that-workspace]
do: follow "Add someone to your workspace" in the console as the manager, then remove the person again with the minus icon
expect:
  - the Add to workspace dialog lists only workspaces the manager manages
  - after Add, the Users page shows the workspace in the person's Directly Granted Workspaces column
cleanup: remove the person from the workspace with Remove from workspace
-->

## When sign-in is managed by an identity provider

With `auth.mode: external`, an identity provider owns sign-in and accounts, and SaFE keeps only
authorization (roles and workspaces). For you this means:

- The console sends you to the provider to sign in. The sign-in page has no password form and no
  **Create one** link, and SaFE does not serve password sign-in (`POST /api/v1/login`) or
  self-registration (`POST /api/v1/users`). It also refuses to create API keys or set passwords;
  keys come from the provider.
- Your account is created the first time you sign in. It holds the base roles and joins the
  default workspaces, as described at the top of this page.
- `system-admin` and `system-admin-readonly` come only from the provider's groups, through the
  deployment's group mappings. A role stored on a user record does not count for them, and a patch
  that grants either one is refused. A group mapping can also give an ordinary user workspaces or
  workspace management; like team access, it is computed per request.
- You get a workspace by joining a bound team, by being added by a manager, or by requesting it.

## Who to contact

- The **No access yet** page prints a contact line under your details. It is plain text that your
  administrators set in the deployment (the `console.access_contact` value of the `primus-safe`
  chart; the console reads it from `GET /api/v1/envs` as `accessContact`). When the deployment does
  not set it, the chart's default text is `Please contact an administrator to get access`. An
  administrator can replace it with a person or a channel, or set an empty string to show no line.
  The line appears only on that page.
- For one workspace, ask its managers: **Access → Requests → Workspaces** lists them in the
  **Managers** column. They and the system administrators are the people who can approve.

## Common situations

| What you see | Likely cause | What to do |
|--------------|--------------|------------|
| **No access yet** page | Your account holds only `self-read`, or no role that grants more. | Use **Request workspace access**, or ask the contact line. Then click **Check again**. |
| **No workspace yet** in the **Workspace** selector | You hold the `default` role but no workspace. | Open **Access → Requests**. If nothing is listed, no workspace takes requests: ask an administrator. |
| The workspace you need is not in **Access → Requests** | Its access policy is `closed`. | Ask a manager of that workspace or a system administrator. Join the bound team if it has one. |
| Request stays **Pending** | No approver has decided yet. It closes after 336 hours by default. | Copy the approval link from **My Requests** and send it to a manager. Or cancel it and request again to notify a different manager. |
| Request **Rejected** | An approver declined it. | Read the **Decision** column, talk to that person, and submit again if it is still needed. |
| Request **Auto-closed** | Nobody decided in time. | Submit it again. |
| **Submit** is disabled in the request dialog | The workspace has more than one manager with an e-mail address and none is chosen. | Choose one under **Send the request to**. |
| **Confirm** on a create form does nothing | No workspace is selected. | Select a workspace in the sidebar, or request one first. |
| Pages load but changes are refused | The account holds `system-admin-readonly` (view only), or the item belongs to someone else: members manage only their own workloads. | Ask an administrator or the workspace manager. |
| Every request fails with `The user is restricted` | Your account is frozen. | Ask an administrator. |
| Submitting a request fails with a server error that says `database is not enabled` | The platform's request store is not available. | Ask an administrator. |

Once you are in a workspace, continue with [Your first job](/getting-started/first-training-job).
For what each role may do in a workspace, see [Workspace](/concepts/workspace#access-model-brief).

<!-- @test todo:
  - "With auth.mode external, add a verify block (no password form or registration page on the sign-in route; the console redirects to the provider) once the test environment provides an external-mode deployment."
-->
