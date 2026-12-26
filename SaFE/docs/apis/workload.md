# Workload API

The Workload API is a core set of interfaces for managing workloads, enabling users to create, manage, monitor, and operate various types of computing tasks. These APIs support multiple workload types, including machine learning training jobs (PyTorchJob), deployed services (Deployment), stateful applications (StatefulSet), and development machines (Authoring).


## API List

### 1. Create Workload

Create a new workload.

**Endpoint**: `POST /api/v1/workloads`

**Authentication Required**: Yes

***PytorchJob Request Example***:
```json
{
  "displayName": "my-training-job",
  "description": "Training job description",
  "workspaceId": "cluster-workspace",
  "groupVersionKind": {
    "kind": "PyTorchJob",
    "version": "v1"
  },
  "resources": [{
    "cpu": "128",
    "gpu": "8",
    "memory": "1024Gi",
    "ephemeralStorage": "300Gi",
    "replica": 1
  },{
     "cpu": "128",
     "gpu": "8",
     "memory": "1024Gi",
     "ephemeralStorage": "300Gi",
     "replica": 31
  }],
  "images": ["harbor.example.com/ai/pytorch:2.0","harbor.example.com/ai/pytorch:2.0"],
  "entryPoints": ["cHl0aG9uIHRyYWluLnB5","cHl0aG9uIHRyYWluLnB5"],
  "priority": 0,
  "timeout": 3600,
  "pendingTimeout": 600,
  "maxRetry": 0,
  "env": {
    "NCCL_DEBUG": "INFO",
    "CUDA_VISIBLE_DEVICES": "0,1,2,3,4,5,6,7"
  },
  "specifiedNodes": [],
  "excludedNodes": [],
  "isSupervised": false,
  "ttlSecondsAfterFinished": 60,
  "customerLabels": {
    "key": "val"
  },
  "dependencies": ["my-pre-training-job"],
  "cronJobs": [
    {
      "schedule": "2025-09-30T16:04:00.000Z",
      "action": "start"
    }
  ],
  "secrets": [
    {
      "id": "test-secret-id1",
      "type": "image"
    }
  ],
  "isTolerateAll": false,
  "labels": {
    "team": "ml-platform"
  },
  "annotations": {
    "description": "Training job for model v2"
  },
  "preheat": true,
  "nodesAffinity": "required",
  "privileged": false,
  "dockerInPod": false,
  "useWorkspaceStorage": true, 
  "forceHostNetwork": false
}
```

***Deployment Request Example***:
```json
{
  "displayName": "my-infer-job",
  "description": "Infer job description",
  "workspaceId": "cluster-workspace",
  "groupVersionKind": {
    "kind": "Deployment",
    "version": "v1"
  },
  "images": ["harbor.example.com/ai/infer:1.0"],
  "entryPoints": ["cHl0aG9uIHRyYWluLnB5"],
  "resources": [{
    "cpu": "128",
    "gpu": "8",
    "memory": "256Gi", 
    "ephemeralStorage": "300Gi",
    "replica": 2
  }],
  "priority": 2,
  "env": {
    "NCCL_DEBUG": "INFO",
    "CUDA_VISIBLE_DEVICES": "0,1,2,3,4,5,6,7"
  },
  "liveness": {
    "path": "/health",
    "port": 8088,
    "initialDelaySeconds": 600,
    "periodSeconds": 3,
    "failureThreshold": 3
  },
  "readiness": {
    "path": "/health",
    "port": 8088,
    "initialDelaySeconds": 600,
    "periodSeconds": 3,
    "failureThreshold": 3
  },
  "service": {
    "protocol": "TCP",
    "port": 8080,
    "nodePort": 12345,
    "targetPort": 8088,
    "serviceType": "NodePort",
    "extends": {}
  },
  "secrets": [
    {
      "id": "test-secret-id1",
      "type": "image"
    }
  ]
}
```

***CICD (AutoscalingRunnerSet) Request Example***:

```json
{
  "displayName": "your-name",
  "groupVersionKind": {
    "kind": "AutoscalingRunnerSet",
    "version": "v1"
  },
  "resources": [{
    "replica": 1,
    "cpu": "1",
    "memory": "4Gi",
    "ephemeralStorage": "10Gi"
  }],
  "workspace": "your-workspace",
  "env": {
    "UNIFIED_JOB_ENABLE": "false",
    "GITHUB_CONFIG_URL": "https://github.com/OWNER/REPO",
    "RESOURCES": "{\"replica\":1,\"cpu\":\"4\",\"gpu\":\"0\",\"memory\":\"16Gi\",\"sharedMemory\":\"8Gi\",\"ephemeralStorage\":\"100Gi\"}",
    "IMAGE": "primussafe/buildah-runner:v2.329.0-3",
    "ENTRYPOINT": "L2FjdGlvbnMtcnVubmVyL3J1bi5zaA=="
  },
  "githubAuth": {
    "type": "pat",
    "token": "your-token"
  }
}
```

***TorchFT Request Example***:
```json
{
  "displayName": "my-torchFT-job",
  "description": "TorchFT job description",
  "workspaceId": "cluster-workspace",
  "groupVersionKind": {
    "kind": "TorchFT",
    "version": "v1"
  },
  "images": ["harbor.example.com/ai/torchft:2.0","harbor.example.com/ai/torchft:2.0"],
  "entryPoints": ["cHl0aG9uIHRyYWluLnB5","cHl0aG9uIHRyYWluLnB5"],
  "resources": [{
    "cpu": "2",
    "memory": "4Gi",
    "ephemeralStorage": "10Gi",
    "replica": 1
  },{
     "cpu": "128",
     "gpu": "8",
     "memory": "1024Gi",
     "ephemeralStorage": "300Gi",
     "replica": 6
  }],
  "priority": 0,
  "timeout": 3600,
  "maxRetry": 0,
  "env": {
     "NCCL_DEBUG": "INFO", 
     "REPLICA_COUNT": "6",
     "MAX_REPLICA_COUNT": "8",
     "MIN_REPLICA_COUNT": "4"
  },
  "specifiedNodes": [],
  "isSupervised": false,
  "ttlSecondsAfterFinished": 60,
  "customerLabels": {
    "key": "val"
  },
  "secrets": [
    {
      "id": "test-secret-id1",
      "type": "image"
    }
  ],
  "isTolerateAll": false,
  "labels": {
    "team": "ml-platform"
  },
  "annotations": {
    "description": "Training job for model v2"
  },
  "preheat": true
}
```

***RayJob Request Example***:
```json
{
    "displayName": "verl-sgalng-qwen3-8b",
    "groupVersionKind": {
        "kind": "RayJob",
        "version": "v1"
    },
    "resources": [
        {
            "cpu": "96",
            "gpu": "8",
            "memory": "2049Gi",
            "ephemeralStorage": "100Gi",
            "replica": 1
        },
        {
            "cpu": "96",
            "gpu": "8",
            "memory": "2049Gi",
            "ephemeralStorage": "100Gi",
            "replica": 1
        }
    ],
    "workspace": "my-workspace",
    "env": {
        "AINIC_DRIVER_VERSION": "1.117.5-a-56",
        "RAY_JOB_ENTRYPOINT": "bash my-train-job.sh"
    },
    "images": [
        "docker.io/sglang:202603021059",
        "docker.io/sglang:202603021059"
    ],
    "entryPoints": [
        "init-head.sh",
        "init-worker.sh"
    ],
    "excludedNodes": [
        "node-1"
    ]
}
```

***MonarchJob Request Example***:
```json
{
    "displayName": "my-monarch",
    "groupVersionKind": {
        "kind": "MonarchJob",
        "version": "v1"
    },
    "entryPoints": [ "ZWNobyAiU3RhcnRpbmcgdHJhaW5pbmcgJFBPRF9JUCIKcHl0aG9uIC9zaGFyZWRfbmZzL3dlaWxlaS9jbGllbnQucHkgXAogICAtLW1vZGVsLWNvbmZpZyBsbGFtYTNfZnRfOGIgXAogICAtLXRva2VuaXplci1wYXRoIC9zaGFyZWRfbmZzL3dlaWxlaS90b3JjaHRpdGFuL2Fzc2V0cy9oZi9MbGFtYS0zLjEtOEIvIFwKICAgLS1kYXRhc2V0LXBhdGggL3NoYXJlZF9uZnMvd2VpbGVpL3RvcmNodGl0YW4vdGVzdHMvYXNzZXRzL2M0X3Rlc3QgXAogICAtLXRyYWluaW5nLXN0ZXBzIDE1MDAgXAogICAtLXdhbmRiLXByb2plY3QgbW9uYXJjaC1kZW1vIFwKICAgLS13YW5kYi1ncm91cCBydW4gXAogICAtLXdhbmRiLXJ1bi1wcmVmaXggcnVu",""],
    "resources": [
        {
            "cpu": "2",
            "memory": "16Gi",
            "ephemeralStorage": "10Gi",
            "replica": 1
        },
        {
            "cpu": "160",
            "memory": "2000Gi",
            "gpu": "8",
            "ephemeralStorage": "1000Gi",
            "replica": 2
        }
    ],
    "priority": 2,
    "workspace": "my-workspace",
    "env": {
        "REPLICA_COUNT": "2",
        "PYTHONUNBUFFERED": "1",
        "TORCHINDUCTOR_DISABLE": "1",
        "NCCL_DEBUG": "INFO",
        "RUST_BACKTRACE": "1",
        "NCCL_IB_GID_INDEX": "1"
    }
}
```

**Notes for RayJob**:

RayJob uses two distinct entry point concepts:

| Concept | Location | Purpose |
|---------|----------|---------|
| **Training entry point** | `env.RAY_JOB_ENTRYPOINT` | The main training command that Ray executes (e.g. `bash my-train-job.sh`). This is the actual job entrypoint submitted to the Ray cluster. |
| **Node initialization** | `entryPoints[i]` | Startup commands/scripts for head and worker containers of ray-cluster. These run when each pod starts to initialize the environment (e.g. `init-head.sh`, `init-worker.sh`) before the Ray job is submitted. |

For RayJob workloads, the `resources`, `entryPoints`, and `images` arrays must have a one-to-one correspondence:

| Array Index | Role | Description |
|-------------|------|-------------|
| 0 | Head | The first element configures the Ray head node |
| 1 | Worker | The second element configures the first worker group |
| 2 | Worker | The third element configures the second worker group (optional) |

- Each index position across all three arrays (`resources[i]`, `entryPoints[i]`, `images[i]`) defines a single node role
- `entryPoints[i]` configures the **initialization** entry for that role (head or worker)
- **Required env**: `RAY_JOB_ENTRYPOINT` must be set to the main training command
- Currently supports **at most 2 worker groups** (i.e., array length <= 3)
- The `replica` field in `resources` specifies the number of pods for that role
- **Head node replica should be 1** (`resources[0].replica = 1`)

**Notes for TorchFT/MonarchJob**:

TorchFT is a fault-tolerant distributed training framework that supports elastic scaling of replica groups. The following environment variables are **required** for TorchFT workloads:

| Environment Variable | Type   | Required | Description |
|---------------------|--------|----------|-------------|
| `REPLICA_COUNT`     | string | Yes      | The initial number of replica groups to start with. Each group runs as an independent training process that can fail and recover independently. In the example above, `"6"` means 6 replica groups will be created initially. |
| `MAX_REPLICA_COUNT` | string | Yes      | The maximum number of replica groups allowed. The system can scale up to this number when resources are available. Must be >= `REPLICA_COUNT`. |
| `MIN_REPLICA_COUNT` | string | Yes      | The minimum number of replica groups required for the job to continue running. If the number of healthy groups falls below this threshold, the entire job will be marked as failed. Must be <= `REPLICA_COUNT`. |

***Key Concepts***:

1. ***Replica Group***: A replica group is a logical unit of computation. Each group can fail and restart independently without affecting other groups, enabling fault-tolerant training.

2. ***Elastic Scaling***: TorchFT supports dynamic scaling between `MAX_REPLICA_COUNT` and `MAX_REPLICA_COUNT`:
   - **Scale Up**: When resources become available, new groups can be added up to `MAX_REPLICA_COUNT`
   - **Scale Down**: When resources are needed elsewhere or groups fail, the job continues as long as at least `MAX_REPLICA_COUNT` groups are running

3. ***Resource Configuration***:
   - `resources[0]`: Resources for the **lighthouse** (coordinator) container - typically lightweight (1 replica)
   - `resources[1]`: Resources for each **worker** container - this is multiplied by `REPLICA_COUNT`
   - **Note**: If `specifiedNodes` is provided, `resources[1].replica` must equal the number of specified nodes


**Notes for CICD (`AutoscalingRunnerSet`)**: For runner image, Workload API create payload, proxy vs runner resources, GitHub auth (`githubAuth` vs legacy `GITHUB_PAT`), and multi-node unified jobs (`UNIFIED_JOB_ENABLE`, NFS), see **[SaFE CICD quickstart](./cicd-quickstart.md)**.

**Field Description**:

| Field                        | Type     | Required | Description                                                                                                                                                                                               |
|------------------------------|----------|----------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| displayName                  | string   | Yes      | Workload display name                                                                                                                                                                                     |
| description                  | string   | No       | Workload description                                                                                                                                                                                      |
| workspaceId                  | string   | Yes      | Workspace ID. The field `workspace` is accepted as well; `workspaceId` wins when both are set |
| groupVersionKind.kind        | string   | Yes      | Workload type: PyTorchJob/Deployment/StatefulSet/Authoring/AutoscalingRunnerSet/TorchFT/RayJob/MonarchJob/GithubRunner/Sandbox/DynamoDeployment/InferaDeployment. See "Workload Types" |
| groupVersionKind.version     | string   | Yes      | Version, usually v1                                                                                                                                                                                       |
| images                       | []string | No       | Image address. The length of the `images` array should match the length of the `resources` array to ensure that each resource has a corresponding image configuration.                                    |
| entryPoints                  | []string | No       | Startup command/script (Base64 encoded). The length of the `entryPoints` array should match the length of the `resources` array to ensure that each resource has a corresponding entryPoint configuration. |
| resources                    | []object | Yes      | Resource requirements, It may involve multiple resources, e.g., a PyTorchJob with master and worker roles.                                                                                                |
| resources[].cpu              | string   | Yes      | Number of CPU cores                                                                                                                                                                                       |
| resources[].gpu              | string   | No       | Number of GPU cards                                                                                                                                                                                       |
| resources[].memory           | string   | Yes      | Memory size, e.g. "256Gi"                                                                                                                                                                                 |
| resources[].ephemeralStorage | string   | No       | Ephemeral-storage for pod. default 50Gi                                                                                                                                                                   |
| resources[].ephemeralStorageLimit | string | No | Ephemeral-storage limit for pod, e.g. "100Gi". Default: equal to ephemeralStorage. Must not be smaller than ephemeralStorage; the pod is scheduled on ephemeralStorage and evicted by the kubelet when its usage passes this limit |
| resources[].replica          | int      | Yes      | Number of replicas. See below for special rules when `specifiedNodes` is provided.                                                                                                                        |
| priority                     | int      | No       | Priority (0-2), default 0                                                                                                                                                                                 |
| timeout                      | int      | No       | Timeout in seconds. Counted from the workload's startTime, the first time it is Running; the time before that, queued or starting its pods, does not count. An unset or 0 value is filled with the runtime limit of the workspace policy, and 0 means no timeout only when the policy sets no limit. A value above that limit requires the `workload/long-runtime` grant in the workspace. |
| pendingTimeout               | int      | No       | Maximum time in seconds the workload may wait to start: queued, or dispatched with its pods not running yet. 0 or unset disables it. Counted from the creation of the workload, or from its latest scheduled start time (`cronJobs` with action `start`) when that is later, until the workload starts. A workload that has not started when it is reached is stopped and removed, with the stop reason `pending_timeout`. Cannot be negative. |
| maxRetry                     | int      | No       | Maximum retry count, default 0                                                                                                                                                                            |
| env                          | object   | No       | Environment variable key-value pairs                                                                                                                                                                      |
| githubAuth                   | object   | No       | CICD (`AutoscalingRunnerSet`) only: GitHub credentials. `type`=`pat` with `token`, or `type`=`github_app` with `appId`, `installationId`, `privateKey`. Preferred over `GITHUB_PAT` in `env`.                |
| specifiedNodes               | []string | No       | List of nodes to run on                                                                                                                                                                                   |
| nodesAffinity                | string   | No       | How strictly scheduling follows `specifiedNodes` and `excludedNodes`: `required` (hard: must run on the listed nodes and must not run on the excluded nodes) or `preferred` (soft: prefer the listed nodes and avoid the excluded nodes, but may use others). If omitted and `specifiedNodes` is non-empty, defaults to `required`; `excludedNodes` alone is a hard constraint unless `preferred` is set. Ignored when both `specifiedNodes` and `excludedNodes` are empty. |
| excludedNodes                | []string | No       | List of nodes to avoid running on: a hard constraint, or a soft preference when `nodesAffinity` is `preferred`. Ignored when `specifiedNodes` is provided with `nodesAffinity` `required` (the default for `specifiedNodes`). |                                                                                                  
| isSupervised                 | bool     | No       | When enabled, it performs operations like hang detection                                                                                                                                                  |
| ttlSecondsAfterFinished      | int      | No       | The lifecycle of the workload after completion, in seconds. Default is 60                                                                                                                                 |
| customerLabels               | object   | No       | The workload will run on nodes with the user-specified labels                                                                                                                                             |
| liveness.path                | string   | No       | Liveness probe HTTP path. liveness is only for Deployment/StatefulSet                                                                                                                                     |
| liveness.port                | int      | No       | Liveness probe port                                                                                                                                                                                       |
| liveness.initialDelaySeconds | int      | No       | Liveness initial delay seconds, default 600                                                                                                                                                               |
| liveness.periodSeconds       | int      | No       | Liveness check period seconds, default 3                                                                                                                                                                  |
| liveness.failureThreshold    | int      | No       | Liveness failure threshold, default 3                                                                                                                                                                     |
| liveness.timeoutSeconds      | int      | No       | Liveness probe timeout in seconds. Kubernetes default of 1 when unset                                                                                                                                     |
| readiness.*                  | object   | No       | Readiness probe, only for Deployment/StatefulSet. Takes the same fields as `liveness`: `path`, `port`, `initialDelaySeconds`, `periodSeconds`, `failureThreshold`, `timeoutSeconds`                          |
| service.protocol             | string   | No       | Service protocol, e.g. TCP/UDP, default TCP                                                                                                                                                               |
| service.port                 | int      | No       | Service port for external access                                                                                                                                                                          |
| service.nodePort             | int      | No       | Service NodePort (for NodePort type)                                                                                                                                                                      |
| service.targetPort           | int      | No       | Target container port. On a hostNetwork workload it may not be a host port that SaFE's RayJob (GCS 6379, dashboard 8265, metrics) or Monarch (26600) workloads bind, unless the workload is of that kind |
| service.serviceType          | string   | No       | Service type, e.g. ClusterIP/NodePort                                                                                                                                                                     |
| service.extends              | object   | No       | Additional service fields (advanced)                                                                                                                                                                      |
| service.name                 | string   | No       | Kubernetes Service name. Defaults to the workload ID                                                                                                                                                      |
| service.extraSelectors       | object   | No       | Extra label selectors merged onto the default workload selector of the Service, e.g. to limit the endpoints of a multi-role workload to one role                                                         |
| dependencies                 | []string | No       | Dependent workload IDs that must complete first                                                                                                                                                           |
| cronJobs[].schedule          | string   | No       | Scheduled trigger time (RFC3339 Milli timestamp)                                                                                                                                                          |
| cronJobs[].action            | string   | No       | Action to perform, e.g. start                                                                                                                                                                             |
| secrets                      | []object | No       | Secrets automatically use all image secrets bound to the workspace.  You can also define your own Secret, such as a token used for CI/CD                                                                  |
| secrets[].id                 | string   | Yes      | Secret ID                                                                                                                                                                                                 |
| secrets[].type               | string   | No       | Secret type: image/ssh/general                                                                                                                                                                            |
| secrets[].asEnv              | bool     | No       | Also expose the keys of a `general` secret to every container as environment variables. Only keys that are valid environment variable names are exposed. Default false                                  |
| isTolerateAll                | bool     | No       | Whether to tolerate all node taints                                                                                                                                                                       |
| labels                       | object   | No       | User-defined labels (key-value pairs). Keys cannot start with "primus-safe"                                                                                                                               |
| annotations                  | object   | No       | User-defined annotations (key-value pairs). Keys cannot start with "primus-safe"                                                                                                                          |
| preheat                      | bool     | No       | Whether to preheat the workload to prepare image in advance                                                                                                                                               |
| workloadId                   | string   | NO       | If a workload ID is specified, use that ID directly instead of generating one from the display name. An ID recorded for a workload of another workspace, or for one the owner of the new workload may not read, is refused (409). For an `isolated-user`, an ID that any workload has had, deleted ones included, or that starts with such an ID and a hyphen, is refused (409), and so is every ID when the database is disabled (403). |
| userEntity.id                | string   | No       | The workload will be created using that specific user ID. This field is only accessible to administrators; for any other caller it is ignored.                                                           |
| userEntity.name              | string   | No       | The workload will be created using that specific user name. This field is only accessible to administrators; for any other caller it is ignored.                                                         |
| privileged                   | bool     | No       | Whether to run the workload in privileged mode. Creating one requires the `workload/privileged` grant in the workspace (the important-user role grants it to the important users of the workspace; workspace administrators and system administrators hold it as well).                                  |
| dockerInPod                  | bool     | No       | Whether the workload's pods get a Docker endpoint, exported to the main container as `DOCKER_HOST`. Default false. See [Docker in Pod](#docker-in-pod). It cannot be changed after creation. |
| useWorkspaceStorage          | bool     | No       | Whether to use the workspace storage for workload. Default true.                                                                                                                                          |
| workspaceStorageReadOnly     | bool     | No       | Whether to mount every workspace volume read-only, whatever its access mode. On external nodes the user directory is not mounted and shared paths are read-only. Cannot be changed after creation. Default false. |
| hostpath                     | []string | No       | Host paths to mount into the workload. Each must be the directory a `hostpath` volume of the workspace mounted into the workload's scope mounts (`hostPath`, joined with `subPath`), or a directory under it, but not, for a volume with `enableUserDir`, that directory itself or its `users` directories; it is mounted read-only when that volume is `ReadOnlyMany`. Any other host path, and any path that reaches a volume with `requiresPrivilegedGrant`, requires the `workload/privileged` grant in the workspace (the important-user role grants it to the important users of the workspace; workspace administrators and system administrators hold it as well). A Sandbox may name only declared paths, whatever its creator holds, and mounts them read-only, except the entries its annotation `primus-safe.workload.hostpath.readwrite` lists (a JSON array; accepted only with `useWorkspaceStorage` false and `workspaceStorageReadOnly` unset, with no entry inside another, for entries under a single writable `hostpath` volume of the workspace without `enableUserDir` or `subPath`, which no `hostpath` volume of another workspace of the cluster contains, and that contain the directory of no other `hostpath` volume of the cluster's workspaces and overlap the user directories of none). A request cannot set that annotation; the sandbox service sets it. |
| forceHostNetwork             | bool     | No       | Whether to use host network forcibly. Default logic relies on task size: it triggers only for multi-node tasks using full GPU allocation.                                                    |
| githubApp                    | object   | No       | CICD (`GithubRunner`) only: GitHub App with `appId`, `installationId` and `privateKey`. SaFE uses it to remove the runners of the workload from GitHub when the workload is deleted. See [Removing the runners of a GithubRunner](#removing-the-runners-of-a-githubrunner). |
| proxyAuth                    | object   | No       | CICD (`AutoscalingRunnerSet`/`GithubRunner`) only: egress proxy credential the runner registers through, with `username` and `password`. It is written to the runner's Secret and never to the workload env. |
| ownerId                      | string   | No       | ID of an owner workload this workload is bound to. The owner must exist and cannot be the workload itself; the workload is stopped when its owner ends                                                    |
| lowUtilizationExempt         | bool     | No       | Keep the workload out of the low-utilization policy of its workspace. Setting it requires the `workload/low-util-exempt` grant in the workspace (workspace administrators and system administrators hold it) |
| userDirMounts                | bool     | No       | Set to false to mount the hostpath volumes of an external workload whole, as when `external_execution.user_dir_mounts` is off. Only a system administrator may set it                                     |
| dynamoOptions                | object   | No       | `DynamoDeployment` only: backend framework, KV transfer backend, service roles and multi-node roles. See [dynamo-options-design.md](./dynamo-options-design.md)                                         |
| inferaOptions                | object   | No       | `InferaDeployment` only: same structure as `dynamoOptions`, with an additional `idleRoles` list. Applied at creation                                                                                     |

**Replica Rules when `specifiedNodes` is provided**:

| Kind | resources[0].replica | resources[1].replica |
|------|---------------------|---------------------|
| PyTorchJob | Fixed to `1` (master) | `len(specifiedNodes) - 1` (workers) |
| TorchFT | Fixed to `1` (lighthouse) | `len(specifiedNodes)` (workers) |
| RayJob | Fixed to `1` (head) | `len(specifiedNodes) - 1` (workers) |
| Other types | `len(specifiedNodes)` | N/A |

#### Removing the runners of a GithubRunner

A `GithubRunner` registers its runners with the registration token in `githubAuth`. With a GitHub App in `githubApp`, SaFE also removes them from GitHub when the workload is stopped or deleted. `githubApp` is accepted on create, on resume, and on update of a running workload.

- The App needs write access to `Administration` of the repository in `GITHUB_CONFIG_URL`, or to `Self-hosted runners` when it is an organization. Only `github.com` is supported.
- The credential is kept in a Secret of the control plane, which is not mounted in the runner pods, and is deleted with the workload. A resume takes `githubApp` from its body, as a create does.
- Create and update check that the fields are complete and that the private key can be read. They do not call GitHub.
- SaFE removes the offline and idle runners the workload registered, and retries for up to five minutes. The workload is then deleted whether or not they were removed. A registration carries the label `safe-workload-<uid>`, which tells the runners of the workload from others with the same name. A workload whose registrations were made without that label has its runners matched by pod name and the absence of the label.
- The runners keep the registration of the first dispatch, so `GITHUB_CONFIG_URL` of a `GithubRunner` cannot be changed after it. A resumed workload registers its runners again.
- Without a GitHub App, the runners stay listed on GitHub as offline until GitHub removes them.

#### Docker in Pod

`dockerInPod: true` gives the workload's pods a Docker endpoint. The main container gets `DOCKER_HOST`, which the Docker CLI and SDKs read, so they work without further setup. The platform adds the endpoint only: the image provides the Docker CLI or SDK it uses. Every workload kind accepts it.

| Workspace | Endpoint | Grant |
|-----------|----------|-------|
| With external capacity | The node's per-pod Docker socket, mounted at `/var/run/docker.sock`. The pod sees and controls only the containers it starts; they share the pod's network and resource limits. Privileged containers, user-defined networks and bind mounts of paths outside the pod's volumes are refused. The endpoint runs and pulls images; it does not build them (`docker build`, with or without BuildKit, is refused). | None |
| Without external capacity | A Docker daemon sidecar in the pod, reached at `unix:///var/run/dind/docker.sock`. The daemon mounts the main container's volumes at the same paths, so they can be bind-mounted into the containers it starts. | `workload/privileged` in the workspace (important users of the workspace, workspace administrators and system administrators). CI/CD kinds take `workload/cicd-privileged` instead. |

- A request that leaves `dockerInPod` out creates the workload with Docker in Pod off, whatever its kind: the jobs of an `AutoscalingRunnerSet` created without it have no Docker. A resume takes the value from its body as a create does; the GET response carries the value to send back.
- A workload stored without a value counts as on when it is an `AutoscalingRunnerSet`, `EphemeralRunner` or `UnifiedJob`, and as off when it is of any other kind, `GithubRunner` included.
- The Docker daemon sidecar is limited to the CPU, memory and ephemeral storage the main container is limited to, and adds nothing to what the pod requests. The pod's QoS class is `Burstable`, and its limits are the main container's plus the daemon's. Its socket belongs to group `123`, a supplemental group of the pod, so a main container that does not run as root reaches it.
- In a pod on the host network (`forceHostNetwork`, or a workload the platform places on it), the Docker daemon sidecar runs in the node's network namespace: its `docker0` bridge and its iptables rules are created on the node, and the daemons of several such pods on one node share them.
- Updating a workload that runs the Docker daemon sidecar takes `workload/privileged`, as creating it does.
- The Docker daemon sidecar is an init container with `restartPolicy: Always`, which takes Kubernetes 1.29 or later. A workload that gets the sidecar fails at dispatch on an older cluster, with a message that names the version.
- The Docker daemon sidecar carries the `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` env of the main container, in either case, and pulls images through that proxy. It takes them from the workload's `env`, and from the Secrets the workload exposes with `asEnv` for the names `env` does not set. An update of the workload's env updates them.
- A `DOCKER_HOST` the workload sets in `env` is kept. One that comes from a Secret exposed with `asEnv` is not: the container takes the `DOCKER_HOST` Docker in Pod sets in `env` first.
- The main container must not mount another volume at `/var/run/dind`, or at `/var/run/docker.sock` in a workspace with external capacity.
- A workload with Docker in Pod on cannot use a Secret named `dind-sock`, or `docker-sock` in a workspace with external capacity: the pod's volume of that name is the Docker endpoint.
- An `EphemeralRunner` or `UnifiedJob` that names an `AutoscalingRunnerSet` takes the value of that scale set. The value of an `AutoscalingRunnerSet` is for the jobs it starts; its own pod is left as it is.
- An `EphemeralRunner` or `UnifiedJob` created without a value whose scale set cannot be read is refused with an internal error, on which the create can be retried. One imported from an adopted cluster without a value, whose scale set is not resolved, is on.
- A CI/CD runner reaches its Docker endpoint at `/var/run/docker.sock` on both kinds of workspace.
- A `Sandbox` with egress control cannot use Docker in Pod.
- A `Sandbox` pod passes the cluster's `sandbox-pod-guardrails` admission policy when, in a workspace with external capacity, the policy's host path roots of the workspace namespace include `/var/run/docker.sock`, and, in a workspace without it, the namespace is listed under `privileged.namespaces`.
- A workload the sandbox control plane creates turns Docker in Pod on with the annotation `primus-safe.workload.docker.in.pod: "true"`. It may also carry `primus-safe.workload.docker.in.pod.authorized: "true"`, which a workspace without external capacity requires and which is admitted when the asserted user holds `workload/privileged` in the workspace. Neither annotation can be changed after creation. A workload of a CI/CD kind that the sandbox control plane creates is admitted when the asserted user holds `workload/privileged` in the workspace. An update the sandbox control plane makes to a workload of a CI/CD kind, or to one that carries the authorization annotation in a workspace without external capacity, is admitted while the asserted user holds the grant.

The endpoint can be checked from the main container. Both commands print the version of the Docker daemon behind it:

```bash
echo "$DOCKER_HOST"
# With the Docker CLI in the image
docker version
# Without it, through the Docker Engine API
curl --unix-socket "${DOCKER_HOST#unix://}" http://docker/version
```

**Response Example**:

```json
{
  "workloadId": "my-training-job-abc12"
}
```

**Field Description**:

| Field | Type | Description |
|-------|------|-------------|
| workloadId | string | Generated workload ID |

---

### 2. List Workloads

Get workload list with filtering and pagination support.

**Endpoint**: `GET /api/v1/workloads`

**Authentication Required**: Yes

**Query Parameters**:

| Parameter | Type | Required | Description                                                                                                                    |
|-----------|------|----------|--------------------------------------------------------------------------------------------------------------------------------|
| workspaceId | string | No | Filter by workspace ID                                                                                                         |
| clusterId | string | No | Filter by cluster ID                                                                                                           |
| userId | string | No | Filter by user ID                                                                                                              |
| userName | string | No | Filter by username (fuzzy match)                                                                                               |
| phase | string | No | Filter by status: Succeeded/Failed/Pending/Running/Stopped/Updating/NotReady (comma-separated)                                 |
| kind | string | No | Filter by type: Deployment/PyTorchJob/StatefulSet/Authoring/AutoscalingRunnerSet/GithubRunner/TorchFT/RayJob/MonarchJob/Sandbox/DynamoDeployment/InferaDeployment (comma-separated) |
| description | string | No | Filter by description (fuzzy match)                                                                                            |
| workloadId | string | No | Filter by workload ID (fuzzy match)                                                                                            |
| since | string | No | Start time, RFC3339 Milli format: 2006-01-02T15:04:05.000Z                                                                     |
| until | string | No | End time, similar to since                                                                                                     |
| offset | int | No | Pagination offset, default 0                                                                                                   |
| limit | int | No | Records per page, default 100                                                                                                  |
| sortBy | string | No | Sort field, default creationTime. The environment is no sort field |
| order | string | No | Sort order: desc/asc, default desc                                                                                             |
| scaleRunnerSet | string | No | Filter by Scale Runner Set ID. This is the ID of the CICD-created AutoscalingRunnerSet; lists all workloads associated with it |
| scaleRunnerId | string | No | Filter by Github Action Runner ID.                                                                                             |
| envKey | string | No | Filter by environment variable key. When provided without `envValue`, returns workloads that contain this env key. Applies to historical workloads stored in the database. |
| envValue | string | No | Filter by environment variable value (exact match). Only effective together with `envKey`; matches workloads whose `envKey` equals this value. The value of a credential, by the name of the variable or a password in a URL, is refused (400). |


**Response Example**:

```json
{
  "totalCount": 100,
  "items": [
    {
      "workloadId": "my-training-job-abc123",
      "displayName": "my-training-job",
      "description": "Training job description",
      "workspaceId": "cluster-workspace",
      "clusterId": "cluster-001",
      "userId": "user-001",
      "userName": "zhangsan",
      "phase": "Running",
      "priority": 0, 
      "maxRetry": 0,
      "resources": [{
        "cpu": "128",
        "gpu": "8",
        "memory": "256Gi",
        "ephemeralStorage": "256Gi",
        "sharedMemory": "64Gi",
        "replica": 1
      }],
      "groupVersionKind": {
        "kind": "PyTorchJob",
        "version": "v1"
      },
      "creationTime": "2025-01-15T10:30:00",
      "startTime": "2025-01-15T10:31:00",
      "endTime": "",
      "deletionTime": "",
      "duration": "1h30m45s",
      "queuePosition": 0,
      "dispatchCount": 1,
      "isTolerateAll": false,
      "timeout": 3600,
      "secondsUntilTimeout": 1800,
      "message": "",
      "avgGpuUsage": 22.13
    }
  ]
}
```
**Field Description**:

| Field                        | Type | Description                                                                              |
|------------------------------|-----|------------------------------------------------------------------------------------------|
| totalCount                   | int | Total number of workloads matching the query (not limited by pagination)                 |
| workloadId                   | string | Workload ID                                                                              |
| displayName                  | string | Workload display name                                                                    |
| description                  | string | Workload description                                                                     |
| workspaceId                  | string | Workspace the workload belongs to                                                        |
| clusterId                    | string | Cluster the workload belongs to                                                          |
| userId                       | string | ID of the user who submitted the workload                                                |
| userName                     | string | Username of the submitter                                                                |
| phase                        | string | Status: Pending/Running/Succeeded/Failed/Stopped/Updating/NotReady. See "Workload Status" |
| message                      | string | Pending reason (shown when applicable), the wait of a dispatched workload no node has taken yet (NotReady), or the failure reason (Failed) |
| priority                     | int | Scheduling priority (0-2), default 0                                                     |
| maxRetry                     | int | Failure retry limit. default 0                                                           |
| creationTime                 | string | Creation time (RFC3339), e.g. "2025-01-15T10:30:00"                                      |
| startTime                    | string | Start time (RFC3339): the first time the workload is Running. Empty until then; see [Timeout and Pending Timeout](#timeout-and-pending-timeout) |
| endTime                      | string | End time (RFC3339), empty if not finished                                                |
| deletionTime                 | string | Deletion time (RFC3339), empty if not deleted                                            |
| duration                     | string | Human-readable duration from start to end (or now), e.g. "1h30m45s"                      |
| secondsUntilTimeout          | int | Seconds until timeout, counted from the start time; -1 if a timeout is set but the workload has not started; 0 when no timeout is set or the workload has ended |
| queuePosition                | int | Queue position when workload is pending                                                  |
| dispatchCount                | int | Number of dispatch attempts                                                              |
| isTolerateAll                | bool | Whether to tolerate all node taints                                                      |
| groupVersionKind.kind        | string | Workload type: PyTorchJob/Deployment/StatefulSet/Authoring/AutoscalingRunnerSet/TorchFT  |
| groupVersionKind.version     | string | API version (usually v1)                                                                 |
| timeout                      | int | Timeout seconds (0 means no timeout). Counted from the start of the workload                |
| pendingTimeout               | int | Maximum time to start in seconds. Only returned until the workload starts, when a pending timeout is set |
| workloadUid                  | string | Workload UID                                                                             |
| avgGpuUsage                  | float | Average GPU usage in the last 3 hours; -1 if unavailable                                 |
| scaleRunnerSet               | string | Associated Scale Runner Set ID for CI/CD workloads (if any)                              |
| scaleRunnerId                | string | Associated Github Action Runner ID for CI/CD workloads (if any)                          |
| resources[].cpu              | string | CPU cores, e.g. "128"                                                                    |
| resources[].gpu              | string | GPU cards, e.g. "8"                                                                      |
| resources[].memory           | string | Memory size, e.g. "256Gi"                                                                |
| resources[].ephemeralStorage | string | Ephemeral storage size, e.g. "256Gi"                                                     |
| resources[].ephemeralStorageLimit | string | Ephemeral storage limit, when larger than ephemeralStorage |
| resources[].sharedMemory     | string | Shared memory size, e.g. "64Gi"                                                          |
| resources[].replica          | int | Replica count                                                                            |

---

### 3. Get Workload Details

Get detailed information about a specific workload.

**Endpoint**: `GET /api/v1/workloads/{WorkloadId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Response Example**:

```json
{
  "workloadId": "my-training-job-abc123",
  "displayName": "my-training-job",
  "description": "Training job description",
  "workspaceId": "cluster-workspace",
  "clusterId": "cluster-001",
  "userId": "user-001",
  "userName": "zhangsan",
  "phase": "Running",
  "priority": 0,
  "resources": [{
    "cpu": "128",
    "gpu": "8",
    "memory": "256Gi",
    "replica": 1
  }],
  "images": ["harbor.example.com/ai/pytorch:2.0"],
  "entryPoints": ["python train.py"],
  "isSupervised": false,
  "maxRetry": 0,
  "timeout": 3600,
  "ttlSecondsAfterFinished": 60,
  "groupVersionKind": {
    "kind": "PyTorchJob",
    "version": "v1"
  },
  "creationTime": "2025-01-15T10:30:00",
  "startTime": "2025-01-15T10:31:00",
  "endTime": "",
  "duration": "1h30m45s",
  "secondsUntilTimeout": 1800,
  "env": {
    "NCCL_DEBUG": "INFO"
  },
  "conditions": [
    {
      "type": "AdminDispatched",
      "status": "True",
      "lastTransitionTime": "2025-01-15T10:31:00.000Z",
      "reason": "Dispatch0",
      "message": "workload dispatched"
    }
  ],
  "pods": [
    {
      "podId": "my-training-job-abc123-worker-0",
      "phase": "Running",
      "adminNodeName": "node-001",
      "sshCommand": "ssh user-001.my-training-job-abc123-worker-0.cluster-workspace@10.0.0.1"
    }
  ],
  "nodes": [["node-001"]],
  "ranks": [["0"]],
  "nodesHistory": [
    {
      "dispatchCount": 2,
      "phase": "Failed",
      "startTime": "2025-01-14T08:00:00",
      "endTime": "2025-01-14T09:10:00",
      "nodes": [["node-007"], ["node-008"]],
      "ranks": [["0"], ["0"]]
    }
  ],
  "customerLabels": {},
  "specifiedNodes": [],
  "excludedNodes": [],
  "cronJobs": [
    {
      "schedule": "2025-10-26T10:41:00.000Z",
      "action": "start"
    }
  ],
  "secrets": [
    {
      "id": "test-secret-id1",
      "type": "image"
    }, {
      "id": "test-secret-id2",
      "type": "general"
    }
  ],
  "workloadUid": "a8e357ad-f73d-43ac-99fe-118886d5e193",
  "nodesAffinity": "required",
  "privileged": false,
  "dockerInPod": false,
  "useWorkspaceStorage": true,
  "forceHostNetwork": false,
  "hostpath": ["/shared_nfs/team-a"]
}
```

**Field Description**:

Only fields not already covered by "List Workloads" are listed below. Other fields share the same meaning as in the list response.

| Field                           | Type       | Description                                                                                                                             |
|---------------------------------|------------|-----------------------------------------------------------------------------------------------------------------------------------------|
| images                          | []string   | Image address used by the workload                                                                                                      |
| entryPoints                     | []string   | Startup command/script (in base64 encoding)                                                                                             |
| isSupervised                    | bool       | When enabled, it performs operations like hang detection                                                                                |
| ttlSecondsAfterFinished         | int        | The lifecycle after completion, in seconds, default 60.                                                                                 |
| env                             | object     | Environment variables key-value pairs. A credential value is returned as `******` to a caller who is neither the owner of the workload nor a system administrator |
| conditions[].type               | string     | Condition type: AdminScheduling/AdminScheduled/AdminDispatched/K8sPending/K8sSucceeded/K8sFailed/K8sNotReady/K8sRunning/K8sUpdating/K8sDeleted/AdminFailover/AdminFailed/AdminStopped/AdminLowUtilization/RuntimeExtended/LowUtilizationExempt |
| conditions[].status             | string     | Condition status: True/False/Unknown                                                                                                    |
| conditions[].lastTransitionTime | string     | Last transition time of the condition                                                                                                   |
| conditions[].reason             | string     | Reason of the condition; for most conditions it names the dispatch count, e.g. `run_1_times`                                           |
| conditions[].message            | string     | Human-readable message for the condition. For `AdminStopped` it states why the workload was stopped, e.g. a timeout or a pending timeout |
| pods[].podId                    | string     | Pod ID of a workload pod                                                                                                                |
| pods[].podUid                   | string     | UID of the pod. A pod of the same name created later has another                                                                        |
| pods[].resourceId               | int        | Index of the `resources` entry the pod is bound to; below 0 when it belongs to none                                                    |
| pods[].phase                    | string     | Pod phase, e.g. Pending/Running/Succeeded/Failed                                                                                        |
| pods[].adminNodeName            | string     | The Admin Node name where the pod is scheduled on                                                                                       |
| pods[].sshCommand               | string     | SSH command for direct login into the container                                                                                         |
| pods[].startTime                | string     | Pod start time                                                                                                                          |
| pods[].endTime                  | string     | Pod end time                                                                                                                            |
| pods[].hostIP                   | string     | The node IP address where the Pod is running                                                                                            |
| pods[].podIP                    | string     | The pod IP address where the Pod is running                                                                                             |
| pods[].rank                     | string     | The rank of pod, only for pytorch-job                                                                                                   |
| pods[].failedMessage            | string     | Why the pod failed, when it did; may be empty                                                                                           |
| pods[].groupId                  | int        | The group id of pod. TorchFT: 0 lighthouse, above 0 worker. MonarchJob: -1 client, 0 or above mesh                                                                                               
| pods[].containers[].name        | string     | Container name                                                                                                                          |
| pods[].containers[].reason      | string     | Why the container last terminated, as the kubelet named it: OOMKilled/Error/ContainerCannotRun/DeadlineExceeded/Completed             |
| pods[].containers[].message     | string     | Message regarding the last termination of the container                                                                                 |
| pods[].containers[].exitCode    | int32      | Exit status from the last termination of the container                                                                                  |
| nodes                           | [][]string | The node used for each workload execution, e.g. [["node-001"]]                                                                          |
| ranks                           | [][]string | The rank is only valid for the PyTorch job and corresponds one-to-one with the nodes listed above, e.g. [["0"]]                         |
| nodesHistory                    | []object   | Nodes used by earlier runs of this workload id, archived when a resume reused the id. Oldest run first, up to the last 10 runs          |
| nodesHistory[].dispatchCount    | int        | Number of dispatch attempts of that run                                                                                                 |
| nodesHistory[].phase            | string     | Phase that run ended in                                                                                                                 |
| nodesHistory[].startTime        | string     | Start time of that run (RFC3339)                                                                                                        |
| nodesHistory[].endTime          | string     | End time of that run (RFC3339)                                                                                                          |
| nodesHistory[].nodes            | [][]string | The node used for each dispatch of that run, e.g. [["node-007"]]                                                                        |
| nodesHistory[].ranks            | [][]string | The rank corresponding to each node of that run                                                                                          |
| customerLabels                  | object     | Custom labels associated with the workload                                                                                              |
| specifiedNodes                  | []string   | The nodes explicitly specified to run on                                                                                                |
| nodesAffinity                   | string     | Node affinity mode for `specifiedNodes` and `excludedNodes`: `required`, `preferred`, or empty when not applicable. Same semantics as create request.       |
| liveness                        | object     | Refer to the CreateWorkload parameter                                                                                                   |
| readiness                       | object     | Refer to the CreateWorkload parameter                                                                                                   |
| service                         | object     | Refer to the CreateWorkload parameter                                                                                                   |
| dependencies                    | object     | Refer to the CreateWorkload parameter                                                                                                   |
| cronJobs                        | object     | Refer to the CreateWorkload parameter                                                                                                   |
| secrets                         | object     | Refer to the CreateWorkload parameter                                                                                                   |
| workloadUid                     | string     | UID of the workload                                                                                                                     |
| privileged                      | bool       | Whether to run the workload in privileged mode.                                                                                         |
| dockerInPod                     | bool       | Whether the workload's pods get a Docker endpoint.                                                                                      |
| useWorkspaceStorage             | bool       | Whether to use the workspace storage for workload. Default true.                                                                        |
| lowUtilizationExempt            | bool       | Whether the workload is kept out of the low-utilization policy of its workspace                                                         |
| forceHostNetwork                | bool       | Whether to use the Host Network  forcibly                                                                                                       |
| hostpath                        | []string   | Extra host paths mounted into the workload (`spec.hostpath`); omitted when there are none. Refer to the CreateWorkload parameter       |

> Other fields not listed here are identical to those in the "List Workloads" Field Description.

---

### 4. Update Workload

Partially update workload configuration. The workload must still exist as a live resource; a workload that has been removed can no longer be edited.

**Endpoint**: `PATCH /api/v1/workloads/{WorkloadId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Request Parameters**:

***Example 1: General Workload Update***

```json
{
   "resources": [{
      "cpu": "128",
      "gpu": "8",
      "memory": "1024Gi",
      "ephemeralStorage": "300Gi",
      "sharedMemory": "64Gi",
      "replica": 1
   },{
      "cpu": "128",
      "gpu": "8",
      "memory": "1024Gi",
      "ephemeralStorage": "300Gi",
      "sharedMemory": "64Gi",
      "replica": 31
   }],
  "images": ["harbor.example.com/ai/pytorch:2.1","harbor.example.com/ai/pytorch:2.1"],
  "entryPoints": ["YmFzaCBydW4uc2gK","YmFzaCBydW4uc2gK"],
  "priority": 1,
  "description": "New description",
  "timeout": 7200,
  "maxRetry": 3,
  "env": {
    "NEW_VAR": "value",
    "EXISTING_VAR": "keep_this_value"
  },
  "cronJobs": [
    {
      "schedule": "2025-09-30T16:04:00.000Z",
      "action": "start"
    }
  ], 
  "service": {
    "protocol": "TCP",
    "port": 8080,
    "nodePort": 12345,
    "targetPort": 8088,
    "serviceType": "NodePort",
    "extends": {}
  }
}
```

***Example 2: Change the pending timeout of a pending workload***

```json
{
  "pendingTimeout": 1800
}
```

***Example 3: CICD Workload - Update GitHub PAT***

```json
{
  "env": {
    "ENTRYPOINT": "ZXhlYyAvaG9tZS9ydW5uZXIvYWN0aW9ucy1ydW5uZXIvcnVuLnNo",
    "IMAGE": "primussafe/buildah-runner:v2.329.0-3",
    "RESOURCES": "{\"replica\":1,\"cpu\":\"2\",\"gpu\":\"0\",\"memory\":\"8Gi\",\"sharedMemory\":\"4Gi\",\"ephemeralStorage\":\"100Gi\"}",
    "UNIFIED_JOB_ENABLE": "false",
    "GITHUB_CONFIG_URL": "https://github.com/AMD-AGI/Primus-SaFE",
    "GITHUB_PAT": "your token"
  }
}
```

**Important Notes**:

1. **Full Field Update Required**: When updating object or array fields (such as `env`, `cronJobs`, `service`), you must provide the **complete** updated value for that field, not just the changed parts. The system will replace the entire field with your provided value.
   - Example: If updating `env`, include all environment variables you want to keep, not just new/changed ones
   - Example: If updating `cronJobs`, include all cron jobs you want, not just new ones

2. **Updating CICD GitHub PAT**: For CICD (AutoscalingRunnerSet) workloads, to update GitHub credentials:
   - **Preferred**: send `githubAuth` on `PATCH` with the new PAT or GitHub App fields. The server creates a new Kubernetes secret, updates the workload annotation, and deletes the old secret when appropriate.
   - **Alternative**: include `GITHUB_PAT` with the new token inside the **full** `env` object you are patching (same rules as any full-field `env` update).

**Field Description**: All fields are optional; only provided fields will be updated

| Field               | Type      | Required | Description                                                      |
|---------------------|-----------|----|------------------------------------------------------------------|
| priority            | int       | No | Scheduling priority (0-2); unchanged if omitted                  |
| resources           | []obeject | No | A complete list of resources requirements for a workload.        |
| images              | []string  | No | Image address             |
| entryPoints         | []string  | No | Startup command/script (Base64 encoded)                          |
| description         | string    | No | Workload description                                             |
| timeout             | int       | No | Timeout in seconds. Allowed on a running workload, still counted from the workload's startTime for all replicas at once. A value already reached stops the workload at once. A value above the runtime limit of the workspace policy, or 0 when the policy sets a limit, requires the `workload/long-runtime` grant in the workspace. The pods carry the timeout in the annotation `autopilot.amd.com/timeout-seconds`, which is rewritten when it changes. |
| pendingTimeout      | int       | No | Maximum time to start in seconds; 0 disables it. Can be changed only before the workload starts, and cannot be negative. Sending the value the workload already has is accepted in any phase |
| maxRetry            | int       | No | Failure retry limit                                              |
| env                 | object    | No | Environment variable key-value pairs. A credential value sent back as `******` keeps the stored value |
| githubAuth          | object    | No | CICD (`AutoscalingRunnerSet`) only: new PAT (`type`/`token`) or GitHub App credentials; preferred over embedding `GITHUB_PAT` in `env` when rotating tokens |
| githubApp           | object    | No | CICD (`GithubRunner`) only: sets or replaces the GitHub App that removes the runners from GitHub when the workload is deleted. The runner pods are not restarted |
| proxyAuth           | object    | No | CICD only: new egress proxy credential (`username`/`password`) for the runner |
| lowUtilizationExempt | bool     | No | Set or clear the exemption of the workload from the low-utilization policy of its workspace. A change requires the `workload/low-util-exempt` grant in the workspace |
| cronJobs[].schedule | string    | No | Scheduled trigger time (RFC3339), e.g. "2025-09-30T16:04:00.000Z" |
| cronJobs[].action   | string    | No | Action to perform, e.g. "start"                                  |
| service.name        | string    | No | Kubernetes Service name                                          |
| service.extraSelectors | object | No | Extra label selectors merged onto the default workload selector  |
| service.protocol    | string    | No | Service protocol, e.g. TCP/UDP, default TCP                      |
| service.port        | int       | No | Service port for external access                                 |
| service.nodePort    | int       | No | Service NodePort (for NodePort type)                             |
| service.targetPort  | int       | No | Target container port; a change on a hostNetwork workload is checked against the same reserved host ports as on creation |
| service.serviceType | string    | No | Service type, e.g. ClusterIP/NodePort                            |

**Response**: 200 OK with no response body

---

### 5. Delete Workload

Delete a specific workload.

**Endpoint**: `DELETE /api/v1/workloads/{WorkloadId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Response**: 200 OK with no response body

---

### 6. Stop Workload

Stop a running workload.

**Endpoint**: `POST /api/v1/workloads/{WorkloadId}/stop`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Response**: 200 OK with no response body

---

### 7. Batch Delete Workloads

Delete multiple workloads in batch.

**Endpoint**: `POST /api/v1/workloads/delete`

**Authentication Required**: Yes

**Request Parameters**:

```json
{
  "workloadIds": [
    "workload-001",
    "workload-002",
    "workload-003"
  ]
}
```

**Response**: 200 OK with no response body

---

### 8. Batch Stop Workloads

Stop multiple workloads in batch.

**Endpoint**: `POST /api/v1/workloads/stop`

**Authentication Required**: Yes

**Request Parameters**:

```json
{
  "workloadIds": [
    "workload-001",
    "workload-002"
  ]
}
```

**Response**: 200 OK with no response body

---

### 9. Get Workload Pod Logs

Get logs from a specific pod of the workload.

**Endpoint**: `GET /api/v1/workloads/{WorkloadId}/pods/{PodId}/logs`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |
| PodId | Pod ID |

**Query Parameters**:

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| tailLines | int | No | Return last N lines of logs, default 1000 |
| container | string | No | Container name, default main container |
| sinceSeconds | int | No | Return logs from last N seconds |

**Response Example**:

```json
{
  "workloadId": "my-training-job-abc123",
  "podId": "my-training-job-abc123-worker-0",
  "namespace": "cluster-workspace",
  "logs": [
    "2025-01-15 10:31:00 INFO Starting training...",
    "2025-01-15 10:31:05 INFO Epoch 1/100",
    "2025-01-15 10:32:00 INFO Loss: 0.5432"
  ]
}
```

---

### 10. Get Workload Pod Containers

Get container list and available shells for a workload pod.

**Endpoint**: `GET /api/v1/workloads/{WorkloadId}/pods/{PodId}/containers`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |
| PodId | Pod ID |

**Response Example**:

```json
{
  "containers": [
    {
      "name": "pytorch"
    },
    {
      "name": "sidecar"
    }
  ],
  "shells": ["bash", "sh", "zsh"]
}
```
**Field Description**:

| Field | Type | Description |
|-------|------|-------------|
| containers[].name | string | Container name in the Pod |
| shells | []string | Supported interactive shells for exec |

---

### 11. Get Workload Service

Get Service information associated with the workload.

**Endpoint**: `GET /api/v1/workloads/{WorkloadId}/service`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Response Example**:

```json
{
    "port": {
        "protocol": "TCP",
        "port": 8080,
        "targetPort": 8080,
        "nodePort": 12345
    },
    "externalDomain": "http://tas.primus-safe.amd.com/safe-cluster/safe-cluster-dev/test-infer-htmqc",
    "internalDomain": "test-infer-htmqc.safe-cluster-dev.svc.cluster.local:8080",
    "clusterIp": "10.254.205.115",
    "type": "ClusterIP"
}
```

**Field Description**:

| Field | Type | Description |
|-------|------|-------------|
| port | object | Kubernetes Service port info (protocol, port, targetPort). |
| externalDomain | string | Public URL via Higress when enabled and system host is set; empty otherwise. |
| internalDomain | string | In-cluster DNS address of the Service with port (service.namespace.svc.cluster.local:port). |
| clusterIp | string | ClusterIP assigned to the Service; empty for headless/None. |
| type | string | Service type: ClusterIP, NodePort. |

Port fields:
| Field | Type | Description |
|-------|------|-------------|
| protocol | string | Protocol of the service port (e.g., TCP/UDP). |
| port | integer | Service port exposed by the Service. |
| targetPort | integer | Container port targeted by the Service. |
| nodePort | integer | Node port allocated when Service type is NodePort; 0 or omitted otherwise. |

---

### 12. Resume Workload

Create a workload again under the ID of an existing one. The owner of the original workload is kept.

**Endpoint**: `POST /api/v1/workloads/{WorkloadId}/resume`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | ID of the workload to resume |

**Request Parameters**: The same body as "Create Workload". The workload is created with the given `WorkloadId`, and with the user ID and name of the original workload. A caller who cannot see the credentials of the original workload sends the `******` placeholders it read, and the stored values are kept.

**Response**: The same as "Create Workload": the ID of the workload.

The nodes used by the earlier run are archived and returned in `nodesHistory` of "Get Workload Details". The API requires the database to be enabled.

---

### 13. Get Workload Pending Reason

Explain why a workload is Pending, or why a Deployment/StatefulSet/AutoscalingRunnerSet is NotReady.

**Endpoint**: `GET /api/v1/workloads/{WorkloadId}/pending-reason`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| WorkloadId | Workload ID |

**Response Example**:

```json
{
  "reason": "In queue - insufficient resources, no gpu available"
}
```

**Field Description**:

| Field | Type | Description |
|-------|------|-------------|
| reason | string | One sentence stating the core cause of the wait. Empty when the workload is in any other phase, or no longer exists |
| detail | string | Further lines about the wait, one fact per line. Omitted when there are none |

---

## Workload Status

| Status | Description                                                     |
|--------|-----------------------------------------------------------------|
| Pending | Waiting for scheduling. A workload that waits longer than its `pendingTimeout` is stopped and removed |
| Running | Currently running                                               |
| Succeeded | Completed successfully                                          |
| Failed | Execution failed                                                |
| Stopped | Stopped by a user, or by the platform: timeout, pending timeout, low utilization, or the end of its owner. The message of the `AdminStopped` condition states the reason |
| Updating | Being updated, only for Deployment/StatefulSet                                                 |
| NotReady | not ready, only for Deployment/StatefulSet/GithubRunner/Sandbox/AutoscalingRunnerSet/MonarchJob. A workload that has not been Running yet is still waiting to start, so its `pendingTimeout` applies |


## Workload Types

| Type                 | Description                           | Use Case |
|----------------------|---------------------------------------|----------|
| PyTorchJob           | PyTorch distributed training          | Deep learning training |
| Deployment           | K8s stateless deployment              | Inference service |
| StatefulSet          | K8s stateful deployment               | Stateful service |
| Authoring            | Development environment               | Interactive development |
| AutoscalingRunnerSet | GitHub Actions autoscaling runner set | CI/CD runners |
| TorchFT              | Fault-tolerant distributed training   | Deep learning training |
| RayJob               | Ray cluster job                       | Distributed training |
| MonarchJob           | Monarch distributed job               | Deep learning training |
| GithubRunner         | Persistent self-hosted GitHub Actions runner (StatefulSet) | CI/CD runners |
| DynamoDeployment     | Dynamo inference deployment, see `dynamoOptions` | Inference service |
| InferaDeployment     | Infera inference deployment, see `inferaOptions` | Inference service |
| Sandbox              | Agent sandbox                         | Agent execution |

## Timeout and Pending Timeout

A workload has two time limits, both in seconds. `pendingTimeout` bounds the wait before the workload starts, and `timeout` bounds the time after it. The workload starts when its `startTime` is written. From then on only `timeout` applies.

```text
 create                 dispatch               startTime                          end
   |----------------------|----------------------|---------------------------------|
   |        queued        |   pods are starting  |             running             |
   |<------------- pendingTimeout -------------->|<----------- timeout ----------->|
```

With a scheduled start (`cronJobs` with action `start`), `pendingTimeout` is counted from the scheduled start time instead of the creation.

|                  | `pendingTimeout` | `timeout` |
|------------------|------------------|-----------|
| Bounds           | The wait to start: the time in the queue, and the time after the dispatch while the pods are not running yet (placement on a node, image pull, container start) | The time from the start of the workload |
| Counted from     | The creation of the workload, or its latest scheduled start time when that is later | `startTime` |
| Counted until    | `startTime` is written | The workload ends |
| Unset or 0       | No limit | Filled with the runtime limit of the workspace policy. No timeout only when the policy sets no limit |
| When reached     | The workload is stopped and removed. Stop reason `pending_timeout`, `AdminStopped` message `the workload has been pending longer than its pending timeout` | The workload is stopped and removed. Stop reason `timeout`, `AdminStopped` message `the workload has timed out` |
| Change (`PATCH`) | Until the workload starts | Before or after the start. The new value is still counted from `startTime`, and a value already reached stops the workload at once |
| In the response  | `pendingTimeout`, until the workload starts | `timeout` and `secondsUntilTimeout`, which is -1 until the workload starts |

**When a workload starts.** `startTime` is written the first time the workload is `Running`, or `Updating` for a Deployment or StatefulSet. A workload whose object finishes or fails before it was seen running gets its `startTime` at that moment. A workload that is stopped before it starts has no `startTime`.

| Type | Running when |
|------|--------------|
| PyTorchJob, Authoring | The PyTorchJob reports its `Running` condition |
| TorchFT | The lighthouse and every worker group report their `Running` condition |
| RayJob | The RayJob reports job status `RUNNING` and deployment status `Running` |
| MonarchJob | A pod of its client Job is Ready. On a cluster whose Jobs do not report `status.ready`: a pod of the Job is active |
| Deployment | The Deployment is `Available` |
| StatefulSet, GithubRunner | Every replica is ready |
| DynamoDeployment | The deployment reports state `successful` |
| InferaDeployment | The deployment reports state `ready` |
| Sandbox | The Sandbox is `Ready` |
| AutoscalingRunnerSet | The listener pod is running |

**Retries.** `startTime` is written once. A workload that is retried (`maxRetry`) is queued and dispatched again with the same `startTime`: that time counts toward `timeout`, and `pendingTimeout` no longer applies.

**Example.** A workload with `pendingTimeout` 600 and `timeout` 3600 is created at 10:00:00, dispatched at 10:03:00 and `Running` at 10:05:00. It started within its pending timeout, which would have been reached at 10:10:00. Its `startTime` is 10:05:00, and it is stopped at 11:05:00 if it still runs.

## Notes

1. **EntryPoint Encoding**: `entryPoint` field must be Base64 encoded
2. **Node Specification**: When `specifiedNodes` is set, `replica` will be automatically set to the number of nodes. Use `nodesAffinity` (`required` / `preferred`) to control whether those nodes, and any `excludedNodes`, are a hard or soft constraint; if omitted with non-empty `specifiedNodes`, the API defaults to `required`.
3. **Resource Units**: CPU is in cores, memory format like "256Gi"
4. **Priority**: 0 is low, 1 is med, 2 is high (requires appropriate permissions)
5. **Timeout Setting**: `timeout` bounds the time from the start of the workload; the time before that, queued or starting its pods, does not count. An unset or 0 timeout is filled with the runtime limit of the workspace policy, and means no timeout only when the policy sets none. It can be changed on a running workload; see the update API and [Timeout and Pending Timeout](#timeout-and-pending-timeout).
6. **Secrets**: User-defined secrets: image-type secrets are added to k8s imagePullSecrets, and default-type secrets are mounted under /etc/secrets/{secret.id}.
7. **Pending Timeout**: `pendingTimeout` bounds the wait before the workload starts, queued or dispatched with its pods not running yet; 0 or unset disables it. A workload that has not started when it is reached is stopped and removed, and its `AdminStopped` condition states that it was pending longer than its pending timeout. A workload still in the queue has no pod, so no pod event is written. It can be changed only before the workload starts. See [Timeout and Pending Timeout](#timeout-and-pending-timeout).
8. **Clone**: There is no clone endpoint. The Web Console's Clone opens the Create form pre-filled with the configuration of the original workload; submitting it is an ordinary Create Workload request (`POST /api/v1/workloads`).
