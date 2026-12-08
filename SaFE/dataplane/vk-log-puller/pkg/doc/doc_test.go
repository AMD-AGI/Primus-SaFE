/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package doc

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParseLine(t *testing.T) {
	tests := []struct {
		name, raw, msg string
		wantErr        bool
	}{
		{name: "good", raw: "2025-03-01T10:00:00.123456789Z hello world", msg: "hello world"},
		{name: "crlf", raw: "2025-03-01T10:00:00Z hello\r\n", msg: "hello"},
		{name: "offset", raw: "2025-03-01T12:00:00+02:00 x", msg: "x"},
		{name: "empty text", raw: "2025-03-01T10:00:00Z", msg: ""},
		{name: "empty text with space", raw: "2025-03-01T10:00:00Z \n", msg: ""},
		{name: "inner spaces kept", raw: "2025-03-01T10:00:00Z  a  b", msg: " a  b"},
		{name: "no timestamp", raw: "hello world", wantErr: true},
		{name: "empty", raw: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, msg, err := ParseLine(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if msg != tt.msg {
				t.Errorf("msg = %q, want %q", msg, tt.msg)
			}
			if ts.Location() != time.UTC || ts.Year() != 2025 || ts.Hour() != 10 {
				t.Errorf("ts = %v, want 2025-03-01 10:00 UTC", ts)
			}
		})
	}
}

func testSource() Source {
	return Source{
		Namespace: "ns", Pod: "pod-0", PodUID: "uid-1", Container: "main",
		Node: "vk-node-1", WorkloadID: "wl-1", DispatchCount: "2", Restart: 1,
	}
}

func TestBuildFields(t *testing.T) {
	ts := time.Date(2025, 3, 1, 12, 0, 0, 5, time.FixedZone("x", 7200))
	e := Build(testSource(), ts, "hello", 0)
	if got := e.Doc["@timestamp"]; got != "2025-03-01T10:00:00.000000005Z" {
		t.Errorf("@timestamp = %v", got)
	}
	if e.Doc["message"] != "hello" || e.Doc["stream"] != "stdout" {
		t.Errorf("message/stream = %v/%v", e.Doc["message"], e.Doc["stream"])
	}
	k, ok := e.Doc["kubernetes"].(map[string]any)
	if !ok {
		t.Fatalf("kubernetes is %T, want a nested object", e.Doc["kubernetes"])
	}
	want := map[string]string{
		"pod_name": "pod-0", "namespace_name": "ns", "pod_id": "uid-1",
		"container_name": "main", "host": "vk-node-1",
	}
	for key, v := range want {
		if k[key] != v {
			t.Errorf("kubernetes.%s = %v, want %s", key, k[key], v)
		}
	}
	labels, ok := k["labels"].(map[string]string)
	if !ok {
		t.Fatalf("labels is %T", k["labels"])
	}
	if len(labels) != 2 ||
		labels["primus-safe_workload_id"] != "wl-1" ||
		labels["primus-safe_workload_dispatch_count"] != "2" {
		t.Errorf("labels = %v", labels)
	}
	for key := range labels {
		if strings.Contains(key, ".") {
			t.Errorf("label key %q still has a dot", key)
		}
	}
}

func TestIDStable(t *testing.T) {
	ts := time.Date(2025, 3, 1, 10, 0, 0, 1, time.UTC)
	a := Build(testSource(), ts, "hello", 0)
	b := Build(testSource(), ts.In(time.FixedZone("x", 3600)), "other text", 0)
	if a.ID != b.ID {
		t.Errorf("same line, different ids: %s %s", a.ID, b.ID)
	}
	if len(a.ID) != 64 {
		t.Errorf("id %q is not a hex sha256", a.ID)
	}
	if c := Build(testSource(), ts, "hello", 1); c.ID == a.ID {
		t.Error("id equal for different seq")
	}
	src := testSource()
	src.Restart = 2
	if c := Build(src, ts, "hello", 0); c.ID == a.ID {
		t.Error("id equal for different restart")
	}
	if c := Build(testSource(), ts.Add(time.Nanosecond), "hello", 0); c.ID == a.ID {
		t.Error("id equal for different timestamp")
	}
}

func TestMarshalNDJSON(t *testing.T) {
	ts := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	entries := []Entry{Build(testSource(), ts, "a <b>", 0), Build(testSource(), ts, "c", 1)}
	data, err := MarshalNDJSON(entries)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		t.Error("no trailing newline")
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	for i, line := range lines {
		var got struct {
			ID  string `json:"_id"`
			Doc struct {
				Message    string `json:"message"`
				Kubernetes struct {
					Labels map[string]string `json:"labels"`
				} `json:"kubernetes"`
			} `json:"doc"`
		}
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if got.ID != entries[i].ID || got.Doc.Message != entries[i].Doc["message"] {
			t.Errorf("line %d = %+v", i, got)
		}
		if got.Doc.Kubernetes.Labels["primus-safe_workload_id"] != "wl-1" {
			t.Errorf("line %d labels = %v", i, got.Doc.Kubernetes.Labels)
		}
	}
	if empty, err := MarshalNDJSON(nil); err != nil || len(empty) != 0 {
		t.Errorf("empty input = %q, %v", empty, err)
	}
}
