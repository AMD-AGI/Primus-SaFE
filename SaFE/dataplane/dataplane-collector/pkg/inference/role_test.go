/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"encoding/base64"
	"testing"
)

// wrapped mimics how these workloads are recorded: the launcher receives the
// real command as a single base64 argument.
func wrapped(inner string) string {
	return "/bin/sh -c exec /bin/sh /shared-data/launcher.sh " +
		base64.StdEncoding.EncodeToString([]byte(inner))
}

const (
	prefillCommand = "python3 -m infera.engine.sglang --model-path /cephfs/models/GLM-5.3 " +
		"--max-running-requests 12 --disaggregation-mode prefill --disaggregation-transfer-backend mooncake"
	decodeCommand = "python3 -m infera.engine.sglang --model-path /cephfs/models/GLM-5.3 " +
		"--max-running-requests 48 --disaggregation-mode decode --disaggregation-transfer-backend mooncake"
	routerCommand = "python3 -m infera.server --host 0.0.0.0 --port 8000 " +
		"--router-backend rust --router-policy round-robin"
)

// Prefill and decode differ only in flags inside the encoded payload, which is
// the whole reason the role cannot be taken from the shared workload intent.
func TestServingRoleSeparatesPrefillFromDecode(t *testing.T) {
	if got := servingRole(wrapped(prefillCommand)); got != "prefill" {
		t.Errorf("prefill instance: role = %q, want %q", got, "prefill")
	}
	if got := servingRole(wrapped(decodeCommand)); got != "decode" {
		t.Errorf("decode instance: role = %q, want %q", got, "decode")
	}
}

func TestServingRoleDetectsRouter(t *testing.T) {
	if got := servingRole(wrapped(routerCommand)); got != "router" {
		t.Errorf("router instance: role = %q, want %q", got, "router")
	}
}

// Plain commands must work too: not every deployment wraps its entrypoint.
func TestServingRoleReadsUnwrappedCommand(t *testing.T) {
	if got := servingRole(decodeCommand); got != "decode" {
		t.Errorf("unwrapped command: role = %q, want %q", got, "decode")
	}
}

// A single-instance deployment has no role to report, and labelling it with a
// guess would imply a disaggregation that does not exist.
func TestServingRoleEmptyWhenNotDisaggregated(t *testing.T) {
	cases := map[string]string{
		"no command": "",
		"plain vllm": "python3 -m vllm.entrypoints.openai.api_server --model /models/llama",
		"plain sglang": "python3 -m sglang.launch_server --model-path /models/llama " +
			"--max-running-requests 32",
	}

	for name, command := range cases {
		if got := servingRole(command); got != "" {
			t.Errorf("%s: role = %q, want empty", name, got)
		}
	}
}

func TestFlagValueAcceptsBothSpellings(t *testing.T) {
	if got := flagValue("run --mode decode --tp 8", "--mode"); got != "decode" {
		t.Errorf("space-separated: got %q, want %q", got, "decode")
	}
	if got := flagValue("run --mode=prefill --tp 8", "--mode"); got != "prefill" {
		t.Errorf("equals-separated: got %q, want %q", got, "prefill")
	}
	if got := flagValue(`run --mode="decode"`, "--mode"); got != "decode" {
		t.Errorf("quoted: got %q, want %q", got, "decode")
	}
}

// A trailing flag has no value to read and must not consume the flag itself.
func TestFlagValueMissingValue(t *testing.T) {
	if got := flagValue("run --tp 8 --mode", "--mode"); got != "" {
		t.Errorf("got %q, want empty", got)
	}
	if got := flagValue("run --tp 8", "--mode"); got != "" {
		t.Errorf("absent flag: got %q, want empty", got)
	}
}
