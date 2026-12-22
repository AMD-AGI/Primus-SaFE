# Datasets and Datasync

Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/ops-job.md, SaFE/docs/apis/dataset.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.
Related: references/09a-storage-and-mounts.md

## Entries

### [g2-16] How do I upload a dataset? Where does it end up?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/dataset.md:5,186-255; SaFE/apiserver/pkg/handlers/model-handlers/dataset.go:76-215,237-306,337-371,580-604; SaFE/apiserver/pkg/handlers/model-handlers/routers.go:33-42; Web/apps/safe/src/components/layout/BaseMenu.vue:125,466-472; Web/apps/safe/src/router/index.ts:415-418; Web/apps/safe/src/pages/Dataset/Components/CreateDialog.vue:73-85,152,203; SaFE/common/pkg/workspace/workspace.go:24-36

The Dataset feature (console Model Lab → Dataset; upload files or import from Hugging Face): files are first uploaded to S3, then a download OpsJob downloads them to workspace storage at `{mountPath of that workspace's first pfs volume}/datasets/{displayName}`; leaving the workspace empty at creation = download to all workspaces (deduplicated by path) [doc plus code]. Console limits: total size ≤10GB (frontend check), formats JSON/JSONL/CSV/TXT/Parquet, name globally unique, types sft/dpo/pretrain/rlhf/inference/evaluation/other. The routes are registered only when S3 is enabled in the deployment. Who can use it [code]: the Model Lab menu is shown only to system-admin and the read-only administrator, so ordinary members do not see the menu; but the `/dataset` route and `/api/v1/datasets` have no role restriction, so any logged-in user can reach them directly; the list is not filtered by creator, and delete does not compare the creator (only system datasets are protected). docs-site has no Dataset page.

### [g2-17] How do I sync data from S3 into my workspace storage (Datasync)?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/Download/Components/AddDialog.vue:24-66,116-130; Web/apps/safe/src/pages/Download/Components/CreateS3SecretDialog.vue:96-108; SaFE/docs/apis/ops-job.md:215; SaFE/docs/apis/dataset.md:248-255; SaFE/charts/primus-safe-cr/templates/user/role.yaml:157-167; Web/apps/safe/src/components/layout/BaseMenu.vue:67-90; SaFE/common/pkg/s3/client.go:500-553

In the console, Artifacts → Datasync (`/download`) → create a task: Name; Secret (a secret of type general carrying the label `secret.usage=s3`, which can be created directly in the dialog by entering the Access Key and Secret Key, stored as `access_key` and `secret_key`); Url (an http or https address made of the endpoint, the bucket and an optional path; a file or a directory); Destination Path (a relative path, appended to the root of that workspace's storage). A download overwrites files that already exist at the same path without asking, and a file whose download fails is removed: use a new, empty destination directory, or check it for files of the same name first [code]. Underneath it is an OpsJob of type=download, and workspace members of the default role have `opsjob/download` create [code]. docs-site has no page for this.

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Dataset visibility: the Model Lab menu as a whole is shown only to system-admin and the read-only administrator (Web/apps/safe/src/components/layout/BaseMenu.vue:125), but the /dataset route and /api/v1/datasets have no role restriction, so any logged-in user can reach them directly (g2-16). docs-site has no Dataset page.
- Not in docs-site: Dataset, Datasync, the console switch for read-only storage, and the USER_DATA_PATH environment variable. The official docs' "Get results out" is still a TODO, and no user-facing feature for exporting workspace data to S3 was found (not found does not mean it does not exist).
