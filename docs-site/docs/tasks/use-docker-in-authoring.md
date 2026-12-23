---
sidebar_position: 10
title: Use Docker in a dev box
---

# Use Docker inside an Authoring dev box

To pull and run containers from an **Authoring** dev box, turn on **Docker in Pod** when you create
it (`dockerInPod: true` in the API). The dev box gets a Docker endpoint, and its main container gets
`DOCKER_HOST`, which the Docker CLI and SDKs read. You do not need the **privileged** switch, and you
do not start `dockerd` yourself.

<!-- @test
scope: page
mode: contract
priority: P2
targets: [console]
-->

## Two kinds of workspace

What the endpoint is, what it can do and who may turn it on depend on whether the workspace runs on
**external capacity**, that is, on nodes from an external provider.

| | Workspace with external capacity | Workspace without it |
|---|---|---|
| Endpoint | A Docker socket the node provides for this pod, at `/var/run/docker.sock` | A Docker daemon in a sidecar of the pod, at `unix:///var/run/dind/docker.sock` |
| Who may turn it on | Everyone who can create a dev box there; no extra grant | Holders of `workload/privileged` in the workspace |
| `docker pull`, `run`, `exec` | Yes | Provided by the daemon |
| `docker build` (with or without BuildKit) | **Refused** | The platform sets no restriction. *Not verified on a cluster.* |
| Privileged containers, user-defined networks | Refused | The platform sets no restriction. *Not verified on a cluster.* |
| Bind mounts (`-v`) | Only paths inside the dev box's volumes | The dev box's volumes are visible to the daemon at the same paths |
| Containers you can see | Only those this pod started | Those of this pod's own daemon |

Running containers has been verified on external capacity, by a system administrator: `docker pull`,
`run` and `exec` work, the pod is not privileged and has no sidecar, and a container that is given
the GPU devices sees exactly the GPUs of the dev box (see [Use the GPUs](#use-the-gpus-in-a-container)). The sidecar kind of endpoint is described from the platform's code
and has not been verified on a running cluster, GPU access from its containers included.

To find out which kind a workspace is, look at the `external` field of
`GET /api/v1/workspaces/<workspace-id>`. In the console you can tell only partly: if you are a
default member and the **Docker in Pod** switch is available, the workspace is external.

## Who can turn it on

| Role in the workspace | With external capacity | Without it |
|-----------------------|------------------------|------------|
| System administrator, workspace administrator, important user | Yes | Yes |
| Default member | Yes | No |

In a workspace without external capacity, ask a workspace administrator to mark you as an
**important user** (**Workspaces → (your workspace) → Members**, switch **Important user**). That
mark also gives you high-priority workloads and the other rights of
`workload/privileged` in that workspace.

:::warning
Without external capacity, the daemon is a **privileged** container, even though your main container
is not. Treat a dev box with Docker in Pod there as having the node's privileges. In a pod on the
host network, the daemon also creates its bridge and iptables rules on the node.
:::

## What the image needs

The platform adds the endpoint only. The image must bring the **Docker CLI or an SDK** (or you
install the client after the dev box starts). It does not need to start a daemon.

## Create the dev box

**Console**

1. Go to **Workloads → Authoring → Create Authoring**.
2. Choose an image that has the Docker CLI, and set the resources as usual (see
   [Develop & interact with your jobs](/tasks/interact-with-your-job)).
3. Open **Advanced Options** and switch **Docker in Pod** on. It is off by default. If it is greyed
   out, you lack the grant; see [Who can turn it on](#who-can-turn-it-on).
4. Submit, wait for `Running`, then connect with WebShell or SSH.

The dev box's detail page shows **Docker in Pod: Yes**.

**API**

```bash
curl -X POST https://<your-console>/api/v1/workloads \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "displayName": "docker-box",
    "workspaceId": "<workspace-id>",
    "groupVersionKind": { "kind": "Authoring", "version": "v1" },
    "images": ["<image-with-docker-cli>"],
    "resources": [{ "cpu": "16", "memory": "128Gi", "gpu": "1", "ephemeralStorage": "200Gi", "replica": 1 }],
    "dockerInPod": true
  }'
```

Leaving `dockerInPod` out creates the dev box without Docker.

<!-- @test
mode: contract
priority: P2
personas: [member, admin]
preconditions: [running-cluster, workspace-with-authoring-scope without external capacity, external workspace if available]
do: open the Create Authoring form and expand Advanced Options in each workspace, as a default member and as a workspace administrator
expect:
  - without external capacity, the default member sees the Docker in Pod switch greyed out with "Only important users, workspace admins and system admins can turn this on in this workspace"
  - without external capacity, the workspace administrator can switch Docker in Pod on
  - in the external workspace, the default member can switch Docker in Pod on
  - the switch is off when the form opens
cleanup: close the form without submitting
-->

## Check that it works

In a shell of the running dev box:

```bash
echo "$DOCKER_HOST"
docker version                  # shows the client and the server (the daemon)
docker run --rm hello-world     # pulls an image and runs it
```

If the image has no Docker CLI, ask the Docker Engine API directly:

```bash
curl --unix-socket "${DOCKER_HOST#unix://}" http://docker/version
```

<!-- @test
mode: behavior
priority: P2
personas: [member, admin]
preconditions: [running-cluster, external workspace (member) or workspace without external capacity (admin), an image with the Docker CLI]
do: follow "Create the dev box" with Docker in Pod on, then run the commands of "Check that it works" in its WebShell
expect:
  - DOCKER_HOST is a unix socket path matching the workspace kind in "Two kinds of workspace"
  - docker version prints a server section
  - the hello-world container prints its greeting and exits
cleanup: stop and delete the dev box
-->

## Use the GPUs in a container

On external capacity, pass the GPU devices to the container. It then sees the GPUs of the dev box, and
no others:

```bash
docker run --rm --device /dev/kfd --device /dev/dri <image-with-rocm> rocminfo
```

## Limits

- **Fixed at creation.** You cannot turn Docker in Pod on or off for an existing dev box by editing
  it. Create a new one, or [save its image](/tasks/interact-with-your-job), stop it, and choose
  **Resume** on its row in **Workloads → Authoring**: in the form, set the image to the one you saved
  and the switch as you want. Stopping deletes everything outside the mounted volumes. The Resume icon
  on the detail page has no form and keeps the old setting. Over the API, a resume takes
  `dockerInPod` from its request, so send it again.
- **No image builds on external capacity.** Build the image somewhere that can, then
  [import it](/tasks/manage-images) or use it from your registry.
- **Reserved paths and names.** Do not mount another volume at `/var/run/dind`, or, on external
  capacity, at `/var/run/docker.sock`. A Secret named `dind-sock` (on external capacity,
  `docker-sock`) cannot be used with Docker in Pod. Do not mount the node's Docker socket through
  `hostpath`; use Docker in Pod.
- **Your own `DOCKER_HOST`** set in the workload's `env` is kept and overrides the endpoint.
- **Without external capacity:**
  - The cluster must run Kubernetes 1.29 or later.
  - The daemon's CPU, memory and ephemeral storage limits equal those of the main container, and it
    adds nothing to what the pod requests. Size `ephemeralStorage` for the images you pull.
  - Images and containers of the daemon are lost when the dev box stops.
  - The daemon pulls images through the `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` of the dev box.
  - `-v` shows the same content only for paths on the dev box's volumes, not for the rest of its
    file system.

## Common errors

| What you see | Cause and fix |
|--------------|---------------|
| `403` `Docker in Pod runs a privileged Docker daemon in workspace <workspace>; turning it on requires the workload/privileged grant in the workspace` | You lack the grant in a workspace without external capacity. See [Who can turn it on](#who-can-turn-it-on). |
| `docker: command not found` | The image has no Docker CLI. Install it or use another image. |
| `Cannot connect to the Docker daemon` | Check `echo "$DOCKER_HOST"`. Empty: Docker in Pod is off, or your shell dropped the variable (for example after `sudo` or `su -`). |
| The workload fails at dispatch with `Docker in Pod runs its daemon as a sidecar init container, which takes Kubernetes 1.29 or later` | The cluster is too old for the sidecar. Ask your administrator. |
| `the main container mounts volume <name> at <path>, where Docker in Pod mounts its endpoint` | Mount your volume somewhere else. |
| `the workload has a volume named <name>, such as a Secret of that name, ...` | Rename the Secret. |
| `external workloads cannot run as privileged` (`400`) | You switched **privileged** on in an external workspace. Switch it off; Docker in Pod does not need it. |
| `external workloads require a user account; log in via SSO once` (`400`) | Your account has never logged in through SSO, which every workload on external capacity needs. Log in to the console once, then submit again. |
| A `FailedMount` event for `docker-sock` while the pod starts, on external capacity | Harmless if the pod starts a few seconds later. |

## Docker only for CI

If you only need Docker in a CI pipeline, use a GitHub Actions runner scale set with **Docker in
Pod**, which is on by default in its console form and off when an API request leaves it out. See
[Run GitHub Actions runners](/tasks/run-cicd-runners).
