---
sidebar_position: 10
title: Use Docker in a dev box
---

# Use Docker inside an Authoring dev box

Building images or running containers from an **Authoring** dev box takes a Docker daemon and extra
privileges. This page says what the platform gives you today, which permission you need, and which
parts have not been verified on a running cluster.

<!-- @test
scope: page
mode: contract
priority: P2
targets: [console]
-->

:::note Where this stands
Primus-SaFE does **not** start a Docker daemon for you. A dev box is a single container with no
Docker-in-Docker sidecar (the [CI/CD runner](/tasks/run-cicd-runners) template has one; the dev box
template does not), and nodes are expected to have a clean container runtime. Built-in Docker
support for dev boxes is in development. Until it lands, what follows is what the platform allows
today.
:::

## What you need

1. **A privileged dev box.** Docker needs the pod to run privileged. Create the dev box with the
   **privileged** switch (console) or `"privileged": true` (API).
2. **The `workload/privileged` grant in the workspace.** Who holds it is in the next section. Without
   it, creating the dev box fails with `403`.
3. **A workspace that is not external.** A workspace that runs on an external provider rejects
   privileged workloads with `external workloads cannot run as privileged` (HTTP 400).
4. **Docker in the image.** The dev box does not provide a daemon, so the image has to contain
   Docker (or you install it after the box starts) and you start `dockerd` inside the pod.
   *Not verified on a cluster.*

A privileged dev box runs its main container as `root` with `privileged: true`, and the pod shares
the node's PID and IPC namespaces (`hostPID` and `hostIPC`). Treat it as having the node's
privileges and give it only to people who need it.

## Who can create a privileged dev box

| Role | Holds `workload/privileged` | Console **privileged** switch |
|------|-----------------------------|-------------------------------|
| System administrator | Yes, in every workspace | Shown |
| Workspace administrator | Yes, in the workspaces they administer | Shown in the Create form of that workspace |
| Important user | Yes, only in the workspaces where they are marked | **Not shown** — use the API |
| Default member | No | Not shown |

A default member who sends `privileged: true` gets `403`:

```text
The user(<name>) is not allowed to create workload/privileged, workspace: [<workspace>]
```

To get the grant, ask a workspace administrator to create the dev box for you, or to mark you as an
**important user**: **Workspaces → (your workspace) → Members**, switch on **Important user** for
your row. Marking someone takes a workspace administrator or a system administrator. Being marked
also gives you high-priority workloads in that workspace.

:::warning
The console shows the **privileged** switch only to system administrators and to administrators of
the current workspace, even though important users also hold the grant. If you are an important user
and the switch is missing, that is expected: send the request through the API.
:::

## Create the dev box

**Console** (system administrator or workspace administrator):

1. Go to **Workloads → Authoring → Create Authoring**.
2. Choose an image that contains Docker, and set the resources as usual (see
   [Develop & interact with your jobs](/tasks/interact-with-your-job)).
3. Open **Advanced Options** and switch **privileged** on.
4. Submit, wait for `Running`, then connect with WebShell or SSH.

**API** (works for every holder of the grant):

```bash
curl -X POST https://<your-console>/api/v1/workloads \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "displayName": "docker-box",
    "workspaceId": "<workspace-id>",
    "groupVersionKind": { "kind": "Authoring", "version": "v1" },
    "images": ["<image-with-docker>"],
    "resources": [{ "cpu": "16", "memory": "128Gi", "gpu": "1", "replica": 1 }],
    "privileged": true
  }'
```

The privileged setting is fixed when the dev box is created (the update request has no
`privileged` field, and the console's Edit form disables the switch). Create a new dev box to change it.

<!-- @test
mode: contract
priority: P2
personas: [member, admin]
preconditions: [running-cluster, workspace-with-authoring-scope]
do: open the Create Authoring form and expand Advanced Options, once as a default member and once as a workspace administrator
expect:
  - as the default member there is no privileged switch under Advanced Options
  - as the workspace administrator the privileged switch is present
cleanup: close the form without submitting
-->

## Start Docker inside the dev box

Once the privileged dev box is running, start the daemon from a shell in the pod, for example
`dockerd &`, then check it with `docker info`. This is the approach the platform's own CI/CD runner
uses (it runs a `dockerd` in a privileged sidecar), applied inside one container.

*Not verified on a cluster:* the exact packages and flags depend on your image. Files the inner
daemon writes (images, layers, containers) go to its data directory. Unless that directory is on a
mounted volume, they count against the pod's **ephemeral storage**, and the kubelet evicts the pod
when its usage passes `ephemeralStorageLimit`. Size `ephemeralStorage` for the images you pull.

## Mounting the host's `docker.sock`

A user who holds `workload/privileged` may pass `hostpath` entries outside the directories the
workspace declares, and the API accepts `/var/run/docker.sock` this way. Each entry is mounted at the
same path inside the container. There are two limits, and neither is verified on a cluster:

- Primus-SaFE does not install Docker on nodes, and nodes are expected to have a clean container
  runtime, so a Docker socket may not exist on the node at all.
- The pod declares every `hostpath` volume with type `Directory`. Kubernetes checks that type before
  the container starts, and a socket file is not a directory, so the pod is expected to stay in
  `ContainerCreating` with a host path type error.

In the console, the **extra mounts** field of the Create form takes host directories. It is shown
only in a workspace that has a volume with user directories, and it checks each entry against the
workspace's volumes, except that system administrators and administrators of the workspace may also
enter a path outside them. Important users and other holders of the grant have to use the API.
Starting your own `dockerd` in the pod, as above, does not depend on the host.

## Docker only for CI

If you only need Docker in a CI pipeline, use a GitHub Actions runner scale set. Its template runs a
`dockerd` sidecar for the workflow steps. See [Run GitHub Actions runners](/tasks/run-cicd-runners).
