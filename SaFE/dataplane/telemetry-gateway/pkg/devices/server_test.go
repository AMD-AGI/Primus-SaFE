/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package devices

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/lib/pq"

	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/proto"
)

func TestReportNodeName(t *testing.T) {
	if got := reportNodeName("node-a", "node-b"); got != "node-a" {
		t.Fatalf("prefer request name: got %q", got)
	}
	if got := reportNodeName("", " ", "node-b"); got != "node-b" {
		t.Fatalf("fallback to item name: got %q", got)
	}
	if got := reportNodeName("  ", "", " "); got != "" {
		t.Fatalf("empty stays empty: got %q", got)
	}
}

// closedStore fails every statement without a database behind it.
func closedStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("postgres", "host=127.0.0.1 port=1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return NewStore(db)
}

func TestReportsWithoutANodeNameWriteNothing(t *testing.T) {
	s := NewGRPCServer(closedStore(t), func() { t.Error("onBindingsChanged ran for an empty report") })
	ctx := context.Background()
	if _, err := s.ReportDevices(ctx, &pb.ReportDevicesRequest{Devices: []*pb.Device{{DeviceType: "gpu", Address: "a"}}}); err != nil {
		t.Errorf("ReportDevices: %v", err)
	}
	if _, err := s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{Bindings: []*pb.PodDevice{{PodUid: "p"}}}); err != nil {
		t.Errorf("ReportPodDevices: %v", err)
	}
	if _, err := s.ReportContainers(ctx, &pb.ReportContainersRequest{Containers: []*pb.Container{{ContainerId: "c"}}}); err != nil {
		t.Errorf("ReportContainers: %v", err)
	}
	if _, err := s.ReportSpurJobs(ctx, &pb.ReportSpurJobsRequest{Jobs: []*pb.SpurJob{{JobId: "1"}}}); err != nil {
		t.Errorf("ReportSpurJobs: %v", err)
	}
	if _, err := s.ReportMounts(ctx, &pb.ReportMountsRequest{Mounts: []*pb.Mount{{MountPoint: "/m", Identity: "i"}}}); err != nil {
		t.Errorf("ReportMounts: %v", err)
	}
}

func TestReportsReturnTheDatabaseError(t *testing.T) {
	s := NewGRPCServer(closedStore(t), nil)
	ctx := context.Background()
	if _, err := s.ReportDevices(ctx, &pb.ReportDevicesRequest{NodeName: "n", Devices: []*pb.Device{{DeviceType: "gpu", Address: "a"}}}); err == nil {
		t.Error("ReportDevices hid the error")
	}
	if _, err := s.ReportPodDevices(ctx, &pb.ReportPodDevicesRequest{NodeName: "n"}); err == nil {
		t.Error("ReportPodDevices hid the error")
	}
	if _, err := s.ReportContainers(ctx, &pb.ReportContainersRequest{NodeName: "n"}); err == nil {
		t.Error("ReportContainers hid the error")
	}
	if _, err := s.ReportSpurJobs(ctx, &pb.ReportSpurJobsRequest{NodeName: "n"}); err == nil {
		t.Error("ReportSpurJobs hid the error")
	}
	if _, err := s.ReportMounts(ctx, &pb.ReportMountsRequest{NodeName: "n", Mounts: []*pb.Mount{{MountPoint: "/m", Identity: "i"}}}); err == nil {
		t.Error("ReportMounts hid the error")
	}
	if err := closedStore(t).UpdateNodeAddress(ctx, "n", "192.0.2.1"); err == nil {
		t.Error("UpdateNodeAddress hid the error")
	}
	if err := closedStore(t).UpdateNodeAddress(ctx, "", ""); err != nil {
		t.Errorf("UpdateNodeAddress without a node: %v", err)
	}
	if _, err := closedStore(t).UpsertDevices(ctx, "", []Device{{DeviceType: "gpu"}}); err == nil {
		t.Error("UpsertDevices accepted devices without a node")
	}
	if n, err := closedStore(t).UpsertDevices(ctx, "n", nil); n != 0 || err != nil {
		t.Errorf("UpsertDevices(nil) = %d, %v", n, err)
	}
}
