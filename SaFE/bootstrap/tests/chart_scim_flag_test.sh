#!/bin/bash
#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Checks that the job-manager and webhooks configs render auth.scim.enabled as the apiserver does, so
# every process that reads the team ceilings of a Qos sees the same SCIM setting:
# - with auth.scim.enabled false, both configs render false;
# - with the setting unset, both configs render true.
#
# Needs helm and yq (v4). Usage: bootstrap/tests/chart_scim_flag_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SAFE_DIR="$(cd "$HERE/../.." && pwd)"
CHART="$SAFE_DIR/charts/primus-safe"
for tool in helm yq; do
  command -v "$tool" > /dev/null || { echo "$tool is required" >&2; exit 2; }
done

W="$(mktemp -d)"
trap 'rm -rf "$W"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }
pass() { echo "ok: $*"; }

cat > "$W/base.yaml" <<'EOF'
auth:
  mode: external
  login_url: "https://console.example.com/login"
  authenticators:
    - type: introspection
      url: "https://identity.example.com"
      client_id: "safe"
      client_secret_file: "/etc/secrets/introspection"
  group_mappings:
    - group: admins
      roles: [system-admin]
EOF
{ cat "$W/base.yaml"; printf '  scim:\n    enabled: false\n'; } > "$W/scim-off.yaml"
# A null scim removes the chart default of auth.scim.enabled, so the templates fall back to true.
{ cat "$W/base.yaml"; printf '  scim: null\n'; } > "$W/scim-unset.yaml"

# scim_flag VALUES_FILE CONFIGMAP prints auth.scim.enabled as rendered in the config of the configmap.
scim_flag() {
  helm template primus-safe "$CHART" -n primus-safe -f "$1" 2> "$W/err" \
    | yq "select(.kind == \"ConfigMap\" and .metadata.name == \"primus-safe-$2\") | .data[\"config.yaml\"]" \
    | yq '.auth.scim.enabled' 2>/dev/null
}

for values in scim-off scim-unset; do
  if ! helm template primus-safe "$CHART" -n primus-safe -f "$W/$values.yaml" > /dev/null 2> "$W/err"; then
    cat "$W/err" >&2
    fail "helm template with $values.yaml failed"
    exit 1
  fi
done

for cm in job-manager webhooks; do
  got="$(scim_flag "$W/scim-off.yaml" "$cm")"
  if [[ "$got" == "false" ]]; then pass "$cm renders auth.scim.enabled false"; else fail "$cm auth.scim.enabled is '$got', want false"; fi
done

for cm in job-manager webhooks; do
  got="$(scim_flag "$W/scim-unset.yaml" "$cm")"
  if [[ "$got" == "true" ]]; then pass "$cm renders auth.scim.enabled true when unset"; else fail "$cm unset auth.scim.enabled is '$got', want true"; fi
done

exit $FAILED
