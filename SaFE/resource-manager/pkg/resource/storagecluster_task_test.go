/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCephCommand answers "osd dump" and "osd df" from files and records every other call.
const fakeCephCommand = `#!/bin/sh
case "$1 $2" in
  "osd dump") cat "$FAKE_CEPH_DIR/dump.json" ;;
  "osd df") cat "$FAKE_CEPH_DIR/df.json" ;;
  *) echo "$@" >> "$FAKE_CEPH_DIR/calls" ;;
esac
`

// runWeightScript runs the weight task for the given daemons against a fake ceph command line and
// returns its exit code, its output and the calls that change the storage.
func runWeightScript(t *testing.T, ids, dump, df string) (int, string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ceph"), []byte(fakeCephCommand), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dump.json"), []byte(dump), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "df.json"), []byte(df), 0o644))
	cmd := exec.Command(python, "-c", cephWeightScript)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_CEPH_DIR="+dir, osdWeightIdsEnv+"="+ids, osdWeightWaitEnv+"=0")
	output, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		require.True(t, ok, "%v: %s", err, output)
		code = exit.ExitCode()
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return code, string(output), string(calls)
}

// The weight task gives a weight to the daemons that have none and succeeds only when every listed
// daemon of the storage has a weight.
func TestCephWeightScript(t *testing.T) {
	t.Parallel()
	const dump = `{"osds":[{"osd":0,"up":1},{"osd":1,"up":1},{"osd":2,"up":0}]}`
	tests := []struct {
		name    string
		ids     string
		df      string
		code    int
		output  string
		changes string
	}{
		{
			name:    "a daemon without a weight is given the weight of its disk size",
			ids:     "0,1",
			df:      `{"nodes":[{"id":0,"crush_weight":0.4883,"kb":524288000},{"id":1,"crush_weight":0,"kb":524288000}]}`,
			output:  "RESULT weighted",
			changes: "osd crush reweight osd.1 0.4883\n",
		},
		{
			name:   "a daemon that is no longer part of the storage is left out",
			ids:    "0,7",
			df:     `{"nodes":[{"id":0,"crush_weight":0.4883,"kb":524288000}]}`,
			output: "RESULT weighted",
		},
		{
			name:   "a daemon that is not up",
			ids:    "2",
			df:     `{"nodes":[{"id":2,"crush_weight":0,"kb":524288000}]}`,
			code:   taskRefusedExitCode,
			output: "REFUSED osd.2 is not up",
		},
		{
			name:   "a daemon that does not report its size yet",
			ids:    "0,1",
			df:     `{"nodes":[{"id":0,"crush_weight":0,"kb":524288000},{"id":1,"crush_weight":0,"kb":0}]}`,
			code:   taskRefusedExitCode,
			output: "REFUSED osd.1 does not report its size",
		},
		{
			name:   "a daemon without usage",
			ids:    "1",
			df:     `{"nodes":[]}`,
			code:   taskRefusedExitCode,
			output: "REFUSED osd.1 does not report its size",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, output, changes := runWeightScript(t, tt.ids, dump, tt.df)
			assert.Equal(t, tt.code, code, output)
			assert.Contains(t, output, tt.output)
			assert.Equal(t, tt.changes, changes)
		})
	}
}
