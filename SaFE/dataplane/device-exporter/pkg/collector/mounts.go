/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// sharedFSTypes are filesystems reachable from more than one node. The value is
// the storage kind reported for them.
var sharedFSTypes = map[string]string{
	"nfs":       "nfs",
	"nfs4":      "nfs",
	"lustre":    "lustre",
	"gpfs":      "gpfs",
	"ceph":      "ceph",
	"wekafs":    "weka",
	"beegfs":    "beegfs",
	"glusterfs": "gluster",
}

// localFSTypes are filesystems backed by a disk in this machine.
var localFSTypes = map[string]struct{}{
	"ext2": {}, "ext3": {}, "ext4": {}, "xfs": {}, "btrfs": {}, "zfs": {}, "f2fs": {},
}

// excludedMountPrefixes are paths whose mounts belong to a container runtime
// rather than to a workload.
var excludedMountPrefixes = []string{
	"/var/lib/docker",
	"/var/lib/containerd",
	"/run",
}

// excludedMountPatterns match kubelet's per-pod volume tree wherever it lives.
// Matching on the shape of the path rather than on a root prefix is deliberate:
// kubelet's root is configurable and on this fleet it sits under
// /mnt/m2m_nobackup/kubelet, so a /var/lib/kubelet prefix caught none of it and
// 208 per-pod bind mounts leaked into the inventory.
//
// Two things make that tree actively harmful to record. Its NFS entries mount a
// subdirectory of an export, which yields a second identity for a filesystem
// already inventoried under its own mount point -- the 360T export was counted
// twice, putting the fleet's NFS total at 743T instead of 383T. Its block-device
// entries are CSI volumes that a node can only see as ext4/xfs over a device,
// so recording them would file a Ceph RBD volume as a local disk; identifying
// those needs the volume handle from the Kubernetes API.
var excludedMountPatterns = []string{
	"/kubelet/pods/",
	"/kubelet/plugins/",
	"/volume-subpaths/",
	"/volumes/kubernetes.io~",
}

const (
	// statfsBudget bounds how long a single capacity probe may take.
	statfsBudget = 3 * time.Second
	// maxMounts caps a single snapshot.
	maxMounts = 512
)

// MountCollector snapshots the node's data-bearing filesystems.
//
// Capacity is the awkward part. statfs against a hung NFS mount blocks in the
// kernel in uninterruptible sleep: the call cannot be cancelled, and a context
// deadline does nothing to it. So a probe runs on its own goroutine and is
// abandoned when it overruns, and inflight remembers which mount points already
// have one outstanding. A permanently hung mount therefore costs one stuck
// goroutine in total rather than one per collection cycle, and reports itself
// as unresponsive instead of stalling the whole snapshot.
type MountCollector struct {
	hostRoot string
	nodeName string

	mu       sync.Mutex
	inflight map[string]struct{}
}

// NewMountCollector returns a collector reading the host filesystem through
// hostRoot, which is where the node's own root is mounted into this container.
func NewMountCollector(hostRoot, nodeName string) *MountCollector {
	return &MountCollector{
		hostRoot: hostRoot,
		nodeName: nodeName,
		inflight: map[string]struct{}{},
	}
}

// Collect returns the node's current data-bearing mounts with their capacity:
// an empty slice when it has none, and an error when the mount table cannot be
// read, which must not be reported as a node without mounts.
func (c *MountCollector) Collect() ([]model.Mount, error) {
	entries, err := c.readMountInfo()
	if err != nil {
		return nil, fmt.Errorf("read host mount table: %w", err)
	}

	uuids := c.deviceUUIDs()
	out := make([]model.Mount, 0, len(entries))
	for _, e := range entries {
		kind, ok := classifyFS(e.fsType)
		if !ok || isExcludedMount(e.mountPoint) {
			continue
		}
		identity := c.identity(kind, e, uuids)
		if identity == "" {
			continue
		}
		m := model.Mount{
			NodeName:   c.nodeName,
			MountPoint: e.mountPoint,
			Identity:   identity,
			Kind:       kind,
			FSType:     e.fsType,
			Source:     e.source,
			Options:    e.options,
			ReadOnly:   hasOption(e.options, "ro"),
		}
		c.fillCapacity(&m)
		out = append(out, m)
		if len(out) >= maxMounts {
			slog.Warn("mount snapshot truncated", "limit", maxMounts)
			break
		}
	}
	return out, nil
}

// mountEntry is one line of the host's mount table.
type mountEntry struct {
	mountPoint string
	source     string
	fsType     string
	options    string
}

// readMountInfo parses PID 1's mountinfo, which is the host's mount table even
// though this process lives in its own namespace. mountinfo is used rather than
// /proc/mounts because it octal-escapes paths containing whitespace.
func (c *MountCollector) readMountInfo() ([]mountEntry, error) {
	path := filepath.Join(c.hostRoot, "proc", "1", "mountinfo")
	f, err := os.Open(path) //nolint:gosec // fixed path under the configured host root
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close() //nolint:errcheck // read-only

	var entries []mountEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		// mountinfo: <id> <parent> <maj:min> <root> <mount point> <options> \
		//            <optional...> - <fstype> <source> <super options>
		left, right, found := strings.Cut(sc.Text(), " - ")
		if !found {
			continue
		}
		lf := strings.Fields(left)
		rf := strings.Fields(right)
		if len(lf) < 6 || len(rf) < 2 {
			continue
		}
		entries = append(entries, mountEntry{
			mountPoint: unescapeMountField(lf[4]),
			source:     unescapeMountField(rf[1]),
			fsType:     rf[0],
			options:    lf[5],
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return entries, nil
}

// fillCapacity probes the mount, leaving the capacity fields zero and
// Responsive false when the probe overruns its budget or fails outright. Both
// mean the same thing to a reader -- no capacity was measured -- and reporting
// zero instead would be indistinguishable from a full disk. The two cases are
// separated in the logs, since a fleet-wide run of failed probes points at the
// host root not being mounted rather than at the storage.
func (c *MountCollector) fillCapacity(m *model.Mount) {
	c.mu.Lock()
	if _, busy := c.inflight[m.MountPoint]; busy {
		c.mu.Unlock()
		return
	}
	c.inflight[m.MountPoint] = struct{}{}
	c.mu.Unlock()

	type result struct {
		fs  syscall.Statfs_t
		err error
	}
	done := make(chan result, 1) // buffered so an abandoned probe can still exit
	go func() {
		var fs syscall.Statfs_t
		err := syscall.Statfs(filepath.Join(c.hostRoot, m.MountPoint), &fs)
		done <- result{fs: fs, err: err}
		c.mu.Lock()
		delete(c.inflight, m.MountPoint)
		c.mu.Unlock()
	}()

	select {
	case r := <-done:
		if r.err != nil {
			slog.Debug("statfs failed", "mount", m.MountPoint, "error", r.err)
			return
		}
		bs := int64(r.fs.Bsize) //nolint:unconvert // Bsize is int64 on amd64, int32 elsewhere
		m.Responsive = true
		m.TotalBytes = int64(r.fs.Blocks) * bs
		m.AvailBytes = int64(r.fs.Bavail) * bs
		m.UsedBytes = int64(r.fs.Blocks-r.fs.Bfree) * bs
		m.InodesTotal = int64(r.fs.Files)
		m.InodesUsed = int64(r.fs.Files - r.fs.Ffree)
	case <-time.After(statfsBudget):
		slog.Warn("statfs did not answer within budget; reporting mount as unresponsive",
			"mount", m.MountPoint, "budget", statfsBudget)
	}
}

// identity canonicalises the storage behind a mount so that the same export
// observed from any node yields the same string.
func (c *MountCollector) identity(kind string, e mountEntry, uuids map[string]string) string {
	if kind == "local" {
		// A local filesystem is only ever reachable from this node, so the node
		// name is part of its identity. The filesystem UUID survives the device
		// being renumbered across reboots, which the device path does not.
		dev := c.resolveDevice(e.source)
		if id := uuids[dev]; id != "" {
			return fmt.Sprintf("local://%s/%s", c.nodeName, id)
		}
		// Falling back to the device rather than the mount point matters: a node
		// routinely bind-mounts one filesystem at several paths (/ and
		// /home/ubuntu are both /dev/vda1 here), and keying on the path would
		// count one disk as several and inflate the fleet's total capacity.
		if strings.HasPrefix(dev, "/dev/") {
			return fmt.Sprintf("local://%s%s", c.nodeName, dev)
		}
		return fmt.Sprintf("local://%s%s", c.nodeName, e.mountPoint)
	}
	// Shared filesystems name themselves as <endpoint>:<export>; normalising the
	// separator to a slash is enough to make the result a stable URI.
	host, export, found := strings.Cut(e.source, ":")
	if !found {
		return fmt.Sprintf("%s://%s", kind, strings.TrimPrefix(e.source, "/"))
	}
	return fmt.Sprintf("%s://%s/%s", kind, host, strings.TrimPrefix(export, "/"))
}

// resolveDevice canonicalises a block device path to the name the kernel uses,
// following the one level of symlink that /dev/mapper and friends introduce. An
// LVM volume is mounted as /dev/mapper/<vg>-<lv> but indexed under /dev/dm-N, so
// without this the UUID lookup misses every logical volume.
func (c *MountCollector) resolveDevice(source string) string {
	if !strings.HasPrefix(source, "/dev/") {
		return source
	}
	target, err := os.Readlink(filepath.Join(c.hostRoot, source))
	if err != nil {
		return source
	}
	return "/dev/" + filepath.Base(target)
}

// deviceUUIDs maps a block device path to its filesystem UUID by resolving the
// /dev/disk/by-uuid symlinks.
func (c *MountCollector) deviceUUIDs() map[string]string {
	dir := filepath.Join(c.hostRoot, "dev", "disk", "by-uuid")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(ents))
	for _, ent := range ents {
		target, err := os.Readlink(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		out["/dev/"+filepath.Base(target)] = ent.Name()
	}
	return out
}

// classifyFS reports the storage kind for a filesystem type, and whether it
// holds data at all.
func classifyFS(fsType string) (string, bool) {
	if kind, ok := sharedFSTypes[fsType]; ok {
		return kind, true
	}
	if _, ok := localFSTypes[fsType]; ok {
		return "local", true
	}
	return "", false
}

func isExcludedMount(mountPoint string) bool {
	for _, p := range excludedMountPrefixes {
		if mountPoint == p || strings.HasPrefix(mountPoint, p+"/") {
			return true
		}
	}
	for _, p := range excludedMountPatterns {
		if strings.Contains(mountPoint, p) {
			return true
		}
	}
	return false
}

func hasOption(options, want string) bool {
	for _, o := range strings.Split(options, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// unescapeMountField decodes the octal escapes the kernel writes for space,
// tab, newline and backslash in mountinfo paths.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+4], "%o", &v); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
