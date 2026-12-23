---
sidebar_position: 4
title: Storage & data
---

# Storage & data

During the life cycle of an AI workload, several different types of data are involved, including code, datasets, checkpoints, and logs. Each type has different requirements for capacity, performance, isolation, and lifetime. Primus-SaFE provides multiple storage solutions to accommodate these varying requirements.

Primus-SaFE has native support for Kubernetes ephemeral storage, which users can specify from the UI when starting a workload. This storage is backed by locally attached writable devices on the host and shares the same life cycle as the workload, so it is only suited to temporary data such as logs. Keep in mind that if a host has multiple drives, they can be used both for ephemeral storage and for forming a distributed file system such as Ceph. Plan ahead to balance large scratch space against shared storage.

Primus-SaFE also provides a **volume** abstraction, attached at the **workspace** level, to strike a balance between data sharing and isolation. Once a volume is configured, it is mounted into every workload started by users in that workspace.


Primus-SaFE supports two types of volume:
| Type | What it is | Typical use |
|------|------------|-------------|
| **`pfs`** | A shared parallel filesystem exposed through a CSI interface. It creates one PV/PVC per workspace that is mounted on each node and shared across workloads. | Datasets, checkpoints, and models shared across a distributed job. |
| **`hostpath`** | A path on the node mounted into the pod. | Storage systems that only support a host mount, or sharing with other systems such as NFS-mounted home directories. |

A volume can be limited to some workload types with `scopes`; it is then mounted only into workloads of those types.

A workload can also ask for host paths of its own with `hostpath`. Each entry must be the directory a `hostpath` volume of its workspace mounts into the workload's type (the volume's `hostPath`, joined with its `subPath` when it has one), or a directory under it. For a volume with `enableUserDir` that excludes the volume's directory itself and its user directories (`users` and everything below it): each user already gets their own directory from the volume. The pod mounts the declared directory (for a volume with `enableUserDir`, the directory directly under the volume's that holds the entry) and reaches the entry through `subPath`, so a symbolic link inside it cannot lead out of it; the entry is mounted read-only when the volume is `ReadOnlyMany`. Any other host path gives the workload the node's files, so it is allowed only to users who may run privileged workloads in the workspace (the `workload/privileged` grant, held by workspace administrators, system administrators and the workspace's important users). Sandboxes can only use declared paths (a sandbox with a path the workspace does not declare when its Pod is created is not started), and mount them read-only unless the sandbox lists them as read-write (see [Read-write directories in a sandbox](#read-write-directories-in-a-sandbox)).


## Your own directory and extra directories

A `hostpath` volume with `enableUserDir` gives every user a directory of their own,
`<volume>/users/<your user id>` (for example `/shared_nfs/users/<your user id>`). It is mounted
into your workloads automatically: keep your code and checkpoints there. It is not a guarantee of
privacy. A workload that mounts a directory above it, such as the whole tree, can reach it, and on
external capacity a Pod mounts the whole volume, every user directory included, unless the
deployment mounts user directories there (`external_execution.user_dir_mounts`, off by default).
The volume can also list shared directories (`sharedPaths`), such as model
and cache directories. What they add to a Pod's mounts applies only on external capacity, when the
deployment mounts user directories there: each such Pod then mounts your directory and these shared
directories instead of the whole volume. Pods on the cluster's own nodes mount the volume as usual;
a read-only shared path does not make that directory read-only there, so a Pod that mounts a writable
volume whole can write to it. It only keeps a sandbox from listing the directory, or a path that
overlaps it, as a read-write `hostpath` entry (see
[Read-write directories in a sandbox](#read-write-directories-in-a-sandbox)).

What a workload sees by default depends on its type, through the volume's `scopes`. A common
setup on the cluster's own nodes, used for example for `/shared_nfs`, mounts the whole volume into
development environments (Authoring), while PyTorch jobs, TorchFT, Monarch and Ray jobs, inference
services and the other types get only your own directory. When such a workload
needs more of the volume, name the directories yourself:

1. Open the create form of the workload (for example **Training → PyTorch Job → Create**).
2. Below the resource settings (the **Resource** section; **Ray Cluster** for Ray jobs), find **extra mounts**. It appears when a volume of the workspace
   has `enableUserDir`; its hint names the volume and your own directory.
3. Type a directory, for example `/shared_nfs/team-a`, and press Enter. Repeat for each directory.
4. Submit. Each directory is mounted at the same path inside the container.

Each directory must lie under a `hostpath` volume of the workspace that is mounted into this
workload type. The form refuses, before you submit:

- the volume itself (for example `/shared_nfs`);
- the `users` directory and anything below it, your own directory included: yours is already
  mounted, and other users' directories cannot be;
- a shared directory or a path inside one: the form treats it as already mounted. If your workload
  does not have it, name it in the API's `hostpath` field instead;
- a relative path or one with `..`.

**Clone** and **Resume** keep the extra directories of the original workload; you can change
them in the cloned form. **Edit** shows them but cannot change them: clone the workload instead.
Through the API, the same list is the `hostpath` field of the workload (see the API reference).

<!-- @test
mode: behavior
priority: P1
personas: [member]
preconditions: [running-cluster, workspace-with-userdir-volume]
do: follow "Your own directory and extra directories" steps 1 to 4 with one directory under the volume, then clone the workload
expect:
  - the form shows extra mounts with a hint that names your own directory under users
  - the form refuses the volume itself and a path under users before submit
  - the created workload's container has the directory mounted at the same path
  - the clone form is prefilled with the same extra mounts
cleanup: delete the workload and its clone via their row actions
-->

## Read-write directories in a sandbox

A sandbox mounts the host paths it names read-only. On the cluster's own nodes the mount asks
for `recursiveReadOnly: IfPossible`, so file systems mounted below the path on the node are
read-only too where the node's container runtime supports it. A sandbox that does not mount workspace
storage (`useWorkspaceStorage: false`) can mount some of them read-write: the annotation
`primus-safe.workload.hostpath.readwrite` of its Workload lists them as a JSON array.

```yaml
metadata:
  annotations:
    primus-safe.workload.use.workspace.storage: "false"
    primus-safe.workload.hostpath.readwrite: '["/shared_nfs/tickets/t-1"]'
spec:
  hostpath:
    - /shared_nfs/models        # read-only
    - /shared_nfs/tickets/t-1   # read-write
```

This sandbox sees the two directories at the same paths and nothing else of the volume. The
rules, checked when the Workload is created:

- Each listed path is one of the sandbox's `hostpath` entries, written as a clean absolute path.
- It lies under a `hostpath` volume the workspace mounts into sandboxes, and that volume is not
  `ReadOnlyMany`, does not have `enableUserDir` and has no `subPath`.
- No other `hostpath` volume of the workspace, whatever it is mounted into, contains that
  volume's directory or lies between it and the path, and the path neither lies in nor contains
  the user directories (`users` and below) of a volume with `enableUserDir`.
- The path contains the directory of no other `hostpath` volume of the workspace.
- The path is not a read-only shared path (`sharedPaths[].readOnly`) of a `hostpath` volume of
  the workspace, does not lie under one and does not contain one.
- No `hostpath` volume of another workspace of the same cluster mounts a directory that
  contains that volume's directory or lies inside the path, and the path neither lies in nor
  contains the user directories of such a volume.
- For a volume with a `subPath`, its `hostPath` counts in the rules on other volumes as well as
  the directory it mounts, and with `enableUserDir` so does `users` under its `hostPath` as well
  as `users` under the directory it mounts.
- No `hostpath` entry of the sandbox equals or contains another, so no read-only directory lies
  inside a read-write one.
- The sandbox does not mount workspace storage, read-write or read-only, and that cannot be
  turned on afterwards. The annotation itself cannot be changed after creation.
- In an external workspace the same rules apply. A sandbox on external nodes mounts each entry
  as its own host path: the directory of a volume itself, or, with
  `external_execution.user_dir_mounts` on, a directory below it.

These rules keep every mount inside its volume: the directory the mount starts from is the
volume's `hostPath`, which no workload without the `workload/privileged` grant can replace.

Paths are compared as written. On the cluster's own nodes a symbolic link inside the volume is
followed when the entry is mounted, as long as it leads to a directory of the same volume. A
workload that can write a directory above an entry, which every workload that mounts the whole
volume can, therefore decides which directory of the volume the sandbox gets at that path. Name
entries whose parent directories only trusted workloads write, and no entry inside a directory
another sandbox mounts read-write. On external nodes an entry with a symbolic link anywhere on
its path is refused.

A listed entry that no longer meets the rules about the workspace's volumes is mounted
read-only. A sandbox is not started when its workspace does not mount one of its entries into
sandboxes, or when another workspace has come to mount a directory that contains the volume of
one of its read-write entries, lies inside such an entry, or has user directories the entry
overlaps.

The platform does not create, size or clean up these directories, and sandboxes that mount the
same directory share it.

The workload API does not accept the annotation in a request. The sandbox service sets it on
the Workload of a create that names directories (its create option `mounts`).

A workspace administrator makes a directory available to sandboxes by adding a `hostpath`
volume to the workspace: one without `scopes`, or whose `scopes` include `Sandbox`. A volume
with `requiresPrivilegedGrant` is not available to sandboxes.

## What backs PFS

PFS is provisioned as a Kubernetes PersistentVolume/PersistentVolumeClaim per workspace,
backed by a **CSI driver**. In a default install that driver is **WekaFS CSI**
(`csi_volume_handle` at install time); volumes are matched by a selector label
(`primus-safe.pfs-selector`) to the workspace's PVC. Other CSI/NFS storage classes can back a
PV as well.

When you submit a workload, the platform attaches the workspace's PVCs automatically
(`useWorkspaceStorage` defaults to `true`), so your job sees the shared filesystem at its
configured `mountPath`.
Set `workspaceStorageReadOnly: true` to mount every workspace volume read-only instead (on
external nodes the user directory is then left out and shared paths are read-only); the
setting cannot be changed after the workload is created.

:::note
The platform's workspace PFS path is **WekaFS CSI** in the core install. JuiceFS appears only
as an optional Bootstrap script and is not the default workspace storage path. The
[Architecture](/architecture) page stays vendor-neutral on purpose.
:::

## Object storage (optional)

S3 can be enabled at install (`s3.enable`) for importing models and downloading logs. When
configured, the platform can sync between S3 and PFS — useful for getting large model
artifacts onto the shared filesystem.

The mount path for a volume is chosen when you create the workspace, and the console makes
the available options clear at that point, so it needs no separate walkthrough here.
