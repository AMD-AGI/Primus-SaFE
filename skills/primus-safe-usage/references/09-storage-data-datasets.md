# Storage and data: workspace storage, user directory, extra mounts, read-only, Dataset, Datasync

Source: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/faq/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/ops-job.md, SaFE/docs/apis/dataset.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.

## Answer notes

- Put checkpoints and data on workspace storage (e.g. /shared_nfs), not on the pod's local disk; automatic fault-tolerant resume requires the checkpoint to be written to workspace storage.
- The per-user directory is <volume mount path>/users/<your user id> (only when the workspace's hostpath volume has enableUserDir on); a workspace without it has no per-user directory.
- The read-only-storage switch and the do-not-mount-workspace-storage switch exist only in the API/MCP; the console create form does not have them.

## Entries

### [g2-11] Where should my data and checkpoints go so they are not lost? What is the difference between pod-local disk and /shared_nfs?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:8-21,81-86,94-98; docs-site/docs/faq.md:29-32; SaFE/docs/apis/workload.md:370,415; SaFE/docs/apis/ops-job.md:121
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/ https://amd-agi.github.io/Primus-SaFE/faq/

Three tiers [doc]: (1) Pod-local storage (Kubernetes ephemeral storage, set on the create form, default 50Gi) shares the workload's lifecycle and suits only temporary files such as logs. (2) Workspace storage (a volume the admin configured for the workspace, type pfs or hostpath, e.g. /shared_nfs): mounted automatically when the job is submitted (`useWorkspaceStorage` defaults to true), persistent and shareable; put datasets, checkpoints and models here, and the checkpoint must be written here for automatic fault tolerance to resume. (3) Object storage S3 (optional at install time), which can be synced between S3 and PFS (see entries g2-16, g2-17). Save Image does not include data in mounted directories (see entry g2-04 in 07-images-harbor-import-save.md).

### [g2-12] Which directory under `/shared_nfs` is mine? Can others see it?
Mark: doc | docs-site: covered (except USER_DATA_PATH)
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:26-39; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:1596-1608,1658-1677,4725-4727; SaFE/apis/pkg/apis/amd/v1/workspace_types.go:154-217
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

When the workspace's hostpath volume has `enableUserDir` on, each user has their own directory `<volume mount path>/users/<your user id>` (for example `/shared_nfs/users/<user id>`), mounted automatically into your jobs and not mounted into other users' jobs; put private data, code and checkpoints here [doc]. Other members of the workspace who can open a shell in your pod can still read it, because that access is the `get` permission on the workload (see entry g1-11 in 02-authoring-access-ssh-webshell.md) [code]. The environment variable `USER_DATA_PATH` in the container points to it [code, not in the docs]. The volume's `scopes` decide what each job type sees by default: a common configuration is that Authoring mounts the whole volume, while PyTorch, TorchFT, Monarch, Ray, inference and so on mount only your own directory [doc]. The volume's `sharedPaths` (models, caches) apply only to Pods on external capacity when the deployment mounts user directories for them; Pods on the cluster's own nodes are not affected (apis/.../workspace_types.go:190-199; the docs-site storage page said every workload gets them) [code]. A workspace without enableUserDir has no per-user directory.

### [g2-13] How do I mount an extra directory such as `/shared_nfs/team-a` into a job (extra mounts / hostpath)? Who can mount an arbitrary host path?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:23,34-57; SaFE/docs/apis/workload.md:414,417; Web/apps/safe/src/components/Workload/ExtraHostPathField.vue:99-101; Web/apps/safe/src/utils/workloadHostPath.ts:103-136; SaFE/apiserver/pkg/handlers/authority/workload_hostpath.go:31-61; SaFE/charts/primus-safe-cr/templates/user/role.yaml:169-247
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

On the create form, under the Resource area, "extra mounts": type a directory and press Enter; each directory is mounted into the container at the same path; for Ray jobs the field is in the Ray Cluster area [doc]. The directory must be under a hostpath volume declared by the workspace; it cannot be the volume root, `users` or anything under it (including your own directory, which is already mounted automatically), or `sharedPaths`, and it cannot be a relative path or contain `..`; the console rejects it before submit; Edit shows it but cannot change it (use Clone), and Clone/Resume keep it [doc]. The field is shown only when the workspace has a volume with enableUserDir on [code]. API field `hostpath[]`. An arbitrary host path outside the declared scope (e.g. `/etc`) is equivalent to privilege and needs the `workload/privileged` grant: important-user (only inside its important workspace), workspace-admin, system-admin; a default member gets 403 "the hostpath [...] is not declared by workspace X for Y workloads; mounting it requires the workload/privileged grant in the workspace" [code].

### [g2-14] How do I mount workspace storage read-only?
Mark: doc | docs-site: covered (the docs do not mention that the console has no switch for it)
Source: Primus-SaFE@a852724ed: docs-site/docs/concepts/storage-and-data.md:23,81-86; SaFE/docs/apis/workload.md:415-417; SaFE/apis/pkg/apis/amd/v1/workspace_types.go:166; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:739,765-772; SaFE/apiserver/pkg/handlers/resources/workload.go:1354-1359; SaFE/webhooks/pkg/workload_webhook.go:1690-1703; skills/primus-safe/references/api-cheatsheet.md:26
Doc: https://amd-agi.github.io/Primus-SaFE/concepts/storage-and-data/

Three ways [doc plus code]: (1) The admin sets the volume's `accessMode` to `ReadOnlyMany`; that volume is read-only for all workloads, and extra mounts under that volume are also read-only. (2) Per job, the API field `workspaceStorageReadOnly:true` makes all workspace volumes read-only (on external nodes the user directory is not mounted and shared paths are read-only); it cannot be changed after creation and GitHub runner does not allow it. (3) `useWorkspaceStorage:false` does not mount workspace storage at all (default true). (2) and (3) can be set only through the API and MCP (`workload_create`'s `use_workspace_storage` and `workspace_storage_read_only`); the console create form has neither switch [code: the Web source only sends back useWorkspaceStorage, not workspaceStorageReadOnly]. Sandbox can use only declared paths and only read-only.

### [g2-16] How do I upload a dataset? Where does it end up?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/dataset.md:5,186-255; SaFE/apiserver/pkg/handlers/model-handlers/dataset.go:76-215,237-306,337-371,580-604; SaFE/apiserver/pkg/handlers/model-handlers/routers.go:33-42; Web/apps/safe/src/components/layout/BaseMenu.vue:125,466-472; Web/apps/safe/src/router/index.ts:415-418; Web/apps/safe/src/pages/Dataset/Components/CreateDialog.vue:73-85,152,203; SaFE/common/pkg/workspace/workspace.go:24-36

The Dataset feature (console Model Lab → Dataset; upload files or import from Hugging Face): files are first uploaded to S3, then a download OpsJob downloads them to workspace storage at `<mountPath of that workspace's first pfs volume>/datasets/<displayName>`; leaving the workspace empty at creation = download to all workspaces (deduplicated by path) [doc plus code]. Console limits: total size ≤10GB (frontend check), formats JSON/JSONL/CSV/TXT/Parquet, name globally unique, types sft/dpo/pretrain/rlhf/inference/evaluation/other. The routes are registered only when S3 is enabled in the deployment. Who can use it [code]: the Model Lab menu is shown only to system-admin and the read-only administrator, so ordinary members do not see the menu; but the `/dataset` route and `/api/v1/datasets` have no role restriction, so any logged-in user can reach them directly; the list is not filtered by creator, and delete does not compare the creator (only system datasets are protected). docs-site has no Dataset page.

### [g2-17] How do I sync data from S3 into my workspace storage (Datasync)?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/Download/Components/AddDialog.vue:24-66,116-130; Web/apps/safe/src/pages/Download/Components/CreateS3SecretDialog.vue:96-108; SaFE/docs/apis/ops-job.md:215; SaFE/docs/apis/dataset.md:248-255; SaFE/charts/primus-safe-cr/templates/user/role.yaml:157-167; Web/apps/safe/src/components/layout/BaseMenu.vue:67-90

In the console, Artifacts → Datasync (`/download`) → create a task: Name; Secret (a secret of type general carrying the label `secret.usage=s3`, which can be created directly in the dialog by entering the Access Key and Secret Key, stored as `access_key` and `secret_key`); Url (`http(s)://endpoint/bucket[/path]`, a file or a directory); Destination Path (a relative path, appended to the root of that workspace's storage). Underneath it is an OpsJob of type=download, and workspace members of the default role have `opsjob/download` create [code]. docs-site has no page for this.

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Dataset visibility: the Model Lab menu as a whole is shown only to system-admin and the read-only administrator (Web/apps/safe/src/components/layout/BaseMenu.vue:125), but the /dataset route and /api/v1/datasets have no role restriction, so any logged-in user can reach them directly (g2-16). docs-site has no Dataset page.
- User directory path: the comment at SaFE/apis/pkg/apis/amd/v1/workspace_types.go:163 says {mount_path}/{user_id}, while the actual path is {mount_path}/users/{user_id} (job-manager/pkg/dispatcher/dispatcher_help.go:1658-1667,4725-4727); follow docs-site's users/<id>.
- Not in docs-site: Dataset, Datasync, the console switch for read-only storage, and the USER_DATA_PATH environment variable. The official docs' "Get results out" is still a TODO, and no user-facing feature for exporting workspace data to S3 was found (not found does not mean it does not exist).
