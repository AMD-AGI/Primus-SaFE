/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logparser

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// seedMigration holds the built-in patterns. It is telemetry-gateway's migration,
// which a test in this module cannot embed, so it is read from disk: if it moves,
// the test fails loudly rather than quietly validating nothing.
const seedMigration = "../../../telemetry-gateway/pkg/migrations/sql/0001_robust_schema.sql"

// seedCase pairs a seeded pattern with a log line it must recognise. The
// patterns are stored in SQL and only ever compiled at runtime, so an invalid
// or subtly wrong regex would surface as the registry skipping it and the log
// pipeline silently producing nothing.
type seedCase struct {
	name    string
	pattern string
	line    string
	groups  map[string]string
}

func seedCases() []seedCase {
	return []seedCase{
		{
			name:    "megatron-iteration",
			pattern: `iteration\s+(?P<iteration>\d+)/\s*\d+\s*\|.*?elapsed time per iteration \(ms\):\s*(?P<elapsed_ms>[0-9.]+)\s*\|.*?learning rate:\s*(?P<lr>[0-9.eE+-]+)\s*\|.*?lm loss:\s*(?P<loss>[0-9.eE+-]+)`,
			line:    ` iteration       10/    1000 | consumed samples:          160 | elapsed time per iteration (ms): 3162.6 | learning rate: 1.500E-05 | global batch size:    16 | lm loss: 1.084637E+01 | loss scale: 1.0 | grad norm: 3.207 |`,
			groups:  map[string]string{"iteration": "10", "elapsed_ms": "3162.6", "lr": "1.500E-05", "loss": "1.084637E+01"},
		},
		{
			name:    "megatron-validation",
			pattern: `validation loss at iteration\s+(?P<iteration>\d+)\s*\|\s*lm loss value:\s*(?P<val_loss>[0-9.eE+-]+)`,
			line:    ` validation loss at iteration 1000 | lm loss value: 1.234567E+00 | lm loss PPL: 3.456789E+00`,
			groups:  map[string]string{"iteration": "1000", "val_loss": "1.234567E+00"},
		},
		{
			name:    "deepspeed-step",
			pattern: `\bstep=(?P<iteration>\d+),\s*skipped=(?P<skipped>\d+),\s*lr=\[(?P<lr>[0-9.eE+-]+)`,
			line:    `[2026-01-01 00:00:00,000] [INFO] [logging.py:96:log_dist] [Rank 0] step=100, skipped=0, lr=[1.5e-05], mom=[[0.9, 0.999]]`,
			groups:  map[string]string{"iteration": "100", "skipped": "0", "lr": "1.5e-05"},
		},
		{
			name:    "pytorch-lightning-progress",
			pattern: `Epoch\s+\d+:.*?\b(?P<step>\d+)/\d+\s*\[.*?loss=(?P<loss>[0-9.eE+-]+)`,
			line:    `Epoch 0:  10%|1 | 100/1000 [00:10<01:30, loss=1.234, v_num=0]`,
			groups:  map[string]string{"step": "100", "loss": "1.234"},
		},
		{
			name:    "generic-step-loss",
			pattern: `\bstep\s*[:=]\s*(?P<step>\d+)\b.*?\bloss\s*[:=]\s*(?P<loss>[0-9.eE+-]+)`,
			line:    `train | step: 4200 | loss: 0.8421 | lr: 3e-05`,
			groups:  map[string]string{"step": "4200", "loss": "0.8421"},
		},
		{
			name:    "generic-iteration-loss",
			pattern: `\biter(?:ation)?\s*[:=]?\s*(?P<iteration>\d+)\b.*?\bloss\s*[:=]\s*(?P<loss>[0-9.eE+-]+)`,
			line:    `iter 350 elapsed 1.2s loss = 2.5`,
			groups:  map[string]string{"iteration": "350", "loss": "2.5"},
		},
		{
			name:    "megatron-training-start",
			pattern: `\[before the start of training step\]`,
			line:    `[before the start of training step] datetime: 2026-01-01 00:00:00`,
		},
		{
			name:    "generic-training-start",
			pattern: `(?i)\b(?:start(?:ing)?|begin(?:ning)?) training\b`,
			line:    `INFO: Starting training for 3 epochs`,
		},
		{
			name:    "megatron-training-end",
			pattern: `\[after training is done\]`,
			line:    `[after training is done] datetime: 2026-01-01 04:00:00`,
		},
		{
			name:    "generic-training-end",
			pattern: `(?i)\btraining (?:is )?(?:completed?|finished|done)\b`,
			line:    `Training completed in 4:01:22`,
		},
		{
			name:    "megatron-checkpoint-save",
			pattern: `saving checkpoint at iteration\s+(?P<iteration>\d+)`,
			line:    `saving checkpoint at iteration    1000 to /shared_nfs/ckpt`,
			groups:  map[string]string{"iteration": "1000"},
		},
		{
			name:    "deepspeed-checkpoint-save",
			pattern: `\[Torch\] Checkpoint (?P<tag>\S+) is about to be saved`,
			line:    `[Torch] Checkpoint global_step1000 is about to be saved!`,
			groups:  map[string]string{"tag": "global_step1000"},
		},
		{
			name:    "huggingface-checkpoint-save",
			pattern: `(?i)saving model checkpoint to (?P<path>\S+)`,
			line:    `Saving model checkpoint to /output/checkpoint-500`,
			groups:  map[string]string{"path": "/output/checkpoint-500"},
		},
		{
			name:    "megatron-checkpoint-load",
			pattern: `(?i)successfully loaded checkpoint from (?P<path>\S+)`,
			line:    `successfully loaded checkpoint from /shared_nfs/ckpt at iteration 1000`,
			groups:  map[string]string{"path": "/shared_nfs/ckpt"},
		},
		{
			name:    "generic-checkpoint-load",
			pattern: `(?i)\bloading checkpoint (?:from )?(?P<path>\S+)`,
			line:    `Loading checkpoint from /output/checkpoint-500`,
			groups:  map[string]string{"path": "/output/checkpoint-500"},
		},
		{
			name:    "nccl-debug",
			pattern: `^\S+:\d+:\d+ \[\d+\] NCCL INFO `,
			line:    `node-01:1234:1300 [0] NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P`,
		},
		{
			name:    "package-download-progress",
			pattern: `(?i)^\s*(?:downloading|collecting|requirement already satisfied)\b`,
			line:    `Downloading torch-2.4.0-cp310-cp310-linux_x86_64.whl (797.1 MB)`,
		},
		{
			name:    "vllm-engine-dead",
			pattern: `(?i)(EngineDeadError|engine process (?:died|failed)|engine is dead)`,
			line:    `ERROR 12-09 06:30:01 [async_llm.py:420] vllm.v1.engine.exceptions.EngineDeadError: EngineCore encountered an issue.`,
		},
		{
			name:    "inference-kv-cache-exhausted",
			pattern: `(?i)(KV cache|cache blocks?).*(?:full|exhausted|no space|allocation failed)`,
			line:    `WARNING 12-09 06:31:12 [scheduler.py:1460] KV cache is full; preempting sequence group 17`,
		},
		{
			name:    "inference-model-load-failed",
			pattern: `(?i)(?:failed|error).*(?:load|loading).*(?:model|weights)`,
			line:    `ERROR 12-09 06:00:05 [core.py:390] Failed to load model weights from /models/llama: out of memory`,
		},
	}
}

func TestSeedPatternsMatchRealLogLines(t *testing.T) {
	for _, tc := range seedCases() {
		t.Run(tc.name, func(t *testing.T) {
			re, err := regexp.Compile(tc.pattern)
			if err != nil {
				t.Fatalf("pattern does not compile under RE2, the registry would skip it: %v", err)
			}
			match := re.FindStringSubmatch(tc.line)
			if match == nil {
				t.Fatalf("pattern did not match its sample line:\n  line: %s", tc.line)
			}
			got := extractNamedGroups(re, match)
			for name, want := range tc.groups {
				if got[name] != want {
					t.Errorf("group %q = %q, want %q", name, got[name], want)
				}
			}
		})
	}
}

// The seeded patterns only exist as SQL literals, so nothing would otherwise
// notice a pattern being edited in the migration but not here, or a new one
// being added with no sample line to prove it works.
func TestSeedPatternsMatchMigration(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash(seedMigration))
	if err != nil {
		t.Fatalf("read seed migration: %v", err)
	}
	sql := string(raw)

	cases := seedCases()
	for _, tc := range cases {
		if !strings.Contains(sql, "'"+tc.pattern+"'") {
			t.Errorf("pattern for %q is not in the migration; it was edited in one place only", tc.name)
		}
	}

	// Every VALUES row ends with the source marker, so counting it counts the
	// seeded patterns.
	if seeded := strings.Count(sql, "'builtin')"); seeded != len(cases) {
		t.Errorf("migration seeds %d patterns but %d have a sample line here", seeded, len(cases))
	}
}

// Blacklisting is checked before any other pattern and drops the line outright,
// so a blacklist entry that also matches ordinary training output would silently
// disable the pipeline for that framework.
func TestSeedBlacklistSparesTrainingOutput(t *testing.T) {
	var blacklist []*regexp.Regexp
	for _, tc := range seedCases() {
		if tc.name == "nccl-debug" || tc.name == "package-download-progress" {
			blacklist = append(blacklist, regexp.MustCompile(tc.pattern))
		}
	}
	if len(blacklist) == 0 {
		t.Fatal("no blacklist patterns found among the seed cases")
	}

	for _, tc := range seedCases() {
		if tc.name == "nccl-debug" || tc.name == "package-download-progress" {
			continue
		}
		for _, bl := range blacklist {
			if bl.MatchString(tc.line) {
				t.Errorf("blacklist %q swallows the sample line for %q", bl, tc.name)
			}
		}
	}
}
