# Secrets: image secret, general secret and asEnv

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/secret.md, SaFE/docs/apis/workload.md, SaFE/docs/apis/workspace.md
Source: code paths in each entry are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (not documented); unconfirmed = inferred from code or otherwise not verified on a cluster. Answer unconfirmed items as "inferred from code, not confirmed", never as settled fact.

## Answer notes

- An image secret handles private image pulls; a general secret is an arbitrary set of key-value pairs. The secret dropdown on the console job-creation form lists image secrets only; to mount a general secret use the API or the MCP `workload_create` `secrets[]`.
- An image secret created by someone else cannot be referenced by your workload unless it is bound to the workspace (the default role can only get secrets it created).
- Never echo a secret value into the chat; mention only the name and usage.

## Entries

### [g2-07] How do I create an image secret for a private image registry?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/administration/manage-access-and-quota.md:86-110; SaFE/docs/apis/secret.md:57-81,100-125,263-309; SaFE/apiserver/pkg/handlers/resources/secret.go:99-134,584-626; Web/apps/safe/src/pages/Secrets/Components/AddDialog.vue:33-47,82-121,280-285; SaFE/charts/primus-safe-cr/templates/user/role.yaml:51-69,157-167
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

Console Artifacts → Secrets → Create, Type Image: fill in Name, then one or more (Add) of Server (registry domain), User Name and Password; each server can have only one credential. For non-system-admin users the Workspaces dropdown is greyed out and defaults to the current workspace [code]. API: `POST /api/v1/secrets`, body `{name, type:"image", workspaceIds, params:[{server, username, password}]}`; the password must be Base64 (the console encodes it automatically). Members of the default role can create one (workspace members have secret create); the creator is the owner and has get/list/update/delete on their own secrets [code]. PATCH replaces params as a whole. The image secret then becomes the pod's imagePullSecrets (see entry g2-08).

### [g2-08] After an image secret is created, how do I make a job pull a private image? Can colleagues in the same workspace use it?
Mark: code | docs-site: not covered (only one sentence on workspace binding)
Source: Primus-SaFE@a852724ed: docs-site/docs/administration/manage-access-and-quota.md:107-109; SaFE/docs/apis/workload.md:403; SaFE/webhooks/pkg/workload_webhook.go:1120-1170; SaFE/apiserver/pkg/handlers/resources/workload.go:269-277; SaFE/apiserver/pkg/handlers/resources/secret.go:510-545; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:299-308,399,722-727; SaFE/docs/apis/secret.md:377-383; SaFE/docs/apis/workspace.md:337
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

Two paths [code]: (1) A workspace admin binds the secret to the workspace (the workspace's imageSecretIds); from then on every workload in that workspace carries it automatically and all members can use it (the webhook merges all of the workspace's image secrets into workload.secrets). docs-site has only this one sentence: "A workspace-admin can bind a secret to a workspace so all members can use it". (2) Use it yourself: in the create form, Advanced Options → secret dropdown (lists only image-type secrets that you are allowed to list); on submit the API checks that you have get permission on every secret. The default role can only get secrets it created, so an image secret created by someone else cannot be referenced by your workload unless it is bound to the workspace (an image secret bound to a workspace is the exception allowed in getAndAuthorizeSecret). Clone/Resume clears the selected secrets, so select them again. When importing a private image, the secret is used only to authenticate to the source registry; the result goes into the public sync project (see entry g2-02 in 07-images-harbor-import-save.md).

### [g2-09] What is a general secret? How do I use it in a job, and what is asEnv?
Mark: code | docs-site: not covered (the `/etc/secrets` mount is not documented at all; asEnv appears only in the API docs)
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/workload.md:403-406; SaFE/docs/apis/secret.md:128-140,301-302,364-375; SaFE/apiserver/pkg/handlers/resources/secret.go:627-636; SaFE/utils/pkg/stringutil/util.go:35-44; SaFE/apiserver/pkg/handlers/resources/view/secret_view.go:35; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:674-681,688-700,1010-1014; SaFE/webhooks/pkg/workload_webhook.go:1706-1730; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:399,541; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:97-104; docs-site/docs/administration/manage-access-and-quota.md:107-109
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

A general secret is an arbitrary set of key-value pairs (for example `github_token`, or a third-party key used in training). Create: console Secrets → Create → General, add Key/Value rows (the console Base64-encodes the values automatically); API `params:[{"KEY":"<Base64 value>"}]`. Note: the code Base64-decodes every general value, and a decode failure silently becomes an empty string, so the docs' "Use Base64 when needed" is in fact mandatory [code; see Docs vs code differences below]. Use: in the job's `secrets[]` write `{id, type:"general", asEnv}`; regardless of asEnv, a general secret is mounted read-only into the container at `/etc/secrets/<secretId>/` (one file per key) [code]; with `asEnv:true` the keys are also injected as environment variables, effective only for valid env names [doc], and only the general type is allowed (webhook validation) [code]. The secret dropdown on the console job-creation form lists image types only and submits neither type nor asEnv, so the console cannot mount a general secret; use the API or the MCP `workload_create` `secrets[]` [code]. PATCH on a general secret replaces params as a whole; to add one key, send the existing keys together with it.

## Docs vs code differences

Answer per the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- general secret Base64: docs-site and SaFE/docs/apis/secret.md:134,370 say "Use Base64 when needed"; the code Base64-decodes every value, and invalid Base64 silently becomes an empty string (resources/secret.go:634, utils/stringutil/util.go:35-44), while the comment at view/secret_view.go:35 says "need to be Base64 encoded". Sending plaintext directly through the API results in an empty value.
