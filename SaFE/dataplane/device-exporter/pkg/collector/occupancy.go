/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// amdSmiProcEntry is the subset of `amd-smi process --json` we parse: per-GPU
// index, the list of processes currently holding the GPU.
//
// process_info is polymorphic in amd-smi output: an object ({"pid": ...}) when
// the GPU has processes, but a plain string ("No running processes detected")
// when idle. It is kept as RawMessage so a single idle GPU cannot break parsing
// for the whole (possibly partially-occupied) node.
type amdSmiProcEntry struct {
	GPU         int `json:"gpu"`
	ProcessList []struct {
		ProcessInfo json.RawMessage `json:"process_info"`
	} `json:"process_list"`
}

// pidFromProcessInfo extracts a pid from a process_info value, tolerating the
// idle string form ("No running processes detected") by returning 0.
func pidFromProcessInfo(raw json.RawMessage) int64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0
	}
	var info struct {
		PID int64 `json:"pid"`
	}
	if err := json.Unmarshal(trimmed, &info); err != nil {
		return 0
	}
	return info.PID
}

// procRoot is where the host's /proc is read; a variable so tests can point it at a fake one.
var procRoot = "/proc"

var (
	reContainerID = regexp.MustCompile(`[0-9a-f]{64}`)
	reSpurJob     = regexp.MustCompile(`spur/job_(\d+)`)
)

// containerOccupancy is the GPU footprint of a single container: the set of
// physical device addresses (BDF) its processes are using, plus a best-effort
// spur job id parsed from a member process's cgroup.
type containerOccupancy struct {
	Addresses map[string]struct{}
	JobID     string
}

// gpuOccupancyByContainer maps container id -> occupancy by intersecting the
// GPU-using pids reported by amd-smi with each pid's docker cgroup. gpuAddr
// resolves an amd-smi GPU index to its BDF (from the device inventory). A node
// without GPUs has no occupancy, and amd-smi is not run there.
func gpuOccupancyByContainer(ctx context.Context, executor *CommandExecutor, gpuAddr map[int]string) (map[string]*containerOccupancy, error) {
	out := map[string]*containerOccupancy{}
	if len(gpuAddr) == 0 {
		return out, nil
	}

	raw, err := executor.Execute(ctx, "amd-smi", "process", "--json")
	if err != nil {
		return nil, fmt.Errorf("amd-smi process: %w", err)
	}

	jsonStr := model.ExtractJSON(string(raw))
	if jsonStr == "" {
		return nil, fmt.Errorf("no JSON array found in amd-smi process output")
	}

	var entries []amdSmiProcEntry
	if err := json.Unmarshal([]byte(jsonStr), &entries); err != nil {
		return nil, fmt.Errorf("parse amd-smi process json: %w", err)
	}

	for _, e := range entries {
		addr, ok := gpuAddr[e.GPU]
		if !ok || addr == "" {
			continue
		}
		for _, p := range e.ProcessList {
			pid := pidFromProcessInfo(p.ProcessInfo)
			if pid <= 0 {
				continue
			}
			cid, jobID := containerAndJobOfPID(pid)
			if cid == "" {
				continue
			}
			occ := out[cid]
			if occ == nil {
				occ = &containerOccupancy{Addresses: map[string]struct{}{}}
				out[cid] = occ
			}
			occ.Addresses[addr] = struct{}{}
			if occ.JobID == "" && jobID != "" {
				occ.JobID = jobID
			}
		}
	}
	return out, nil
}

// containerAndJobOfPID reads /proc/<pid>/cgroup and extracts the docker
// container id and (best-effort) the spur job id. Either may be empty.
func containerAndJobOfPID(pid int64) (containerID, jobID string) {
	data, err := os.ReadFile(procRoot + "/" + itoa(pid) + "/cgroup")
	if err != nil {
		return "", ""
	}
	content := string(data)
	if m := reContainerID.FindString(content); m != "" {
		containerID = m
	}
	if m := reSpurJob.FindStringSubmatch(content); len(m) == 2 {
		jobID = m[1]
	}
	return containerID, jobID
}

// jobIDOfPID returns just the best-effort spur job id for a pid.
func jobIDOfPID(pid int64) string {
	_, jobID := containerAndJobOfPID(pid)
	return jobID
}

// sortedAddresses converts the address set into a stable sorted slice.
func sortedAddresses(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// itoa avoids importing strconv just for a positive int64.
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
