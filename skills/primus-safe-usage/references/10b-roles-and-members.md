# Roles and permissions, and adding a colleague as manager

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/external-authentication.md, SaFE/docs/apis/workspace-access-request.md, SaFE/docs/apis/user.md, SaFE/docs/apis/workspace.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.
Related: references/10a-sign-in-and-access.md

## Answer notes

- Answer permission questions in three layers: whether the product supports it / whether you hold the permission / console or API. workspace-admin and important-user are not values of roles; they are identities derived per workspace.

## Entries

### [g3-04] Which workspaces do I have now, and am I a member or manager in each? How do I check?
Mark: doc | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/user.md:91-119,324-359; SaFE/apiserver/pkg/mcp/tools/tools_user.go:21-36; SaFE/docs/apis/external-authentication.md:55,82-86; SaFE/docs/apis/workspace.md:505; Web/apps/safe/src/components/layout/BaseMenu.vue; Web/apps/safe/src/pages/Settings/index.vue:7-26; Web/apps/safe/src/stores/user.ts:47-62; SaFE/docs/apis line numbers at 9de57936

Console: the workspace selector at the top of the sidebar lists the workspaces you can use; the Profile on the Settings page shows your role (a manager of the current workspace is shown as workspace-admin). API: `GET /api/v1/users/self` (returns roles, workspaces, managedWorkspaces, importantWorkspaces), or `GET /api/v1/users/self/workspaces` (each workspace carries `sources`: `direct` for the user record or the workspace's managers, `team:{id}` for an identity team binding, `group:{name}` for a group mapping). The matching MCP tool is `user_self`. Key points: identity inside a workspace is per workspace, so the same person can be a member in A and a manager in B. `workspace-admin` is not a value of `roles`; it is derived from `managedWorkspaces`, the workspace's `managers`, or a group mapping; `important-user` likewise comes only from a per-workspace flag (see the Supplement in 03b-privileged-and-403.md). A system administrator can access all workspaces but both lists are empty, so look at `roles` first. In external mode, access brought by identity teams and group mappings is computed on every request and is not written into the user record, so looking only at the user record will miss it.

### [g3-05] What can default, workspace-admin (manager) and system-admin each do?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/charts/primus-safe-cr/templates/user/role.yaml:41-211,249-267; docs-site/docs/administration/manage-users.md:56-66,198-208,232-239; SaFE/docs/apis/user.md:384-414; SaFE/docs/apis/external-authentication.md:55-58; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/

default (everyone, Role object `default`): can view, edit, delete and resume their own workloads; can create workloads in their own workspaces, with low / medium priority only; can view other people's workloads in the same workspace (the role.yaml comment states that get covers pod logs, services and SSH/webshell of others' workloads, with credential-type env values masked and secrets omitted); read-only on their own workspaces and nodes; can create their own secrets, SSH public keys and image imports, and create, list and delete their own API keys; can create download and dumplog opsjobs (preflight also takes `workload/privileged`, which the default role lacks). Cannot modify a workspace, cannot grant access to others, cannot use high priority, cannot use privileged. manager (workspace-admin, effective only in the workspaces they manage): manages everyone's workloads in that workspace (including deletion), changes the workspace configuration, grants other people access to that workspace (g3-06), approves access requests (direct managers only), high priority, privileged, long-runtime, low-util-exempt, marks important users; note that changing a node's taint, label, flavor, address or deleting it is still system-administrator only. system-admin: all verbs on all resources; system-admin-readonly: read-only on all resources. self-read: can only read their own user record. In external mode, system-admin and system-admin-readonly come only from `auth.group_mappings`, and these two roles stored on a user record are ignored.

### [g3-06] I am a workspace manager. How do I add a colleague to my workspace?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/UserManage/index.vue:122-130,236-240,357-385; Web/apps/safe/src/components/layout/BaseMenu.vue:645-653; SaFE/apiserver/pkg/handlers/resources/user.go:613-700; SaFE/docs/apis/user.md:272-295; SaFE/charts/primus-safe-cr/templates/user/role.yaml:194-199; SaFE/apiserver/pkg/handlers/resources/workspace_team.go:771-778; docs-site/docs/administration/manage-users.md:210-239,276-277; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ https://amd-agi.github.io/Primus-SaFE/tasks/request-workspace-access/

Console: the Users page in the sidebar (for non-system-administrators Users is a top-level sidebar item; every member can see the page, and the server decides whom to list; a manager sees the Roles and Directly Granted Workspaces columns on that page) → find the user → the "+" icon at the end of the row, Add to workspace → choose a workspace you manage → save; this corresponds to `PATCH /api/v1/users/{id}` with body `{"addWorkspaces":["{workspaceId}"]}` (use `removeWorkspaces` to remove). You can only act on workspaces you manage, and you must have management rights on every workspace named in the request. Note: the first example on the docs-site manage-users page uses `roles` + `workspaces` (which replaces the whole list); that form needs system-admin and a manager cannot use it; a manager must use the incremental field `addWorkspaces` (the page shows that too). Binding a team works differently: changing the binding between a workspace and an identity team (`PUT /workspaces/{id}/teams`) requires a system administrator for any binding change per the code (inconsistent with the API doc, see the end of this file); team membership itself is managed in the identity console. If the other person has submitted an access request themselves, just approve it at Access → Approvals (g3-03). Through MCP, `user_list` finds the user's ID by exact name or email and `user_update` with `add_workspaces` adds the workspace, with the same permissions; it is a write, so it needs the user's confirmation. Approving an access request has no MCP tool.

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Who can change a workspace's team binding: SaFE/docs/apis/user.md:413 and the handler comment workspace_team.go:47 say a workspace manager can add or remove member bindings; but SaFE/docs/apis/workspace.md:331,528 and the code authorizeTeamsChange (resources/workspace_team.go:771-778) both require a system administrator. Follow the code: a manager cannot change any team binding (whether to change the doc or the code is for the SaFE maintainers to decide).
