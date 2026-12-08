#!/usr/bin/env bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Lints and publishes the charts under SaFE/charts/dataplane. A published chart version is never
# overwritten: with REQUIRE_NEW_VERSION=true "lint" fails when a chart keeps a version that the
# registry already has, and "publish" skips such a chart.
#
# Usage: dataplane-charts.sh lint|publish <chart dir> ...
# Environment: CHART_REGISTRY (default oci://registry-1.docker.io/primussafe), REQUIRE_NEW_VERSION

set -euo pipefail

MODE="${1:-}"
shift || true
REGISTRY="${CHART_REGISTRY:-oci://registry-1.docker.io/primussafe}"

if [[ "$MODE" != "lint" && "$MODE" != "publish" ]]; then
  echo "Usage: $0 lint|publish <chart dir> ..." >&2
  exit 2
fi

chart_field() {
  sed -n "s/^$2:[[:space:]]*['\"]\{0,1\}\([^'\"[:space:]]*\).*/\1/p" "$1/Chart.yaml" | head -n 1
}

published() {
  helm show chart "$REGISTRY/$1" --version "$2" >/dev/null 2>&1
}

failed=0
for dir in "$@"; do
  if [[ ! -f "$dir/Chart.yaml" ]]; then
    echo "Skip $dir: no Chart.yaml."
    continue
  fi
  name=$(chart_field "$dir" name)
  version=$(chart_field "$dir" version)
  echo "== $name $version ($dir)"

  if grep -q '^dependencies:' "$dir/Chart.yaml"; then
    helm dependency update "$dir"
  fi

  if [[ "$MODE" == "lint" ]]; then
    helm lint "$dir" || failed=1
    helm template "$name" "$dir" >/dev/null || failed=1
    if [[ "${REQUIRE_NEW_VERSION:-false}" == "true" ]] && published "$name" "$version"; then
      echo "Error: $REGISTRY/$name:$version is already published; bump version in $dir/Chart.yaml." >&2
      failed=1
    fi
    continue
  fi

  if published "$name" "$version"; then
    echo "Skip $name: $version is already published."
    continue
  fi
  pkgdir=$(mktemp -d)
  helm package "$dir" --destination "$pkgdir"
  helm push "$pkgdir/$name-$version.tgz" "$REGISTRY"
  rm -rf "$pkgdir"
done
exit $failed
