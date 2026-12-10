/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpumem

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxBinaryLen bounds the binary label. The kernel keeps 15 bytes of a task's name, but /proc escapes control
// characters, so the text read back can be longer.
const maxBinaryLen = 32

// containerIDRe finds the container id in a cgroup path. Every runtime names a container's cgroup after its 64-hex
// id (cri-containerd-<id>.scope, crio-<id>.scope, docker-<id>.scope, .../pod<uid>/<id>); pod UIDs never match.
var containerIDRe = regexp.MustCompile(`[0-9a-f]{64}`)

// ProcInfo is what /proc says about a process that holds GPU memory.
type ProcInfo struct {
	// ContainerID is empty for a process outside any container.
	ContainerID string
	// ContainerPID is the pid in the process's innermost PID namespace, the pid seen inside its container.
	ContainerPID int64
	// Binary is the process name (comm).
	Binary string
}

// ReadProcInfo reads the container, in-container pid and name of a host pid from procRoot, the host's /proc. An error
// means the process is gone, or procRoot is not the host's /proc.
func ReadProcInfo(procRoot string, pid int64) (ProcInfo, error) {
	dir := filepath.Join(procRoot, strconv.FormatInt(pid, 10))
	cgroup, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return ProcInfo{}, err
	}
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return ProcInfo{}, err
	}
	info := ProcInfo{ContainerID: containerIDRe.FindString(string(cgroup)), ContainerPID: pid}
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		switch key {
		case "Name":
			info.Binary = boundLabel(strings.TrimSpace(value))
		case "NSpid":
			// One pid per nested namespace, outermost first; kernels before 4.1 have no NSpid line.
			if f := strings.Fields(value); len(f) > 0 {
				if n, err := strconv.ParseInt(f[len(f)-1], 10, 64); err == nil && n > 0 {
					info.ContainerPID = n
				}
			}
		}
	}
	return info, nil
}

// boundLabel makes s a valid UTF-8 label value of at most maxBinaryLen bytes.
func boundLabel(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= maxBinaryLen {
		return s
	}
	s = s[:maxBinaryLen]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
