---
sidebar_position: 4
title: Import, save and use images
---

# Import, save and use images

Every workload runs a container image. This page shows how to choose an image in a create form,
how to **import** an external image into the platform's registry, how to **save** a running dev
box as a new image, who can see and delete images, and what to do when you need to push to the
registry yourself.

<!-- @test
scope: page
mode: verify
priority: P2
targets: [console]
-->

## Choose an image for a workload

The **image** field of the create forms (training, Authoring, inference and the other workload
types) has two modes, switched with the **Select** and **Custom** buttons above the field:

- **Select** lists the images registered with the platform: the versions on **Artifacts →
  Images** whose status is `Ready`, which are the images that were imported. It shows up to 50 at
  a time; type part of a name to search.
- **Custom** takes any image address the cluster nodes can pull, and passes it to the container
  as you typed it. An address without a registry domain, such as `rocm/pytorch:latest`, is pulled
  from `docker.io`. For a private registry, bind an image secret to the workspace — see
  [Manage access & quota → Registry secret](/administration/manage-access-and-quota#registry-secret-to-pull-private-images).

That gives three ways to get an image into a workload:

| The image comes from | Do this first | Pick it in the form |
|----------------------|---------------|---------------------|
| An external registry, pulled directly | Nothing. | **Custom**, the image address |
| An external image copied into the platform registry | [Import it](#import-an-image) | **Select** |
| Your own dev box environment | [Save it as an image](#save-a-dev-box-as-an-image) | **Custom**, paste the saved address (saved images are not in the **Select** list) |

## Import an image

Importing copies an image from an external registry into the platform's registry, so that jobs
pull it from inside the cluster. To pre-pull it onto nodes as well, see
[Preheat an image](#preheat-an-image).

### Import from the console

1. Go to **Artifacts → Images**. On the **Import** tab, click **Import Image**.
2. In **Source**, enter the full image address, **including the registry domain**, for example
   `docker.io/library/nginx:latest`.
3. For a private source, choose an image **Secret**. Leave it empty for a public image.
4. Click **Confirm**. The platform checks that the source exists and can be read, then starts the
   import in the background and closes the dialog. If an image with the same imported name already
   exists, the console shows the warning `Image already existed. We don't need to import it again.`
   and starts nothing. A version whose import `Failed` does not count; see
   [Import status, Retry and duplicates](#import-status-retry-and-duplicates).
5. Watch the **Status** of the version: `Importing`, then `Ready`. Click the version to open
   **Import Progress**, which shows per-layer progress and logs. Once it is `Ready`, choose it with
   **Select** in a create form.

### How an imported image is named

The imported copy is named `<registry>/sync/<repository>:<tag>`. `<registry>` is the platform's
default registry. `<repository>:<tag>` is the source address with its first segment, the registry
domain, removed.

| Source | Imported as |
|--------|-------------|
| `docker.io/library/nginx:latest` | `<registry>/sync/library/nginx:latest` |
| `quay.io/example-org/app:v1.0` | `<registry>/sync/example-org/app:v1.0` |

In the **Images** list, each row is one repository: **Registry Host** shows the registry and
**Repo** shows `sync/<repository>`. Expand a row to see its versions.

Two different sources that end up with the same imported name collide. For example
`docker.io/library/nginx:latest` and `mirror.example.com/library/nginx:latest` both become
`<registry>/sync/library/nginx:latest`, so importing the second one reports the first as already
existing.

<!-- @test
mode: behavior
priority: P2
personas: [member]
preconditions: [running-cluster, harbor-registry]
do: follow "Import from the console" with Source docker.io/library/busybox:1.36
expect:
  - the dialog closes and a row for the image appears in the Images list
  - the version Status becomes Ready (poll, the import runs in the background)
  - the Repo column of the row shows sync/library/busybox
  - importing the same Source again shows the warning that the image already existed
cleanup: delete the imported version with its Delete row action
-->

:::warning Always include the registry domain
When the platform builds the imported name, it drops everything before the first `/` of
**Source**, taking it for the registry domain. `rocm/pytorch:latest` is pulled from `docker.io`,
but its first segment is dropped and it is stored as `<registry>/sync/pytorch:latest`, so images
from different `docker.io` organizations can collide. A source with no `/` at all, such as
`nginx:latest`, is rejected with `source image name is invalid`. Write the full address, for
example `docker.io/rocm/pytorch:latest`.
:::

<!-- @test
mode: contract
priority: P2
personas: [member]
preconditions: [running-cluster, harbor-registry]
do: in Import Image enter nginx:latest as Source and click Confirm
expect:
  - the import is rejected and no new row appears in the Images list
-->

### Private sources

- Create an image secret first — see
  [Manage access & quota → Registry secret](/administration/manage-access-and-quota#registry-secret-to-pull-private-images).
  The **Secret** list offers image secrets only, and the API rejects any other type.
- The secret's **server** entry must match the registry domain in **Source**.
- You can use an image secret that you may read, or one that is bound to a workspace you are a member
  of. Any other secret is refused with `403`.
- The secret is used only to sign in to the **source** registry during the import. The platform
  keeps its ID with the image so that a retry can use it again.
- Imported images are stored in the `sync` project, which the platform keeps **public**. Pulling an
  imported image needs no secret, so anyone who can reach the registry can pull it, including a
  copy of an image that was private at its source. Do not import images that must stay private.
- The description of every imported version is `Import from <source>` and is visible to all users,
  so keep credentials out of **Source**.

### Import status, Retry and duplicates

| Status | Meaning |
|--------|---------|
| `Pending` | The import record exists but the import has not started, for example because starting it failed. |
| `Importing` | The import is running. |
| `Ready` | The image is in the registry and appears in **Select**. |
| `Failed` | The import job failed. Open the version and check its logs. |

The row action **Retry** is enabled only for `Pending` versions. To start over after a `Failed`
import, import the image again. Any user can do this, not only the one whose import failed: the
version then belongs to the user of the new import. A failed import first retries on its own for
some minutes, and until it has ended the image is still reported as already existing. Over the API,
`PUT /api/v1/images/<id>/importing:retry` runs the import again for an existing record. Only the user
who imported the version, or a system administrator, can retry or delete it.

### Import with the API

```bash
curl -X POST https://<your-console>/api/v1/images:import \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{ "source": "docker.io/library/nginx:latest", "secretId": "<image-secret-id>" }'
```

`secretId` is optional. A new import answers `200` with

```json
{ "state": 0, "message": "", "alreadyImageId": 0 }
```

If the imported name already exists, the answer is `200` with a non-zero `alreadyImageId` — the ID
of the existing image — and the message `Image already existed. We don't need to import it again`.
Use `alreadyImageId` to tell the two cases apart: `state` is always `0`. Follow the import with
`GET /api/v1/images?image=<name>`, which lists versions with their `status`.

### Limits and permissions

- **A multi-architecture source is narrowed to `linux/amd64`.** When the source is an index or a
  manifest list, only its `linux/amd64` entry is copied, and a source that has none is rejected with
  `No matching manifest found for OS linux and architecture amd64`. A source that is a single image
  is not checked for its platform.
- **A default registry must exist.** Without one, the import fails with
  `Default push registry not exist. Please contact your administrator`.
- **Who can import:** every user who holds the `default` role. They can import and list images, and
  retry or delete the ones they imported. A user who holds only `self-read` cannot import, list or
  delete imported images — see [Add users & assign access](/administration/manage-users).

## Save a dev box as an image

**Save as Image** turns the changes you made inside a running Authoring dev box — installed
packages, configuration, tools — into a new image in the registry, so you do not rebuild the
environment next time. For the dev box itself, see
[Develop & interact with your jobs](/tasks/interact-with-your-job).

### Before you save

All of these must hold, or the save fails:

- **You can update the dev box.** Your own dev box qualifies. Being able to see someone else's dev
  box is not enough.
- **The main container is running.**
- **It was started from an image that is in the registry the save goes to** — normally the
  platform registry, so an imported image or an earlier saved image. The new image is assembled
  inside that registry on top of the image the container started from. If the dev box was started
  from an address on an external registry, import that image first and start a new dev box from
  the imported copy. Otherwise the save fails and its `log` says that the image the container was
  started from is not in the registry.
- **The main container runs as root.** Otherwise the save is refused, because files the container
  cannot read would be missing from the image.
- **The platform has finished recording the container's starting files.** A dev box started by an
  older platform version is refused with a request to restart it. A dev box that has only just
  started is refused with `save it again in a minute`. Do not delete the `.run.sh` file that the
  platform writes in the working directory to start your entry point.
- **`SAFE_SAVE_IMAGE_RECORD` is not set to `0`** (or `false` or `off`) in the workload's
  environment variables. Such a dev box cannot be saved.
- **A registry is configured to save into.** It is the registry configured for your cluster, by
  default the platform's default registry. Without one the save fails with a message to contact
  your administrator.

Also note:

- Saves run one at a time per user. A second save waits until the first one finishes, and the wait
  counts against its time limit, so it can fail before it starts.
- A save can add at most 500 GiB to the image.
- The console gives a save 30 minutes. If the save is not done by then, it fails. For a very large
  change, start the save through the [API](#save-with-the-api) with a larger `timeoutSecond`.

### Save from the console

1. Go to **Workloads → Authoring** and click the dev box's name to open its detail page.
2. Open the **Images** tab and click **Save as Image**.
3. Enter the reason for saving and click **Save**. The reason is required and at most 64
   characters; the dialog shows `Reason is required` or `Reason must be at most 64 characters`
   otherwise. It becomes the **Label** of the saved image.
4. The console shows `Save completed` as soon as the request is accepted; the save itself runs in
   the background. Click the **Images** tab again to refresh. The **Status** goes from `Pending`
   to `Running` and ends as `Succeeded` or `Failed`.
5. When the status is `Succeeded`, **Image Name** shows the saved image's address. Use the copy
   icon next to it. A `Failed` row reads `Save failed – no image generated`; the reason is in the
   `log` field of the API response below.

While a save is `Running`, the console does not open WebShell or copy the SSH command for that dev
box, and shows `Image saving is in progress, please try again later`.

<!-- @test
mode: behavior
priority: P1
personas: [member]
preconditions: [running-cluster, workspace-with-authoring-scope, authoring-devbox-running-from-a-registry-image]
do: follow "Save from the console" on the running dev box with the reason doc-as-test
expect:
  - the Images tab lists the save with the Label doc-as-test
  - the Status reaches Succeeded (poll by clicking the Images tab again)
  - Image Name contains /custom/
cleanup: delete the saved image with its Delete action on the Images tab
-->

<!-- @test
mode: contract
priority: P2
personas: [member]
preconditions: [running-cluster, workspace-with-authoring-scope, authoring-devbox-running]
do: on the dev box Images tab click Save as Image, submit an empty reason, then a reason of 65 characters
expect:
  - the empty reason is refused with Reason is required
  - the 65 character reason is refused with Reason must be at most 64 characters
-->

### Find and use the saved image

The saved image is named
`<registry>/custom/<namespace>/<repository>:<YYYYMMDDHHMMSS>-<suffix>`:

- `custom` is the default project. An administrator can configure another one for a cluster, and
  its saves are named under that project instead.
- `<namespace>/<repository>` are the last two path segments of the address the dev box was started
  from, in lowercase. With a single segment the namespace is `library`.
- The timestamp is UTC, and the suffix is six random hexadecimal characters, so two saves in the
  same second get different names in practice.

For example, a dev box started from `<registry>/sync/rocm/pytorch:latest` is saved as
`<registry>/custom/rocm/pytorch:20261218093000-1a2b3c`.

To find it, open the dev box's **Images** tab: it lists the saves of that dev box with **Image
Name**, **Label**, **Status** and **Created Time**. Saved images are **not** on **Artifacts →
Images** and are **not** in the **Select** list, because both show imported images only. To use
one, click **Custom** in the create form and paste the **Image Name**.

### What is saved

A save keeps the changes made inside the container since it started your entry point: files you
added or changed, and files you deleted. It leaves out:

- everything on a mounted volume or other mount, such as workspace storage and Secrets;
- `/proc`, `/sys` and `/dev`;
- `/etc/hosts`, `/etc/hostname` and `/etc/resolv.conf`;
- SSH host keys (`/etc/ssh/ssh_host_*`).

The platform records the image's files in the background after the container starts. A file you
delete from a directory that had already changed before it was recorded **stays in the saved
image**, so deleting a file is not a sure way to keep it out, above all a file that came with the
base image.

Keep data you need on workspace storage, not in the container — see
[Storage & data](/concepts/storage-and-data).

:::warning Saved images are public
The platform creates the `custom` project as public, so anyone who can reach the registry can pull
a saved image without a secret. A project that already exists keeps its setting, so your
administrator may have made it private. Unless you know that, assume the image is public and
remove credentials from the container before you save it: SSH keys, tokens, `~/.git-credentials`
and shell history. Because a deletion can be missed (see above), do not save a dev box whose base
image already contains a secret.
:::

### Save with the API

```bash
curl -X POST https://<your-console>/api/v1/opsjobs \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "save-my-devbox",
    "type": "exportimage",
    "inputs": [
      { "name": "workload", "value": "<workload-id>" },
      { "name": "label", "value": "pytorch with my dependencies" }
    ],
    "timeoutSecond": 7200
  }'
```

The answer is `{ "jobId": "..." }`. `label` is optional. Without `timeoutSecond`, the job gets
43200 seconds (12 hours) unless an administrator changed the default.

List the saves of a dev box, and delete one:

```bash
curl "https://<your-console>/api/v1/images/custom?workload=<workload-id>" \
  -H "Authorization: Bearer <token>"

curl -X DELETE "https://<your-console>/api/v1/images/custom/<jobId>" \
  -H "Authorization: Bearer <token>"
```

Each item has `jobId`, `imageName`, `workload`, `status`, `createdTime`, `label` and `log`. For a
failed save, `log` holds the reason. `ready=true` returns only `Succeeded` saves.

## Who can see and delete images

**Other users can see and use the images you import or save. Only you, or a system administrator, can delete them.**

- **Artifacts → Images** lists every imported image, whoever imported it. The console does not
  filter the list by user.
- Imported images are in the public `sync` project and saved images in the `custom` project, which
  is public unless your administrator changed it.
- A dev box's **Images** tab lists the saves of that dev box. The API behind it,
  `GET /api/v1/images/custom`, is not limited to your own saves: without the `workload` filter it
  returns the saves of all workloads.

<!-- @test
mode: contract
priority: P2
personas: [admin, member]
preconditions: [running-cluster, harbor-registry]
do: as admin follow "Import from the console" with Source docker.io/library/busybox:1.36, then open Artifacts > Images as a member
expect:
  - the member sees the version the admin imported in the Images list
cleanup: as admin, delete the imported version with its Delete row action
-->

**Deleting.**

- To delete an imported image, go to **Artifacts → Images**, expand the row, and click **Delete**
  on the version. To delete a saved image, click **Delete** on the dev box's **Images** tab.
- Deleting removes the record and, on a best-effort basis, the image in the registry. The request
  succeeds even if the registry cleanup fails. Deleting an image that is still importing also
  tries to cancel the import.
- The delete calls — `DELETE /api/v1/images/<id>` and `DELETE /api/v1/images/custom/<jobId>` —
  answer `403` to anyone but the user who imported or saved the image and system administrators. A
  read-only system administrator is refused too.

<!-- @test
mode: contract
priority: P2
personas: [admin, member]
preconditions: [running-cluster, harbor-registry]
do: as admin import docker.io/library/busybox:1.36, then as a member send DELETE /api/v1/images/<id> for that version
expect:
  - the answer is 403 and the version is still in the Images list
cleanup: as admin, delete the imported version with its Delete row action
-->

:::warning Keep the source of an image you depend on
Keep the source of anything you depend on. An imported image can be imported again from its
source. A saved image cannot be rebuilt from anywhere, so write down how you built it, and keep a
copy outside the platform registry if you cannot afford to lose it.
:::

## Push to the built-in registry

The platform's built-in registry is a Harbor instance, managed with an administrator credential
that stays inside the platform. No console page or API hands a Harbor login to a user, so there is
no documented `docker login` and `docker push` flow for regular users. Use one of these instead:

1. Push the image to a registry you can already use, then [import it](#import-an-image) — with an
   image secret if that registry is private.
2. Build the environment in a dev box and [save it as an image](#save-a-dev-box-as-an-image).

To read the registry address, list the registries. Any user who holds the `default` role can:

```bash
curl "https://<your-console>/api/v1/image-registries" \
  -H "Authorization: Bearer <token>"
```

The item with `"default": true` is the registry that imports use, and that saves use unless your
cluster is set up to save elsewhere. Its `url` is the `<registry>` in the names above. The list is
paged, 10 entries per page and newest first (`pageNum`, `pageSize`), and it never returns
passwords.

:::note Not verified: pushing directly
Whether you can sign in to the built-in registry yourself depends on whether your administrator
created a Harbor account for you, and this page does not describe such a flow. An image pushed
that way is not registered with the platform, so it does not appear in **Select**; use **Custom**
and its full address. The console's Quick Start also mentions a Harbor proxy URL for public images;
how to build it is specific to your site, so ask your administrator.
:::

Only a system administrator can add, change or delete registries, under **System → Registries** or
through `POST`, `PUT` and `DELETE` on `/api/v1/image-registries`; the `default` role can only read
them. On the built-in Harbor the platform itself creates the projects it needs: `sync` (kept
public), `custom` (created public) and a private `save-staging` that it uses while a dev box is
being saved.

<!-- @test todo:
  - "The registry listing (GET /api/v1/image-registries), the import and retry API, and the saved-image API have no console path for a member. Add behavior steps once a console or CLI path is documented."
-->

## Preheat an image

To pre-pull a ready image onto every node of a workspace before a large launch, use the
**Preheat** tab on **Artifacts → Images** — see [Speed up workload startup](/tasks/speed-up-startup).
