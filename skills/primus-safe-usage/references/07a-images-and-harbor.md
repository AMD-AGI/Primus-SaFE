# Images: your own image, importing into the built-in Harbor, naming and pushing

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/getting-started/install/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/image.md, SaFE/docs/apis/ops-job.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/07b-save-image-and-preheat.md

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

Target name = `<default-registry-host>/sync/<repo:tag of the source address with the first segment removed>`, for example `docker.io/rocm/pytorch:latest` → `<harbor-host>/sync/rocm/pytorch:latest` [code]. The source address must carry the registry host: the code drops everything before the first `/` when it builds the destination name, so `rocm/pytorch:latest` is pulled from docker.io but stored as `sync/pytorch:latest`, and images from different docker.io organizations can collide; `nginx:latest`, which has no `/`, fails with source image name is invalid [code; inferred from reading the code, not run]. A multi-arch source (an OCI index or Docker manifest list) is narrowed to its linux/amd64 entry and fails when there is none; a source that is a single image is not checked for its platform (image-handlers/image.go:1291) [code; differs from the API doc, see Docs vs code differences below]. The `sync` project is created by the apiserver as a public project, and pulling needs no secret [code]. If a target with the same name already exists it is not imported again. Without a default registry it fails with "Default push registry not exist. Please contact your administrator" [code]. All imported images appear in the Images list (visible to every user who may use images, which the default role does).

### [g2-03] Can I docker login / docker push directly to SaFE's Harbor? Which registry and what credentials?
Mark: code | docs-site: not covered | contains an unconfirmed sentence (see [unconfirmed] in the body)
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/image-handlers/harbor.go:62-110,133-174; SaFE/apiserver/pkg/handlers/image-handlers/save_staging.go:31-39,102-174; SaFE/apiserver/pkg/handlers/image-handlers/router.go:63-77; SaFE/apiserver/pkg/handlers/image-handlers/image_registry.go:118-160; SaFE/charts/primus-safe-cr/templates/user/role.yaml:100-109; Web/apps/safe/src/components/layout/BaseMenu.vue:601-605; docs-site/docs/getting-started/install.md:149-161
Doc: https://amd-agi.github.io/Primus-SaFE/getting-started/install/

The docs, the API and the console have no entry that gives ordinary users Harbor login credentials [code]: the Harbor administrator password is only in a Secret in the harbor namespace and is read only by the apiserver; the apiserver itself creates three projects: `sync` (public, for imports), `custom` (public, Save Image results) and `save-staging` (private, only for the Save Image robot account). There are only two supported paths: (1) push the image to an external registry you can access first, then Import it (configure an image secret for a private source, see entry g2-01 in this file and entry g2-07 in 08-secrets-image-general.md); (2) install the environment in Authoring and then Save Image (see g2-04). Pushing directly to the built-in Harbor: whether it works depends on whether the administrator opened an account for you in Harbor; the repository has no such flow [unconfirmed]. To learn the Harbor host of the deployment: any logged-in user calls `GET /api/v1/image-registries`, and the `url` of the item with `default=true` (name Builtin) is it; the list does not contain the password; the Registries page of the console is shown only to administrators. The `harbor.example.com` in docs-site is only a placeholder example. In an answer, do not make up a Harbor host or a docker login command.

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Import response code: SaFE/docs/apis/image.md:152-155 says state 0 failed / 1 started / 2 already exists; the code returns an empty response on success (state 0, empty message), and for already exists it returns state 0 plus alreadyImageId (image-handlers/image.go:770-778,828).
- Multi-arch: image.md:383-384 says Automatically handles multi-architecture images; the code fixes the platform to linux/amd64: it takes the linux/amd64 entry of a multi-arch index or manifest list and fails when there is none, and does not check the platform of a single-image source (image-handlers/constant.go:8-13, image.go:1164-1180,1291).
- image.md:141 says that after passing secretId the image will be marked as private and require this secret to pull, while :158 on the same page says the secret is used to authenticate to the source registry during import; the result is actually in the public sync project (image-handlers/harbor.go:176-211), pulling needs no secret, and secretId is only recorded.
