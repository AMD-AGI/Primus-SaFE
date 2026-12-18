# Images: your own image, importing into the built-in Harbor, Save as Image, preheating

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/getting-started/install/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/image.md, SaFE/docs/apis/ops-job.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.

## Answer notes

- Do not make up a Harbor domain, docker login or docker push steps: the docs, the API and the console have no entry that gives ordinary users Harbor credentials. The supported paths are Import (push to an external registry you can access first, then import) and Save as Image in Authoring.
- Import needs the full address including the registry host, narrows a multi-arch source to linux/amd64, and the result lands in the public sync project; the result of Save Image lands in the public custom project, and in the create form you must use Custom mode and paste the full address.
- Whether a direct docker push works depends on whether the administrator opened an account for you in Harbor; the repository has no such flow [unconfirmed].

## Entries

### [g1-02] Can Authoring use my own image? How is an image from a private registry pulled? How do I save an installed environment as an image?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/interact-with-your-job.md:29-33,51-59; docs-site/docs/administration/manage-access-and-quota.md:88-110; SaFE/docs/apis/workload.md:403; Web/apps/safe/src/components/Base/ImageInput.vue:1-45; Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:399; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:138-145,317-320
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

Yes. The image field of the create form has two modes: Select (pick a registered/imported image) and Custom (enter any pullable image address; docker.io is the default when no registry host is written) [doc]. Private registry: an image-type Secret is needed; the image secret bound to the workspace is used automatically, and you can also pick another one under Advanced Options -> secret (the form lists only image-type secrets) [doc + code]. Importing the image into the built-in Harbor (Images -> Import) can speed up pulling [doc]. Saving an environment as an image: Authoring detail page, Images tab -> Save as Image, a save reason must be filled in, and the image can then be selected in new tasks; the docs have only 3 sentences and are marked TODO, so the concrete steps are missing [doc + code]. The steps for a direct docker push to Harbor are not in the docs, see entry g2-03 in 07-images-harbor-import-save.md.

### [g2-01] How do I import an external image (Docker Hub or a private registry) into SaFE's built-in image registry?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/speed-up-startup.md:13-26; SaFE/docs/apis/image.md:116-162; Web/apps/safe/src/pages/Images/index.vue:270-299; SaFE/apiserver/pkg/handlers/image-handlers/image.go:737-831; SaFE/apiserver/pkg/handlers/image-handlers/types.go:54-58; SaFE/charts/primus-safe-cr/templates/user/role.yaml:142-148
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/

Console Artifacts → Images → Import Image: in Source enter the full address including the registry host (for example `docker.io/rocm/pytorch:latest`); when the source is a private registry choose an image-type secret in the Secret dropdown; Confirm. Import is asynchronous, with status importing → ready (failed on failure, with a Retry on the row), and after ready you pick it in the image dropdown when creating a job. API: `POST /api/v1/images:import`, body `{source, secretId}`. The default role is enough and no administrator is needed: the role `default` grants all users all verbs on `imageimport` [code]. Note the response code: the API doc says state 0 failed / 1 started / 2 already exists, but in the code both success and "already exists" return state 0, and "already exists" is told by a non-zero `alreadyImageId` [code; differs from the API doc, see Docs vs code differences below].

### [g2-02] What is the imported image called in the built-in Harbor? What are the import limits?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/image-handlers/image.go:1195-1235; SaFE/apiserver/pkg/handlers/image-handlers/constant.go:8-13,68; SaFE/apiserver/pkg/handlers/image-handlers/image.go:1164-1180; SaFE/apiserver/pkg/handlers/image-handlers/harbor.go:62-80,176-211

Target name = `<default-registry-host>/sync/<repo:tag of the source address with the first segment removed>`, for example `docker.io/rocm/pytorch:latest` → `<harbor-host>/sync/rocm/pytorch:latest` [code]. The source address must carry the registry host: the code simply drops everything before the first `/`, so writing `rocm/pytorch:latest` is treated as host `rocm` and ends up as `sync/pytorch:latest`; `nginx:latest`, which has no `/`, fails with source image name is invalid [code; inferred from reading the code, not run]. A multi-arch source (an OCI index or Docker manifest list) is narrowed to its linux/amd64 entry and fails when there is none; a source that is a single image is not checked for its platform (image-handlers/image.go:1291) [code; differs from the API doc, see Docs vs code differences below]. The `sync` project is created by the apiserver as a public project, and pulling needs no secret [code]. If a target with the same name already exists it is not imported again. Without a default registry it fails with "Default push registry not exist. Please contact your administrator" [code]. All imported images appear in the Images list (visible to all users).

### [g2-03] Can I docker login / docker push directly to SaFE's Harbor? Which registry and what credentials?
Mark: code | docs-site: not covered | contains an unconfirmed sentence (see [unconfirmed] in the body)
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/image-handlers/harbor.go:62-110,133-174; SaFE/apiserver/pkg/handlers/image-handlers/save_staging.go:31-39,102-174; SaFE/apiserver/pkg/handlers/image-handlers/router.go:63-77; SaFE/apiserver/pkg/handlers/image-handlers/image_registry.go:118-160; SaFE/charts/primus-safe-cr/templates/user/role.yaml:100-109; Web/apps/safe/src/components/layout/BaseMenu.vue:601-605; docs-site/docs/getting-started/install.md:149-161
Doc: https://amd-agi.github.io/Primus-SaFE/getting-started/install/

The docs, the API and the console have no entry that gives ordinary users Harbor login credentials [code]: the Harbor administrator password is only in a Secret in the harbor namespace and is read only by the apiserver; the apiserver itself creates three projects: `sync` (public, for imports), `custom` (public, Save Image results) and `save-staging` (private, only for the Save Image robot account). There are only two supported paths: (1) push the image to an external registry you can access first, then Import it (configure an image secret for a private source, see entry g2-01 in this file and entry g2-07 in 08-secrets-image-general.md); (2) install the environment in Authoring and then Save Image (see g2-04). Pushing directly to the built-in Harbor: whether it works depends on whether the administrator opened an account for you in Harbor; the repository has no such flow [unconfirmed]. To learn the Harbor host of the deployment: any logged-in user calls `GET /api/v1/image-registries`, and the `url` of the item with `default=true` (name Builtin) is it; the list does not contain the password; the Registries page of the console is shown only to administrators. The `harbor.example.com` in docs-site is only a placeholder example. In an answer, do not make up a Harbor host or a docker login command.

### [g2-04] How do I save an environment installed in Authoring as an image (Save Image)? What are the prerequisites?
Mark: doc | docs-site: not covered (only 3 sentences, no steps)
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/ops-job.md:103-125; SaFE/apiserver/pkg/handlers/resources/ops_job.go:491-580; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:138-146,317-360; Web/apps/safe/src/pages/Authoring/index.vue:564-573; SaFE/common/pkg/config/config.go:453-460; docs-site/docs/tasks/interact-with-your-job.md:51-59
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/

Console: Workloads → Authoring → click the pod name to open the detail page → Images tab → "Save as Image", fill in a save reason (required, at most 64 characters); in the background an OpsJob of type=exportimage is created (console timeout 1800 s, API default 43200 s). Prerequisites [doc]: you have update permission on that workload (default role = your own workloads; being able to see it is not enough); the main container is running and runs as root; the container was started by a platform version that supports Save (one that is too old must be restarted before saving; right after startup, if the record is not complete yet, retry later); a workload with `SAFE_SAVE_IMAGE_RECORD=0` in its env cannot be saved. What does not get into the image: volumes and other mounts (such as /shared_nfs), SSH host keys, runtime files such as /etc/hosts — so put data in storage; the image only stores changes to the container filesystem. The console offers the entry only on the Authoring detail page [code]; the API works for any workload you can update. docs-site has only 3 sentences and is marked TODO.

### [g2-05] Where do I see an image made by Save Image, how do I use it in a new task, and can others pull it?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/ops-job.md:123-125; SaFE/docs/apis/image.md:201-255; Web/apps/safe/src/components/Base/ImageInput.vue:92-99; SaFE/apiserver/pkg/handlers/image-handlers/image.go:288-322; SaFE/resource-manager/pkg/ops_job/exportimage_job_controller.go:328-334,399; SaFE/common/pkg/common/constant.go:23-24; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:387-400

The result is named `<registry>/custom/<path>:<YYYYMMDDHHMMSS>-<random>` (the OpsJob output `target`), and the registry is the built-in Harbor by default [doc]. It is listed on the Authoring detail → Images tab, where the full imageName can be copied (`GET /api/v1/images/custom?workload=<id>`), and the row has Delete (which also deletes the Harbor artifact, best effort). Usage [code]: this list comes from the ops_job table and is not written into the image table; the Select mode of the image field in the create-job form only reads the image table (imported images), so a saved image needs the Custom mode with the full address pasted (docs-site says "selectable as the image", which does not match the code, see Docs vs code differences below). Visibility [doc]: the `custom` project is created public, so anyone who can reach the registry can pull it without a secret; do not leave credentials in a container that is being saved.

### [g2-06] Who can import and delete images and configure registries? Can I delete an image someone else imported?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/charts/primus-safe-cr/templates/user/role.yaml:100-109,142-148,249-267; SaFE/apiserver/pkg/handlers/image-handlers/image.go:76-114,161-200,221-285; SaFE/apiserver/pkg/handlers/image-handlers/image_registry.go:24-100; SaFE/apiserver/pkg/handlers/authority/types.go:19-20; SaFE/apiserver/pkg/handlers/authority/access_controller.go:257-269

The default role's grant on `imageimport` is all users, all verbs [code]: any default-role user can import, list, retry and delete. The delete endpoint (imported images and Save Image results) only checks this verb and does not compare with the image creator, and the list is not filtered by user either [code] — according to the code any user can delete images that others imported or saved, and whether this is intended needs SaFE maintainer confirmation (see Docs vs code differences below). Registry configuration (create, modify and delete on `/api/v1/image-registries`): the default role has only get/list, and writing needs system-admin. A user who holds only the `self-read` role (just logged in) can use none of the image or registry actions.

### [g2-19] How do I preheat an image (Preheat)? Who can do it?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/speed-up-startup.md:41-69; SaFE/docs/apis/image.md:259-326; SaFE/apiserver/pkg/handlers/resources/ops_job.go:586-650; Web/apps/safe/src/pages/Images/index.vue:316-352
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/

Console Artifacts → Images → Preheat tab, choose the Image and the Workspace and submit; in the background a short-lived DaemonSet pulls the image to all nodes of that workspace, with progress 0% → 100%; you can also tick preheat in the advanced options when creating a job so the image is preheated with the task [doc]. Permission: the API only requires get on that workspace, so a member is enough [code]. Use it for multi-node large images before a large-scale start; preheating and importing are two different things (import puts the image into the in-cluster registry, preheat pulls it onto the nodes).

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Save Image result: docs-site tasks/interact-with-your-job.md:53-55 says the saved image is selectable as the image; in the code the result exists only in the ops_job table (GET /api/v1/images/custom), and the Select of the image field in the create form reads only the image table (Web/apps/safe/src/components/Base/ImageInput.vue:94), so the Custom mode with the full address must be used.
- Import response code: SaFE/docs/apis/image.md:152-155 says state 0 failed / 1 started / 2 already exists; the code returns an empty response on success (state 0, empty message), and for already exists it returns state 0 plus alreadyImageId (image-handlers/image.go:770-778,828).
- Multi-arch: image.md:383-384 says Automatically handles multi-architecture images; the code fixes the platform to linux/amd64: it takes the linux/amd64 entry of a multi-arch index or manifest list and fails when there is none, and does not check the platform of a single-image source (image-handlers/constant.go:8-13, image.go:1164-1180,1291).
- image.md:141 says that after passing secretId the image will be marked as private and require this secret to pull, while :158 on the same page says the secret is used to authenticate to the source registry during import; the result is actually in the public sync project (image-handlers/harbor.go:176-211), pulling needs no secret, and secretId is only recorded.
- Found by reading the code, not run; SaFE maintainers need to confirm whether this is intended: the image delete endpoint does not compare the creator (image.go:76-114,221-285); on import, getAndValidateImageSecret only checks that the secret exists and is image-type and does not verify the caller's permission on that secret (image.go:752-761,1813-1833) [unconfirmed: inferred from code, not run].
