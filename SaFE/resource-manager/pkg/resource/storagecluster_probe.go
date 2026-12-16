/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	diskProbeAppLabel  = "app.kubernetes.io/name"
	diskProbeAppName   = "primus-safe-disk-probe"
	diskProbeContainer = storageTaskContainer
	diskProbeTimeout   = 5 * time.Minute
	// diskProbeMaxAge is how long the inventory of a finished probe pod is used before probing again.
	diskProbeMaxAge     = 10 * time.Minute
	diskProbeLinkPrefix = "LINK "
	diskProbeOsdPrefix  = "OSD "
	// diskSizeTolerance is the share of the flavor disk size a device may differ by and still match.
	diskSizeTolerance = 0.05

	// diskProbeScript lists the block devices of the host, every udev symlink with its target, and the
	// storage daemon id and Ceph cluster id recorded on every whole disk that holds a storage daemon.
	diskProbeScript = `lsblk --bytes --pairs --output NAME,KNAME,TYPE,SIZE,FSTYPE,MOUNTPOINT,RO,PKNAME
for l in $(find /dev/disk -type l 2>/dev/null); do echo "LINK $l $(readlink -f "$l")"; done
for d in $(lsblk --bytes --noheadings --nodeps --output KNAME,TYPE,SIZE | awk '$2 == "disk" && $3 > 0 {print $1}'); do
  label=$(timeout 20 ceph-bluestore-tool show-label --dev "/dev/$d" 2>/dev/null) || continue
  id=$(echo "$label" | sed -n 's/.*"whoami": *"\([0-9]*\)".*/\1/p' | head -n 1)
  fsid=$(echo "$label" | sed -n 's/.*"ceph_fsid": *"\([^"]*\)".*/\1/p' | head -n 1)
  if [ -n "$id$fsid" ]; then echo "OSD $d id=$id fsid=$fsid"; fi
done
exit 0`
)

var (
	lsblkPairRegexp = regexp.MustCompile(`(\w+)="([^"]*)"`)
	osdLabelRegexp  = regexp.MustCompile(`^OSD (\S+) id=(\S*) fsid=(\S*)$`)
	// defaultDevicePathPrefixes are the udev symlink locations tried in order when naming a new device.
	defaultDevicePathPrefixes = []string{"/dev/disk/by-path/", "/dev/disk/by-id/wwn-", "/dev/disk/by-id/"}
)

// blockDevice is a block device reported by the disk probe.
type blockDevice struct {
	kname       string
	devType     string
	size        int64
	fsType      string
	mountpoint  string
	readOnly    bool
	hasChildren bool
	// hasOsd tells whether a storage daemon is recorded on the device
	hasOsd bool
}

// osdLabel is the storage daemon recorded on a data disk.
type osdLabel struct {
	// id of the storage daemon
	id string
	// fsid of the Ceph cluster the daemon belongs to
	fsid string
}

// diskInventory is the block devices of a node and the udev symlinks pointing to them.
type diskInventory struct {
	devices []blockDevice
	// links maps a symlink path to the kernel device path it resolves to
	links map[string]string
	// osds maps the kernel name of a disk to the storage daemon recorded on it
	osds map[string]osdLabel
}

// parseDiskInventory parses the output of the disk probe script.
func parseDiskInventory(output string) *diskInventory {
	inv := &diskInventory{links: map[string]string{}, osds: map[string]osdLabel{}}
	parents := map[string]struct{}{}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, diskProbeOsdPrefix) {
			if m := osdLabelRegexp.FindStringSubmatch(line); m != nil {
				inv.osds[m[1]] = osdLabel{id: m[2], fsid: m[3]}
			}
			continue
		}
		if strings.HasPrefix(line, diskProbeLinkPrefix) {
			if parts := strings.Fields(line); len(parts) == 3 {
				inv.links[parts[1]] = parts[2]
			}
			continue
		}
		fields := map[string]string{}
		for _, m := range lsblkPairRegexp.FindAllStringSubmatch(line, -1) {
			fields[m[1]] = m[2]
		}
		if fields["KNAME"] == "" {
			continue
		}
		if parent := fields["PKNAME"]; parent != "" {
			parents[parent] = struct{}{}
		}
		size, _ := strconv.ParseInt(fields["SIZE"], 10, 64)
		inv.devices = append(inv.devices, blockDevice{
			kname:      fields["KNAME"],
			devType:    fields["TYPE"],
			size:       size,
			fsType:     fields["FSTYPE"],
			mountpoint: fields["MOUNTPOINT"],
			readOnly:   fields["RO"] == "1",
		})
	}
	for i := range inv.devices {
		_, inv.devices[i].hasChildren = parents[inv.devices[i].kname]
		_, inv.devices[i].hasOsd = inv.osds[inv.devices[i].kname]
	}
	return inv
}

// isBlank reports whether the device is a whole disk carrying no partition, filesystem, mount or
// storage daemon.
func (d blockDevice) isBlank() bool {
	return d.devType == "disk" && d.size > 0 && !d.readOnly && !d.hasChildren && !d.hasOsd &&
		d.fsType == "" && d.mountpoint == ""
}

// matchesSize reports whether the device size is within the tolerance of the flavor disk size.
func (d blockDevice) matchesSize(want resource.Quantity) bool {
	target := float64(want.Value())
	if target <= 0 {
		return false
	}
	diff := float64(d.size) - target
	if diff < 0 {
		diff = -diff
	}
	return diff <= target*diskSizeTolerance
}

// kernelPath resolves a device name of the storage spec to the kernel device path on the node.
func (inv *diskInventory) kernelPath(name string) string {
	if target, ok := inv.links[name]; ok {
		return target
	}
	if strings.HasPrefix(name, "/dev/") {
		return name
	}
	return "/dev/" + name
}

// osdOn returns the storage daemon recorded on a device of the storage spec, and the device itself. The
// device is nil when the node has no such device.
func (inv *diskInventory) osdOn(name string) (osdLabel, *blockDevice) {
	kname := strings.TrimPrefix(inv.kernelPath(name), "/dev/")
	for i := range inv.devices {
		if inv.devices[i].kname == kname {
			return inv.osds[kname], &inv.devices[i]
		}
	}
	return osdLabel{}, nil
}

// stablePath returns the udev symlink used to name the device, preferring the given prefixes in order.
// The kernel device path is returned when no symlink matches.
func (inv *diskInventory) stablePath(kname string, prefixes []string) string {
	target := "/dev/" + kname
	var candidates []string
	for link, t := range inv.links {
		if t == target {
			candidates = append(candidates, link)
		}
	}
	sort.Strings(candidates)
	for _, prefix := range prefixes {
		for _, link := range candidates {
			if strings.HasPrefix(link, prefix) {
				return link
			}
		}
	}
	return target
}

// selectBlankDisks returns the device paths of count blank disks that match the flavor data disk and
// are not among the devices already used. The second result is the number of matching blank disks.
func (inv *diskInventory) selectBlankDisks(dataDisk *v1.DiskFlavor, used []string, prefixes []string, count int) ([]string, int) {
	usedKernelPaths := map[string]struct{}{}
	for _, name := range used {
		usedKernelPaths[inv.kernelPath(name)] = struct{}{}
	}
	var paths []string
	for _, d := range inv.devices {
		if !d.isBlank() || !d.matchesSize(dataDisk.Quantity) {
			continue
		}
		if _, ok := usedKernelPaths["/dev/"+d.kname]; ok {
			continue
		}
		paths = append(paths, inv.stablePath(d.kname, prefixes))
	}
	sort.Strings(paths)
	found := len(paths)
	if found < count {
		return nil, found
	}
	return paths[:count], found
}

// devicePathPrefixes returns the symlink locations used to name new devices: the directories of the
// device names already in use first, then the default udev locations.
func devicePathPrefixes(existing map[string][]string) []string {
	var prefixes []string
	seen := map[string]struct{}{}
	for _, names := range existing {
		for _, name := range names {
			if !strings.HasPrefix(name, "/dev/disk/") {
				continue
			}
			dir := path.Dir(name) + "/"
			if _, ok := seen[dir]; !ok {
				seen[dir] = struct{}{}
				prefixes = append(prefixes, dir)
			}
		}
	}
	sort.Strings(prefixes)
	return append(prefixes, defaultDevicePathPrefixes...)
}

// diskProbePodName returns the name of the probe pod of a node for a storage cluster.
func diskProbePodName(storageCluster, k8sNode string) string {
	sum := sha256.Sum256([]byte(storageCluster + "/" + k8sNode))
	return "safe-disk-probe-" + hex.EncodeToString(sum[:])[:12]
}

// newDiskProbePod builds the one-shot privileged pod that lists the block devices of a node.
func newDiskProbePod(sc *v1.StorageCluster, namespace, k8sNode, image string) *corev1.Pod {
	pod := newNodeTaskPod(sc, namespace, k8sNode, image, diskProbePodName(sc.Name, k8sNode), diskProbeAppName, diskProbeScript, nil)
	pod.Spec.ActiveDeadlineSeconds = pointer.Int64(int64(diskProbeTimeout.Seconds()))
	return pod
}

// diskProbeResult is the outcome of the disk probe of one node.
type diskProbeResult struct {
	// done is false while the probe pod is still running
	done      bool
	inventory *diskInventory
	// failure describes why the probe produced no inventory
	failure string
}

// runDiskProbe creates the probe pod of a node when it is missing and returns its result once finished.
func runDiskProbe(ctx context.Context, factory *storageClients, sc *v1.StorageCluster,
	namespace, k8sNode, image string) (*diskProbeResult, error) {
	pods := factory.ClientSet().CoreV1().Pods(namespace)
	name := diskProbePodName(sc.Name, k8sNode)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = pods.Create(ctx, newDiskProbePod(sc, namespace, k8sNode, image), metav1.CreateOptions{})
		return &diskProbeResult{}, err
	}
	if err != nil {
		return nil, err
	}
	finished := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	if finished && time.Since(pod.CreationTimestamp.Time) > diskProbeMaxAge {
		err = pods.Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: pointer.Int64(0)})
		return &diskProbeResult{}, client.IgnoreNotFound(err)
	}
	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		raw, err := factory.PodLogs(ctx, namespace, name, &corev1.PodLogOptions{Container: diskProbeContainer})
		if err != nil {
			return nil, err
		}
		return &diskProbeResult{done: true, inventory: parseDiskInventory(string(raw))}, nil
	case corev1.PodFailed:
		return &diskProbeResult{done: true,
			failure: fmt.Sprintf("the disk probe on node %s failed: %s", k8sNode, podFailureReason(pod))}, nil
	}
	if time.Since(pod.CreationTimestamp.Time) > diskProbeTimeout {
		return &diskProbeResult{done: true,
			failure: fmt.Sprintf("the disk probe on node %s did not finish in %s", k8sNode, diskProbeTimeout)}, nil
	}
	return &diskProbeResult{}, nil
}

// podFailureReason returns the reason a pod failed, taken from the pod or its first terminated container.
func podFailureReason(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("exit code %d %s", t.ExitCode, t.Reason)
		}
	}
	if pod.Status.Reason != "" {
		return pod.Status.Reason
	}
	return string(pod.Status.Phase)
}

// deleteDiskProbePods removes the probe pods of a storage cluster.
func deleteDiskProbePods(ctx context.Context, kube kubernetes.Interface, sc *v1.StorageCluster, namespace string) error {
	return deleteStoragePods(ctx, kube, sc, namespace, diskProbeAppName)
}

// deleteStoragePods removes the one-shot pods of one kind that a storage cluster started.
func deleteStoragePods(ctx context.Context, kube kubernetes.Interface, sc *v1.StorageCluster, namespace, app string) error {
	selector := fmt.Sprintf("%s=%s,%s=%s", diskProbeAppLabel, app, v1.StorageClusterNameLabel, sc.Name)
	pods := kube.CoreV1().Pods(namespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return err
	}
	for i := range list.Items {
		err = pods.Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{GracePeriodSeconds: pointer.Int64(0)})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
