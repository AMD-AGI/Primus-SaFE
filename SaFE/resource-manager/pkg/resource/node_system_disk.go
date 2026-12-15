/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

// systemDiskScriptBody bind-mounts each directory of $targets from the directory of the same
// name under $base and records the bind mounts in /etc/fstab, ordered after the mount of $base.
// A directory that is already bound is left as it is. A directory under $base must be empty to
// be bound. The script changes nothing when /etc/fstab mounts something else on a target.
// kubelet and containerd are stopped while a directory is mounted and started again afterwards
// if they were running.
const systemDiskScriptBody = `set -eu
exec 2>&1
started=""
trap 'for svc in $started; do systemctl start "$svc" || true; done' EXIT
same_dir() { [ "$(stat -L -c %d:%i "$1")" = "$(stat -L -c %d:%i "$2")" ]; }
fstab_sources() {
  awk -v d="$1" '$1 !~ /^#/ { a = $1; b = $2; sub(/\/+$/, "", a); sub(/\/+$/, "", b); if (b == d) print a }' /etc/fstab 2>/dev/null || true
}
if ! mountpoint -q "$base"; then
  echo "$base is not a mount point"
  exit 1
fi
for dst in $targets; do
  src="$base/$(basename "$dst")"
  for other in $(fstab_sources "$dst"); do
    if [ "$other" != "$src" ]; then
      echo "/etc/fstab mounts $other on $dst"
      exit 1
    fi
  done
done
pending=""
for dst in $targets; do
  src="$base/$(basename "$dst")"
  mkdir -p "$src" "$dst"
  if same_dir "$src" "$dst"; then
    continue
  fi
  if mountpoint -q "$dst"; then
    echo "$dst is a mount point of another directory"
    exit 1
  fi
  if [ -n "$(ls -A "$src")" ]; then
    echo "$src is not empty"
    exit 1
  fi
  pending="$pending $dst"
done
if [ -n "$pending" ]; then
  for svc in kubelet containerd; do
    if systemctl is-active --quiet "$svc" 2>/dev/null; then
      started="$svc $started"
      systemctl stop "$svc"
    fi
  done
  for dst in $pending; do
    mount --bind "$base/$(basename "$dst")" "$dst"
  done
fi
if [ -s /etc/fstab ] && [ -n "$(tail -c 1 /etc/fstab)" ]; then
  echo >> /etc/fstab
fi
for dst in $targets; do
  src="$base/$(basename "$dst")"
  mountpoint -q "$dst" || continue
  if [ -z "$(fstab_sources "$dst")" ]; then
    echo "$src $dst none bind,x-systemd.requires-mounts-for=$base 0 0" >> /etc/fstab
  fi
done
`

// systemDiskScript builds the remote script that places the system directories of a node
// under mountPath.
func systemDiskScript(mountPath string) string {
	return "base=" + shellQuote(mountPath) + "\n" +
		"targets=" + shellQuote(strings.Join(v1.SystemDiskDirs, " ")) + "\n" +
		systemDiskScriptBody
}

// getSystemDiskMountPath returns the mount path of the data disk when the flavor of the node
// selects the data disk as the system disk, and an empty string otherwise.
func (r *ClusterBaseReconciler) getSystemDiskMountPath(ctx context.Context, node *v1.Node) (string, error) {
	name := node.GetSpecNodeFlavor()
	if name == "" {
		return "", nil
	}
	nf := &v1.NodeFlavor{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, nf); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return nf.GetSystemDiskMountPath(), nil
}

// prepareSystemDisk places the containerd and kubelet directories of the node on the data disk
// when the flavor of the node selects the data disk as the system disk.
func (r *ClusterBaseReconciler) prepareSystemDisk(ctx context.Context, node *v1.Node) error {
	mountPath, err := r.getSystemDiskMountPath(ctx, node)
	if err != nil || mountPath == "" {
		return err
	}
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()

	if err = r.executeSSHCommand(sshClient, systemDiskScript(mountPath)); err != nil {
		return fmt.Errorf("failed to place the system directories of node %s on %s: %w", node.Name, mountPath, err)
	}
	klog.Infof("node %s: system directories %v are on %s", node.Name, v1.SystemDiskDirs, mountPath)
	return nil
}
