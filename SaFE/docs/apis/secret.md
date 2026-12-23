# Secret API

Secret management API for managing SSH keys and image registry authentication information.

## API List

### 1. Create Secret

Create new SSH key or image registry secret.

**Endpoint**: `POST /api/v1/secrets`

**Authentication Required**: Yes

**SSH Key Request Example**:

```json
{
  "name": "my-ssh-key",
  "type": "ssh",
  "labels": {
    "key1": "val1",
    "key2": "val2"
  },
  "params": [
    {
      "username": "test",
      "password": "test",
      "privateKey": "",
      "publicKey": ""
    }
  ]
}
```

**SSH Key (Key Pair) Request Example**:

```json
{
  "name": "my-ssh-keypair",
  "type": "ssh",
  "labels": {
    "key1": "val1",
    "key2": "val2"
  },
  "params": [
    {
      "username": "test",
      "password": "",
      "privateKey": "dGVzdAo=...(Base64 encoded private key)",
      "publicKey": "dGVzdAo=...(Base64 encoded public key)"
    }
  ]
}
```

**Image Registry Secret Request Example**:

```json
{
  "name": "harbor-secret",
  "type": "image",
  "workspaceIds": ["dev"],
  "labels": {
    "key1": "val1",
    "key2": "val2"
  },
  "params": [
    {
      "server": "harbor.example.com",
      "username": "admin",
      "password": "dGVzdAo=(Base64 encoded password)"
    },
    {
      "server": "docker.io",
      "username": "dockeruser",
      "password": "dGVzdAo=(Base64 encoded password)"
    }
  ]
}
```

**GitHub PAT Secret Request Example**:

```json
{
  "name": "github-secret",
  "type": "general",
  "workspaceIds": ["dev"],
  "labels": {
    "key1": "val1",
    "key2": "val2"
  },
  "params": [{
        "github_token": "Z2hwX3lvdXItdG9rZW4="
  }]
}
```

**Field Description**:

| Field | Type | Required | Description                                       |
|-------|------|----------|---------------------------------------------------|
| name | string | Yes | Secret name                                       |
| type | string | Yes | Secret type: ssh/image/general                            |
| workspaceIds | []string | No | The workspace used by this Secret. If not specified, it can be cluster-wide(but it is typically configurable by administrators)                            |
| params | []object | Yes | Authentication parameter list                     |
| labels | object | No | User-defined labels. Keys cannot start with "primus-safe."                   |

**SSH Key Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| username | string | Yes | SSH username |
| password | string | Conditional | SSH password (Base64 encoded, either password or key pair) |
| privateKey | string | Conditional | Private key (Base64 encoded, either password or key pair) |
| publicKey | string | Conditional | Public key (Base64 encoded, used with privateKey) |

**Image Registry Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| server | string | Yes | Image registry address |
| username | string | Yes | Username |
| password | string | Yes | Password (Base64 encoded) |


**General Parameters**:

For secrets with type=general:

- params is a list of free-form key-value maps (map<string, string>)
- Keys and values are fully user-defined
- Every value must be Base64 encoded: the server Base64-decodes each value before storing it, and a request with a value that does not decode is refused with 400
- Example: store a GitHub Personal Access Token (PAT) with key github_token (the value is the Base64 encoding of the token)

| Example Key | Value Description                 |
|-------------|-----------------------------------|
| github_token| GitHub Personal Access Token (PAT)|



**Response Example**:

```json
{
  "secretId": "my-ssh-key"
}
```

---

### 2. List Secrets

Get secret list with type filtering support.

**Endpoint**: `GET /api/v1/secrets`

**Authentication Required**: Yes

**Query Parameters**:

| Parameter | Type   | Required | Description |
|-----------|--------|----------|-------------|
| type | string | No | Filter by type: ssh/image/general (comma-separated) |
| workspaceId | string | No | Filter by workspace ID, e.g. 'dev' |
| labels | object   | No | User-defined labels. Keys cannot start with "primus-safe."     |

**Request Example**:
 `GET /api/v1/secrets?type=general&labels[key1]=val1&labels[key2]=val2`

**Response Example**:

```json
{
  "totalCount": 2,
  "items": [{
    "secretId": "test-image-abc12",
    "secretName": "test-image",
    "workspaceIds": [
      "dev", "prod"
    ],
    "type": "image",
    "creationTime": "2025-09-27T01:19:28",
    "userId": "user-zhangsan-abc123",
    "userName": "zhangsan"
  }, {
    "secretId": "test-ssh-abc12",
    "secretName": "test-ssh",
    "type": "ssh",
    "creationTime": "2025-09-25T09:41:27",
    "userId": "user-zhangsan-abc123",
    "userName": "zhangsan"
  }]
}
```

**Field Description**:

Most response fields are consistent with the "Create Secret" request above.
Additional fields:

| Field | Type | Description |
|-------|------|-------------|
| userId | string | Secret creator user ID |
| userName | string | Secret creator username |

---

### 3. Get Secret Details

Get detailed information about a specific secret.

**Endpoint**: `GET /api/v1/secrets/{SecretId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| SecretId | Secret ID |

**Response Example**:

```json
{
  "secretId": "my-ssh-key",
  "secretName": "my-ssh-key",
  "type": "image",
  "workspaceIds": [
      "dev", "prod"
  ],
  "labels": {
    "key1": "val1",
    "key2": "val2"
  },
  "params": [
    {
      "server": "harbor.example.com",
      "username": "admin",
      "password": "dGVzdAo=(Base64 encoded password)"
    },
    {
      "server": "docker.io",
      "username": "dockeruser",
      "password": "dGVzdAo=(Base64 encoded password)"
    }
  ],
  "creationTime": "2025-01-10T10:00:00",
  "userId": "user-zhangsan-abc123",
  "userName": "zhangsan"
}
```

**Field Description**:

The response fields are consistent with the "Create Secret" request above.


---

### 4. Update Secret

Update secret authentication information or binding settings.

**Endpoint**: `PATCH /api/v1/secrets/{SecretId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| SecretId | Secret ID |

**Request Parameters**:

```json
{
  "params": [
    {
      "server": "harbor.example.com",
      "username": "newuser",
      "password": "dGVzdAo="
    },
    {
      "server": "docker.io",
      "username": "dockeruser",
      "password": "dGVzdAo="
    }
  ],
  "workspaceIds": ["dev", "prod"]
}
```

**Field Description**:

- All fields are optional; only provided fields will be updated
- When provided, `params` and `workspaceIds` will replace the existing configuration
- For a general Secret, `params` replaces every key: a key not in the request is deleted. To add
  one key, send the existing keys (from Get Secret) along with it

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| params | []object | No | Update secret parameters. For image secrets supports multiple registries. The Base64 rules are the same as in Create Secret |
| workspaceIds | []string | No | Replace the set of workspaces bound to this secret |

**Response**: 200 OK with no response body

---

### 5. Delete Secret

Delete a specific secret.

**Endpoint**: `DELETE /api/v1/secrets/{SecretId}`

**Authentication Required**: Yes

**Path Parameters**:

| Parameter | Description |
|-----------|-------------|
| SecretId | Secret ID |

**Prerequisites**: Secret is not being used by any cluster or node

**Response**: 200 OK with no response body

---

### Deletion Behavior

- When a secret is deleted, the system will automatically remove its bindings from associated clusters and workspaces (e.g., workspace-level secret references), preventing dangling references.

---

## Secret Types

### SSH Key (type=ssh)

Used for node SSH login, supports two authentication methods:

1. **Password Authentication**: Provide username and password
2. **Key Pair Authentication**: Provide username, privateKey and publicKey

**Use Cases**:
- Specify sshSecretId during node registration
- Specify sshSecretId during cluster creation

### Image Registry Key (type=image)

Used for pulling images from private registries.

**Features**:
- Supports multiple registry configurations (multiple params)
- Each server can only have one authentication configuration

**Use Cases**:
- Bind imageSecretIds to workspace
- Specify imageSecretId during cluster creation

### General Secret (type=general)

Used for storing arbitrary key-value authentication/configuration data.

**Features**:
- params is a list of free-form maps; keys and values are user-defined
- Every value must be Base64 encoded; a request with a value that does not decode is refused with 400
- Flexible for various integrations (e.g., GitHub PAT, cloud tokens)

**Use Cases**:
- Store GitHub Personal Access Token under key `github_token`
- Provide custom credentials for third-party services or tools

## Secret Binding

### Manual Binding 

- Per-secret assignment (by user): When creating or updating a secret, specify `workspaceIds` to declare which workspaces the secret belongs to. The secret owner (or admins) can use the secret in those workspaces; other members cannot by default.
- Workspace-level binding (by admin): Administrators can bind selected secrets to a workspace for organization-wide use via the Workspace update API. When bound, all members of that workspace can reference the secret. 


## Base64 Encoding

Following fields need Base64 encoding:
- SSH: `password`, `privateKey`, `publicKey`
- Image registry: `password`
- General: every value in `params`

A request with a value that is not valid Base64 is refused with 400, for every type.

**Encoding Example** (Linux/Mac):
```bash
echo -n "MyPassword" | base64
```

**Decoding Example**:
```bash
echo "TXlQYXNzd29yZA==" | base64 -d
```

## Sandbox Environment Secret

When the chart value `sandbox.env_secret` is `sandbox-env` (set it with `sandbox_env_secret` in
`.env`; it is the only accepted name, empty turns the feature off), every sandbox receives each
key of the Secret `sandbox-env` in its own workspace namespace as an environment variable,
through `envFrom: [{secretRef: {name: sandbox-env, optional: true}}]` on the sandbox's main
container.

- **By reference**: values stay in the Secret. They are not in the Workload, its `env`, or the
  Pod spec.
- **Per workspace**: a Pod reads Secrets only from its own namespace, which is its workspace, so
  one workspace's sandboxes never see another workspace's values.
- **Optional**: a workspace without the Secret starts its sandboxes as before.
- **Precedence**: a variable the sandbox template or the Workload's `env` sets explicitly keeps
  that value; the Secret only adds variables.
- **Key names**: every key must be a valid environment variable name (letters, digits and `_`,
  not starting with a digit). The kubelet silently skips any other key and only records an
  `InvalidEnvironmentVariableNames` event on the Pod; the sandbox still starts, without it.
- **Adding a variable** needs no chart or code change, only a new key in the Secret, but how
  depends on the tool: an API `PATCH /api/v1/secrets/sandbox-env` with `params` **replaces
  every key** (see [Update Secret](#4-update-secret)), so a PATCH carrying only the new variable
  deletes all the others, in every workspace the Secret is mirrored to. Through the API, send the
  full set: `GET` the Secret, add the key to its `params[0]`, and `PATCH` all of them back. With
  kubectl, add the one key in place (see below). Running sandboxes keep the environment they
  started with; sandboxes created after a change see it.
- **Admins only**: every key reaches every sandbox in the workspace, so through this API only a
  system admin, or an admin of every workspace the Secret is bound to, may create, update or
  delete a Secret named `sandbox-env` (others get 403). The workspace image-secret API
  (`imageSecretIds`) binds image Secrets only, so it refuses a general `sandbox-env` with 400
  before any role check; an image Secret of that name gets the same admin check there (403).
  Once the Secret has a workspace selector
  (`primus-safe.workspace.selector`, or a `primus-safe.workspace.selector.applied` record of
  copies one made), only a system admin may change or delete it: the selector reaches workspaces
  the ids list does not name. The 403 does not name the Secret's workspaces. The name is
  reserved whether or not the feature is on, so turning it on opens no window in which a member
  could take it.

On a site that already runs an older version, turn the feature on in an upgrade after the one
that installs this version, so that every apiserver pod already reserves the name when the
sandbox template starts reading it. A fresh install may turn it on from the start:
`sandbox_env_secret=sandbox-env ./install.sh` (install.sh saves it to `.env` for later
upgrades).

Only writes from this version on are checked: a `sandbox-env` written before it, possibly by a
member, is still mirrored, and its keys would reach every sandbox of the workspaces it is bound
to. Before turning the feature on, check who made each one, and delete any an administrator did
not make (an admin can then create it again):

```bash
# in the primus-safe namespace: the user who created it through the API (empty if made with
# kubectl) and the workspaces it is bound to
kubectl -n primus-safe get secret sandbox-env \
  -o jsonpath='{.metadata.labels.primus-safe\.user\.id}{"\n"}{.metadata.annotations.primus-safe\.workspace\.ids}{"\n"}'
# on each data-plane cluster: every sandbox-env in a workspace namespace; one without the mirror
# label was made there directly, not copied from the primus-safe namespace
kubectl get secrets -A --field-selector metadata.name=sandbox-env -L primus-safe/secret-mirror
```

A workspace whose sandboxes run on an external (virtual) node needs that node to resolve
`envFrom` from a Secret; verify it before creating the Secret there.

There are two ways to provide the Secret. Use one per workspace; do not mix them.

1. **In the workspace namespace** (one value per workspace), by an administrator with direct
   access to the workspace's data-plane cluster. Values are read from files, so they do not land
   in shell history:

   ```bash
   kubectl -n <workspace> create secret generic sandbox-env \
     --from-file=HF_TOKEN=./hf-token --from-file=ANOTHER_VAR=./another-var
   # add or change a key later, keeping the others
   kubectl -n <workspace> create secret generic sandbox-env \
     --from-file=HF_TOKEN=./hf-token --from-file=ANOTHER_VAR=./another-var --from-file=NEW_VAR=./new-var \
     --dry-run=client -o yaml | kubectl apply -f -
   # list the variable names only
   kubectl -n <workspace> get secret sandbox-env -o go-template='{{range $k, $v := .data}}{{$k}}{{"\n"}}{{end}}'
   ```

2. **Through the mirror** (one value shared by several workspaces): create a general Secret named
   `sandbox-env` through this API (as an admin) bound to those workspaces, or in the
   `primus-safe` namespace with the `primus-safe.workspace.ids` annotation; resource-manager
   copies it into each workspace namespace and keeps the copies in sync. To add or change one
   variable without resending the others, patch the source Secret in the `primus-safe` namespace
   (the value is read from a file and base64-encoded; the other keys are kept):

   ```bash
   kubectl -n primus-safe patch secret sandbox-env --type=json \
     -p "[{\"op\":\"add\",\"path\":\"/data/NEW_VAR\",\"value\":\"$(base64 -w0 ./new-var)\"}]"
   ```

If both are used for one workspace, whichever Secret is in the workspace namespace first wins:

- A `sandbox-env` made in the workspace namespace (it lacks the mirror label
  `primus-safe/secret-mirror: "true"`) is never taken over by the mirror, even for an explicit
  `primus-safe.workspace.ids` grant, so it is neither overwritten nor deleted when that grant is
  withdrawn. resource-manager leaves it as it is, lists the workspace in the mirrored Secret's
  `primus-safe.workspace.mirror.conflicts` annotation, raises a `MirrorConflict` Warning event
  on it once (not on every reconcile), and checks again every 10 minutes: once the Secret in the
  workspace namespace is removed, the copy is made there and the workspace leaves the
  annotation (which is removed when none is left). This is not a reconcile error. The API call
  that bound the Secret has already succeeded; check the annotation:

  ```bash
  kubectl -n primus-safe get secret sandbox-env \
    -o jsonpath='{.metadata.annotations.primus-safe\.workspace\.mirror\.conflicts}'
  ```
- A copy the mirror made keeps being synced from the mirrored Secret, so a `kubectl apply` over it
  in the workspace namespace is overwritten, and withdrawing the grant deletes it.

Do not use the workspace selector for it: it is a credential, and anyone who can edit a
workspace's scopes can make it match.

## Secret Update Strategy

When updating a secret, the system automatically:

1. **Updates Associated Clusters**: If cluster uses this secret, updates cluster's secret reference
2. **Updates Associated Workspaces**: If workspace is bound to this secret, updates workspace's secret reference
3. **Version Control**: System tracks secret versions through ResourceVersion

## Notes

1. **Secret Name**: Cannot be modified after creation, need to delete and recreate with new name
2. **Base64 Encoding**: Private keys, public keys and passwords must be Base64 encoded, and so must every value of a general secret
3. **Key Pair**: When using key pair authentication, privateKey and publicKey must be matched
4. **Multiple Registries**: Image secrets can configure multiple registries, but each registry can only have one authentication
