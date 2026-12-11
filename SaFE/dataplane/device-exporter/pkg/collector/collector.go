/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/gpumem"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/sink"
)

const (
	defaultDriByPath   = "/dev/dri/by-path"
	defaultCRIEndpoint = "unix:///run/containerd/containerd.sock"
	// defaultHostRoot is empty, which disables mount collection: where the host
	// filesystem lives depends on how the exporter was deployed, and there is no
	// safe guess. Under the Kubernetes DaemonSet it is bind-mounted at /host,
	// while on Slurm/Spur nodes the exporter is a systemd process on the host
	// itself and the answer is "/". Guessing "/" inside a container would read
	// the container's own mount namespace and report its overlay as if it were
	// the node's storage, so an unconfigured deployment reports nothing instead.
	defaultHostRoot = ""

	// ModeCRI resolves pod->device bindings via the CRI runtime (Kubernetes).
	ModeCRI = "cri"
	// ModeDocker reports Docker containers + occupied GPU addresses (Slurm/Spur).
	ModeDocker = "docker"
)

// Config controls the device-exporter collection loop.
type Config struct {
	// InventoryInterval is how often device inventory is rebuilt (slow cadence).
	InventoryInterval time.Duration
	// BindingInterval is how often pod-device bindings / containers are snapshotted.
	BindingInterval time.Duration
	// MountInterval is how often the mount snapshot is taken. It is far slower
	// than the device cadence on purpose: mounts are established at boot and
	// capacity on a multi-terabyte export does not move meaningfully in a minute,
	// while every node reporting converges on the same handful of shared-volume
	// rows, so the cost of reporting scales with fleet size and the value does not.
	MountInterval time.Duration
	// DriByPath is the /dev/dri/by-path directory (host /dev/dri mounted in).
	DriByPath string
	// CRIEndpoint is the container runtime CRI socket.
	CRIEndpoint string
	// Mode selects the binding source: "cri" (Kubernetes) or "docker" (Slurm/Spur).
	Mode string
	// DockerSocket is the Docker Engine API unix socket (docker mode).
	DockerSocket string
	// SpurPluginEnabled turns on the spur plugin: reading and reporting on-disk
	// spur launch scripts (docker mode only). Off by default.
	SpurPluginEnabled bool
	// SpurSpoolDir is the spur spool directory holding job<ID> subdirs.
	SpurSpoolDir string
	// HostRoot is where the node's root filesystem is reachable from this
	// process: "/host" under the Kubernetes DaemonSet, "/" for the systemd
	// deployment on Slurm/Spur nodes. Mount collection needs it both to read the
	// host's mount table and to reach the mount points themselves. Empty
	// disables mount collection.
	HostRoot string
	// GPUMemoryEnabled turns on the GPU memory per container and its top processes, exported on /metrics (CRI mode
	// only: the series are labelled with the pod).
	GPUMemoryEnabled bool
	// GPUMemoryInterval is how often the GPU memory per container is read.
	GPUMemoryInterval time.Duration
	// GPUMemoryMaxContainers bounds the container and GPU pairs exported; 0 is no bound.
	GPUMemoryMaxContainers int
	// KFDRoot is KFD's sysfs directory, with the topology and a directory per GPU process.
	KFDRoot string
	// ProcRoot is the host's /proc: "/host/proc" through the DaemonSet's host-root mount, so that the host's
	// processes are readable without the host PID namespace, or "/proc" with it.
	ProcRoot string
}

// DefaultConfig returns the config resolved from environment with sane defaults.
func DefaultConfig() Config {
	cfg := Config{
		InventoryInterval: 60 * time.Second,
		BindingInterval:   15 * time.Second,
		MountInterval:     5 * time.Minute,
		DriByPath:         defaultDriByPath,
		CRIEndpoint:       defaultCRIEndpoint,
		Mode:              ModeCRI,
		DockerSocket:      defaultDockerSocket,
		SpurPluginEnabled: false,
		SpurSpoolDir:      defaultSpurSpoolDir,
		HostRoot:          defaultHostRoot,

		GPUMemoryEnabled:       true,
		GPUMemoryInterval:      15 * time.Second,
		GPUMemoryMaxContainers: gpumem.DefaultMaxContainers,
		KFDRoot:                gpumem.DefaultKFDRoot,
		ProcRoot:               "/proc",
	}
	if v := os.Getenv("DEVICE_EXPORTER_DRI_BY_PATH"); v != "" {
		cfg.DriByPath = v
	}
	if v := os.Getenv("DEVICE_EXPORTER_CRI_ENDPOINT"); v != "" {
		cfg.CRIEndpoint = v
	}
	if v := os.Getenv("DEVICE_EXPORTER_MODE"); v != "" {
		cfg.Mode = strings.ToLower(v)
	}
	if v := os.Getenv("DEVICE_EXPORTER_DOCKER_SOCKET"); v != "" {
		cfg.DockerSocket = v
	}
	if v := os.Getenv("DEVICE_EXPORTER_SPUR_PLUGIN_ENABLED"); v != "" {
		cfg.SpurPluginEnabled = parseBool(v)
	}
	if v := os.Getenv("DEVICE_EXPORTER_SPUR_SPOOL_DIR"); v != "" {
		cfg.SpurSpoolDir = v
	}
	if v, ok := os.LookupEnv("DEVICE_EXPORTER_HOST_ROOT"); ok {
		cfg.HostRoot = v
	}
	if v := os.Getenv("DEVICE_EXPORTER_GPU_MEMORY_ENABLED"); v != "" {
		cfg.GPUMemoryEnabled = parseBool(v)
	}
	if v := os.Getenv("DEVICE_EXPORTER_GPU_MEMORY_MAX_CONTAINERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.GPUMemoryMaxContainers = n
		}
	}
	if v := os.Getenv("DEVICE_EXPORTER_KFD_ROOT"); v != "" {
		cfg.KFDRoot = v
	}
	if v := os.Getenv("DEVICE_EXPORTER_PROC_ROOT"); v != "" {
		cfg.ProcRoot = v
	}
	return cfg
}

// parseBool interprets common truthy strings ("1", "true", "yes", "on").
func parseBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "enabled":
		return true
	default:
		return false
	}
}

// Collector builds the node's device inventory and pod-device bindings and
// publishes them through a Sink. Inventory is the entity authority for the
// device table; bindings are the authority for the workload_instance_device table.
type Collector struct {
	cfg      Config
	executor *CommandExecutor
	cri      *CRIClient
	docker   *dockerClient
	sink     sink.Sink
	nodeName string
	mounts   *MountCollector
	// gpuMemory is nil when the GPU memory per container is off.
	gpuMemory *gpumem.Store

	mu        sync.RWMutex
	inventory *Inventory
}

// New creates a Collector. The CRI client is dialed lazily on Start.
func New(cfg Config, s sink.Sink) *Collector {
	node := nodeNameFromEnv()
	c := &Collector{
		cfg:      cfg,
		executor: NewCommandExecutor(),
		sink:     s,
		nodeName: node,
	}
	if cfg.HostRoot != "" {
		c.mounts = NewMountCollector(cfg.HostRoot, node)
	}
	if cfg.GPUMemoryEnabled {
		if cfg.Mode == ModeDocker {
			slog.Info("GPU memory per container needs the CRI runtime, off in docker mode")
		} else {
			if cfg.GPUMemoryInterval <= 0 {
				c.cfg.GPUMemoryInterval = 15 * time.Second
			}
			c.gpuMemory = gpumem.NewStore(node)
		}
	}
	return c
}

// GetExecutor exposes the command executor (used for preflight logging).
func (c *Collector) GetExecutor() *CommandExecutor { return c.executor }

// GPUMemory returns the exporter of the GPU memory per container, or nil when it is off.
func (c *Collector) GPUMemory() *gpumem.Store { return c.gpuMemory }

// NodeName returns the resolved node name.
func (c *Collector) NodeName() string { return c.nodeName }

// Start runs the collection loop until ctx is cancelled.
func (c *Collector) Start(ctx context.Context) error {
	if c.cfg.Mode == ModeDocker {
		c.docker = newDockerClient(c.cfg.DockerSocket)
	} else {
		cri, err := NewCRIClient(ctx, c.cfg.CRIEndpoint)
		if err != nil {
			return err
		}
		c.cri = cri
		defer c.cri.Close()
		if c.gpuMemory != nil {
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.runGPUMemory(ctx)
			}()
			// Deferred after Close, so it runs before it: the loop stops before its runtime connection goes.
			defer func() { <-done }()
		}
	}

	c.refreshInventory(ctx)
	c.snapshotMounts(ctx)
	c.snapshotBindings(ctx)

	invTicker := time.NewTicker(c.cfg.InventoryInterval)
	defer invTicker.Stop()
	bindTicker := time.NewTicker(c.cfg.BindingInterval)
	defer bindTicker.Stop()
	mountTicker := time.NewTicker(c.cfg.MountInterval)
	defer mountTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("device-exporter collector stopping")
			return nil
		case <-invTicker.C:
			c.refreshInventory(ctx)
		case <-bindTicker.C:
			c.snapshotBindings(ctx)
		case <-mountTicker.C:
			c.snapshotMounts(ctx)
		}
	}
}

// snapshotMounts reports the node's data-bearing filesystems. It runs on both
// CRI and Docker nodes: a Slurm/Spur node's bind mounts are the same host paths
// a Kubernetes hostPath resolves to, and the point of this table is that both
// arrive as the same fact.
func (c *Collector) snapshotMounts(ctx context.Context) {
	if c.mounts == nil {
		return
	}
	// An empty snapshot is sent too: the node has no data mounts left. One that could not be taken is not.
	mounts, err := c.mounts.Collect()
	if err != nil {
		slog.Error("mount snapshot failed, not publishing it", "error", err)
		return
	}
	if err := c.sink.PublishMounts(ctx, mounts); err != nil {
		slog.Error("failed to publish mounts", "error", err)
	}
}

func (c *Collector) refreshInventory(ctx context.Context) {
	inv := collectInventory(ctx, c.executor, c.nodeName, c.cfg.DriByPath)
	c.mu.Lock()
	inv.keepFailedFrom(c.inventory)
	c.inventory = inv
	c.mu.Unlock()

	if !inv.complete() {
		slog.Error("device inventory lacks devices the node has, not publishing it", "failed", inv.missing)
		return
	}
	if err := c.sink.PublishDevices(ctx, inv.Devices); err != nil {
		slog.Error("failed to publish device inventory", "error", err)
	}
}

func (c *Collector) snapshotBindings(ctx context.Context) {
	c.mu.RLock()
	inv := c.inventory
	c.mu.RUnlock()
	if inv == nil {
		return
	}

	if c.cfg.Mode == ModeDocker {
		// A snapshot that could not be taken is not sent: the gateway would end every container missing from it.
		if !inv.complete() {
			slog.Error("device inventory incomplete, not publishing containers")
		} else if containers, err := collectContainers(ctx, c.docker, c.executor, inv, c.nodeName); err != nil {
			slog.Error("container snapshot failed, not publishing it", "error", err)
		} else if err := c.sink.PublishContainers(ctx, containers); err != nil {
			slog.Error("failed to publish containers", "error", err)
		}
		if c.cfg.SpurPluginEnabled {
			if jobs, err := collectSpurJobs(c.cfg.SpurSpoolDir, c.nodeName); err != nil {
				slog.Error("spur job snapshot failed, not publishing it", "error", err)
			} else if err := c.sink.PublishSpurJobs(ctx, jobs); err != nil {
				slog.Error("failed to publish spur jobs", "error", err)
			}
		}
		return
	}

	if !inv.complete() {
		slog.Error("device inventory incomplete, not publishing pod-device bindings")
		return
	}
	bindings, err := collectPodDevices(ctx, c.cri, inv, c.nodeName)
	if err != nil {
		slog.Error("pod-device snapshot failed, not publishing it", "error", err)
		return
	}
	if err := c.sink.PublishPodDevices(ctx, bindings); err != nil {
		slog.Error("failed to publish pod-device bindings", "error", err)
	}
}

// Devices returns a copy of the current device inventory.
func (c *Collector) Devices() []model.Device {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.inventory == nil {
		return nil
	}
	out := make([]model.Device, len(c.inventory.Devices))
	copy(out, c.inventory.Devices)
	return out
}
