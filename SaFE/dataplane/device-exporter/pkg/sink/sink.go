/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package sink

import (
	"context"
	"log/slog"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// Sink receives the device inventory and pod-device bindings produced each
// cycle and is responsible for delivering them to the entity store
// (telemetry-gateway). Implementations must be safe for sequential use from the
// collector loop.
type Sink interface {
	// PublishDevices delivers the full device inventory for this node.
	PublishDevices(ctx context.Context, devices []model.Device) error
	// PublishPodDevices delivers the full pod-device binding snapshot for this node.
	PublishPodDevices(ctx context.Context, bindings []model.PodDevice) error
	// PublishContainers delivers the full Docker container snapshot for this node
	// (Slurm/Spur mode). It carries each container's occupied GPU addresses.
	PublishContainers(ctx context.Context, containers []model.Container) error
	// PublishSpurJobs delivers the full on-disk spur launch-script snapshot for
	// this node (Slurm/Spur mode, optional spur plugin).
	PublishSpurJobs(ctx context.Context, jobs []model.SpurJob) error
	// PublishMounts delivers the full data-bearing mount snapshot for this node.
	PublishMounts(ctx context.Context, mounts []model.Mount) error
}

// LogSink is a no-op Sink that logs what would be published. It is the default
// until the telemetry-gateway gRPC client is wired in.
type LogSink struct{}

func (LogSink) PublishDevices(_ context.Context, devices []model.Device) error {
	slog.Info("device inventory", "count", len(devices))
	for _, d := range devices {
		slog.Debug("device", "type", d.DeviceType, "address", d.Address, "model", d.Model, "serial", d.Serial)
	}
	return nil
}

func (LogSink) PublishPodDevices(_ context.Context, bindings []model.PodDevice) error {
	slog.Info("pod-device bindings", "count", len(bindings))
	for _, b := range bindings {
		slog.Debug("pod_device", "pod_uid", b.PodUID, "type", b.DeviceType, "address", b.Address, "pod", b.PodNamespace+"/"+b.PodName)
	}
	return nil
}

func (LogSink) PublishContainers(_ context.Context, containers []model.Container) error {
	slog.Info("containers", "count", len(containers))
	for _, c := range containers {
		slog.Debug("container", "id", c.ContainerID, "name", c.Name, "image", c.Image, "gpu", c.GPU, "addresses", c.Addresses, "job_id", c.JobID)
	}
	return nil
}

func (LogSink) PublishSpurJobs(_ context.Context, jobs []model.SpurJob) error {
	slog.Info("spur jobs", "count", len(jobs))
	for _, j := range jobs {
		slog.Debug("spur_job", "job_id", j.JobID, "spool_mtime", j.SpoolMtime, "has_job_sh", j.SpurJobSh != "", "has_ns_sh", j.SpurNsSh != "")
	}
	return nil
}

func (LogSink) PublishMounts(_ context.Context, mounts []model.Mount) error {
	slog.Info("mounts", "count", len(mounts))
	for _, m := range mounts {
		slog.Debug("mount", "mount_point", m.MountPoint, "identity", m.Identity, "kind", m.Kind,
			"responsive", m.Responsive, "total_bytes", m.TotalBytes, "used_bytes", m.UsedBytes)
	}
	return nil
}
