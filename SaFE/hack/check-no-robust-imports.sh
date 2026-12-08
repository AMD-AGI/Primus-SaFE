#!/usr/bin/env bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Fails when any Go module of SaFE requires, or any Go file imports, a module of the internal
# Primus-Robust-Internal repository. Services moved in from Robust depend only on SaFE's own modules;
# a dependency always shows up in a go.mod, so the go.mod files and the import paths are enough.
#
# Usage: check-no-robust-imports.sh [root]   (root defaults to the SaFE directory)

set -euo pipefail

ROOT="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
FORBIDDEN='github.com/AMD-AGI/Primus-Robust-Internal'

hits=$(grep -rn --include='go.mod' --include='*.go' -F "$FORBIDDEN" "$ROOT" 2>/dev/null || true)
if [[ -n "$hits" ]]; then
  echo "Error: SaFE code must not depend on $FORBIDDEN:" >&2
  echo "$hits" >&2
  exit 1
fi
echo "No module of Primus-Robust-Internal is required or imported under $ROOT."
