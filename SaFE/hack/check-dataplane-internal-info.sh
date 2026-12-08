#!/usr/bin/env bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Fails when the code or charts moved in from Robust name internal clusters, amd.com hosts or private
# network addresses. Primus-SaFE is public; examples use neutral names and the documentation ranges
# (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24). A line that must keep such a value carries the
# marker "internal-scan: allow" and is reviewed like any other change.
#
# Usage: check-dataplane-internal-info.sh [dir ...]
#        (defaults to SaFE/dataplane and SaFE/charts/dataplane; missing directories are skipped)

set -euo pipefail

SAFE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [[ $# -gt 0 ]]; then
  DIRS=("$@")
else
  DIRS=("$SAFE/dataplane" "$SAFE/charts/dataplane")
fi

CLUSTERS='\b(ccs300|crusoe|tw325|tw-[0-9]+)\b'
HOSTS='[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.amd\.com\b'
# Anchored on characters that cannot continue a dotted number, so versions and OIDs do not match.
PRIVATE_IPV4='(^|[^0-9.])(10\.([0-9]{1,3}\.){2}[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[01])\.[0-9]{1,3}\.[0-9]{1,3}|192\.168\.[0-9]{1,3}\.[0-9]{1,3})([^0-9.]|$)'

failed=0
for dir in "${DIRS[@]}"; do
  [[ -d "$dir" ]] || continue
  for check in "cluster name:$CLUSTERS" "amd.com host:$HOSTS" "private address:$PRIVATE_IPV4"; do
    what="${check%%:*}"
    pattern="${check#*:}"
    # crds/ holds upstream CRDs vendored unchanged; their field docs carry example addresses.
    hits=$(grep -rnIE --exclude-dir=crds "$pattern" "$dir" 2>/dev/null | grep -v 'internal-scan: allow' || true)
    if [[ -n "$hits" ]]; then
      echo "Error: $what in $dir:" >&2
      echo "$hits" >&2
      failed=1
    fi
  done
done
if [[ $failed -ne 0 ]]; then
  echo "Replace these with neutral names or documentation addresses, or mark a line that must stay with 'internal-scan: allow'." >&2
  exit 1
fi
echo "No internal cluster name, amd.com host or private address in: ${DIRS[*]}"
