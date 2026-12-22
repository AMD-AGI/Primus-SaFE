# Save as Image, deleting images and preheating

Source: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/getting-started/install/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/workload.md, SaFE/docs/apis/image.md, SaFE/docs/apis/ops-job.md
Source: code paths in each entry are at Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = written in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); unconfirmed = inferred or not verified on a cluster. Anything marked unconfirmed must be hedged in the answer ("inferred from the code, not confirmed"), never stated as fact.
Related: references/07a-images-and-harbor.md

## Entries

### [g2-04] How do I save an environment installed in Authoring as an image (Save Image)? What are the prerequisites?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/ops-job.md:103-125; SaFE/apiserver/pkg/handlers/resources/ops_job.go:491-580; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:138-146,317-360; Web/apps/safe/src/pages/Authoring/index.vue:564-573; SaFE/common/pkg/config/config.go:453-460; docs-site/docs/tasks/interact-with-your-job.md:52-62; docs-site/docs/tasks/manage-images.md:186-192; SaFE/docs/apis/ops-job.md:123; SaFE/resource-manager/pkg/ops_job/exportimage_job_controller.go:380 (@9de57936)
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/interact-with-your-job/ https://amd-agi.github.io/Primus-SaFE/tasks/manage-images/

Console: Workloads → Authoring → click the pod name to open the detail page → Images tab → "Save as Image", fill in a save reason (required, at most 64 characters); in the background an OpsJob of type=exportimage is created (console timeout 1800 s, API default 43200 s). Prerequisites [doc]: you have update permission on that workload (default role = your own workloads; being able to see it is not enough); the main container is running and runs as root; the container was started by a platform version that supports Save (one that is too old must be restarted before saving; right after startup, if the record is not complete yet, retry later); a workload with `SAFE_SAVE_IMAGE_RECORD=0` in its env cannot be saved; the image the dev box was started from must be in the registry the save goes to (normally the platform registry, so an imported or earlier saved image) — a box started from an external registry address needs that image imported first and a new box started from the imported copy, otherwise the save fails and its log says the starting image is not in the registry [doc + code]. What does not get into the image: volumes and other mounts (such as /shared_nfs), SSH host keys, runtime files such as /etc/hosts — so put data in storage; the image only stores changes to the container filesystem. The console offers the entry only on the Authoring detail page [code]; the API works for any workload you can update.

### [g2-05] Where do I see an image made by Save Image, how do I use it in a new task, and can others pull it?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/docs/apis/ops-job.md:123-125; SaFE/docs/apis/image.md:210-229,232-238,241-251,251-267; Web/apps/safe/src/components/Base/ImageInput.vue:92-99; SaFE/apiserver/pkg/handlers/image-handlers/image.go:288-322; SaFE/resource-manager/pkg/ops_job/exportimage_job_controller.go:328-334,399; SaFE/common/pkg/common/constant.go:23-24; Web/apps/safe/src/pages/Authoring/AuthoringDetail.vue:387-400; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/manage-images/

The result is named `{registry}/custom/{path}:{YYYYMMDDHHMMSS}-{random}` (the OpsJob output `target`), and the registry is the built-in Harbor by default [doc]. It is listed on the Authoring detail → Images tab, where the full imageName can be copied (`GET /api/v1/images/custom?workload={id}`), and the row has Delete (which also deletes the Harbor artifact, best effort). Usage [doc + code]: this list comes from the ops_job table and is not written into the image table; the Select mode of the image field in the create-job form only reads the image table (imported images), so a saved image needs the Custom mode with the full address pasted. Visibility [doc]: the `custom` project is created public, so anyone who can reach the registry can pull it without a secret; do not leave credentials in a container that is being saved.

### [g2-06] Who can import and delete images and configure registries? Can I delete an image someone else imported?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/charts/primus-safe-cr/templates/user/role.yaml:100-109,142-148,249-267; SaFE/apiserver/pkg/handlers/image-handlers/image.go:76-114,161-200,221-285; SaFE/apiserver/pkg/handlers/image-handlers/image_registry.go:24-100; SaFE/apiserver/pkg/handlers/authority/types.go:19-20; SaFE/apiserver/pkg/handlers/authority/access_controller.go:257-269
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/manage-images/

The default role's grant on `imageimport` is all users, all verbs [doc]: any default-role user can import, list, retry and delete. The delete endpoint (imported images and Save Image results) only checks this verb and does not compare with the image creator, and the list is not filtered by user either — so any user who holds the default role can delete images that others imported or saved [doc]. Registry configuration (create, modify and delete on `/api/v1/image-registries`): the default role has only get/list, and writing needs system-admin. A user who holds only the `self-read` role (just logged in) can use none of the image or registry actions.

### [g2-19] How do I preheat an image (Preheat)? Who can do it?
Mark: doc | docs-site: covered
Source: Primus-SaFE@a852724ed: docs-site/docs/tasks/speed-up-startup.md:42-70; SaFE/docs/apis/image.md:271-338; SaFE/apiserver/pkg/handlers/resources/ops_job.go:586-650; Web/apps/safe/src/pages/Images/index.vue:316-352; SaFE/docs/apis line numbers at 9de57936
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/speed-up-startup/

Console Artifacts → Images → Preheat tab, choose the Image and the Workspace and submit; in the background a short-lived DaemonSet pulls the image to all nodes of that workspace, with progress 0% → 100%; you can also tick preheat in the advanced options when creating a job so the image is preheated with the task [doc]. Permission: the API only requires get on that workspace, so a member is enough [code]. Use it for multi-node large images before a large-scale start; preheating and importing are two different things (import puts the image into the in-cluster registry, preheat pulls it onto the nodes).

## Docs vs code differences

Answer from the code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.

- Found by reading the code, not run; SaFE maintainers need to confirm whether this is intended: on import, getAndValidateImageSecret only checks that the secret exists and is image-type and does not verify the caller's permission on that secret (image.go:752-761,1813-1833) [unconfirmed: inferred from code, not run].
