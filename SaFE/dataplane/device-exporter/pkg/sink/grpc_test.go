/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package sink

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/proto"
)

// gateway records the requests of telemetry-gateway's DeviceService.
type gateway struct {
	pb.UnimplementedDeviceServiceServer
	mu         sync.Mutex
	devices    *pb.ReportDevicesRequest
	bindings   *pb.ReportPodDevicesRequest
	containers *pb.ReportContainersRequest
	jobs       *pb.ReportSpurJobsRequest
	mounts     *pb.ReportMountsRequest
}

func (g *gateway) ReportDevices(_ context.Context, r *pb.ReportDevicesRequest) (*pb.ReportDevicesResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.devices = r
	return &pb.ReportDevicesResponse{Accepted: int32(len(r.Devices))}, nil
}

func (g *gateway) ReportPodDevices(_ context.Context, r *pb.ReportPodDevicesRequest) (*pb.ReportPodDevicesResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bindings = r
	return &pb.ReportPodDevicesResponse{Accepted: int32(len(r.Bindings))}, nil
}

func (g *gateway) ReportContainers(_ context.Context, r *pb.ReportContainersRequest) (*pb.ReportContainersResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.containers = r
	return &pb.ReportContainersResponse{Accepted: int32(len(r.Containers))}, nil
}

func (g *gateway) ReportSpurJobs(_ context.Context, r *pb.ReportSpurJobsRequest) (*pb.ReportSpurJobsResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.jobs = r
	return &pb.ReportSpurJobsResponse{Accepted: int32(len(r.Jobs))}, nil
}

func (g *gateway) ReportMounts(_ context.Context, r *pb.ReportMountsRequest) (*pb.ReportMountsResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mounts = r
	return &pb.ReportMountsResponse{Accepted: int32(len(r.Mounts))}, nil
}

func serve(t *testing.T, srv pb.DeviceServiceServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	pb.RegisterDeviceServiceServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}

func TestGRPCSinkReportsEverySnapshot(t *testing.T) {
	g := &gateway{}
	s, err := NewGRPCSink(serve(t, g), "node-a", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	if err := s.PublishDevices(ctx, []model.Device{{NodeName: "node-a", DeviceType: "gpu", Address: "0000:05:00.0", Serial: "S0",
		UUID: "u", Model: "MI300X", Vendor: "AMD", NUMANode: 1, Attributes: map[string]string{"index": "0"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishPodDevices(ctx, []model.PodDevice{{PodUID: "pod-1", PodName: "p", PodNamespace: "team", ContainerID: "c1",
		NodeName: "node-a", DeviceType: "gpu", Address: "0000:05:00.0"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishContainers(ctx, []model.Container{{NodeName: "node-a", ContainerID: "c1", Name: "train", Image: "i", State: "running",
		PID: 42, JobID: "7001", GPU: true, Addresses: []string{"0000:05:00.0"}, InspectJSON: "{}"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishSpurJobs(ctx, []model.SpurJob{{NodeName: "node-a", JobID: "7001", SpurJobSh: "sh", SpurNsSh: "ns", SpoolMtime: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishMounts(ctx, []model.Mount{{NodeName: "node-a", MountPoint: "/shared", Identity: "nfs://192.0.2.2/shared", Kind: "nfs",
		FSType: "nfs4", Source: "192.0.2.2:/shared", Options: "rw", Responsive: true, TotalBytes: 100, UsedBytes: 10, AvailBytes: 90,
		InodesTotal: 5, InodesUsed: 1}}); err != nil {
		t.Fatal(err)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.devices.GetNodeName() != "node-a" || g.devices.GetNodeAddress() != "127.0.0.1" || g.devices.GetDevices()[0].GetNumaNode() != 1 ||
		g.devices.GetDevices()[0].GetAttributes()["index"] != "0" {
		t.Errorf("devices = %v", g.devices)
	}
	if g.bindings.GetBindings()[0].GetPodUid() != "pod-1" || g.containers.GetContainers()[0].GetJobId() != "7001" ||
		g.jobs.GetJobs()[0].GetSpurNsSh() != "ns" || g.mounts.GetMounts()[0].GetInodesUsed() != 1 {
		t.Errorf("bindings %v containers %v jobs %v mounts %v", g.bindings, g.containers, g.jobs, g.mounts)
	}
}

func TestGRPCSinkReturnsTheGatewayError(t *testing.T) {
	s, err := NewGRPCSink(serve(t, pb.UnimplementedDeviceServiceServer{}), "node-a", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for name, err := range map[string]error{
		"devices":    s.PublishDevices(ctx, nil),
		"bindings":   s.PublishPodDevices(ctx, nil),
		"containers": s.PublishContainers(ctx, nil),
		"jobs":       s.PublishSpurJobs(ctx, nil),
		"mounts":     s.PublishMounts(ctx, nil),
	} {
		if err == nil {
			t.Errorf("%s: the gateway's error was hidden", name)
		}
	}
	if err := (&GRPCSink{}).Close(); err != nil {
		t.Errorf("closing an unconnected sink: %v", err)
	}
}

func TestDetectOutboundIP(t *testing.T) {
	if got := detectOutboundIP("127.0.0.1:8085"); got != "127.0.0.1" {
		t.Errorf("detectOutboundIP = %q", got)
	}
	if got := detectOutboundIP("no-such-host.invalid:8085"); got != "" {
		t.Errorf("an unresolvable endpoint gave %q", got)
	}
	if _, err := NewGRPCSink("dns:///%%%", "node-a", time.Second); err == nil {
		t.Error("a malformed endpoint was accepted")
	}
}

func TestNodeAddressPrefersNodeIP(t *testing.T) {
	t.Setenv(NodeIPEnv, "192.0.2.7")
	if got := nodeAddress("127.0.0.1:8085"); got != "192.0.2.7" {
		t.Errorf("nodeAddress = %q, want NODE_IP", got)
	}
	g := &gateway{}
	s, err := NewGRPCSink(serve(t, g), "node-a", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PublishDevices(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.devices.GetNodeAddress() != "192.0.2.7" {
		t.Errorf("reported node address = %q", g.devices.GetNodeAddress())
	}
	t.Setenv(NodeIPEnv, "")
	if got := nodeAddress("127.0.0.1:8085"); got != "127.0.0.1" {
		t.Errorf("nodeAddress without NODE_IP = %q, want the outbound address", got)
	}
}

func TestLogSinkAcceptsEverything(t *testing.T) {
	var s Sink = LogSink{}
	ctx := context.Background()
	if s.PublishDevices(ctx, []model.Device{{}}) != nil || s.PublishPodDevices(ctx, []model.PodDevice{{}}) != nil ||
		s.PublishContainers(ctx, []model.Container{{}}) != nil || s.PublishSpurJobs(ctx, []model.SpurJob{{}}) != nil ||
		s.PublishMounts(ctx, []model.Mount{{}}) != nil {
		t.Error("LogSink returned an error")
	}
}
