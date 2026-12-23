# Docker in an Authoring pod: Docker in Pod

Source: https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/ (docs-site, as-of 2026-12-22)
Source: Primus-SaFE@f785cf15 (origin/main, as-of 2026-12-22) API docs: SaFE/docs/apis/workload.md, section "Docker in Pod"
Source: code paths inside entries are Primus-SaFE@f785cf15 (origin/main); as-of 2026-12-22
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = only in the code (the docs do not state it); measured = run on a cluster on 2026-12-21, by a system administrator; unconfirmed = inferred or not verified on a cluster. Hedge anything unconfirmed in the answer; never state it as fact.
Related: references/03b-privileged-and-403.md

## Answer notes (read this first)

1. Yes, docker works: turn on **Docker in Pod** when creating the workload (the console switch, or the API field `dockerInPod: true`, MCP argument `docker_in_pod`). It is off by default (the console CI/CD form has it on).
2. In a workspace with external capacity it needs no grant. In any other workspace a non-CI/CD kind needs `workload/privileged`.
3. The platform gives the endpoint only (`DOCKER_HOST` in the main container): the image brings the Docker CLI or SDK.
4. On external capacity the endpoint runs and pulls images; `docker build` (with or without BuildKit), privileged containers, user-defined networks and bind mounts of paths outside the pod's volumes are refused. For a new image, build it outside the platform, push it to a registry and pull or import it (07a); to keep a dev box's environment, use Save as Image.
5. It cannot be changed after creation. For an existing dev box: Save as Image, Stop, then Resume from its row in the list (or Clone), **set the image to the one just saved** and turn the switch on. Stop deletes the pod and what is outside mounted volumes, and the form is filled with the original image, so skipping either step loses the environment (g1-16 in 04a). Save as Image keeps the main container filesystem (not mounted volumes), not the images or containers of the Docker endpoint; the sidecar's image store is lost with the pod, so push images you need to a registry or `docker save` them to persistent storage first.
6. Do not tell the user to mount `docker.sock`, start dockerd in the pod or set `privileged: true` in order to use docker. Without external capacity a non-CI/CD kind still needs the `workload/privileged` grant to turn Docker in Pod on: say so and check whether the user holds it.

The workspace kind is the `external` field of `workspace_get` (`GET /api/v1/workspaces/{id}`). The console shows it only on the workspace detail page, which takes a workspace admin; for others a greyed-out switch means the workspace is not external and they lack the grant. Creating through the MCP tools is a write: say what you will create and get approval.

## Entries

### [g1-06] Can I use docker inside a SaFE authoring/dev pod, the way I would on a normal dev machine? What does it take?
Mark: doc | docs-site: covered
Source: Primus-SaFE@f785cf15: SaFE/docs/apis/workload.md:416,437-461; SaFE/common/pkg/workload/docker_in_pod.go:46-50; SaFE/apiserver/pkg/handlers/resources/workload.go:1275-1297; SaFE/job-manager/pkg/dispatcher/docker_in_pod.go:92-153,455-506; SaFE/job-manager/pkg/dispatcher/dispatcher_help.go:200-202; SaFE/webhooks/pkg/workload_webhook.go:2596-2598,2603-2608,2809-2815
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-docker-in-authoring/

Yes: create it with Docker in Pod on. The main container gets `DOCKER_HOST`, which the Docker CLI and SDKs read [doc]. How the endpoint is provided depends on the workspace:

- With external capacity: the node's per-pod Docker socket, mounted at `/var/run/docker.sock`; no grant. The pod sees and controls only the containers it starts, and they share its network and resource limits. It runs and pulls images but does not build them, and refuses privileged containers, user-defined networks and bind mounts of paths outside the pod's volumes [doc]. Pull, run and exec work, and a container started with `docker run --device /dev/kfd --device /dev/dri` sees exactly the pod's GPUs [measured]. An account that has never logged in to Primus-SaFE through SSO cannot create any workload on external capacity (400 'external workloads require a user account; log in via SSO once'); this is not about Docker: log in to the console once, then submit again [code].
- Without external capacity (non-CI/CD kinds; CI/CD is below): a privileged Docker daemon sidecar in the pod, at `unix:///var/run/dind/docker.sock`. It takes `workload/privileged` in the workspace (the workspace's workspace-admin, its important users, system-admin; default members get 403 'Docker in Pod runs a privileged Docker daemon in workspace {ws}; turning it on requires the workload/privileged grant in the workspace'). The sidecar the platform adds (non-CI/CD kinds) starts with a copy of all the main container's volume mounts, at the same paths, so those paths can be bind-mounted into containers [doc + code]. It needs Kubernetes 1.29 or later, otherwise the workload fails at dispatch [doc].

For the sidecar, the docs site says the platform sets no restriction on `docker build` or privileged containers [doc], but neither has been verified on a cluster, and nor has GPU use from its containers [unconfirmed: not run]. Without the grant: ask a workspace admin to create it, or to mark you as an important user (g1-08 in 03b).

#### No docs-site page
A Sandbox with egress control cannot use Docker in Pod. Another Sandbox also has to pass the cluster's `sandbox-pod-guardrails` admission policy, else it can be refused: with external capacity the policy's host path roots for the workspace namespace must include `/var/run/docker.sock`; without it the namespace must be listed under `privileged.namespaces` [doc].

### [g1-07] Where do I turn it on? Do I mount docker.sock myself? What about a dev box that already exists?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@f785cf15: Web/apps/safe/src/pages/Authoring/Components/AddDialog.vue:192-200,284,451; Web/apps/safe/src/components/Workload/DockerInPodField.vue:2-12,41-57; Web/apps/safe/src/utils/dockerInPod.ts:13-25; SaFE/apiserver/pkg/mcp/tools/tools_workload.go:152-157,277,644-653; SaFE/docs/apis/workload.md:446,454
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-docker-in-authoring/

Console: Create Authoring -> Advanced Options (collapsed by default) -> the "Docker in Pod" switch [doc]; it is not shown when editing [code]. The other create forms, such as PyTorchJob, have it too; no switch was found for Sandbox [code]. When greyed out it reads 'Only important users, workspace admins and system admins can turn this on in this workspace' [code]. API: `POST /api/v1/workloads` with `dockerInPod: true`; MCP `workload_create` with `docker_in_pod: true`, without privileged (an external workspace rejects privileged with 400) [doc + code].

You do not mount a socket yourself: the platform sets up the endpoint and `DOCKER_HOST`. A `DOCKER_HOST` set in the workload's `env` is kept, though (one from an asEnv Secret is not): the CLI then may not reach Docker in Pod, so remove it [doc]. With it on, the main container must not mount another volume at `/var/run/dind`, or at `/var/run/docker.sock` on external capacity [doc].

An existing workload cannot have it turned on in place (it cannot be changed after creation, and `workload_update` has no such field) [doc + code]. Save as Image, Stop, then open the form with Resume on its row in Workloads -> Authoring (or Clone), set the image to the one just saved, turn the switch on and submit; or create a new one. The Resume icon on the detail page has no form and keeps the old setting [doc + code]. An MCP `workload_resume` without `docker_in_pod` resumes with no Docker endpoint [code]. To check it: `docker version`, or without the CLI `curl --unix-socket "${DOCKER_HOST#unix://}" http://docker/version` [doc].

## Docker in CI/CD
Mark: doc | docs-site: covered
Source: Primus-SaFE@f785cf15: SaFE/docs/apis/workload.md:444,446-447,456,458; docs-site/docs/tasks/run-cicd-runners.md:138,150-151; Web/apps/safe/src/pages/CICD/Components/AddDialog.vue:565
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/run-cicd-runners/ https://amd-agi.github.io/Primus-SaFE/tasks/use-docker-in-authoring/

CI/CD needs it too: a runner scale set with `dockerInPod: true` gives each of its jobs an endpoint at `/var/run/docker.sock`; without it the jobs have no Docker [doc].

The console CI/CD form has the switch on; through the API, leaving it out means off. The grant is `workload/cicd-privileged`, which default members have. On external capacity the runner uses the node's socket (no `docker build`). Without external capacity it uses the Docker daemon of the runner template [doc + code].

#### No docs-site page
Through MCP, leaving it out also means off. An EphemeralRunner or UnifiedJob that names an AutoscalingRunnerSet and leaves it out takes that scale set's value. A stored AutoscalingRunnerSet, EphemeralRunner or UnifiedJob with no recorded value counts as on, a GithubRunner as off [doc + code].

## Docs vs code differences
- No difference is known.
