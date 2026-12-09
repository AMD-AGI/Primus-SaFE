/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// mustCollect collects the mounts, failing the test on an error.
func mustCollect(t *testing.T, c *MountCollector) []model.Mount {
	t.Helper()
	got, err := c.Collect()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// writeHostRoot lays out a fake host root containing the given mountinfo body.
func writeHostRoot(t *testing.T, mountinfo string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "proc", "1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mountinfo"), []byte(mountinfo), 0o600); err != nil {
		t.Fatalf("write mountinfo: %v", err)
	}
	return root
}

func TestCollectFiltersAndIdentifies(t *testing.T) {
	// Lines taken from a real MI355 node, plus the pseudo filesystems that make
	// up the overwhelming majority of a node's mount table.
	const mountinfo = `21 27 0:20 / /proc rw,nosuid,relatime shared:5 - proc proc rw
22 27 0:21 / /sys rw,nosuid,relatime shared:6 - sysfs sysfs rw
23 27 0:5 / /dev rw,nosuid shared:2 - devtmpfs udev rw
26 22 0:23 / /sys/fs/cgroup rw,nosuid shared:9 - cgroup2 cgroup2 rw
27 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
30 27 0:26 / /dev/shm rw,nosuid,nodev shared:4 - tmpfs tmpfs rw
99 27 0:99 / /shared_nfs rw,relatime shared:60 - nfs4 192.0.2.2:/volumes/b2e6868e rw,vers=4.2
100 27 0:100 / /home rw,relatime shared:61 - nfs4 192.0.2.2:/volumes/b0a55a09 rw,vers=4.2
101 27 0:101 / /it-shared ro,relatime shared:62 - nfs 198.51.100.3:/exports/it rw
150 27 259:1 / /var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pvc-1/mount rw,relatime shared:70 - ext4 /dev/rbd0 rw
200 27 0:200 / /var/lib/containerd/io.containerd.runc/rootfs rw,relatime shared:80 - overlay overlay rw
`
	root := writeHostRoot(t, mountinfo)
	got := mustCollect(t, NewMountCollector(root, "node-013"))

	byPoint := map[string]string{} // mount point -> identity
	for _, m := range got {
		byPoint[m.MountPoint] = m.Identity
	}

	want := map[string]string{
		"/":           "local://node-013/dev/nvme0n1p2",
		"/shared_nfs": "nfs://192.0.2.2/volumes/b2e6868e",
		"/home":       "nfs://192.0.2.2/volumes/b0a55a09",
		"/it-shared":  "nfs://198.51.100.3/exports/it",
	}
	if len(got) != len(want) {
		t.Fatalf("collected %d mounts, want %d: %+v", len(got), len(want), byPoint)
	}
	for point, identity := range want {
		if byPoint[point] != identity {
			t.Errorf("mount %s: identity = %q, want %q", point, byPoint[point], identity)
		}
	}

	// Pseudo, ephemeral and kubelet-managed filesystems must not appear. tmpfs is
	// excluded outright, and the kubelet tree is where a CSI volume would be
	// misread as a local disk.
	for _, unwanted := range []string{"/proc", "/sys", "/dev", "/dev/shm", "/sys/fs/cgroup",
		"/var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pvc-1/mount",
		"/var/lib/containerd/io.containerd.runc/rootfs"} {
		if _, found := byPoint[unwanted]; found {
			t.Errorf("mount %s should have been filtered out", unwanted)
		}
	}
}

func TestCollectMarksReadOnlyAndProbesCapacity(t *testing.T) {
	root := writeHostRoot(t, ""+
		"27 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw\n"+
		"28 27 259:3 / /ro-disk ro,relatime shared:2 - xfs /dev/nvme0n1p3 rw\n")
	if err := os.MkdirAll(filepath.Join(root, "ro-disk"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	got := mustCollect(t, NewMountCollector(root, "node-a"))
	if len(got) != 2 {
		t.Fatalf("collected %d mounts, want 2", len(got))
	}
	for _, m := range got {
		// Both paths resolve under the temp root, so statfs answers and the
		// capacity fields must be populated rather than left at zero.
		if !m.Responsive {
			t.Errorf("mount %s: Responsive = false, want true", m.MountPoint)
		}
		if m.TotalBytes <= 0 {
			t.Errorf("mount %s: TotalBytes = %d, want > 0", m.MountPoint, m.TotalBytes)
		}
		if m.UsedBytes+m.AvailBytes > m.TotalBytes {
			t.Errorf("mount %s: used+avail = %d exceeds total %d",
				m.MountPoint, m.UsedBytes+m.AvailBytes, m.TotalBytes)
		}
		wantRO := m.MountPoint == "/ro-disk"
		if m.ReadOnly != wantRO {
			t.Errorf("mount %s: ReadOnly = %v, want %v", m.MountPoint, m.ReadOnly, wantRO)
		}
	}
}

func TestReadMountInfoUnescapesPaths(t *testing.T) {
	// The kernel octal-escapes whitespace in mountinfo paths.
	root := writeHostRoot(t,
		`27 1 259:2 / /mnt/my\040disk rw,relatime shared:1 - ext4 /dev/sdb1 rw`+"\n")
	entries, err := NewMountCollector(root, "node-a").readMountInfo()
	if err != nil {
		t.Fatalf("readMountInfo: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("parsed %d entries, want 1", len(entries))
	}
	if entries[0].mountPoint != "/mnt/my disk" {
		t.Errorf("mount point = %q, want %q", entries[0].mountPoint, "/mnt/my disk")
	}
	if entries[0].source != "/dev/sdb1" || entries[0].fsType != "ext4" {
		t.Errorf("unexpected source/fstype: %q %q", entries[0].source, entries[0].fsType)
	}
}

// A mount listed in the table but not reachable through the host root is
// reported with no capacity rather than with a zero that reads like a full disk.
func TestUnreachableMountReportsNoCapacity(t *testing.T) {
	root := writeHostRoot(t,
		"28 27 259:3 / /ro-disk rw,relatime shared:2 - xfs /dev/nvme0n1p3 rw\n")
	got := mustCollect(t, NewMountCollector(root, "node-a"))
	if len(got) != 1 {
		t.Fatalf("collected %d mounts, want 1", len(got))
	}
	if got[0].Responsive {
		t.Errorf("Responsive = true, want false for an unreachable mount")
	}
	if got[0].TotalBytes != 0 || got[0].UsedBytes != 0 {
		t.Errorf("capacity = %d/%d, want zero when no reading was taken",
			got[0].UsedBytes, got[0].TotalBytes)
	}
	// The mount itself is still reported: knowing it exists and cannot be probed
	// is the point.
	if got[0].Identity == "" {
		t.Error("Identity is empty; an unprobed mount must still be inventoried")
	}
}

// The mount table and /dev layout here are copied from a live node. Both cases
// it covers were found by running the collector against that node and neither
// is hypothetical: one filesystem bind-mounted at several paths must resolve to
// a single volume, or the fleet's total capacity is inflated by counting the
// same disk repeatedly.
func TestLocalIdentityDeduplicatesOneFilesystem(t *testing.T) {
	root := writeHostRoot(t, ""+
		// / and /home/ubuntu are the same ext4 filesystem on /dev/vda1.
		"27 1 259:2 / / rw,relatime shared:1 - ext4 /dev/vda1 rw\n"+
		"36 27 259:2 /ubuntu /home/ubuntu rw,relatime shared:2 - ext4 /dev/vda1 rw\n"+
		"40 27 259:6 / /boot rw,relatime shared:3 - ext4 /dev/vda16 rw\n"+
		// An LVM volume is mounted through /dev/mapper but indexed under /dev/dm-N.
		"44 27 253:8 / /mnt/nobackup rw,relatime shared:4 - xfs /dev/mapper/nvme_vg-nvme_lv rw\n")

	byUUID := filepath.Join(root, "dev", "disk", "by-uuid")
	if err := os.MkdirAll(filepath.Join(root, "dev", "mapper"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.MkdirAll(byUUID, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for target, uuid := range map[string]string{
		"../../vda1":  "uuid-root",
		"../../vda16": "uuid-boot",
		"../../dm-8":  "uuid-nvme",
	} {
		if err := os.Symlink(target, filepath.Join(byUUID, uuid)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	if err := os.Symlink("../dm-8", filepath.Join(root, "dev", "mapper", "nvme_vg-nvme_lv")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	byPoint := map[string]string{}
	for _, m := range mustCollect(t, NewMountCollector(root, "node-a")) {
		byPoint[m.MountPoint] = m.Identity
	}

	if byPoint["/"] != byPoint["/home/ubuntu"] {
		t.Errorf("one filesystem produced two identities: / = %q, /home/ubuntu = %q",
			byPoint["/"], byPoint["/home/ubuntu"])
	}
	if want := "local://node-a/uuid-root"; byPoint["/"] != want {
		t.Errorf("/ identity = %q, want %q", byPoint["/"], want)
	}
	if want := "local://node-a/uuid-boot"; byPoint["/boot"] != want {
		t.Errorf("/boot identity = %q, want %q", byPoint["/boot"], want)
	}
	// Reached only by following /dev/mapper/nvme_vg-nvme_lv to /dev/dm-8.
	if want := "local://node-a/uuid-nvme"; byPoint["/mnt/nobackup"] != want {
		t.Errorf("LVM identity = %q, want %q", byPoint["/mnt/nobackup"], want)
	}
}

// Without a UUID to key on, two paths backed by the same device must still
// collapse to one identity.
func TestLocalIdentityFallsBackToDeviceNotMountPoint(t *testing.T) {
	root := writeHostRoot(t, ""+
		"27 1 259:2 / / rw,relatime shared:1 - ext4 /dev/vda1 rw\n"+
		"36 27 259:2 /ubuntu /home/ubuntu rw,relatime shared:2 - ext4 /dev/vda1 rw\n")

	byPoint := map[string]string{}
	for _, m := range mustCollect(t, NewMountCollector(root, "node-a")) {
		byPoint[m.MountPoint] = m.Identity
	}
	if byPoint["/"] != byPoint["/home/ubuntu"] {
		t.Errorf("same device produced two identities: %q vs %q", byPoint["/"], byPoint["/home/ubuntu"])
	}
	if want := "local://node-a/dev/vda1"; byPoint["/"] != want {
		t.Errorf("fallback identity = %q, want %q", byPoint["/"], want)
	}
}

// Kubelet's root is configurable, and on this fleet it is under
// /mnt/m2m_nobackup rather than /var/lib. These lines are copied from the live
// cluster, where a prefix-based filter missed them entirely: the NFS subpath
// entry registered a second identity for an export already inventoried at
// /shared_nfs and doubled its capacity in the fleet total.
func TestKubeletTreeExcludedWhereverItsRootIs(t *testing.T) {
	const kubeletRoot = "/mnt/m2m_nobackup/kubelet"
	root := writeHostRoot(t, ""+
		"27 1 259:2 / / rw,relatime shared:1 - ext4 /dev/vda1 rw\n"+
		"44 27 253:8 / /mnt/m2m_nobackup rw,relatime shared:4 - xfs /dev/dm-8 rw\n"+
		"99 27 0:99 / /shared_nfs rw,relatime shared:60 - nfs 192.0.2.2:/volumes/b2e6868e rw\n"+
		"150 44 0:99 /users/abc "+kubeletRoot+"/pods/a5ba/volume-subpaths/hostpath-1/pytorch/5 rw,relatime shared:70 - nfs 192.0.2.2:/volumes/b2e6868e/users/abc rw\n"+
		"151 44 0:99 / "+kubeletRoot+"/pods/6e08/volumes/kubernetes.io~nfs/sharednfs rw,relatime shared:71 - nfs 192.0.2.2:/volumes/b2e6868e rw\n"+
		"152 44 259:1 / "+kubeletRoot+"/plugins/rbd.csi.ceph.com/mount rw,relatime shared:72 - ext4 /dev/rbd0 rw\n")

	var points, identities []string
	for _, m := range mustCollect(t, NewMountCollector(root, "node-a")) {
		points = append(points, m.MountPoint)
		identities = append(identities, m.Identity)
	}

	if len(points) != 3 {
		t.Fatalf("collected %d mounts, want 3: %v", len(points), points)
	}
	for _, p := range points {
		if strings.Contains(p, "/kubelet/") {
			t.Errorf("kubelet-managed mount %s was not filtered out", p)
		}
	}
	// The export must appear exactly once, not again under its subpath.
	seen := 0
	for _, id := range identities {
		if strings.HasPrefix(id, "nfs://") {
			seen++
		}
		if strings.Contains(id, "/users/abc") {
			t.Errorf("subpath mount produced a second identity for one export: %s", id)
		}
	}
	if seen != 1 {
		t.Errorf("one NFS export produced %d volumes, want 1", seen)
	}
}

func TestMissingHostRootDoesNotPanic(t *testing.T) {
	if got, err := NewMountCollector("/nonexistent-host-root", "node-a").Collect(); err == nil || got != nil {
		t.Errorf("Collect() = %+v, want an error when the mount table is unreadable", got)
	}
}
