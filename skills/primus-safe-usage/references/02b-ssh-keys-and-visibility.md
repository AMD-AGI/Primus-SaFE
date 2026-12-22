# SSH public keys, and who in the workspace can reach your pod

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/webshell.md, SaFE/docs/apis/public-key.md, SaFE/docs/apis/dataset.md
Source: code paths inside entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer ("inferred from code, not confirmed"); never state it as fact.
Related: references/02a-ssh-webshell-files.md

## Answer notes

- Register an SSH public key first (console Artifacts → Secrets → Create → SSH Key, or the Public Keys page), then SSH; WebShell does not need a public key.
- By the role rules, members of the same workspace can get into another member's pod and read their logs [doc]: remind users not to leave private keys or tokens in places inside the pod that are readable.

## Entries

### [g2-10] How do I register an SSH public key so I can SSH into the pod of an Authoring or a job?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/administration/manage-access-and-quota.md:76-94; docs-site/docs/tasks/interact-with-your-job.md:86-101; SaFE/docs/apis/public-key.md:17-111; SaFE/apiserver/pkg/handlers/resources/public_key.go:58-89; SaFE/apiserver/pkg/handlers/resources/view/public_key_view.go:9-13; SaFE/apiserver/pkg/handlers/ssh-handlers/ssh.go:133-139; Web/apps/safe/src/pages/Secrets/Components/AddDialog.vue:237-244,333-339; Web/apps/safe/src/pages/PublicKeys/Components/AddDialog.vue:19-25,54-66; Web/apps/safe/src/pages/Secrets/index.vue:78,88; SaFE/charts/primus-safe-cr/templates/user/role.yaml:142-148
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Console: Artifacts → Secrets → Create → Type "SSH Key" (this jumps to /publickeys and opens the create dialog automatically); fill Label (required, at most 50 characters) and Public Key [doc]; line breaks are stripped automatically [code]. API: `POST /api/v1/publickeys`, body `{description, publicKey}`; the backend stores only description and publicKey, and a `name` in the request is accepted but not stored [doc]. Format: OpenSSH RSA, ECDSA, Ed25519; the server does not validate at creation, the SSH gateway parses the key when you connect [doc]. Several keys can be registered and each can be enabled/disabled separately (`PATCH /api/v1/publickeys/:id/status`) [doc]. The default role allows all users. Connecting: use the command given by the console (port 2222; the real user name has 5 parts, see g1-09); scp and VS Code Remote-SSH are also supported [doc]. Do not confuse it with a `ssh`-type secret: that is the user name plus password or private key pair for node login, and in the console only system-admin can create, edit and delete it [code].

### [g1-11] Can other members of the same workspace SSH/WebShell into my Authoring, or see my logs?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/charts/primus-safe-cr/templates/user/role.yaml:44-83; SaFE/apiserver/pkg/handlers/ssh-handlers/k8s.go:382-408; SaFE/apiserver/pkg/handlers/resources/workload.go:999-1010,2066-2085; SaFE/apis/pkg/apis/amd/v1/role_types.go:48-53; docs-site/docs/tasks/interact-with-your-job.md:8-10,70-77
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

By the role rules, yes [code]. In the default role, workspace-user has create/get/list on all workloads of its workspace, and a comment in role.yaml states explicitly that 'get covers another member's workload, its pod logs, service and SSH/webshell'; authorization for SSH and WebShell is exactly the get check on that workload, so a same-workspace member who knows your podId can connect. update, delete, stop and resume are allowed only for the owner, that workspace's workspace-admin and system-admin. When others read your workload details, the values of credential-like env (judged by variable name or a URL containing a password) are masked and secrets are omitted, visible only to the owner and system-admin (including read-only); ordinary env values remain visible. So do not leave private keys or tokens in places inside the pod that are readable; if you need isolation, move to a workspace that only you are in. The docs site states that same-workspace members can open a shell in each other's pods and read each other's logs [doc]; this was not tested on a running cluster.

## Docs vs code differences (answer from the code and say so; items tagged [unconfirmed] need confirmation by the SaFE maintainers)

- No difference is known.
