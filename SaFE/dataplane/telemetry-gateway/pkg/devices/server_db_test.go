/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package devices

import (
	"context"
	"database/sql"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/proto"
)

func queryInt(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestReportDevicesUpsertsTheInventoryAndTheNodeAddress(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO nodes (node_name) VALUES ('node-a')`); err != nil {
		t.Fatal(err)
	}
	s := NewGRPCServer(NewStore(db), nil)
	resp, err := s.ReportDevices(ctx, &pb.ReportDevicesRequest{
		NodeName:    "node-a",
		NodeAddress: "192.0.2.10",
		Devices: []*pb.Device{
			{DeviceType: "gpu", Address: "0000:05:00.0", Serial: "s-0", Model: "MI300X", Vendor: "AMD", NumaNode: 0,
				Attributes: map[string]string{"gpu_id": "0"}},
			{DeviceType: "gpu", Address: "0000:15:00.0", Serial: "s-1"},
			{DeviceType: "rdma", Address: "0000:0c:00.0"},
		},
	})
	if err != nil || resp.GetAccepted() != 3 {
		t.Fatalf("ReportDevices = %v, %v", resp, err)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM device WHERE node_name = 'node-a' AND status = 'active'`); n != 3 {
		t.Errorf("active devices = %d, want 3", n)
	}
	var addr string
	if err := db.QueryRowContext(ctx, `SELECT address FROM nodes WHERE node_name = 'node-a'`).Scan(&addr); err != nil || addr != "192.0.2.10" {
		t.Errorf("node address = %q, %v", addr, err)
	}
}

func TestReportPodDevicesOpensAndClosesBindings(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	changed := 0
	s := NewGRPCServer(NewStore(db), func() { changed++ })
	if _, err := s.ReportDevices(ctx, &pb.ReportDevicesRequest{NodeName: "node-a", Devices: []*pb.Device{
		{DeviceType: "gpu", Address: "gpu-0"}, {DeviceType: "gpu", Address: "gpu-1"}, {DeviceType: "rdma", Address: "nic-0"},
	}}); err != nil {
		t.Fatal(err)
	}

	// pod-1 holds gpu-0 and the shared nic, pod-2 holds gpu-1; one binding names a device nobody reported.
	resp, err := s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{NodeName: "node-a", Bindings: []*pb.PodDevice{
		{PodUid: "pod-1", ContainerId: "c-1", DeviceType: "gpu", Address: "gpu-0"},
		{PodUid: "pod-1", ContainerId: "c-1", DeviceType: "rdma", Address: "nic-0"},
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "rdma", Address: "nic-0"},
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "gpu", Address: "gpu-1"},
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "gpu", Address: "gpu-unknown"},
	}})
	if err != nil || resp.GetAccepted() != 4 || resp.GetClosed() != 0 {
		t.Fatalf("first ReportPodDevices = %v, %v", resp, err)
	}

	// pod-1 is gone; its bindings close, including the one on the nic pod-2 still holds.
	resp, err = s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{NodeName: "node-a", Bindings: []*pb.PodDevice{
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "rdma", Address: "nic-0"},
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "gpu", Address: "gpu-1"},
	}})
	if err != nil || resp.GetAccepted() != 2 || resp.GetClosed() != 2 {
		t.Fatalf("second ReportPodDevices = %v, %v", resp, err)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM workload_instance_device WHERE instance_id = 'pod-1' AND end_at IS NOT NULL`); n != 2 {
		t.Errorf("closed pod-1 bindings = %d, want 2", n)
	}

	// The same snapshot again changes nothing and asks for no reload.
	if _, err = s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{NodeName: "node-a", Bindings: []*pb.PodDevice{
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "rdma", Address: "nic-0"},
		{PodUid: "pod-2", ContainerId: "c-2", DeviceType: "gpu", Address: "gpu-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if changed != 2 {
		t.Errorf("onBindingsChanged ran %d times after an unchanged push, want 2", changed)
	}

	// An empty snapshot closes everything left on the node.
	resp, err = s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{NodeName: "node-a"})
	if err != nil || resp.GetClosed() != 2 {
		t.Fatalf("empty ReportPodDevices = %v, %v", resp, err)
	}
	if changed != 3 {
		t.Errorf("onBindingsChanged ran %d times, want 3", changed)
	}
}

func TestOnlyAChangedContainerAsksForAReload(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	reloads := 0
	s := NewGRPCServer(NewStore(db), func() { reloads++ })
	snapshot := func(addrs ...string) *pb.ReportContainersRequest {
		return &pb.ReportContainersRequest{NodeName: "node-a", Containers: []*pb.Container{
			{ContainerId: "c-1", Name: "job-1", State: "running", JobId: "7001", Gpu: true, Addresses: addrs},
		}}
	}
	for i, step := range []struct {
		req  *pb.ReportContainersRequest
		want int
	}{
		{snapshot("gpu-0"), 1},          // new container
		{snapshot("gpu-0"), 1},          // unchanged
		{snapshot("gpu-0", "gpu-1"), 2}, // addresses changed
		{snapshot("gpu-0", "gpu-1"), 2}, // unchanged
	} {
		if _, err := s.ReportContainers(ctx, step.req); err != nil {
			t.Fatal(err)
		}
		if reloads != step.want {
			t.Errorf("step %d: %d reloads, want %d", i, reloads, step.want)
		}
	}
}

func TestReportContainersReconcilesTheNodesContainers(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewGRPCServer(NewStore(db), nil)
	resp, err := s.ReportContainers(ctx, &pb.ReportContainersRequest{NodeName: "node-a", Containers: []*pb.Container{
		{ContainerId: "c-1", Name: "job-1", Image: "train:1", State: "running", Pid: 100, JobId: "7001", Gpu: true,
			Addresses: []string{"gpu-0", "gpu-1"}, InspectJson: `{"Id":"c-1"}`},
		{ContainerId: "c-2", Name: "sidecar", State: "running"},
	}})
	if err != nil || resp.GetAccepted() != 2 {
		t.Fatalf("first ReportContainers = %v, %v", resp, err)
	}
	resp, err = s.ReportContainers(ctx, &pb.ReportContainersRequest{NodeName: "node-a", Containers: []*pb.Container{
		{ContainerId: "c-1", Name: "job-1", State: "running", JobId: "7001", Gpu: true, Addresses: []string{"gpu-0"}},
	}})
	if err != nil || resp.GetAccepted() != 1 || resp.GetClosed() != 1 {
		t.Fatalf("second ReportContainers = %v, %v", resp, err)
	}
	resp, err = s.ReportContainers(ctx, &pb.ReportContainersRequest{NodeName: "node-a"})
	if err != nil || resp.GetClosed() != 1 {
		t.Fatalf("empty ReportContainers = %v, %v", resp, err)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM container WHERE node_name = 'node-a' AND end_at IS NULL`); n != 0 {
		t.Errorf("open containers = %d, want 0", n)
	}
}

func TestReportSpurJobsReconcilesTheNodesJobs(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewGRPCServer(NewStore(db), nil)
	resp, err := s.ReportSpurJobs(ctx, &pb.ReportSpurJobsRequest{Jobs: []*pb.SpurJob{
		{NodeName: "node-a", JobId: "7001", SpurJobSh: "#!/bin/sh\ntrain", SpurNsSh: "ns", SpoolMtime: 1700000000},
		{NodeName: "node-a", JobId: "7002"},
	}})
	if err != nil || resp.GetAccepted() != 2 {
		t.Fatalf("first ReportSpurJobs = %v, %v", resp, err)
	}
	resp, err = s.ReportSpurJobs(ctx, &pb.ReportSpurJobsRequest{NodeName: "node-a", Jobs: []*pb.SpurJob{{JobId: "7002"}}})
	if err != nil || resp.GetAccepted() != 1 || resp.GetClosed() != 1 {
		t.Fatalf("second ReportSpurJobs = %v, %v", resp, err)
	}
	resp, err = s.ReportSpurJobs(ctx, &pb.ReportSpurJobsRequest{NodeName: "node-a"})
	if err != nil || resp.GetClosed() != 1 {
		t.Fatalf("empty ReportSpurJobs = %v, %v", resp, err)
	}
}

func TestReportMountsDeduplicatesVolumesAndPrunesUnmounted(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	s := NewGRPCServer(NewStore(db), nil)
	nfs := func(node, path string, responsive bool, used int64) *pb.Mount {
		return &pb.Mount{NodeName: node, MountPoint: path, Identity: "nfs://192.0.2.2/shared", Kind: "nfs", FsType: "nfs4",
			Source: "192.0.2.2:/shared", Responsive: responsive, TotalBytes: 1000, UsedBytes: used, AvailBytes: 1000 - used}
	}
	resp, err := s.ReportMounts(ctx, &pb.ReportMountsRequest{NodeName: "node-a", Mounts: []*pb.Mount{
		nfs("node-a", "/shared", true, 100),
		nfs("node-a", "/mnt/shared", false, 0),
		{MountPoint: "/data", Identity: "dev:nvme0n1", Kind: "local", FsType: "xfs", Responsive: true, TotalBytes: 50},
		{MountPoint: "", Identity: "skipped"},
	}})
	if err != nil || resp.GetAccepted() != 3 {
		t.Fatalf("node-a ReportMounts = %v, %v", resp, err)
	}
	// A second node mounting the same export shares the volume row.
	if _, err := s.ReportMounts(ctx, &pb.ReportMountsRequest{NodeName: "node-b", Mounts: []*pb.Mount{nfs("node-b", "/shared", false, 0)}}); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM storage_volume`); n != 2 {
		t.Errorf("volumes = %d, want 2", n)
	}
	// The unresponsive probe kept the reading of the responsive one.
	if n := queryInt(t, db, `SELECT used_bytes FROM storage_volume WHERE identity = 'nfs://192.0.2.2/shared'`); n != 100 {
		t.Errorf("used_bytes = %d, want the responsive reading 100", n)
	}
	// node-a unmounts /data and /mnt/shared.
	if _, err := s.ReportMounts(ctx, &pb.ReportMountsRequest{NodeName: "node-a", Mounts: []*pb.Mount{nfs("node-a", "/shared", true, 100)}}); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM storage_mount WHERE node_name = 'node-a'`); n != 1 {
		t.Errorf("node-a mounts = %d, want 1", n)
	}
	// Nothing readable, or nothing usable, is not an empty snapshot.
	for _, req := range []*pb.ReportMountsRequest{{NodeName: "node-a"}, {NodeName: "node-a", Mounts: []*pb.Mount{{MountPoint: "/x"}}}} {
		if resp, err := s.ReportMounts(ctx, req); err != nil || resp.GetAccepted() != 0 {
			t.Errorf("ReportMounts(%v) = %v, %v", req, resp, err)
		}
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM storage_mount WHERE node_name = 'node-a'`); n != 1 {
		t.Errorf("node-a mounts after empty reports = %d, want 1", n)
	}
}
