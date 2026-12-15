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

// systemDiskMarkerPath is the file on a node that lists the bind mounts made by the system disk
// script, one "<source> <target>" pair per line.
const systemDiskMarkerPath = "/etc/primus-safe/system-disk"

// systemDiskScriptHeader holds the settings and helpers shared by the system disk scripts.
// kubelet and containerd that were stopped by stop_services are started again when the script
// exits.
const systemDiskScriptHeader = `set -eu
exec 2>&1
started=""
trap 'for svc in $started; do systemctl start "$svc" || true; done' EXIT
same_dir() { [ "$(stat -L -c %d:%i "$1")" = "$(stat -L -c %d:%i "$2")" ]; }
stop_services() {
  for svc in kubelet containerd; do
    if systemctl is-active --quiet "$svc" 2>/dev/null; then
      started="$svc $started"
      systemctl stop "$svc"
    fi
  done
}
`

// systemDiskBindScriptBody bind-mounts each directory of $targets from the directory of the same
// name under $base and records the bind mounts in /etc/fstab, ordered after the mount of $base.
// A directory that is already bound is left as it is. A directory under $base must be empty to
// be bound. The script changes nothing when /etc/fstab mounts something else on a target.
// kubelet and containerd are stopped while a directory is mounted. Each bind mount made by the
// script is listed in $marker.
const systemDiskBindScriptBody = `fstab_sources() {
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
  stop_services
  mkdir -p "$(dirname "$marker")"
  for dst in $pending; do
    src="$base/$(basename "$dst")"
    mount --bind "$src" "$dst"
    grep -qxF "$src $dst" "$marker" 2>/dev/null || echo "$src $dst" >> "$marker"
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

// systemDiskRestoreScriptBody removes the bind mounts listed in $marker: it unmounts each listed
// target of $targets that is still bound to its source, removes the matching /etc/fstab entries
// and deletes $marker. Bind mounts that are not listed in $marker are left as they are.
// kubelet and containerd are stopped while a directory is unmounted.
const systemDiskRestoreScriptBody = `[ -s "$marker" ] || exit 0
pending=""
while read -r src dst _; do
  case " $targets " in *" $dst "*) ;; *) continue ;; esac
  case " $pending " in *" $dst "*) continue ;; esac
  if mountpoint -q "$dst" && [ -d "$src" ] && same_dir "$src" "$dst"; then
    pending="$pending $dst"
  fi
done < "$marker"
if [ -n "$pending" ]; then
  stop_services
  for dst in $pending; do
    umount "$dst"
  done
fi
if [ -f /etc/fstab ]; then
  tmp=$(mktemp)
  while read -r src dst _; do
    case " $targets " in *" $dst "*) ;; *) continue ;; esac
    awk -v s="$src" -v d="$dst" '{ a = $1; b = $2; sub(/\/+$/, "", a); sub(/\/+$/, "", b); if ($1 !~ /^#/ && a == s && b == d) next; print }' /etc/fstab > "$tmp"
    cat "$tmp" > /etc/fstab
  done < "$marker"
  rm -f "$tmp"
fi
rm -f "$marker"
`

// systemDiskScript builds the remote script for the system directories of a node. With a
// mountPath the directories are placed under it. With an empty mountPath the bind mounts made
// by an earlier run are removed.
func systemDiskScript(mountPath string) string {
	vars := "targets=" + shellQuote(strings.Join(v1.SystemDiskDirs, " ")) + "\n" +
		"marker=" + shellQuote(systemDiskMarkerPath) + "\n"
	if mountPath == "" {
		return vars + systemDiskScriptHeader + systemDiskRestoreScriptBody
	}
	return "base=" + shellQuote(mountPath) + "\n" + vars + systemDiskScriptHeader + systemDiskBindScriptBody
}

// getNodeFlavorOfNode returns the flavor of the node, or nil when the node has no flavor.
func (r *ClusterBaseReconciler) getNodeFlavorOfNode(ctx context.Context, node *v1.Node) (*v1.NodeFlavor, error) {
	name := node.GetSpecNodeFlavor()
	if name == "" {
		return nil, nil
	}
	nf := &v1.NodeFlavor{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, nf); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return nf, nil
}

// prepareSystemDisk applies the system disk selection of the node's flavor. With the data disk
// selected, the containerd and kubelet directories of the node are placed on the data disk.
// With the root disk selected, the bind mounts made by an earlier selection of the data disk
// are removed. A node without a flavor is left as it is.
func (r *ClusterBaseReconciler) prepareSystemDisk(ctx context.Context, node *v1.Node) error {
	nf, err := r.getNodeFlavorOfNode(ctx, node)
	if err != nil || nf == nil {
		return err
	}
	mountPath := nf.GetSystemDiskMountPath()
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()

	if err = r.executeSSHCommand(sshClient, systemDiskScript(mountPath)); err != nil {
		return fmt.Errorf("failed to apply the system disk selection of node %s: %w", node.Name, err)
	}
	if mountPath != "" {
		klog.Infof("node %s: system directories %v are on %s", node.Name, v1.SystemDiskDirs, mountPath)
	}
	return nil
}
