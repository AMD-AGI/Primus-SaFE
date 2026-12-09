/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package sink

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/proto"
)

// GRPCSink pushes device inventory and pod-device bindings to telemetry-gateway
// over the DeviceService gRPC API (ADR 0003 D5).
type GRPCSink struct {
	conn     *grpc.ClientConn
	client   pb.DeviceServiceClient
	nodeName string
	nodeAddr string
	timeout  time.Duration
}

// detectOutboundIP returns the local IP the kernel would use to reach the
// telemetry-gateway. A UDP "connect" only selects a source address; it sends no
// packets. This is the node IP the gateway/cluster observes and can route back
// to, so it is what Prometheus scrape targets must point at.
func detectOutboundIP(endpoint string) string {
	host := endpoint
	if h, _, err := net.SplitHostPort(endpoint); err == nil && h != "" {
		host = h
	}
	conn, err := net.Dial("udp", net.JoinHostPort(host, "80"))
	if err != nil {
		return ""
	}
	defer conn.Close()
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return ua.IP.String()
	}
	return ""
}

// NodeIPEnv names the node's IP. The DaemonSet sets it from status.hostIP: its pods are not on the host network, so
// the outbound address would be the pod's. The systemd install on Slurm/Spur nodes leaves it unset and detects it.
const NodeIPEnv = "NODE_IP"

// nodeAddress is NODE_IP when set, else the outbound IP towards the gateway.
func nodeAddress(endpoint string) string {
	if ip := os.Getenv(NodeIPEnv); ip != "" {
		return ip
	}
	return detectOutboundIP(endpoint)
}

// NewGRPCSink dials the telemetry-gateway device gRPC endpoint. The connection
// is lazy (grpc.NewClient); the first RPC establishes it.
func NewGRPCSink(endpoint, nodeName string, timeout time.Duration) (*GRPCSink, error) {
	conn, err := grpc.NewClient(endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("dial telemetry-gateway %s: %w", endpoint, err)
	}
	addr := nodeAddress(endpoint)
	if addr == "" {
		slog.Warn("could not detect node outbound IP; scrape targets will fall back to node name", "node", nodeName)
	} else {
		slog.Info("node address for scrape targets", "node", nodeName, "address", addr)
	}
	return &GRPCSink{
		conn:     conn,
		client:   pb.NewDeviceServiceClient(conn),
		nodeName: nodeName,
		nodeAddr: addr,
		timeout:  timeout,
	}, nil
}

// Close releases the underlying connection.
func (s *GRPCSink) Close() error {
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func (s *GRPCSink) PublishDevices(ctx context.Context, devices []model.Device) error {
	pbDevices := make([]*pb.Device, 0, len(devices))
	for _, d := range devices {
		pbDevices = append(pbDevices, &pb.Device{
			NodeName:   d.NodeName,
			DeviceType: d.DeviceType,
			Address:    d.Address,
			Serial:     d.Serial,
			Uuid:       d.UUID,
			Model:      d.Model,
			Vendor:     d.Vendor,
			NumaNode:   int32(d.NUMANode),
			Attributes: d.Attributes,
		})
	}

	rpcCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	resp, err := s.client.ReportDevices(rpcCtx, &pb.ReportDevicesRequest{
		NodeName:    s.nodeName,
		Devices:     pbDevices,
		NodeAddress: s.nodeAddr,
	})
	if err != nil {
		return fmt.Errorf("ReportDevices: %w", err)
	}
	slog.Debug("published device inventory", "sent", len(pbDevices), "accepted", resp.GetAccepted())
	return nil
}

func (s *GRPCSink) PublishContainers(ctx context.Context, containers []model.Container) error {
	pbContainers := make([]*pb.Container, 0, len(containers))
	for _, c := range containers {
		pbContainers = append(pbContainers, &pb.Container{
			NodeName:    c.NodeName,
			ContainerId: c.ContainerID,
			Name:        c.Name,
			Image:       c.Image,
			State:       c.State,
			Pid:         c.PID,
			JobId:       c.JobID,
			Gpu:         c.GPU,
			Addresses:   c.Addresses,
			InspectJson: c.InspectJSON,
		})
	}

	rpcCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	resp, err := s.client.ReportContainers(rpcCtx, &pb.ReportContainersRequest{
		NodeName:   s.nodeName,
		Containers: pbContainers,
	})
	if err != nil {
		return fmt.Errorf("ReportContainers: %w", err)
	}
	slog.Debug("published containers", "sent", len(pbContainers), "accepted", resp.GetAccepted(), "closed", resp.GetClosed())
	return nil
}

func (s *GRPCSink) PublishSpurJobs(ctx context.Context, jobs []model.SpurJob) error {
	pbJobs := make([]*pb.SpurJob, 0, len(jobs))
	for _, j := range jobs {
		pbJobs = append(pbJobs, &pb.SpurJob{
			NodeName:   j.NodeName,
			JobId:      j.JobID,
			SpurJobSh:  j.SpurJobSh,
			SpurNsSh:   j.SpurNsSh,
			SpoolMtime: j.SpoolMtime,
		})
	}

	rpcCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	resp, err := s.client.ReportSpurJobs(rpcCtx, &pb.ReportSpurJobsRequest{
		NodeName: s.nodeName,
		Jobs:     pbJobs,
	})
	if err != nil {
		return fmt.Errorf("ReportSpurJobs: %w", err)
	}
	slog.Debug("published spur jobs", "sent", len(pbJobs), "accepted", resp.GetAccepted(), "closed", resp.GetClosed())
	return nil
}

func (s *GRPCSink) PublishMounts(ctx context.Context, mounts []model.Mount) error {
	pbMounts := make([]*pb.Mount, 0, len(mounts))
	for _, m := range mounts {
		pbMounts = append(pbMounts, &pb.Mount{
			NodeName:    m.NodeName,
			MountPoint:  m.MountPoint,
			Identity:    m.Identity,
			Kind:        m.Kind,
			FsType:      m.FSType,
			Source:      m.Source,
			Options:     m.Options,
			ReadOnly:    m.ReadOnly,
			Responsive:  m.Responsive,
			TotalBytes:  m.TotalBytes,
			UsedBytes:   m.UsedBytes,
			AvailBytes:  m.AvailBytes,
			InodesTotal: m.InodesTotal,
			InodesUsed:  m.InodesUsed,
		})
	}

	rpcCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	resp, err := s.client.ReportMounts(rpcCtx, &pb.ReportMountsRequest{
		NodeName: s.nodeName,
		Mounts:   pbMounts,
	})
	if err != nil {
		return fmt.Errorf("ReportMounts: %w", err)
	}
	slog.Debug("published mounts", "sent", len(pbMounts), "accepted", resp.GetAccepted())
	return nil
}

func (s *GRPCSink) PublishPodDevices(ctx context.Context, bindings []model.PodDevice) error {
	pbBindings := make([]*pb.PodDevice, 0, len(bindings))
	for _, b := range bindings {
		pbBindings = append(pbBindings, &pb.PodDevice{
			PodUid:       b.PodUID,
			PodName:      b.PodName,
			PodNamespace: b.PodNamespace,
			ContainerId:  b.ContainerID,
			NodeName:     b.NodeName,
			DeviceType:   b.DeviceType,
			Address:      b.Address,
		})
	}

	rpcCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	resp, err := s.client.ReportPodDevices(rpcCtx, &pb.ReportPodDevicesRequest{
		NodeName: s.nodeName,
		Bindings: pbBindings,
	})
	if err != nil {
		return fmt.Errorf("ReportPodDevices: %w", err)
	}
	slog.Debug("published pod-device bindings", "sent", len(pbBindings), "accepted", resp.GetAccepted(), "closed", resp.GetClosed())
	return nil
}
