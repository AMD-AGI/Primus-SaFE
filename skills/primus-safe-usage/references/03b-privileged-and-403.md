# Privileged and hostpath: who holds the permission and what a 403 means

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-nodes/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/workspace.md
Source: code paths inside entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer ("inferred from code, not confirmed"); never state it as fact.
Related: references/03a-docker-in-authoring.md

## Entries

### [g1-08] Submitting a workload returns 403 (privileged or hostpath), or the console has no privileged switch. What does an ordinary user do? Who holds workload/privileged?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/authority/access_controller.go:195-205; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:47-58; SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-83,169-211,213-247; SaFE/docs/apis/workload.md:415,419; SaFE/docs/apis/workspace.md:491-507; Web/apps/safe/src/pages/Workspace/Components/MembersTab.vue:358; docs-site/docs/concepts/storage-and-data.md:23; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ https://amd-agi.github.io/Primus-SaFE/tasks/use-docker-in-authoring/

Error shapes [code]: without permission for privileged: 'The user({name}) is not allowed to create workload/privileged, workspace: [{ws}]'; a hostpath outside what the workspace declares: 'the hostpath [...] is not declared by workspace {ws} for {Kind} workloads ... requires the workload/privileged grant in the workspace'. Holders of workload/privileged: the workspace's workspace-admin, important users (marked), system-admin; the default role does not have it (default has only workload, low/med-priority, cicd-privileged and similar). What to do: (a) drop privileged and mount in hostpath only directories the workspace declares (rules in the extra mounts part of storage-and-data); (b) ask a workspace admin or system-admin to create it for you; (c) ask the workspace admin to mark you as important user under the workspace detail -> Members (`PUT /api/v1/workspaces/{ws}/members/{uid}/important`, which takes a workspace manager or system-admin), which gives you high priority and privileged at the same time; after marking, the console Authoring form still has no privileged switch, so use the API [code].

## Supplement (merged from g2-15, g3-19, g4-19; content repeated above is omitted)

- Effect of a privileged pod: the main container has `privileged=true` and runs as root, and the pod also gets hostPID and hostIPC [code].
- Besides `privileged: true`, a `hostpath` entry with a host path the workspace does not declare, or one that touches a workspace volume marked `requiresPrivilegedGrant`, also takes `workload/privileged` [code].
- The privileged switch and the 'undeclared extra directories' on the Authoring and RayJob create forms are shown only to a system-admin and the admin of the current workspace [code].
- A preflight (Bench) OpsJob needs both the `opsjob/preflight` create permission and `workload/privileged`; an ordinary member gets 403 (see g4-14 in 15b-opsjobs-clusters.md) [code].
- Nodes are required to have a clean container runtime (docs-site administration/manage-nodes.md:124) [doc].
- Another 403: turning on Docker in Pod for a non-CI/CD kind in a workspace without external capacity without `workload/privileged` (CI/CD kinds take `workload/cicd-privileged` instead) returns 'Docker in Pod runs a privileged Docker daemon in workspace {ws}; turning it on requires the workload/privileged grant in the workspace' [doc + code]. To use docker, do not set `privileged: true` or add a docker.sock hostpath: turn on Docker in Pod (03a). On external capacity it takes no grant, and privileged is rejected there (400) [doc + code]. What to do about this 403: ask a workspace admin to mark you as an important user, after which the Docker in Pod switch of the console form works for you (no API needed, unlike the privileged switch) [code]; or create the workload in a workspace with external capacity if you have one (checked at f785cf15: SaFE/apiserver/pkg/handlers/resources/workload.go:1275-1297; SaFE/webhooks/pkg/workload_webhook.go:2596-2598).
- `important-user` cannot be written into a user's roles; only a workspace manager or system-admin can mark it per workspace with `PUT /api/v1/workspaces/{ws}/members/{uid}/important` [code].

Source (supplement entries g2-15, g3-19, g4-19): Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/workload.go:242-249,1189-1212,1348-1356; SaFE/charts/primus-safe-cr/templates/user/role.yaml:169-247; SaFE/docs/apis/workload.md:415,419; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1008,1048-1060,1097-1110,1680-1688; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:148-178; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:183-189,220-228; Web/apps/safe/src/stores/user.ts:47; docs-site/docs/administration/manage-nodes.md:124; SaFE/charts/primus-safe/templates/configmap/github_runner_template.yaml:139-147; docs-site/docs/tasks/run-cicd-runners.md:24-27; SaFE/apiserver/pkg/handlers/authority/workload_create.go:32-34; SaFE/apiserver/pkg/handlers/resources/workload.go:240-246,922-925; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:18-61; SaFE/webhooks/pkg/workload_webhook.go:2238-2285; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:148-170; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:990,1008,1680; SaFE/docs/apis/workspace.md:490-507; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:183-226; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:15-58; SaFE/apiserver/pkg/handlers/authority/workload_create.go:25-53; SaFE/charts/primus-safe-cr/templates/user/role.yaml:213-247; SaFE/apiserver/pkg/handlers/resources/workspace_important.go:42-64; SaFE/apiserver/pkg/handlers/resources/workload_hostpath_access_test.go:157; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1003-1008

## Docs vs code differences (answer from the code and say so; items tagged [unconfirmed] need confirmation by the SaFE maintainers)

- No difference is known.
