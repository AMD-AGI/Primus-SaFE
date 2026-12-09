/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const defaultDockerSocket = "/var/run/docker.sock"

// errDockerNotFound is a 404 from the Docker API: the container is gone.
var errDockerNotFound = errors.New("not found")

// dockerContainer is the subset of the Docker inspect response we need, plus
// the full raw inspect JSON so consumers can evaluate any field remotely.
type dockerContainer struct {
	ID    string
	Name  string
	Image string
	State string
	PID   int64
	// GPU is true when the container mounts /dev/kfd (an AMD GPU container).
	GPU bool
	// InspectJSON is the `docker inspect` response body with the values of Config.Env removed (see redactInspect).
	InspectJSON string
}

// dockerClient is a tiny Docker Engine API client over the unix socket. It
// avoids the heavyweight github.com/docker/docker dependency: we only need to
// list containers and read a few inspect fields.
type dockerClient struct {
	http *http.Client
}

func newDockerClient(socket string) *dockerClient {
	if socket == "" {
		socket = defaultDockerSocket
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &dockerClient{http: &http.Client{Transport: tr, Timeout: 10 * time.Second}}
}

func (c *dockerClient) get(ctx context.Context, path string, out interface{}) error {
	body, err := c.getRaw(ctx, path)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// getRaw performs a GET against the Docker Engine API and returns the raw
// response body.
func (c *dockerClient) getRaw(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("docker %s: %w", path, errDockerNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker %s: status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 2048)])))
	}
	return body, nil
}

// ListContainers returns all running containers with the fields we need.
func (c *dockerClient) ListContainers(ctx context.Context) ([]dockerContainer, error) {
	var summaries []struct {
		ID string `json:"Id"`
	}
	if err := c.get(ctx, "/containers/json", &summaries); err != nil {
		return nil, err
	}

	out := make([]dockerContainer, 0, len(summaries))
	for _, s := range summaries {
		dc, err := c.inspect(ctx, s.ID)
		if errors.Is(err, errDockerNotFound) {
			// Exited between the list and the inspect.
			continue
		}
		if err != nil {
			// Leaving it out would end a running container's row at the gateway.
			return nil, fmt.Errorf("inspect %s: %w", s.ID, err)
		}
		out = append(out, dc)
	}
	return out, nil
}

func (c *dockerClient) inspect(ctx context.Context, id string) (dockerContainer, error) {
	var raw struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		State struct {
			Status string `json:"Status"`
			Pid    int64  `json:"Pid"`
		} `json:"State"`
		Config struct {
			Image string `json:"Image"`
		} `json:"Config"`
		HostConfig struct {
			Devices []struct {
				PathOnHost string `json:"PathOnHost"`
			} `json:"Devices"`
		} `json:"HostConfig"`
	}
	body, err := c.getRaw(ctx, "/containers/"+id+"/json")
	if err != nil {
		return dockerContainer{}, err
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return dockerContainer{}, err
	}

	gpu := false
	for _, d := range raw.HostConfig.Devices {
		if d.PathOnHost == "/dev/kfd" || strings.HasPrefix(d.PathOnHost, "/dev/dri") {
			gpu = true
			break
		}
	}

	return dockerContainer{
		ID:          raw.ID,
		Name:        strings.TrimPrefix(raw.Name, "/"),
		Image:       raw.Config.Image,
		State:       raw.State.Status,
		PID:         raw.State.Pid,
		GPU:         gpu,
		InspectJSON: redactInspect(body),
	}, nil
}

// redactInspect keeps only the names of a container's environment variables. Jobs get their tokens and passwords as
// environment variables, and the inspect body is stored as it is in the gateway's database.
func redactInspect(body []byte) string {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "null"
	}
	if cfg, ok := doc["Config"].(map[string]any); ok {
		if env, ok := cfg["Env"].([]any); ok {
			names := make([]any, 0, len(env))
			for _, e := range env {
				if s, ok := e.(string); ok {
					name, _, _ := strings.Cut(s, "=")
					names = append(names, name)
				}
			}
			cfg["Env"] = names
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return "null"
	}
	return string(out)
}
