#!/bin/bash
#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Checks the SaFE roles that the primus-safe-cr chart renders: the default role lets the owner
# get its own workloads and members create, get and list the workloads of their workspaces; the
# important-user role grants high priority, long-runtime and privileged workloads and nothing else.
#
# Needs helm, yq (v4) and jq. Usage: bootstrap/tests/chart_default_role_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SAFE_DIR="$(cd "$HERE/../.." && pwd)"
CHART="$SAFE_DIR/charts/primus-safe-cr"
for tool in helm yq jq; do
  command -v "$tool" > /dev/null || { echo "$tool is required" >&2; exit 2; }
done

W="$(mktemp -d)"
trap 'rm -rf "$W"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }
pass() { echo "ok: $*"; }

if ! helm template primus-safe-cr "$CHART" -n primus-safe > "$W/cr.yaml" 2> "$W/cr.err"; then
  cat "$W/cr.err" >&2
  echo "FAIL: helm template primus-safe-cr failed" >&2
  exit 1
fi
yq ea -o=json -I=0 '[.] | map(select(. != null))' "$W/cr.yaml" > "$W/cr.json"

# q FILTER runs a jq filter over the rendered documents.
q() { jq -e "$1" "$W/cr.json" > /dev/null; }

ROLES='[.[] | select(.kind == "Role")]'
q "$ROLES | map(.metadata.name) | index(\"default\") != null" || fail "the chart renders no default Role"

DEFAULT_RULES='[.[] | select(.kind == "Role" and .metadata.name == "default") | .rules[]]'
q "$DEFAULT_RULES | any(
    (.grantedUsers | index(\"owner\")) and (.resources | index(\"workload\")) and (.verbs | index(\"get\")))" \
  && pass "default role: the owner gets its own workloads" \
  || fail "default role: the owner can no longer get its own workloads"
for verb in create get list; do
  q "$DEFAULT_RULES | any(
      (.grantedUsers | index(\"workspace-user\")) and (.resources | index(\"workload\")) and (.verbs | index(\"$verb\")))" \
    && pass "default role: workspace members $verb workloads" \
    || fail "default role: workspace members can no longer $verb workloads"
done

IMPORTANT_RULES='[.[] | select(.kind == "Role" and .metadata.name == "important-user") | .rules[]]'
q "$IMPORTANT_RULES | length > 0 and all(
    (.resources == [\"workload/high-priority\", \"workload/long-runtime\"] and .grantedUsers == [\"workspace-user\"]
      and (.verbs | sort) == [\"create\", \"update\"])
    or (.resources == [\"workload/privileged\"] and .grantedUsers == [\"workspace-user\"]
      and .verbs == [\"create\"])
    or (.resources == [\"workload/privileged\"] and .grantedUsers == [\"owner\"]
      and (.verbs | sort) == [\"delete\", \"get\", \"list\", \"update\"]))" \
  && pass "important-user role: high priority, long-runtime and privileged only" \
  || fail "important-user role grants more than high priority, long-runtime and privileged: $(jq -c "$IMPORTANT_RULES" "$W/cr.json")"

exit "$FAILED"
