#!/usr/bin/env bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Lints and publishes the charts under SaFE/charts/dataplane. A published chart version is never
# overwritten: with REQUIRE_NEW_VERSION=true "lint" fails when a chart keeps a version that the
# registry already has, and "publish" skips such a chart. When the registry cannot say whether a
# version exists (network error, rate limit, auth failure), both modes fail for that chart.
# Every chart is processed; the exit status is non-zero if any of them failed.
#
# PINNED_CHARTS names charts whose version follows an upstream release, as primus-pgo's follows PGO's: they are
# linted without the new-version check, and a change to one is published with the next upstream version.
#
# Usage: dataplane-charts.sh lint|publish <chart dir> ...
# Environment: CHART_REGISTRY (default oci://registry-1.docker.io/primussafe), REQUIRE_NEW_VERSION, PINNED_CHARTS

set -uo pipefail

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

# published prints "yes" or "no", or fails with the registry's answer when it cannot tell. A missing
# tag is "not found"; Docker Hub answers a missing repository with 401 for the repository scope, which
# an account that may push never gets for an existing one.
published() {
  local err
  if err=$(helm show chart "$REGISTRY/$1" --version "$2" 2>&1 >/dev/null); then
    echo yes
  elif grep -qiE ': not found$|manifest unknown|NAME_UNKNOWN|status code 404|status code 401: unauthorized: authentication required: .*Type:repository' <<<"$err"; then
    echo no
  else
    echo "Error: cannot tell whether $REGISTRY/$1:$2 is published: $err" >&2
    return 1
  fi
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
    helm dependency update "$dir" || { failed=1; continue; }
  fi

  if [[ "$MODE" == "lint" ]]; then
    helm lint "$dir" || failed=1
    helm template "$name" "$dir" >/dev/null || failed=1
    if [[ " ${PINNED_CHARTS:-} " == *" $name "* ]]; then
      echo "$name keeps its upstream version; no new-version check."
    elif [[ "${REQUIRE_NEW_VERSION:-false}" == "true" ]]; then
      state=$(published "$name" "$version") || { failed=1; continue; }
      if [[ "$state" == "yes" ]]; then
        echo "Error: $REGISTRY/$name:$version is already published; bump version in $dir/Chart.yaml." >&2
        failed=1
      fi
    fi
    continue
  fi

  state=$(published "$name" "$version") || { failed=1; continue; }
  if [[ "$state" == "yes" ]]; then
    echo "Skip $name: $version is already published."
    continue
  fi
  pkgdir=$(mktemp -d)
  if helm package "$dir" --destination "$pkgdir" && helm push "$pkgdir/$name-$version.tgz" "$REGISTRY"; then
    echo "Published $REGISTRY/$name:$version."
  else
    failed=1
  fi
  rm -rf "$pkgdir"
done
exit $failed
