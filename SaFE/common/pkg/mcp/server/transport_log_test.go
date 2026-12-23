// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

// The transports log no message at any verbosity: the arguments of a tool may hold credentials.
func TestTransports_LogNoMessage(t *testing.T) {
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	var logs bytes.Buffer
	flags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(flags)
	if err := flags.Set("v", "10"); err != nil {
		t.Fatal(err)
	}
	klog.LogToStderr(false)
	klog.SetOutput(&logs)

	srv := New()
	srv.RegisterTool(&MCPTool{
		Name:        "echo",
		InputSchema: map[string]any{"type": "object"},
		Handler: func(_ context.Context, args json.RawMessage) (any, error) {
			return args, nil
		},
	})
	const message = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"password":"VALUE"}}}`

	var out bytes.Buffer
	if err := NewSTDIOTransportWithIO(srv, strings.NewReader(message+"\n"), &out).Start(authedCtx()); err != nil {
		t.Fatal(err)
	}

	sse := NewSSETransport(srv)
	session := &sseSession{id: "s1", messages: make(chan []byte, 1), ctx: context.Background()}
	sse.sessions.Store("s1", session)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/message?session_id=s1", strings.NewReader(message))
	req.Header.Set("Authorization", "Bearer unit-test")
	sse.HandleMessage(w, req)
	klog.Flush()

	if w.Code != http.StatusAccepted || !strings.Contains(out.String(), "VALUE") || !strings.Contains(string(<-session.messages), "VALUE") {
		t.Fatalf("the messages must be handled: %d %s", w.Code, out.String())
	}
	for _, want := range []string{"MCP STDIO: Received", "MCP SSE: Received"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("%q is not logged: %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "VALUE") {
		t.Fatalf("a message is logged: %s", logs.String())
	}
}
