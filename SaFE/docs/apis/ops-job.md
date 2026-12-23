# OpsJob API

## Overview

OpsJob(operations job) performs specific administrative tasks in the system. Common examples include addon installation, node preflight checks, image saves, and system reboots. These jobs automate routine maintenance and operational procedures across the infrastructure.

## API List

### 1. Create OpsJob

**Endpoint**: `POST /api/v1/opsjobs`

**Authentication Required**: Yes

**Request Example (addon)**:
```json
{
  "name": "addon-upgrade",
  "type": "addon",
  "inputs": [
    { "name": "addon.template", "value": "disable-os-upgrade" },
    { "name": "workspace", "value": "prod-cluster-ai-team" }
  ],
  "type": "addon",
  "batchCount": 2,
  "availableRatio": 1.0,
  "securityOperation": true,
  "timeoutSecond": 1800,
  "excludedNodes": ["node-id1"],
  "ttlSecondsAfterFinished": 600,
  "isTolerateAll": false
}
```

**Request Example (preflight cluster)**:
```json
{
  "name": "preflight-check",
  "type": "preflight",
  "inputs": [
    { "name": "cluster", "value": "prod-cluster" }
  ],
  "resource": { "cpu": "8", "memory": "32Gi" },
  "image": "harbor.example.com/tools/preflight:latest",
  "entryPoint": "YmFzaCAtYyAnZWNobyAnJw==",
  "env": { "CHECK_DISK": "true" },
  "hostpath": ["/var/log"],
  "ttlSecondsAfterFinished": 3600,
  "timeoutSecond": 7200,
  "isTolerateAll": true,
  "hostpath": ["/nfs_models"]
}

```

**Request Example (preflight node)**:
```json
{
  "name": "preflight-check",
  "type": "preflight",
  "inputs": [
    { "name": "node", "value": "node1" },
    { "name": "node", "value": "node2" }
  ],
  "resource": { "cpu": "8", "memory": "32Gi" },
  "image": "harbor.example.com/tools/preflight:latest",
  "entryPoint": "YmFzaCAtYyAnZWNobyAnJw==",
  "env": { "CHECK_DISK": "true" },
  "hostpath": ["/var/log"],
  "ttlSecondsAfterFinished": 3600,
  "timeoutSecond": 7200,
  "isTolerateAll": true,
  "workspaceId": "test-workspace",
  "hostpath": ["/nfs_models"]
}

```

**Request Example (dumplog)**:
```json
{
  "name": "dump-training-log",
  "type": "dumplog",
  "inputs": [
    { "name": "workload", "value": "my-training-job-abc123" }
  ],
  "timeoutSecond": 1800
}
```

**Request Example (reboot)**:
```json
{
  "name": "reboot-node",
  "type": "reboot",
  "inputs": [
    { "name": "node", "value": "gpu-node-001" }
  ],
  "ttlSecondsAfterFinished": 3600
}
```

**Request Example (exportimage)**:
```json
{
  "name": "export-workload-image",
  "type": "exportimage",
  "inputs": [
    { "name": "workload", "value": "pytorch-training-001" },
    { "name": "label", "value": "Production backup" }
  ],
  "timeoutSecond": 3600
}
```

**Notes**:
- The system will automatically retrieve the workload's image and add it to inputs as `{ "name": "image", "value": "..." }`.
- The `label` parameter is optional and will be displayed as the label of the saved image in the exported image list (`GET /api/v1/images/custom`).
- The caller needs update permission on the workload (its owner, or a role that grants update); seeing the workload is not enough.
- The workload's main container must be running, as root, and must have been started by a platform version that supports saving: the launcher records the image's files, in the background, when the container starts. An older container is refused with a request to restart it, and one whose record is not finished yet with a request to try again shortly. A workload that sets `SAFE_SAVE_IMAGE_RECORD=0` in its environment skips the record (measured on 905k files: about 7 CPU-seconds on one low-priority core and 98 MB on the Pod's shared volume) and cannot be saved; saving it is refused with that reason.
- No image data passes through the control plane. A program the platform puts on the Pod's shared volume computes, inside the container, what changed since the launcher handed over to the user's entry point, and uploads it as one layer to a staging repository made for this job, in chunks, with short-lived registry tokens (sent on the program's standard input, and renewed there as they expire) minted with a credential that can push to the staging project only; the platform's own credential never enters the container, and saving is refused when no such credential is configured. With the built-in Harbor, the apiserver creates that credential at start-up: the private `save-staging` project, a robot account limited to it, and the Secret `primus-safe/primus-safe-save-image-staging-cred` (an existing Secret is never changed). The resource manager then puts the image together in the registry by mounting the base image's layers and the new layer, and writes only the config and manifest. Left out of the layer: files the launcher installed before the hand-over, SSH host keys, volumes and other mounts, and runtime files such as `/etc/hosts`; deleted files are recorded as whiteouts.
- The staging repositories hold layer blobs only, never a manifest, so there is nothing in them for the Harbor API to delete or a retention policy to select: Harbor records a repository only when a manifest is pushed. A saved image's layer stays referenced by the image it was mounted into; the layer of an export that failed is referenced by nothing, and Harbor's garbage collection deletes it once it is older than the collection's time window (2 hours by default). Schedule garbage collection in Harbor (Administration > Clean Up); without it such layers accumulate in the staging project.
- The registry is set per cluster (`save_image.clusters` in the chart values; the default registry otherwise). The workload's container uploads to it directly, so it must be reachable from the container, and the image the container was started from (its runtime image ID digest) must be in it; otherwise the job fails rather than copying the image.
- On success the job outputs `target` (`<registry>/custom/<namespace>/<repository>:<YYYYMMDDHHMMSS>-<random>`) and `digest` (the manifest digest the registry reports).
- With the built-in Harbor, the `custom` project is created public when it is missing, so workloads can pull saved images without a pull secret. A saved image is readable by anyone who can reach the registry: do not keep credentials in a container you save.

**Request Example (prewarm)**:
```json
{
  "name": "prewarm-pytorch-image",
  "type": "prewarm",
  "inputs": [
    { "name": "image", "value": "harbor.example.com/ai/pytorch:2.0-rocm5.7" },
    { "name": "workspace", "value": "workspace-001" }
  ],
  "timeoutSecond": 1800
}
```

**Notes**:
- The `prewarm` type pulls the specified image to all nodes in the workspace to reduce container startup time.
- The system creates a DaemonSet to distribute the image across nodes.
- Both `image` and `workspace` parameters are required.
- You can check prewarm job status via `GET /api/v1/images/prewarm` endpoint.

**Request Example (addon-template)**:
```json
{
  "inputs": [{	    
    "name": "node",
    "value": "node-001"
  }, { 
    "name": "node",
    "value": "node-002"
  }, {
    "name": "addon.template",
    "value": "sysctl-inotify"
  }],
  "name": "sysctl-inotify",	  
  "type": "addon",	  
  "batchCount": 2,	  
  "availableRatio": 1.0,	  
  "securityOperation": false,	  
  "timeoutSecond": 1800
}
```

**Request Example (addon-script)**:
```json
{
  "inputs": [{	    
    "name": "node",
    "value": "node-001"
  }, {	    
    "name": "script",
    "value": "dWxpbWl0IC1uIDY1NTM1Cg=="
  }], 
  "name": "ulimit",	  
  "type": "addon",	  
  "securityOperation": false,	  
  "timeoutSecond": 1800
}
```

**Request Parameters**:

| Parameter               | Type     | Required      | Description                                                                                                                            |
|-------------------------|----------|---------------|----------------------------------------------------------------------------------------------------------------------------------------|
| name                    | string   | Yes           | Used to generate ops job ID; normalized with random suffix                                                                             |
| type                    | string   | Yes           | Ops job type: addon/preflight/dumplog/reboot/exportimage/prewarm/model-prewarm/download/evaluation                                     |
| inputs[].name           | string   | Yes           | Target selector; allowed: node, addon.template, workload, workspace, cluster, node.template, node.host, image, script, secret, endpoint |
| inputs[].value          | string   | Yes           | Value for the selector (e.g. nodeId, workloadId, workspaceId, clusterId)                                                               |
| timeoutSecond           | int      | No            | Timeout seconds; 0 takes the default of the type, <0 means no timeout. exportimage and evaluation take their default for both, prewarm always |
| ttlSecondsAfterFinished | int      | No            | Job TTL after completion                                                                                                               |
| excludedNodes           | []string | No            | Nodes to exclude from execution                                                                                                        |
| isTolerateAll           | bool     | No            | Whether to tolerate node taints                                                                                                        |
| resource                | object   | Conditionally | Only for preflight; container resources, e.g. {cpu, gpu, memory, ephemeralStorage, sharedMemory, replica}                              |
| image                   | string   | Conditionally | Only for preflight; container image                                                                                                    |
| entryPoint              | string   | Conditionally | Only for preflight; startup command (Base64)                                                                                           |
| env                     | object   | Conditionally | Only for preflight; environment variables key-value                                                                                    |
| hostpath                | []string | Conditionally | Only for preflight; host paths to mount                                                                                                |
| batchCount              | int      | Conditionally | Only for addon; parallel nodes per batch (default 1)                                                                                   |
| availableRatio          | float    | Conditionally | Only for addon; success ratio threshold (default 1.0)                                                                                  |
| SecurityOperation       | bool     | Conditionally | For addon: wait until node idle(no workloads) before upgrade; For preflight: skip the nodes with workloads                             |
| workspaceId             | string   | Conditionally | Only for preflight; The workspace which the job belongs to, Non-admin users must specify a workspace.                                  |
| replica                 | int      | No            | Only for preflight; The number of nodes to be processed (when the workspace and cluster are specified)                                 |

Notes:
- At least one scope selector must be provided via inputs: node/node.host/workload/workspace/cluster. only one takes effect, with priority following this order.
- For dumplog, inputs must include a workload selector.
- For addon, typically include `addon.template` or `node.template` or `script` and one of node/workload/workspace/cluster.
- For preflight, inputs must include one of node/workload/workspace/cluster/node.host.
- For exportimage, inputs must include a workload selector. The job saves the workload's running main container as a new image in the cluster's registry (the default registry unless configured).
- For preheat, inputs must include both `image` and `workspace`. The job will pre-pull the image to all nodes in the workspace.
- For download, inputs must include both `secret`(for s3), `workspace`, `dest.path`(download path) and `endpoint`(input url).
- For evaluation, inputs include `eval.service.id`, `eval.service.type` (`remote_api` or `local_workload`) and `eval.benchmarks` (JSON), and optionally `workspace`, `eval.concurrency` and `eval.judge` (JSON `{"serviceId": "...", "serviceType": "..."}`). The user must be able to create workloads in the workspace and to see the models and workloads it calls. Without `workspace`, a `local_workload` is evaluated in its own workspace, and a `remote_api` model in the first one that holds the dataset of the first benchmark and that the user may use. The API keys of the models reach the evaluation through a Secret of the job; while it takes keys, only a system administrator, and not with a delegated token or a scoped API key, changes the image, entry point or env of its workload or opens a shell in it.

**Response**: `{ "jobId": "opsjob-abc123" }`

---

### 2. List Ops Jobs

**Endpoint**: `GET /api/v1/opsjobs`

**Authentication Required**: Yes

A user who may not read every job of the given type and workspace gets the jobs of their own.

**Query Parameters**:

| Parameter   | Type | Required | Description                                                                             |
|-------------|------|----------|-----------------------------------------------------------------------------------------|
| offset      | int | No | Pagination offset, default 0                                                            |
| limit       | int | No | Records per page, default 100                                                           |
| sortBy      | string | No | Sort field, default creationTime                                                        |
| order       | string | No | Sort order: desc/asc, default desc                                                      |
| since       | string | No | Start time (RFC3339 with milliseconds); default until-720h                              |
| until       | string | No | End time (RFC3339 with milliseconds); default now                                       |
| clusterId   | string | No | Filter by cluster ID                                                                    |
| workspaceId | string | No | Filter by workspace ID, This parameter only works if a workspace was set when creating. |
| userName    | string | No | Filter by submitter username (fuzzy match)                                              |
| phase       | string | No | Filter by job status: Succeeded/Failed/Running/Pending                                  |
| type        | string | No | Filter by job type: addon/preflight/dumplog/reboot/exportimage/prewarm/download                  |
| jobName     | string | No | Filter by job name (fuzzy match)                       |


**Response Example**:
```json
{
  "totalCount": 5,
  "items": [
    {
      "jobId": "opsjob-addon-abc123",
      "jobName": "addon-upgrade",
      "clusterId": "prod-cluster",
      "workspaceId": "prod-cluster-ai-team",
      "userId": "user-001",
      "userName": "alice",
      "type": "addon",
      "phase": "Running",
      "creationTime": "2025-01-10T08:00:00",
      "startTime": "2025-01-10T08:05:00",
      "endTime": "",
      "deletionTime": "",
      "timeoutSecond": 0
    }
  ]
}
```

**Field Description**:

| Field | Type | Description                                         |
|-------|------|-----------------------------------------------------|
| totalCount | int | Total number of ops jobs, not limited by pagination |
| jobId | string | Job ID                                              |
| jobName | string | Job display name                                    |
| clusterId | string | The cluster which the job belongs to                |
| workspaceId | string | The workspace which the job belongs to              |
| userId | string | User ID of job submitter                            |
| userName | string | Username of job submitter                           |
| type | string | Job type: addon/preflight/dumplog/reboot/exportimage/prewarm/model-prewarm/download/evaluation |
| phase | string | Job status: Succeeded/Failed/Running/Pending        |
| creationTime | string | Creation time (RFC3339)                             |
| startTime | string | Start time (RFC3339), empty if not started          |
| endTime | string | End time (RFC3339), empty if not finished           |
| deletionTime | string | Deletion time (RFC3339), empty if not deleted       |
| timeoutSecond | int | Timeout seconds (≤0 means no timeout)               |

---

### 3. Get Operational Job Details

**Endpoint**: `GET /api/v1/opsjobs/{JobId}`

**Authentication Required**: Yes

The owner of a job reads it, and so does a user who may read every job of its type and workspace.

**Response Example**:
```json
{
  "jobId": "opsjob-preflight-def456",
  "jobName": "preflight-check",
  "clusterId": "prod-cluster",
  "workspaceId": "prod-cluster-ai-team",
  "userId": "user-002",
  "userName": "bob",
  "type": "preflight",
  "phase": "Succeeded",
  "creationTime": "2025-01-09T12:00:00",
  "startTime": "2025-01-09T12:01:00",
  "endTime": "2025-01-09T12:10:00",
  "deletionTime": "",
  "timeoutSecond": 7200,
  "conditions": [
    {
      "type": "Running",
      "status": "True",
      "reason": "Started",
      "message": "job started",
      "lastTransitionTime": "2025-01-09T12:01:00Z"
    },
    {
      "type": "Succeeded",
      "status": "True",
      "reason": "Succeed",
      "message": "job finished successfully",
      "lastTransitionTime": "2025-01-09T12:10:00Z"
    }
  ],
  "inputs": [
    { "name": "cluster", "value": "prod-cluster" }
  ],
  "outputs": [
    { "name": "report", "value": "s3://bucket/preflight/report.json" }
  ],
  "env": { "CHECK_DISK": "true" },
  "resource": { "cpu": "8", "memory": "32Gi" },
  "image": "harbor.example.com/tools/preflight:latest",
  "entryPoint": "YmFzaCAtYyAnZWNobyAnJw==",
  "isTolerateAll": true,
  "hostpath": ["/var/log", "/nfs_models"],
  "excludedNodes": ["node1", "node2"],
  "securityOperation": false
}
```

**Field Description**:

Only fields not already covered by "List Ops Jobs" are listed below. Other fields share the same meaning as in the list response.

| Field | Type | Description                                                                                |
|-------|------|--------------------------------------------------------------------------------------------|
| conditions[] | object | Job condition history (k8s metav1.Condition)                                               |
| conditions[].type | string | Condition type, e.g. Running/Succeeded/Failed/Pending                                      |
| conditions[].status | string | Condition status: True/False/Unknown                                                       |
| conditions[].reason | string | Brief reason for the condition change                                                      |
| conditions[].message | string | Human-readable message                                                                     |
| conditions[].lastTransitionTime | string | Last transition time (RFC3339)                                          |
| inputs[] | object | Job inputs (name/value), e.g. node/workload/workspace/cluster/addon.template/node.template; an API key is shown as `[REDACTED]` |
| outputs[] | object | Job outputs (name/value), implementation-defined                                           |
| env | object | Environment variables key-value; credentials among them are shown to the owner of the job and to system administrators |
| resource | object | Preflight only: container resources used by the job                                        |
| image | string | Preflight only: container image                                                            |
| entryPoint | string | Preflight only: startup command (Base64)                                                   |
| isTolerateAll | bool | Whether the job tolerates node taints                                                      |
| hostpath | []string | Preflight only: host paths to mount                                                        |
| excludedNodes  | []string |  Nodes to exclude from execution                                                 |
| securityOperation | bool |  For addon: wait until node idle(no workloads) before upgrade; For preflight: skip the nodes with workloads   |
---

### 4. Stop Operational Job

**Endpoint**: `POST /api/v1/opsjobs/{JobId}/stop`

**Authentication Required**: Yes

**Response**: 200 OK with no response body

---

### 5. Delete Operational Job

**Endpoint**: `DELETE /api/v1/opsjobs/{JobId}`

**Authentication Required**: Yes

**Response**: 200 OK with no response body