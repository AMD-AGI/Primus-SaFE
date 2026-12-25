# Image API

## Overview
The Image API provides comprehensive management capabilities for container images within the system. It enables users to import images from external registries into the internal Harbor registry, manage image lifecycle, and track import progress. The API supports both flat and hierarchical image listing formats, and provides detailed progress tracking for asynchronous import operations. Images serve as the foundation for running workloads, providing the necessary runtime environments and dependencies.

### Core Concepts

An image represents a container image artifact stored in the internal Harbor registry, with the following key characteristics:

* Image Import: Asynchronous process of pulling images from external registries and storing them in the internal Harbor registry.
* Platform: for a multi-architecture source (an OCI index or a Docker manifest list), Import copies the `linux/amd64` entry only, and fails when there is none. A source that is a single image is not checked for its platform.
* Status Tracking: Provides real-time status updates during import operations, including layer-by-layer progress information.
* Image Lifecycle: Manages the complete lifecycle from import to deletion, with detailed metadata and statistics.

## API List

### 1. List Images

**Endpoint**: `GET /api/v1/images`

**Authentication Required**: Yes

**Query Parameters**:
- `page_num`: Page number, default 1
- `page_size`: Records per page, default 50
- `orderBy`: Sort field
- `order`: Sort order, asc/desc
- `tag`: Filter by tag
- `ready`: Filter by ready status
- `userName`: Filter by username
- `flat`: Flat output (true/false)

**Response Example (flat=true)**:
```json
[
  {
    "id": 123,
    "tag": "pytorch:2.0-cuda11.8",
    "description": "PyTorch 2.0 with CUDA 11.8",
    "created_at": 1705305600,
    "created_by": "admin",
    "secretId": ""
  },
  {
    "id": 124,
    "tag": "my-private-image:v1",
    "description": "Private image requiring authentication",
    "created_at": 1705305700,
    "created_by": "admin",
    "secretId": "my-image-secret"
  }
]
```

**Response Example (flat=false)**:
```json
{
  "totalCount": 50,
  "images": [
    {
      "registryHost": "harbor.example.com",
      "repo": "ai/pytorch",
      "artifacts": [
        {
          "imageTag": "2.0-cuda11.8",
          "description": "PyTorch 2.0 with CUDA 11.8",
          "createdTime": "2025-01-15T10:00:00",
          "userName": "admin",
          "status": "ready",
          "id": 123,
          "size": 5368709120,
          "arch": "amd64",
          "os": "linux",
          "digest": "sha256:abc123...",
          "includeType": "full",
          "secretId": ""
        },
        {
          "imageTag": "private-v1",
          "description": "Private image",
          "createdTime": "2025-01-15T11:00:00",
          "userName": "admin",
          "status": "ready",
          "id": 124,
          "size": 2147483648,
          "arch": "amd64",
          "os": "linux",
          "digest": "sha256:def456...",
          "includeType": "full",
          "secretId": "my-image-secret"
        }
      ]
    }
  ]
}
```

**New Field for Private Image Support**:
- `secretId`: The secret ID associated with the image for source registry authentication. It is returned to the user who imported the image and to system administrators, the read-only ones included, and is empty for other users and when no secret was provided

---

### 2. Delete Image

**Endpoint**: `DELETE /api/v1/images/:id`

**Authentication Required**: Yes

**Permission**: the user who created the image, or a system administrator; 403 for other users. The same applies to `DELETE /api/v1/images/custom/{jobId}` and to `PUT /api/v1/images/{id}/importing:retry`. Deleting and retrying an imported image return 409 when another request deletes it or imports it again at the same time.

**Path Parameters**:
- `id`: Image ID

**Response**: 200 OK with no response body

---

### 3. Import Image

Import image from external registry to internal Harbor.

**Endpoint**: `POST /api/v1/images:import`

**Authentication Required**: Yes

**Request Example**:
```json
{
  "source": "docker.io/pytorch/pytorch:2.0.0-cuda11.7-cudnn8-runtime"
}
```

**Request Example (Private Image with Secret)**:
```json
{
  "source": "my-private-registry.com/myrepo/myimage:v1",
  "secretId": "my-image-secret-id"
}
```

**Field Description**:
- `source`: Source image full address (e.g., `docker.io/library/nginx:latest`)
- `secretId`: Optional secret ID for private image authentication. The secret must exist and be of type "image" (created via `/api/v1/secrets` with `type=image`); otherwise the request fails (404 if the secret does not exist, 400 if it is not an image-type secret). The caller must be allowed to read the secret, or be a member of a workspace that has it as an image secret; 403 otherwise. The secret is used only to authenticate against the source registry during import. The ID is stored on the image record and returned as `secretId` when its importer or a system administrator lists images.

**Response Example (import started)**:
```json
{
  "state": 0,
  "message": "",
  "alreadyImageId": 0
}
```

**Response Example (image already exists)**:
```json
{
  "state": 0,
  "message": "Image already existed. We don't need to import it again",
  "alreadyImageId": 123
}
```

**Response Fields**:
- `state`: Always `0`. Do not use it to tell the outcomes apart; a request that is not accepted returns an HTTP error. An import that was accepted runs asynchronously and can still fail later: it then shows the status `Failed`.
- `message`: Empty when the import is started; a short notice when the image already exists.
- `alreadyImageId`: `0` when the import is started. A non-zero value is the ID of the existing image record with the same destination tag, and no new import is started.

An existing record with the status `Failed` does not stop an import by any user. Once the job of the failed import has ended, the new import takes over the record: it keeps its ID, and its creator, source and secret become those of the new import. While that job still retries, the image is reported as existing.

**Notes on Private Images**:
- When `secretId` is provided, the secret is used to authenticate against the source registry during import
- The secret must exist in the system and be of type "image"
- For your own images, a non-empty `secretId` in the list says the image was imported from a private source

---

### 4. Update Image Import Progress

**Endpoint**: `PUT /api/v1/images:import/:name/progress`

**Authentication Required**: Yes

**Description**: Internal API called by tools/sync-image to report image upload progress during import operations

---

### 5. Get Image Import Details

**Endpoint**: `GET /api/v1/images/:id/importing-details`

**Authentication Required**: Yes

**Path Parameters**:
- `id`: Image ID

**Response Example**:
```json
{
  "layersDetail": {
    "layer1": {
      "status": "completed",
      "progress": 100
    },
    "layer2": {
      "status": "downloading",
      "progress": 45
    }
  }
}
```

---

### 6. List Exported Images

**Endpoint**: `GET /api/v1/images/custom`

**Authentication Required**: Yes

**Description**: Lists images that have been exported from workloads using OpsJob (type: exportimage). This endpoint queries the ops_job table to retrieve export history and present it in the same format as the standard image list.

**Query Parameters**: Same as "List Images" endpoint, except:
- Does NOT support `tag` parameter (no tag field in ops_job table)
- Does NOT support `flat` parameter (always returns list format)
- `ready=true` filters jobs with phase='Succeeded'
- **NEW**: `workload=xxx` filters by workload ID

**Response Example**:
```json
{
  "totalCount": 2,
  "items": [
    {
      "jobId": "export-job-001",
      "imageName": "harbor.tas.primus-safe.amd.com/custom/library/busybox:20251113162030",
      "workload": "my-busybox-workload",
      "status": "Succeeded",
      "createdTime": "2025-11-13T12:14:27Z",
      "label": "Production backup",
      "log": "Image exported successfully"
    },
    {
      "jobId": "export-job-002",
      "imageName": "harbor.tas.primus-safe.amd.com/custom/rocm/pytorch:20251113143015",
      "workload": "pytorch-training-001",
      "status": "Failed",
      "createdTime": "2025-11-13T11:30:15Z",
      "label": "Test export",
      "log": "failed to push image: 401 Unauthorized"
    }
  ]
}
```

**Field Description** (7 fields total):
1. `jobId`: ID of the export OpsJob; use it to delete the saved image (`DELETE /api/v1/images/custom/{jobId}`)
2. `imageName`: **Full** target image path in Harbor including registry (from ops_job.outputs.target), e.g. `harbor.tas.primus-safe.amd.com/custom/library/busybox:20251113162030`
3. `workload`: Source workload ID (from ops_job.inputs.workload)
4. `status`: Export job status (from ops_job.phase): `Pending`/`Running`/`Succeeded`/`Failed`
5. `createdTime`: Export job creation time (from ops_job.creation_time, RFC3339 format)
6. `label`: User-defined label (from ops_job.inputs.label), empty if not provided during job creation
7. `log`: Status message or error details (from ops_job.conditions[].message)

**Note**: The `imageName` field contains the complete image path including registry URL, so you can directly use it with `docker pull` or `nerdctl pull` commands.

**Notes**:
- This endpoint queries the `ops_job` table (type='exportimage'), not the `image` table
- Returns a simplified list format with **7 fields**
- Use `ready=true` to filter only successfully exported images (phase='Succeeded')
- Use `workload=xxx` to filter exports from a specific workload
- To add a label to an export job, include `{ "name": "label", "value": "your label text" }` in the inputs when creating the OpsJob

---

### 7. List Prewarm Images

**Endpoint**: `GET /api/v1/images/prewarm`

**Authentication Required**: Yes

**Description**: Lists image prewarm jobs that have been created using OpsJob (type: prewarm). This endpoint queries the ops_job table to retrieve prewarm history and shows the status of image pre-pulling operations across cluster nodes.

**Query Parameters**: Same as "List Images" endpoint, except:
- Does NOT support `tag` parameter (no tag field in ops_job table)
- Does NOT support `flat` parameter (always returns list format)
- `ready=true` filters jobs with phase='Succeeded'
- **NEW**: `image=xxx` filters by image name
- **NEW**: `workspace=xxx` filters by workspace ID
- **NEW**: `status=xxx` filters by prewarm status (from outputs.status field)

**Response Example**:
```json
{
  "totalCount": 2,
  "items": [
    {
      "imageName": "harbor.example.com/ai/pytorch:2.0-rocm5.7",
      "workspaceId": "workspace-001",
      "workspaceName": "AI Training Workspace",
      "status": "Completed",
      "prewarmProgress": "100%",
      "createdTime": "2024-11-20T10:30:00Z",
      "endTime": "2024-11-20T10:35:00Z",
      "userName": "admin",
      "errorMessage": ""
    },
    {
      "imageName": "docker.io/rocm/pytorch:rocm6.0_ubuntu22.04_py3.10",
      "workspaceId": "workspace-002",
      "workspaceName": "Test Workspace",
      "status": "Failed",
      "prewarmProgress": "50%",
      "createdTime": "2024-11-20T11:00:00Z",
      "endTime": "2024-11-20T11:05:00Z",
      "userName": "user123",
      "errorMessage": "Failed to pull image: connection timeout"
    }
  ]
}
```

**Field Description** (9 fields total):
1. `imageName`: Full image path to prewarm (from ops_job.inputs.image)
2. `workspaceId`: Target workspace ID (from ops_job.inputs.workspace)
3. `workspaceName`: Target workspace display name (fetched from Workspace CR)
4. `status`: Prewarm job status (from ops_job.outputs.status): `Completed`/`Failed`/`Running`
5. `prewarmProgress`: Progress percentage (from ops_job.outputs.prewarm_progress), e.g. `85%`
6. `createdTime`: Prewarm job creation time (from ops_job.creation_time, RFC3339 format)
7. `endTime`: Prewarm job completion time (from ops_job.end_time, RFC3339 format)
8. `userName`: User who created the prewarm job (from ops_job.user_name)
9. `errorMessage`: Error details if failed (from ops_job.conditions[].message)

**Notes**:
- This endpoint queries the `ops_job` table (type='prewarm'), not the `image` table
- Returns a list format with **9 fields** including progress tracking
- The prewarm job creates a DaemonSet to pull images to all nodes in the specified workspace
- Use `ready=true` to filter only successfully completed prewarm jobs (phase='Succeeded')
- Use `status=Completed` to filter by the actual prewarm operation status (from outputs)
- Use `workspace=xxx` to view prewarm operations for a specific workspace
- Progress is reported in real-time: `0%` → `50%` → `100%`

---

### 8. Get Harbor Statistics

**Endpoint**: `GET /api/v1/harbor/stats`

**Authentication Required**: Yes

**Response Example**:
```json
{
  "status": "healthy",
  "components": [
    {
      "name": "core",
      "status": "healthy"
    },
    {
      "name": "database",
      "status": "healthy"
    },
    {
      "name": "redis",
      "status": "healthy"
    }
  ],
  "private_project_count": 5,
  "public_project_count": 5,
  "private_repo_count": 250,
  "public_repo_count": 250,
  "total_storage": 1099511627776
}
```

**Field Description**:
- `status`: Overall Harbor health status
- `components`: Health status of Harbor components
- `private_project_count`: Number of private projects
- `public_project_count`: Number of public projects
- `private_repo_count`: Number of private repositories
- `public_repo_count`: Number of public repositories
- `total_storage`: Total storage used in bytes

---

## Image Status

| Status | Description |
|--------|-------------|
| Pending | The import record exists and the import job has not started |
| Importing | Being imported |
| Ready | Ready and available |
| Failed | Import failed |

## Notes

- Image import is asynchronous operation
- Importing large images may take significant time
- Supports multiple source registries (Docker Hub, private registries, etc.)
- For a multi-architecture source (an OCI index or a Docker manifest list) only the `linux/amd64` entry is imported, and the request fails when the source has none. A source that is a single image is not checked for its platform
