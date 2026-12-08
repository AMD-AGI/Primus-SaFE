/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package devices

import (
	"context"
	"strings"

	"k8s.io/klog/v2"

	pb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/proto"
)

// GRPCServer implements the DeviceService: it persists device facts and
// pod->device bindings pushed by device-exporter.
type GRPCServer struct {
	pb.UnimplementedDeviceServiceServer
	store *Store
	// onBindingsChanged is invoked after a reconcile that opened, changed or closed a binding or a
	// container, so the join cache can refresh its address->workload map. May be nil.
	onBindingsChanged func()
}

func NewGRPCServer(store *Store, onBindingsChanged func()) *GRPCServer {
	return &GRPCServer{store: store, onBindingsChanged: onBindingsChanged}
}

// reportNodeName prefers the request-level name, then the first non-empty
// name on a payload item. An empty result means the caller must no-op: writing
// under node_name="" collides every reporter onto one row set and deadlocks
// postgres.
func reportNodeName(reqName string, itemNames ...string) string {
	if n := strings.TrimSpace(reqName); n != "" {
		return n
	}
	for _, n := range itemNames {
		if n = strings.TrimSpace(n); n != "" {
			return n
		}
	}
	return ""
}

func (s *GRPCServer) ReportDevices(ctx context.Context, req *pb.ReportDevicesRequest) (*pb.ReportDevicesResponse, error) {
	devices := make([]Device, 0, len(req.GetDevices()))
	itemNames := make([]string, 0, len(req.GetDevices()))
	for _, d := range req.GetDevices() {
		devices = append(devices, Device{
			NodeName:   d.GetNodeName(),
			DeviceType: d.GetDeviceType(),
			Address:    d.GetAddress(),
			Serial:     d.GetSerial(),
			UUID:       d.GetUuid(),
			Model:      d.GetModel(),
			Vendor:     d.GetVendor(),
			NUMANode:   int(d.GetNumaNode()),
			Attributes: d.GetAttributes(),
		})
		itemNames = append(itemNames, d.GetNodeName())
	}

	nodeName := reportNodeName(req.GetNodeName(), itemNames...)
	if nodeName == "" {
		klog.V(2).Info("[devices] ReportDevices skipped: empty node name")
		return &pb.ReportDevicesResponse{}, nil
	}

	accepted, err := s.store.UpsertDevices(ctx, nodeName, devices)
	if err != nil {
		klog.Errorf("[devices] ReportDevices node=%s: %v", nodeName, err)
		return nil, err
	}
	if addr := req.GetNodeAddress(); addr != "" {
		if err := s.store.UpdateNodeAddress(ctx, nodeName, addr); err != nil {
			klog.Errorf("[devices] ReportDevices node=%s update address=%s: %v", nodeName, addr, err)
		}
	}
	klog.V(2).Infof("[devices] ReportDevices node=%s upserted=%d address=%s", nodeName, accepted, req.GetNodeAddress())
	return &pb.ReportDevicesResponse{Accepted: int32(accepted)}, nil
}

func (s *GRPCServer) ReportPodDevices(ctx context.Context, req *pb.ReportPodDevicesRequest) (*pb.ReportPodDevicesResponse, error) {
	bindings := make([]PodDevice, 0, len(req.GetBindings()))
	itemNames := make([]string, 0, len(req.GetBindings()))
	for _, b := range req.GetBindings() {
		bindings = append(bindings, PodDevice{
			PodUID:      b.GetPodUid(),
			ContainerID: b.GetContainerId(),
			NodeName:    b.GetNodeName(),
			DeviceType:  b.GetDeviceType(),
			Address:     b.GetAddress(),
		})
		itemNames = append(itemNames, b.GetNodeName())
	}

	nodeName := reportNodeName(req.GetNodeName(), itemNames...)
	if nodeName == "" {
		klog.V(2).Info("[devices] ReportPodDevices skipped: empty node name")
		return &pb.ReportPodDevicesResponse{}, nil
	}

	accepted, opened, closed, err := s.store.ReconcilePodDevices(ctx, nodeName, bindings)
	if err != nil {
		klog.Errorf("[devices] ReportPodDevices node=%s: %v", nodeName, err)
		return nil, err
	}
	klog.V(2).Infof("[devices] ReportPodDevices node=%s upserted=%d opened=%d closed=%d", nodeName, accepted, opened, closed)

	if s.onBindingsChanged != nil && (opened > 0 || closed > 0) {
		s.onBindingsChanged()
	}
	return &pb.ReportPodDevicesResponse{Accepted: int32(accepted), Closed: int32(closed)}, nil
}

func (s *GRPCServer) ReportContainers(ctx context.Context, req *pb.ReportContainersRequest) (*pb.ReportContainersResponse, error) {
	containers := make([]Container, 0, len(req.GetContainers()))
	itemNames := make([]string, 0, len(req.GetContainers()))
	for _, c := range req.GetContainers() {
		containers = append(containers, Container{
			ContainerID: c.GetContainerId(),
			NodeName:    c.GetNodeName(),
			Name:        c.GetName(),
			Image:       c.GetImage(),
			State:       c.GetState(),
			PID:         c.GetPid(),
			JobID:       c.GetJobId(),
			GPU:         c.GetGpu(),
			Addresses:   c.GetAddresses(),
			InspectJSON: c.GetInspectJson(),
		})
		itemNames = append(itemNames, c.GetNodeName())
	}

	nodeName := reportNodeName(req.GetNodeName(), itemNames...)
	if nodeName == "" {
		klog.V(2).Info("[devices] ReportContainers skipped: empty node name")
		return &pb.ReportContainersResponse{}, nil
	}

	accepted, changed, closed, err := s.store.ReconcileContainers(ctx, nodeName, containers)
	if err != nil {
		klog.Errorf("[devices] ReportContainers node=%s: %v", nodeName, err)
		return nil, err
	}
	klog.V(2).Infof("[devices] ReportContainers node=%s upserted=%d changed=%d closed=%d", nodeName, accepted, changed, closed)

	if s.onBindingsChanged != nil && (changed > 0 || closed > 0) {
		s.onBindingsChanged()
	}
	return &pb.ReportContainersResponse{Accepted: int32(accepted), Closed: int32(closed)}, nil
}

func (s *GRPCServer) ReportSpurJobs(ctx context.Context, req *pb.ReportSpurJobsRequest) (*pb.ReportSpurJobsResponse, error) {
	jobs := make([]SpurJob, 0, len(req.GetJobs()))
	itemNames := make([]string, 0, len(req.GetJobs()))
	for _, j := range req.GetJobs() {
		jobs = append(jobs, SpurJob{
			NodeName:   j.GetNodeName(),
			JobID:      j.GetJobId(),
			SpurJobSh:  j.GetSpurJobSh(),
			SpurNsSh:   j.GetSpurNsSh(),
			SpoolMtime: j.GetSpoolMtime(),
		})
		itemNames = append(itemNames, j.GetNodeName())
	}

	nodeName := reportNodeName(req.GetNodeName(), itemNames...)
	if nodeName == "" {
		klog.V(2).Info("[devices] ReportSpurJobs skipped: empty node name")
		return &pb.ReportSpurJobsResponse{}, nil
	}

	accepted, closed, err := s.store.ReconcileSpurJobs(ctx, nodeName, jobs)
	if err != nil {
		klog.Errorf("[devices] ReportSpurJobs node=%s: %v", nodeName, err)
		return nil, err
	}
	klog.V(2).Infof("[devices] ReportSpurJobs node=%s upserted=%d closed=%d", nodeName, accepted, closed)
	return &pb.ReportSpurJobsResponse{Accepted: int32(accepted), Closed: int32(closed)}, nil
}

func (s *GRPCServer) ReportMounts(ctx context.Context, req *pb.ReportMountsRequest) (*pb.ReportMountsResponse, error) {
	mounts := make([]Mount, 0, len(req.GetMounts()))
	itemNames := make([]string, 0, len(req.GetMounts()))
	for _, m := range req.GetMounts() {
		mounts = append(mounts, Mount{
			NodeName:    m.GetNodeName(),
			MountPoint:  m.GetMountPoint(),
			Identity:    m.GetIdentity(),
			Kind:        m.GetKind(),
			FSType:      m.GetFsType(),
			Source:      m.GetSource(),
			Options:     m.GetOptions(),
			ReadOnly:    m.GetReadOnly(),
			Responsive:  m.GetResponsive(),
			TotalBytes:  m.GetTotalBytes(),
			UsedBytes:   m.GetUsedBytes(),
			AvailBytes:  m.GetAvailBytes(),
			InodesTotal: m.GetInodesTotal(),
			InodesUsed:  m.GetInodesUsed(),
		})
		itemNames = append(itemNames, m.GetNodeName())
	}

	nodeName := reportNodeName(req.GetNodeName(), itemNames...)
	if nodeName == "" {
		klog.V(2).Info("[devices] ReportMounts skipped: empty node name")
		return &pb.ReportMountsResponse{}, nil
	}

	accepted, err := s.store.UpsertMounts(ctx, nodeName, mounts)
	if err != nil {
		klog.Errorf("[devices] ReportMounts node=%s: %v", nodeName, err)
		return nil, err
	}
	klog.V(2).Infof("[devices] ReportMounts node=%s upserted=%d", nodeName, accepted)
	return &pb.ReportMountsResponse{Accepted: int32(accepted)}, nil
}
