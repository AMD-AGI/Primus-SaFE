# Connecting to an Authoring: SSH, WebShell and file transfer

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/webshell.md, SaFE/docs/apis/public-key.md, SaFE/docs/apis/dataset.md
Source: code paths inside entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer ("inferred from code, not confirmed"); never state it as fact.
Related: references/02b-ssh-keys-and-visibility.md

## Answer notes

- Use the SSH command the console gives (the SSH button in the Authoring list copies it); the user does not need to assemble it. The real user name has 5 parts while the docs example has 3, and following the docs example gives Invalid user [unconfirmed: inferred from code, not run].

## Entries

### [g1-09] How do I connect to an Authoring with SSH (or VS Code Remote-SSH)? What does the ssh command look like?
Mark: code | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:73-146; docs-site/docs/administration/manage-access-and-quota.md:71-85; SaFE/apiserver/pkg/handlers/resources/workload.go:2279-2292,2294-2296; SaFE/apiserver/pkg/handlers/ssh-handlers/types.go:46-57; SaFE/apiserver/pkg/handlers/ssh-handlers/k8s_test.go:29-33; SaFE/apiserver/pkg/handlers/ssh-handlers/ssh.go:116,123-153; SaFE/apiserver/pkg/handlers/ssh-handlers/idle.go:17-19; SaFE/apiserver/pkg/handlers/resources/backend.go:35; Web/apps/safe/src/pages/Authoring/index.vue:694-700,793-806
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

Steps: (1) register an SSH public key first (console Public Keys page, or `POST /api/v1/publickeys`; RSA, ECDSA and Ed25519 are supported); (2) once the Authoring is Running, click the SSH button in the Authoring list, which copies the command to the clipboard (the detail page's Pods tab also has an SSH entry); do not assemble it yourself; (3) port 2222, the gateway accepts public-key authentication only and looks up the public keys you registered by the userId in the user name [doc + code]. The real user name format has 5 parts: `ssh -o ServerAliveInterval=60 {userId}.{podId}.{container}.bash.{workspace}@{gateway-host} -p 2222`; the gateway uses a regex that requires the five parts user.pod.container.shell.namespace, and the three-part form `{user}.{podId}.{workspace}` written in the docs-site fails parsing (Invalid user); the command given by the console is authoritative [code]. The command is generated only when the pod is Running and the cluster has SSH enabled; otherwise the console shows 'SSH command not found' [code]. Supported: scp/sftp, VS Code/Cursor Remote-SSH, -L/-R port forwarding (-R can forward a local proxy into the pod) [doc]. A connection with no data traffic for 2 hours is disconnected; keepalive does not count as activity; the docs do not state this duration [code].

### [g1-10] How do I open WebShell? What are its limits? How does it differ from SSH?
Mark: doc | docs-site: covered | contains an unconfirmed sentence (see [unconfirmed] in the text)
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:61-71; SaFE/docs/apis/webshell.md:17-48,158-170; Web/apps/safe/src/components/Workload/SshConfigDialog.vue:37-39,130-141; Web/apps/safe/src/pages/WebShell/index.vue:95; SaFE/apiserver/pkg/handlers/ssh-handlers/webshell.go:44-100
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Entry: open the Authoring's detail page and, in the Pods tab, click SSH on the pod's row; in the dialog choose the container and the shell (bash, sh, zsh; default sh) and click Open Webshell, which opens a browser terminal in a new tab at /webshell. The SSH button in the Authoring list has no dialog: it only copies the SSH command. No SSH public key registration is needed; it uses the current login identity; the pod must be Running [doc + code]. Limits [doc]: no file upload or download (use mounted volumes), no X11; the docs say at most 10 concurrent sessions per user and disconnect after 30 minutes of inactivity, but the implementation of these two limits was not found in origin/main (webshell.go only has a 60-second read timeout renewed by a 30-second ping); for now follow the docs, marked as not verified in the code [unconfirmed]. SSH and WebShell both exec into the container through the apiserver, and sessions are audit-logged [doc]. The docs-site gives the entry as 'detail page -> WebShell', while the actual console entry is Open Webshell in the dialog of SSH on the pod's row there.

### [g2-18] How do I get local files into the pod, or get results out?
Mark: doc | docs-site: covered (the results-export section is a TODO)
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:70-71,84-86,165-169; SaFE/docs/apis/dataset.md:239-246
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

WebShell does not support file upload or download; the docs say to use volume mounts; the SSH gateway (port 2222) supports scp and VS Code Remote-SSH, so files can be copied directly into the mounted workspace storage (register a public key first, see g2-10) [doc]. In the S3 direction use Datasync (S3 → workspace, see entry g2-17 in 09b-datasets.md). The official "Get results out" section is still a TODO; no user-facing feature for exporting workspace data to S3 was found in the docs-site or the console code [code, not finding it does not mean it does not exist].

## Docs vs code differences (answer from the code and say so; items tagged [unconfirmed] need confirmation by the SaFE maintainers)

- SSH user name: docs-site interact-with-your-job.md:81,92,102 writes `{user}.{podId}.{workspace}` (3 parts); the gateway parser needs 5 parts `{userId}.{podId}.{container}.{shell}.{workspace}` (SaFE/apiserver/pkg/handlers/ssh-handlers/types.go:46-57, k8s_test.go:29-33, resources/workload.go:2294). The docs ssh-config example would be judged Invalid user [unconfirmed: inferred from code, not run].
- WebShell limits: docs-site and SaFE/docs/apis/webshell.md:162-163 say at most 10 concurrent sessions per user and disconnect after 30 minutes of inactivity; the implementation of these two limits was not found in origin/main code (ssh-handlers/webshell.go only has a 60-second read timeout and a 30-second ping) [unconfirmed]; the SSH 2-hour idle disconnect (ssh-handlers/idle.go:19) is not in the docs.
- WebShell entry: docs-site says "detail page → WebShell"; the actual entry is Open Webshell in the dialog of SSH on the pod's row in the detail page's Pods tab (Web/apps/safe/src/components/Workload/SshConfigDialog.vue:37-39; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:209). SSH in the Authoring list only copies the command (Web/apps/safe/src/pages/Authoring/index.vue:693-699,793-810) [code].
