# Workspace storage, user directory, extra mounts and read-only storage

Source: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/faq/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/ops-job.md, SaFE/docs/apis/dataset.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Source: entries updated on 2026-12-22 were re-checked at Primus-SaFE@f785cf15 (origin/main)
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.
Related: references/09b-datasets.md

## Answer notes

- Put checkpoints and data on workspace storage (e.g. /shared_nfs), not on the pod's local disk; to continue after an automatic restart, the script must write checkpoints there and load the latest one when it starts.
- The per-user directory is {volume mount path}/users/{your user id} (only when the workspace's hostpath volume has enableUserDir on); a workspace without it has no per-user directory.
- The read-only-storage switch and the do-not-mount-workspace-storage switch exist only in the API/MCP; the console create form does not have them.

## Entries

### [g2-11] Where should my data and checkpoints go so they are not lost? What is the difference between pod-local disk and /shared_nfs?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:8-21,163-168,176-180; docs-site/docs/faq.md:29-32; SaFE/docs/apis/workload.md:371,417; SaFE/docs/apis/ops-job.md:121; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ https://amd-agi.github.io/Primus-SaFE/faq/

Three tiers [doc]: (1) Pod-local storage (Kubernetes ephemeral storage, set on the create form, default 50Gi) shares the workload's lifecycle and suits only temporary files such as logs. (2) Workspace storage (a volume the admin configured for the workspace, type pfs or hostpath, e.g. /shared_nfs): mounted automatically when the job is submitted (`useWorkspaceStorage` defaults to true), persistent and shareable; put datasets, checkpoints and models here, and the checkpoint must be written here for automatic fault tolerance to resume. (3) Object storage S3 (optional at install time), which can be synced between S3 and PFS (see entries g2-16, g2-17). Save Image does not include data in mounted directories (see entry g2-04 in 07b-save-image-and-preheat.md).

### [g2-12] Which directory under `/shared_nfs` is mine? Can others see it?
Mark: doc | docs-site: covered (except USER_DATA_PATH)
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:26-47; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1596-1608,1658-1677,4725-4727; SaFE/apis/pkg/apis/amd/v1/workspace_types.go:154-217
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

When the workspace's hostpath volume has `enableUserDir` on, each user has their own directory `{volume mount path}/users/{your user id}` (for example `/shared_nfs/users/{user id}`), mounted automatically into your jobs; keep your code and checkpoints here [doc]. It is not a guarantee of privacy: a workload that mounts a directory above it, such as the whole volume, can read it, and on external capacity a Pod mounts the whole volume, every user directory included, unless the deployment mounts user directories there (`external_execution.user_dir_mounts`, off by default) [doc]. Members of the workspace who can open a shell in your pod can still read it, because that access is the `get` permission on the workload (see entry g1-11 in 02b-ssh-keys-and-visibility.md) [doc + code]. The environment variable `USER_DATA_PATH` in the container points to it [code, not in the docs]. The volume's `scopes` decide what each job type sees by default: a common configuration is that Authoring mounts the whole volume, while PyTorch, TorchFT, Monarch, Ray, inference and so on mount only your own directory [doc]. The volume's `sharedPaths` (models, caches) apply only to Pods on external capacity when the deployment mounts user directories for them; Pods on the cluster's own nodes are not affected (apis/.../workspace_types.go:190-199) [doc + code]. A workspace without enableUserDir has no per-user directory.

### [g2-13] How do I mount an extra directory such as `/shared_nfs/team-a` into a job (extra mounts / hostpath)? Who can mount an arbitrary host path?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:23,43-67; SaFE/docs/apis/workload.md:415,419; Web/apps/safe/src/components/Workload/ExtraHostPathField.vue:99-101; Web/apps/safe/src/utils/workloadHostPath.ts:103-136; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:31-61; SaFE/charts/primus-safe-cr/templates/user/role.yaml:169-247; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

On the create form, under the Resource area, "extra mounts": type a directory and press Enter; each directory is mounted into the container at the same path; for Ray jobs the field is in the Ray Cluster area [doc]. The directory must be under a hostpath volume declared by the workspace; it cannot be the volume root, `users` or anything under it (including your own directory, which is already mounted automatically), or `sharedPaths`, and it cannot be a relative path or contain `..`; the console rejects it before submit; Edit shows it but cannot change it (use Clone), and Clone/Resume keep it [doc]. The field is shown only when the workspace has a volume with enableUserDir on [code]. API field `hostpath[]`. An arbitrary host path outside the declared scope (e.g. `/etc`) is equivalent to privilege and needs the `workload/privileged` grant: important-user (only inside its important workspace), workspace-admin, system-admin; a default member gets 403 "the hostpath [...] is not declared by workspace X for Y workloads; mounting it requires the workload/privileged grant in the workspace" [doc + code].

### [g2-14] How do I mount workspace storage read-only?
Mark: doc | docs-site: covered (the docs do not mention that the console has no switch for it)
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:23,163-168; SaFE/docs/apis/workload.md:417-419; SaFE/apis/pkg/apis/amd/v1/workspace_types.go:166; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:739,765-772; SaFE/apiserver/pkg/handlers/resources/workload.go:1354-1359; SaFE/webhooks/pkg/workload_webhook.go:1690-1703; skills/primus-safe/references/api-cheatsheet.md:26; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

Three ways [doc plus code]: (1) The admin sets the volume's `accessMode` to `ReadOnlyMany`; that volume is read-only for all workloads, and extra mounts under that volume are also read-only. (2) Per job, the API field `workspaceStorageReadOnly:true` makes all workspace volumes read-only (on external nodes the user directory is not mounted and shared paths are read-only); it cannot be changed after creation and GitHub runner does not allow it. (3) `useWorkspaceStorage:false` does not mount workspace storage at all (default true). (2) and (3) can be set only through the API and MCP (`workload_create`'s `use_workspace_storage` and `workspace_storage_read_only`); the console create form has neither switch [code: the Web source only sends back useWorkspaceStorage, not workspaceStorageReadOnly]. A Sandbox can use only declared paths, read-only by default. Without workspace storage (`useWorkspaceStorage: false`), the sandbox service can mount eligible directories read-write through its create option `mounts` (a writable volume without enableUserDir or subPath that overlaps no other volume, among other rules: see "Read-write directories in a sandbox" on the storage page); a workload API request cannot set this itself [doc].

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- User directory path: the comment at SaFE/apis/pkg/apis/amd/v1/workspace_types.go:163 says {mount_path}/{user_id}, while the actual path is {mount_path}/users/{user_id} (job-manager/pkg/dispatcher/dispatcher_help.go:1658-1667,4725-4727); follow docs-site's users/{id}.
- Not in docs-site: Dataset, Datasync, the console switch for read-only storage, and the USER_DATA_PATH environment variable. The official docs' "Get results out" is still a TODO, and no user-facing feature for exporting workspace data to S3 was found (not found does not mean it does not exist).
