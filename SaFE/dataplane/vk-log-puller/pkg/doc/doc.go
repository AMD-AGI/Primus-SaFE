/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package doc builds the log documents the puller sends to the telemetry
// gateway store route (POST /api/v1/logs/store), which writes them to the
// node-YYYY.MM.DD indices the data plane's log reads use, next to the logs Fluent Bit ships.
//
// The shape is SaFE's OpenSearchLogDoc, with the metadata nested under a
// "kubernetes" object (not flat dotted keys), as the store validates it.
// The label keys the puller reads from a Pod, as set on SaFE workload Pods
// (topic #8 on the ai-infra board):
//   - primus-safe.workload.id (WorkloadIDLabel): selects the Pods;
//   - primus-safe.workload.dispatch.count (DispatchCountLabel): the key is the
//     one topic #8 names. workload-manager reads only the id label, so the
//     dispatch-count key is not confirmed in this repository.
//
// In the doc the label keys have dots replaced by "_", like the Fluent Bit
// kubernetes filter, so they become primus-safe_workload_id and
// primus-safe_workload_dispatch_count.
//
// The store rejects a doc with an empty message; callers skip empty lines.
package doc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Pod label keys the puller reads.
const (
	WorkloadIDLabel    = "primus-safe.workload.id"
	DispatchCountLabel = "primus-safe.workload.dispatch.count"
)

// defaultStream is used because the kubelet log API does not say stdout from
// stderr.
const defaultStream = "stdout"

// Source describes the container instance a line came from. Node is the VK
// node name; Restart is the container's restart count.
type Source struct {
	Namespace, Pod, PodUID, Container, Node, WorkloadID, DispatchCount string
	Restart                                                            int
}

// Entry is one request line of the store route.
type Entry struct {
	ID  string         `json:"_id"`
	Doc map[string]any `json:"doc"`
}

// ParseLine splits a kubelet timestamps=true line, "<RFC3339Nano> <text>",
// into its timestamp (UTC) and text. Trailing CR and LF are trimmed.
func ParseLine(raw string) (ts time.Time, msg string, err error) {
	raw = strings.TrimRight(raw, "\r\n")
	stamp, text, _ := strings.Cut(raw, " ")
	ts, err = time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("log line has no timestamp: %w", err)
	}
	return ts.UTC(), text, nil
}

// Build returns the entry for one line. seq is the index of the line among
// the lines of the container with an equal timestamp, from 0.
func Build(src Source, ts time.Time, msg string, seq int) Entry {
	ts = ts.UTC()
	stamp := ts.Format(time.RFC3339Nano)
	return Entry{
		ID: id(src, stamp, seq),
		Doc: map[string]any{
			"@timestamp": stamp,
			"message":    msg,
			"stream":     defaultStream,
			"kubernetes": map[string]any{
				"pod_name":       src.Pod,
				"namespace_name": src.Namespace,
				"pod_id":         src.PodUID,
				"container_name": src.Container,
				"host":           src.Node,
				"labels": map[string]string{
					replaceDots(WorkloadIDLabel):    src.WorkloadID,
					replaceDots(DispatchCountLabel): src.DispatchCount,
				},
			},
		},
	}
}

// id is the stable doc _id: the same line of the same container instance
// always gets the same value, so retries and resumes do not duplicate it.
func id(src Source, stamp string, seq int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%d",
		src.PodUID, src.Container, src.Restart, stamp, seq)))
	return hex.EncodeToString(sum[:])
}

func replaceDots(key string) string {
	return strings.ReplaceAll(key, ".", "_")
}

// MarshalNDJSON encodes the entries as one JSON object per line, each line
// ending in a newline.
func MarshalNDJSON(entries []Entry) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf) // Encode appends the newline
	enc.SetEscapeHTML(false)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}
