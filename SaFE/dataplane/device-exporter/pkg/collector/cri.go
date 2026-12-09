/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CRI label keys set by the kubelet on every container.
const (
	criLabelPodName      = "io.kubernetes.pod.name"
	criLabelPodNamespace = "io.kubernetes.pod.namespace"
	criLabelPodUID       = "io.kubernetes.pod.uid"
)

// CRIClient talks to the container runtime's CRI RuntimeService over the
// containerd unix socket. It only needs the runtime gRPC API, not the full
// containerd client.
type CRIClient struct {
	conn    *grpc.ClientConn
	runtime runtimeapi.RuntimeServiceClient
}

// NewCRIClient dials the CRI endpoint (e.g. unix:///run/containerd/containerd.sock).
func NewCRIClient(ctx context.Context, endpoint string) (*CRIClient, error) {
	target := endpoint
	if !strings.Contains(target, "://") {
		target = "unix://" + target
	}
	conn, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("dial CRI endpoint %s: %w", target, err)
	}
	return &CRIClient{
		conn:    conn,
		runtime: runtimeapi.NewRuntimeServiceClient(conn),
	}, nil
}

// Close releases the underlying connection.
func (c *CRIClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// ListContainers returns all containers known to the runtime.
func (c *CRIClient) ListContainers(ctx context.Context) ([]*runtimeapi.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := c.runtime.ListContainers(ctx, &runtimeapi.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	return resp.GetContainers(), nil
}

// ContainerStatus returns the verbose status (including the "info" blob that
// carries the OCI runtime spec) for a container.
func (c *CRIClient) ContainerStatus(ctx context.Context, containerID string) (*runtimeapi.ContainerStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{
		ContainerId: containerID,
		Verbose:     true,
	})
}
