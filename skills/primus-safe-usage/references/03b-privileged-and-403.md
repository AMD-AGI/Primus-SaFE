# Privileged and hostpath: who holds the permission and what a 403 means

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/workspace.md
Source: code paths inside entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer ("inferred from code, not confirmed"); never state it as fact.
Related: references/03a-docker-in-authoring.md

## Entries

### [g1-08] Submitting a workload returns 403 (privileged or hostpath), or the console has no privileged switch. What does an ordinary user do? Who holds workload/privileged?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/authority/access_controller.go:195-205; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:47-58; SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-83,169-211,213-247; SaFE/docs/apis/workload.md:414,417; SaFE/docs/apis/workspace.md:495-511; Web/apps/safe/src/pages/Workspace/Components/MembersTab.vue:358; docs-site/docs/concepts/storage-and-data.md:23
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

Error shapes [code]: without permission for privileged: 'The user(<name>) is not allowed to create workload/privileged, workspace: [<ws>]'; a hostpath outside what the workspace declares: 'the hostpath [...] is not declared by workspace <ws> for <Kind> workloads ... requires the workload/privileged grant in the workspace'. Holders of workload/privileged: the workspace's workspace-admin, important users (marked), system-admin; the default role does not have it (default has only workload, low/med-priority, cicd-privileged and similar). What to do: (a) drop privileged and mount in hostpath only directories the workspace declares (rules in the extra mounts part of storage-and-data); (b) ask a workspace admin or system-admin to create it for you; (c) ask the workspace admin to mark you as important user under the workspace detail -> Members (`PUT /api/v1/workspaces/{ws}/members/{uid}/important`, which takes a workspace manager or system-admin), which gives you high priority and privileged at the same time; after marking, the console Authoring form still has no privileged switch, so use the API [code]. The docs-site says only workspace administrators and system administrators hold workload/privileged, leaving out important users [doc].

## Supplement (merged from g2-15, g3-19, g4-19; content repeated above is omitted)

- Effect of a privileged pod: the main container has `privileged=true` and runs as root, and the pod also gets hostPID and hostIPC [code].
- Besides `privileged: true`, a `hostpath` entry with a host path the workspace does not declare, or one that touches a workspace volume marked `requiresPrivilegedGrant`, also takes `workload/privileged` [code].
- The privileged switch and the 'undeclared extra directories' on the Authoring and RayJob create forms are shown only to a system-admin and the admin of the current workspace [code].
- A preflight (Bench) OpsJob needs both the `opsjob/preflight` create permission and `workload/privileged`; an ordinary member gets 403 (see g4-14 in 15-nodes-opsjobs-clusters.md) [code].
- docker.sock has zero hits in docs-site and SaFE/docs; nodes are required to have a clean container runtime (docs-site administration/manage-nodes.md:124) [doc].
- `important-user` cannot be written into a user's roles; only a workspace manager or system-admin can mark it per workspace with `PUT /api/v1/workspaces/{ws}/members/{uid}/important` [code].

Source (supplement entries g2-15, g3-19, g4-19): Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/workload.go:242-249,1189-1212,1348-1356; SaFE/charts/primus-safe-cr/templates/user/role.yaml:169-247; SaFE/docs/apis/workload.md:414,417; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1008,1048-1060,1097-1110,1680-1688; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:148-178; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:183-189,220-228; Web/apps/safe/src/stores/user.ts:47; docs-site/docs/administration/manage-nodes.md:124; SaFE/charts/primus-safe/templates/configmap/github_runner_template.yaml:139-147; docs-site/docs/tasks/run-cicd-runners.md:24-27; SaFE/apiserver/pkg/handlers/authority/workload_create.go:32-34; SaFE/apiserver/pkg/handlers/resources/workload.go:240-246,922-925; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:18-61; SaFE/webhooks/pkg/workload_webhook.go:2238-2285; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:148-170; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:990,1008,1680; SaFE/docs/apis/workspace.md:494-511; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:183-226; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:15-58; SaFE/apiserver/pkg/handlers/authority/workload_create.go:25-53; SaFE/charts/primus-safe-cr/templates/user/role.yaml:213-247; SaFE/apiserver/pkg/handlers/resources/workspace_important.go:42-64; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:157; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1003-1008

## Docs vs code differences (answer from the code and say so; items tagged [unconfirmed] need confirmation by the SaFE maintainers)

- Who holds workload/privileged is stated three different ways: docs-site concepts/storage-and-data.md:23 (and tasks/run-cicd-runners.md:24-25) say only workspace administrators and system administrators; role.yaml:226-247 and SaFE/docs/apis/workload.md:414,417 also include the important user (only in the workspace where marked); SaFE/docs/apis/workspace.md:497 lists only high priority for the important user and no privileged. Go by role.yaml.
- docs-site tasks/run-cicd-runners.md:24-27 requires workload/privileged, while the API doc cicd-quickstart.md:176 and role.yaml:55,77 say workload/cicd-privileged, which default-role members already have; the page's precondition is stricter than the code. This would also mean ordinary members can use docker through the CI/CD runner's DinD [unconfirmed: not run].
