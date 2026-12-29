
#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

#!/bin/bash



# This script only applies if install.sh has been previously executed and
# the environment configuration and code directory have not changed.

set -euo pipefail
if ! command -v helm &> /dev/null; then
  echo "Error: helm command not found. Please install it first."
  exit 1
fi

if ! command -v kubectl &> /dev/null; then
  echo "Error: kubectl command not found. Please install it first."
  exit 1
fi

NAMESPACE="primus-safe"
chart_name="primus-safe"

# $3 is an optional second values file; it is applied after $2, so it wins.
install_or_upgrade_helm_chart() {
  local chart_name="$1"
  local values_yaml="$2"
  local extra_values="${3:-}"
  local chart_path="./$chart_name"
  local extra=()
  if [[ -n "$extra_values" ]]; then
    extra=(-f "$extra_values")
  fi

  helm upgrade -i "$chart_name" "$chart_path" -n "$NAMESPACE" -f $values_yaml ${extra[@]+"${extra[@]}"}
  echo "✅ $chart_name installed in namespace("$NAMESPACE")"
  echo
}

# Pluggable authentication (auth.*, see docs/apis/external-authentication.md) comes from .env, like
# the other settings of this script. Every key is optional; one that .env does not set keeps the
# chart default, except that a release which is already external refuses to lose it (check_live_auth).
#   auth_mode            builtin | external                                  -> auth.mode
#   auth_login_url       where the console sends users to sign in.
#                        Omitted: https://<sub_domain>.<domain>/login/password.
#                        A stored value is not kept.                            -> auth.login_url
#   auth_logout_url      path on the console host where sign-out ends the identity
#                        provider's session. Omitted: /identity/api/v1/logout  -> auth.logout_url
#   auth_allow_oidc_only true | false. true allows a chain without an
#                        introspection or builtin authenticator              -> auth.allow_oidc_only
#   auth_provider_client removed. Setting it in .env is an error; a release that
#                        has it true is refused until it is turned off
#   auth_client_secret   name of the Secret holding the client secret of an
#                        introspection authenticator (a name, not the secret) -> auth.client_secret
#   auth_identity_service_account  <namespace>/<name> of the identity service's
#                        ServiceAccount, granted get on that Secret and create
#                        on Secrets. Omitted: primus-identity/primus-identity  -> auth.identity_service_account
#                        A stored value is not kept.
#   auth_authenticators  JSON array, the authenticator chain                 -> auth.authenticators
#   auth_group_mappings  JSON array, identity groups to roles                -> auth.group_mappings
#   auth_key_actors      JSON array, client ids that may fetch the keys of
#                        the user a delegated token acts for                 -> auth.key_actors
#   auth_api_keys_url    path where API key creation reaches the identity
#                        provider, when something else routes it              -> auth.api_keys_url
#   auth_api_keys_upstream  host[:port] of the identity provider's service,
#                        which the console's nginx routes /api/v1/apikeys to  -> auth.api_keys_upstream
#   auth_connection      identity connection of the SSO sign-in in external mode.
#                        Omitted: okta-amd                                     -> auth.connection
#   auth_accounts_url    page the console opens for accounts in external mode.
#                        Omitted: /identity/#accounts                         -> auth.accounts_url
#   auth_keys_console_url  page the console opens for API keys in external mode.
#                        Omitted: /identity/#keys                             -> auth.keys_console_url
#   auth_scim_enabled    true | false. Omitted: the chart default, true.
#                        A stored false is not kept.                           -> auth.scim.enabled
#   auth_scim_identity_url  identity service root                          -> auth.scim.identity_url
#   auth_scim_public_url    base URL the identity service calls for SCIM.
#                        Omitted: https://<sub_domain>.<domain>/scim/v2.
#                        A stored value is not kept.                           -> auth.scim.public_url
#   auth_scim_token_secret  name of the Secret holding the SCIM bearer.
#                        Omitted: the chart default primus-safe-scim-token, when the
#                        running release already uses that name. A different stored
#                        name is kept only when .env sets it.                    -> auth.scim.token_secret
# JSON values are single-quoted in .env, e.g. auth_key_actors='["client-a"]'.
AUTH_ENV_KEYS=(auth_mode auth_login_url auth_logout_url auth_allow_oidc_only auth_client_secret auth_identity_service_account auth_authenticators auth_group_mappings auth_key_actors auth_api_keys_url auth_api_keys_upstream auth_connection auth_accounts_url auth_keys_console_url auth_scim_enabled auth_scim_identity_url auth_scim_public_url auth_scim_token_secret)

# check_live_auth refuses an upgrade that would drop the external authentication of a release.
# helm renders every value from the chart defaults and the files it is given, so a release that
# carries an authenticator chain or group mappings loses them on the next upgrade whose .env leaves
# those keys out. auth_mode=builtin is the explicit way back. Omitting auth_mode on a release that
# is already external is refused: that omission would render builtin.
check_live_auth() {
  local releases live live_mode var key present test_expr unset_keys="" missing=""
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so the authentication mode of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0 # nothing installed yet, nothing to lose
  fi
  # An explicit builtin is the way back, including from an external release.
  if [[ -n "${auth_mode+x}" && "$auth_mode" == "builtin" ]]; then
    return 0
  fi
  for var in "${AUTH_ENV_KEYS[@]}"; do
    if [[ -z "${!var+x}" ]]; then
      unset_keys="$unset_keys $var"
    fi
  done
  if [[ -z "$unset_keys" ]]; then
    return 0 # .env says everything: nothing can be dropped
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its authentication mode is unknown" >&2
      return 1
    fi
    if ! live_mode=$(jq -r '.auth.mode // "builtin"' <<<"$live"); then
      echo "Error: cannot read auth.mode from the values of release $chart_name" >&2
      return 1
    fi
  else
    # Without jq only the mode can be read, from the YAML: a release that is not external has nothing
    # to lose and needs nothing else, so it upgrades as it always did.
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
      echo "Error: cannot read the values of release $chart_name, so its authentication mode is unknown" >&2
      return 1
    fi
    if ! live_mode=$(awk '/^auth:/ {a = 1; next} /^[^ #]/ {a = 0} a && /^  mode:/ {gsub(/["\047]/, "", $2); print $2; exit}' <<<"$live"); then
      echo "Error: cannot read auth.mode from the values of release $chart_name" >&2
      return 1
    fi
  fi
  if [[ "$live_mode" != "external" ]]; then
    return 0
  fi
  if [[ -z "${auth_mode+x}" ]]; then
    echo "Error: release $chart_name is running with auth.mode=external, but .env does not set auth_mode." >&2
    echo "       Omitting it would render builtin and replace the external sign-in. Nothing has been changed." >&2
    echo "       Set auth_mode=external and the auth_* keys the release uses, or set auth_mode=builtin to go back on purpose." >&2
    return 1
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: release $chart_name is running with auth.mode=external, and jq is required to see which of its auth settings .env must carry" >&2
    echo "       Nothing has been changed. Install jq, or set every auth_* key in .env, or set auth_mode=builtin to go back" >&2
    echo "       to the built-in authentication on purpose." >&2
    return 1
  fi
  # auth.provider_client was removed: a release that still has it on would lose the setting, so refuse it.
  if ! removed=$(jq -r '.auth.provider_client // false' <<<"$live"); then
    echo "Error: cannot read .auth.provider_client from the values of release $chart_name" >&2
    return 1
  fi
  if [[ "$removed" == "true" ]]; then
    echo "Error: release $chart_name sets auth.provider_client=true, which was removed; set it to false in the release before upgrading" >&2
    return 1
  fi
  for var in $unset_keys; do
    # These have a chart value when .env omits them. A stored login URL, SCIM callback or identity
    # service account is not kept.
    if [[ "$var" == "auth_scim_enabled" || "$var" == "auth_scim_public_url" || "$var" == "auth_login_url" || "$var" == "auth_identity_service_account" ]]; then
      continue
    fi
    # The apiserver creates primus-safe-scim-token. Omitting the key keeps that chart default.
    # A release that stores another name still has to restate it.
    if [[ "$var" == "auth_scim_token_secret" ]]; then
      if ! token_name=$(jq -r '.auth.scim.token_secret // ""' <<<"$live"); then
        echo "Error: cannot read .auth.scim.token_secret from the values of release $chart_name" >&2
        return 1
      fi
      if [[ -z "$token_name" || "$token_name" == "primus-safe-scim-token" ]]; then
        continue
      fi
    fi
    # A boolean switch is lost only when the release has it on.
    test_expr='(. != null and . != "" and . != [] and . != {})'
    case "$var" in
      auth_scim_identity_url) expr='.auth.scim.identity_url' ;;
      auth_scim_token_secret) expr='.auth.scim.token_secret' ;;
      auth_allow_oidc_only) expr=".auth.${var#auth_}"; test_expr='(. == true)' ;;
      *) expr=".auth.${var#auth_}" ;;
    esac
    if ! present=$(jq -r "$expr | $test_expr" <<<"$live"); then
      echo "Error: cannot read $expr from the values of release $chart_name" >&2
      return 1
    fi
    if [[ "$present" == "true" ]]; then
      missing="$missing $var"
    fi
  done
  if [[ -n "$missing" ]]; then
    echo "Error: release $chart_name is running with auth.mode=external, but .env does not set:$missing" >&2
    echo "       Upgrading now would drop those settings: the apiserver would stop accepting the identity" >&2
    echo "       provider's credentials, or the roles its groups grant. Nothing has been changed." >&2
    echo "       Add them to .env (the live values are: helm -n $NAMESPACE get values $chart_name -o json | jq .auth)," >&2
    echo "       or set auth_mode=builtin to go back to the built-in authentication on purpose." >&2
    return 1
  fi
}

# write_auth_values writes the auth_* keys of .env to the values file $1 (JSON, which helm reads as
# YAML) and sets AUTH_VALUES_FILE to it; it stays empty when .env sets none. It returns 1, with a
# message, for a value that cannot be used, before anything is changed.
write_auth_values() {
  local out="$1" json='{}' var key val any=false
  AUTH_VALUES_FILE=""
  if [[ -n "${auth_provider_client+x}" ]]; then
    echo "Error: auth_provider_client was removed; delete it from .env" >&2
    return 1
  fi
  for var in "${AUTH_ENV_KEYS[@]}"; do
    if [[ -n "${!var+x}" ]]; then
      any=true
    fi
  done
  if [[ "$any" != "true" ]]; then
    return 0
  fi
  if ! command -v jq &> /dev/null; then
    # The break-glass alone, auth_mode=builtin, needs no jq to be written.
    if [[ "${auth_mode:-}" == "builtin" && -z "${auth_login_url+x}${auth_logout_url+x}${auth_allow_oidc_only+x}${auth_provider_client+x}${auth_client_secret+x}${auth_identity_service_account+x}${auth_authenticators+x}${auth_group_mappings+x}${auth_key_actors+x}${auth_api_keys_url+x}${auth_api_keys_upstream+x}${auth_connection+x}${auth_accounts_url+x}${auth_keys_console_url+x}${auth_scim_enabled+x}${auth_scim_identity_url+x}${auth_scim_public_url+x}${auth_scim_token_secret+x}" ]]; then
      printf '{"auth":{"mode":"builtin"}}\n' > "$out"
      AUTH_VALUES_FILE="$out"
      return 0
    fi
    echo "Error: jq is required when .env sets auth_* keys other than auth_mode=builtin alone" >&2
    return 1
  fi
  for var in "${AUTH_ENV_KEYS[@]}"; do
    if [[ -z "${!var+x}" ]]; then
      continue
    fi
    val="${!var}"
    key="${var#auth_}"
    case "$var" in
      auth_authenticators|auth_group_mappings|auth_key_actors)
        if [[ -z "${val//[[:space:]]/}" ]]; then
          val='[]'
        fi
        if ! jq -e 'type == "array"' <<<"$val" &> /dev/null; then
          echo "Error: $var in .env is not a JSON array" >&2
          return 1
        fi
        json=$(jq -c --arg k "$key" --argjson v "$val" '.[$k] = $v' <<<"$json")
        ;;
      auth_mode)
        if [[ "$val" != "builtin" && "$val" != "external" ]]; then
          echo "Error: auth_mode in .env must be builtin or external" >&2
          return 1
        fi
        json=$(jq -c --arg k "$key" --arg v "$val" '.[$k] = $v' <<<"$json")
        ;;
      auth_scim_enabled)
        if [[ "$val" != "true" && "$val" != "false" ]]; then
          echo "Error: auth_scim_enabled in .env must be true or false" >&2
          return 1
        fi
        json=$(jq -c --argjson v "$val" '.scim.enabled = $v' <<<"$json")
        ;;
      auth_allow_oidc_only)
        if [[ "$val" != "true" && "$val" != "false" ]]; then
          echo "Error: $var in .env must be true or false" >&2
          return 1
        fi
        json=$(jq -c --arg k "$key" --argjson v "$val" '.[$k] = $v' <<<"$json")
        ;;
      auth_scim_identity_url|auth_scim_public_url|auth_scim_token_secret)
        json=$(jq -c --arg k "${var#auth_scim_}" --arg v "$val" '.scim[$k] = $v' <<<"$json")
        ;;
      *)
        json=$(jq -c --arg k "$key" --arg v "$val" '.[$k] = $v' <<<"$json")
        ;;
    esac
  done
  # The apiserver refuses to start in external mode without a chain.
  if [[ "${auth_mode:-}" == "external" ]] && ! jq -e '(.authenticators // []) | length > 0' <<<"$json" &> /dev/null; then
    echo "Error: auth_mode=external in .env needs a non-empty auth_authenticators" >&2
    return 1
  fi
  jq -n --argjson a "$json" '{auth: $a}' > "$out"
  if ! require_external_chain "$out"; then
    return 1
  fi
  AUTH_VALUES_FILE="$out"
}

# require_external_chain refuses an external auth object that has no fallback authenticator, no
# group that is granted system-admin, or SCIM enabled without an identity service URL and an
# introspection client. An omitted auth.login_url is filled by the chart from the cluster host.
require_external_chain() {
  local file="$1" mode n base
  mode=$(jq -r '.auth.mode // "builtin"' "$file")
  [[ "$mode" == "external" ]] || return 0
  if [[ "$(jq -r '.auth.allow_oidc_only // false' "$file")" != "true" ]]; then
    n=$(jq '[.auth.authenticators[]? | select((.type | ascii_downcase) == "introspection" or (.type | ascii_downcase) == "builtin")] | length' "$file")
    if [[ "$n" == "0" ]]; then
      echo "Error: auth_mode=external needs an introspection or builtin authenticator, or auth_allow_oidc_only=true" >&2
      return 1
    fi
  fi
  n=$(jq '[.auth.group_mappings[]?.roles[]? | select(. == "system-admin")] | length' "$file")
  if [[ "$n" == "0" ]]; then
    echo "Error: auth_mode=external needs a group_mapping whose roles include system-admin" >&2
    return 1
  fi
  if [[ "$(jq -r 'if .auth.scim.enabled == false then "false" else "true" end' "$file")" != "false" ]]; then
    base=$(jq -r '.auth.scim.identity_url // empty' "$file")
    if [[ -z "$base" ]]; then
      base=$(jq -r '[.auth.authenticators[]? | select((.type | ascii_downcase) == "introspection") | (.url // .issuer // empty)] | map(select(length > 0)) | .[0] // empty' "$file")
    fi
    if [[ -z "$base" ]]; then
      echo "Error: auth.scim is enabled but auth_scim_identity_url cannot be resolved" >&2
      return 1
    fi
    if ! jq -e '[.auth.authenticators[]? | select((.type | ascii_downcase) == "introspection" and (((.client_id // "") != "") or ((.client_id_file // "") != "")) and ((.client_secret_file // "") != ""))] | length > 0' "$file" &> /dev/null; then
      echo "Error: auth.scim is enabled but no introspection authenticator in auth_authenticators has client_id (or client_id_file) and client_secret_file" >&2
      return 1
    fi
  fi
}

# render_preflight renders the chart with the values files this upgrade applies. A value the chart
# refuses (for example an external chain that cannot accept the console sign-in) stops the upgrade
# before any cluster object is changed.
render_preflight() {
  local values_yaml="$1" extra=()
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    extra=(-f "$AUTH_VALUES_FILE")
  fi
  if ! helm template "$chart_name" "./$chart_name" -n "$NAMESPACE" -f "$values_yaml" ${extra[@]+"${extra[@]}"} > /dev/null; then
    echo "Error: the chart refuses these values; nothing in the cluster was changed" >&2
    return 1
  fi
}

# replace_or_create_each replaces every manifest in a directory, and creates a manifest
# whose object is not in the cluster yet. One kubectl call on the whole directory
# stops when the directory contains both.
replace_or_create_each() {
  local dir="$1" f
  for f in "$dir"/*; do
    [[ -f "$f" ]] || continue
    kubectl replace -f "$f" -n "$NAMESPACE" || kubectl create -f "$f" -n "$NAMESPACE"
  done
}

# check_cd_cluster_objects stops a console deployment before it changes the cluster when a
# cluster-scoped RBAC, admission policy or webhook object of the chart does not exist, or cannot be
# updated by the deployment account. The account updates such objects but does not create them;
# an administrator upgrade does (see cd-installer-rbac.yaml). It also stops when the account cannot
# update a CRD of the chart: the account may create a missing CRD, but every later deployment
# replaces it and would stop halfway through the CRDs.
check_cd_cluster_objects() {
  local values_yaml="$1" extra=() kind name resource crd missing=()
  for crd in "./$chart_name/crds/"*.yaml; do
    [[ -f "$crd" ]] || continue
    name=$(awk '/^metadata:/ { m = 1; next } m && /^  name:/ { print $2; exit } /^[a-zA-Z]/ { m = 0 }' "$crd")
    [[ -n "$name" ]] || continue
    if ! kubectl auth can-i update "customresourcedefinitions.apiextensions.k8s.io/$name" > /dev/null 2>&1; then
      missing+=("customresourcedefinition/$name")
    fi
  done
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    extra=(-f "$AUTH_VALUES_FILE")
  fi
  local rendered
  rendered=$(helm template "$chart_name" "./$chart_name" -n "$NAMESPACE" -f "$values_yaml" ${extra[@]+"${extra[@]}"})
  while read -r kind name; do
    case "$kind" in
      ClusterRole) resource=clusterroles.rbac.authorization.k8s.io ;;
      ClusterRoleBinding) resource=clusterrolebindings.rbac.authorization.k8s.io ;;
      ValidatingAdmissionPolicy) resource=validatingadmissionpolicies.admissionregistration.k8s.io ;;
      ValidatingAdmissionPolicyBinding) resource=validatingadmissionpolicybindings.admissionregistration.k8s.io ;;
      MutatingWebhookConfiguration) resource=mutatingwebhookconfigurations.admissionregistration.k8s.io ;;
      ValidatingWebhookConfiguration) resource=validatingwebhookconfigurations.admissionregistration.k8s.io ;;
      *) continue ;;
    esac
    kind="${kind,,}"
    if ! kubectl get "$kind" "$name" > /dev/null 2>&1 \
      || ! kubectl auth can-i update "$resource/$name" > /dev/null 2>&1; then
      missing+=("$kind/$name")
    fi
  done < <(awk '/^---/ { k = ""; m = 0 }
    /^kind:/ { k = $2 }
    /^metadata:/ { m = 1; next }
    m && /^  name:/ { n = $2; gsub(/"/, "", n); if (!seen[k " " n]++) print k, n; m = 0 }
    /^[a-zA-Z]/ { m = 0 }' <<< "$rendered")
  if [[ ${#missing[@]} -gt 0 ]]; then
    echo "Error: the deployment account cannot create or update these cluster objects of the chart: ${missing[*]}" >&2
    echo "An administrator applies bootstrap/cd-installer-rbac.yaml and runs bootstrap/upgrade.sh once; nothing in the cluster was changed" >&2
    return 1
  fi
}

# sync_release_ingress <name> <namespace> <rendered>: an Ingress the chart renders only in some modes.
# One that no release owns, or that this release owns, is marked as this release's when <rendered> is
# true, so Helm adopts it instead of refusing, and deleted when it is false. One that another release
# owns is left alone: this upgrade refuses to render it, and does not delete it.
sync_release_ingress() {
  local name="$1" ns="$2" rendered="$3" owner
  if ! owner=$(kubectl get ingress "$name" -n "$ns" \
    -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}/{.metadata.annotations.meta\.helm\.sh/release-namespace}' 2> /dev/null); then
    return 0
  fi
  if [[ -n "$owner" && "$owner" != "/" && "$owner" != "$chart_name/$NAMESPACE" ]]; then
    if [[ "$rendered" == "true" ]]; then
      echo "Error: Ingress $ns/$name is owned by release $owner; remove it or its release first" >&2
      return 1
    fi
    echo "Ingress $ns/$name is owned by release $owner; left in place"
    return 0
  fi
  if [[ "$rendered" != "true" ]]; then
    kubectl delete ingress "$name" -n "$ns" --ignore-not-found
    return 0
  fi
  kubectl annotate ingress "$name" -n "$ns" \
    "meta.helm.sh/release-name=$chart_name" \
    "meta.helm.sh/release-namespace=$NAMESPACE" --overwrite
  kubectl label ingress "$name" -n "$ns" app.kubernetes.io/managed-by=Helm --overwrite
}

# sync_console_scim_route keeps /scim/v2 on the console host pointed at the apiserver.
# The chart renders that Ingress only for Higress with auth.mode=external and SCIM enabled.
sync_console_scim_route() {
  local rendered=false
  if [[ "${ingress:-}" != "higress" ]]; then
    return 0
  fi
  if [[ "${auth_mode:-builtin}" == "external" && "${auth_scim_enabled:-true}" != "false" ]]; then
    rendered=true
  fi
  sync_release_ingress "$chart_name-scim" "$NAMESPACE" "$rendered"
}

# write_console_values adds console.return_prefixes (CONSOLE_RETURN_PREFIXES, see
# resolve_console_return_prefixes) to the extra values file AUTH_VALUES_FILE, writing it to $1 if no
# earlier step wrote one; nothing when it is unset, which leaves the apiserver's default list.
write_console_values() {
  local out="$1" base='{}'
  if [[ -z "$CONSOLE_RETURN_PREFIXES" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson l "$CONSOLE_RETURN_PREFIXES" '$b * {console: {return_prefixes: $l}}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_trusted_proxy_values adds apiserver.trusted_proxies (TRUSTED_PROXIES, see resolve_trusted_proxies)
# to the extra values file AUTH_VALUES_FILE, writing it to $1 if no earlier step wrote one; nothing when
# it is unset, which leaves the chart's empty list.
write_trusted_proxy_values() {
  local out="$1" base='{}'
  if [[ -z "$TRUSTED_PROXIES" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson l "$TRUSTED_PROXIES" '$b * {apiserver: {trusted_proxies: $l}}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_debug_agent_values adds dataplane.debug_agent.users (DEBUG_AGENT_USERS, see resolve_debug_agent_users)
# to the extra values file AUTH_VALUES_FILE, writing it to $1 if no earlier step wrote one; nothing when
# it is unset, which leaves the chart's empty list.
write_debug_agent_values() {
  local out="$1" base='{}'
  if [[ -z "$DEBUG_AGENT_USERS" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson l "$DEBUG_AGENT_USERS" '$b * {dataplane: {debug_agent: {users: $l}}}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_ops_agent_values adds ops_agent (OPS_AGENT_CLIENTS, see resolve_ops_agent_clients) to the extra values file
# AUTH_VALUES_FILE, writing it to $1 if no earlier step wrote one; nothing when it is unset, which leaves the
# chart's empty lists.
write_ops_agent_values() {
  local out="$1" base='{}'
  if [[ -z "$OPS_AGENT_CLIENTS" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson o "$OPS_AGENT_CLIENTS" '$b * {ops_agent: $o}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_sso_values adds sso.bridge_allowlist from .env (checked above) to the extra values file
# AUTH_VALUES_FILE, writing it to $1 if write_auth_values wrote none; nothing when .env does not set it.
write_sso_values() {
  local out="$1" base='{}'
  if [[ -z "${sso_bridge_allowlist+x}" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson l "$sso_bridge_allowlist" '$b * {sso: {bridge_allowlist: $l}}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_cluster_net_values adds clusters.<id>.net.nccl_socket_ifname and nccl_ib_hca from cluster_nets in .env,
# and default_cluster, (checked above) to the extra values file AUTH_VALUES_FILE, writing it to $1 if no earlier
# step wrote one; nothing when .env does not set cluster_nets. A NIC a cluster leaves out keeps the net.* default.
write_cluster_net_values() {
  local out="$1" base='{}'
  if [[ -z "${cluster_nets:-}" ]]; then
    return 0
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson n "$cluster_nets" --arg d "$default_cluster" \
    '$b * {default_cluster: $d, clusters: ($n | with_entries(.value = {net: ({nccl_socket_ifname: .value.ethernet_nic, nccl_ib_hca: .value.rdma_nic} | with_entries(select(.value != null)))}))}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

# write_post_training_values merges post_training_registry from .env, a base64-encoded JSON object, as
# post_training.registry into the extra values file AUTH_VALUES_FILE, writing it to $1 if no other writer did;
# nothing when .env does not set it. Helm merges it with the chart's registry: a list (e.g. images) replaces the
# default one, a map (e.g. network) is merged key by key, and a default key is removed by a null.
write_post_training_values() {
  local out="$1" base='{}' registry
  if [[ -z "${post_training_registry:-}" ]]; then
    return 0
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets post_training_registry" >&2
    return 1
  fi
  if ! registry=$(printf '%s' "$post_training_registry" | base64 -d 2>/dev/null) || \
     ! jq -e 'type == "object"' <<<"$registry" &> /dev/null; then
    echo "Error: post_training_registry in .env is not a base64-encoded JSON object" >&2
    return 1
  fi
  if [[ -n "$AUTH_VALUES_FILE" ]]; then
    base=$(cat "$AUTH_VALUES_FILE")
    out="$AUTH_VALUES_FILE"
  fi
  jq -n --argjson b "$base" --argjson r "$registry" '$b * {post_training: {registry: $r}}' > "$out.tmp"
  mv "$out.tmp" "$out"
  AUTH_VALUES_FILE="$out"
}

echo "====================================="
echo "🔧 Step 1: Load Parameters from .env"
echo "====================================="

if [ -f ".env" ]; then
  source .env
else
  echo "Error: .env file not found. pls execute install.sh first"
  exit 1
fi

# sso_login_* is the previous name of oidc_login_*. A .env that still sets the old name keeps that value.
adopt_sso_login_aliases() {
  local new old
  for pair in \
    oidc_login_enable:sso_login_enable \
    oidc_login_issuer:sso_login_issuer \
    oidc_login_client_id:sso_login_client_id \
    oidc_login_redirect_uri:sso_login_redirect_uri
  do
    new="${pair%%:*}"
    old="${pair##*:}"
    if [[ -n "${!old+x}" ]]; then
      if [[ -n "${!new+x}" && "${!new}" != "${!old}" ]]; then
        echo "Error: .env sets both $old and $new. Use $new." >&2
        exit 1
      fi
      printf -v "$new" '%s' "${!old}"
      echo "Warning: $old is the previous name of $new" >&2
    fi
  done
}

# keep_live_sso copies sso.login and a non-empty bridge allowlist from the running release when .env
# does not set them. An upgrade then does not turn the console sign-in off or empty the allowlist.
# An explicit oidc_login_enable and sso_bridge_allowlist need no read of the release.
keep_live_sso() {
  local releases live en al
  if [[ -n "${oidc_login_enable+x}" && -n "${sso_bridge_allowlist+x}" && -n "${oidc_login_issuer+x}" && -n "${oidc_login_client_id+x}" && -n "${oidc_login_redirect_uri+x}" ]]; then
    return 0
  fi
  if [[ "${oidc_login_enable-}" == "false" && -n "${sso_bridge_allowlist+x}" ]]; then
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list 2>/dev/null); then
    return 0
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its console sign-in settings are unknown" >&2
      exit 1
    fi
    if [[ -z "${oidc_login_enable+x}" ]]; then
      en=$(jq -r 'if .sso.login.enable == true or .sso.login.enable == "true" then "true" else "false" end' <<<"$live")
      if [[ "$en" == "true" ]]; then
        oidc_login_enable=true
      fi
    fi
    if [[ -z "${oidc_login_issuer+x}" ]]; then
      oidc_login_issuer=$(jq -r '.sso.login.issuer // ""' <<<"$live")
    fi
    if [[ -z "${oidc_login_client_id+x}" ]]; then
      oidc_login_client_id=$(jq -r '.sso.login.client_id // ""' <<<"$live")
    fi
    if [[ -z "${oidc_login_redirect_uri+x}" ]]; then
      oidc_login_redirect_uri=$(jq -r '.sso.login.redirect_uri // ""' <<<"$live")
    fi
    if [[ -z "${sso_bridge_allowlist+x}" ]]; then
      al=$(jq -c '.sso.bridge_allowlist // []' <<<"$live")
      if [[ "$al" != "[]" && "$al" != "null" ]]; then
        sso_bridge_allowlist="$al"
      fi
    fi
    return 0
  fi
  if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
    echo "Error: cannot read the values of release $chart_name, so its console sign-in settings are unknown" >&2
    exit 1
  fi
  en=""
  if [[ -z "${oidc_login_enable+x}" ]]; then
    en=$(awk '/^sso:/ {s = 1; next} /^[^ #]/ {s = 0} s && /^  login:/ {l = 1; next} s && /^  [^ ]/ {l = 0} s && l && /^    enable:/ {gsub(/["\047]/, "", $2); print $2; exit}' <<<"$live")
    if [[ "$en" == "true" ]]; then
      oidc_login_enable=true
    fi
  fi
  # issuer, client_id and redirect_uri are not in this yaml path. Leaving them unset renders the chart
  # defaults and the apiserver redeems console codes at the wrong issuer.
  if [[ "${oidc_login_enable:-}" == "true" ]]; then
    if [[ -z "${oidc_login_issuer+x}" || -z "${oidc_login_client_id+x}" || -z "${oidc_login_redirect_uri+x}" ]]; then
      echo "Error: jq is required to keep the running release's sso.login issuer, client_id and redirect_uri when .env does not set them" >&2
      exit 1
    fi
  fi
  if [[ -z "${sso_bridge_allowlist+x}" ]] && grep -qE '^  bridge_allowlist:[[:space:]]*$' <<<"$live"; then
    echo "Error: jq is required to keep the running release's sso.bridge_allowlist when .env does not set it" >&2
    exit 1
  fi
}

adopt_sso_login_aliases
keep_live_sso

# Chart defaults (charts/primus-safe/values.yaml). A key .env does not set, and the running release
# does not already have, is that value.
sso_enable="${sso_enable:-true}"
oidc_login_enable="${oidc_login_enable:-false}"

echo "✅ Cluster Scale: \"$cluster_scale\""
echo "✅ Storage Class: \"$storage_class\""
lens_enable="false"
echo "✅ Robust data-plane: managed via AddonTemplate"
echo "✅ Support S3: \"$s3_enable\""
echo "✅ Support SSO: \"$sso_enable\""
echo "✅ SSO console sign-in at an OIDC provider (sso.login): \"$oidc_login_enable\""
echo "✅ SSO bridge allowlist: $([[ -n "${sso_bridge_allowlist+x}" ]] && echo set || echo '[]')"
echo "✅ Console return prefixes: $([[ -n "${console_return_prefixes+x}" ]] && echo set || echo unset)"
echo "✅ Apiserver trusted proxies: $([[ -n "${apiserver_trusted_proxies+x}" ]] && echo set || echo unset)"
echo "✅ Data plane Debug Agent users: $([[ -n "${dataplane_debug_agent_users+x}" ]] && echo set || echo unset)"
echo "✅ Operations agent clients: $([[ -n "${ops_agent_client_ids+x}" ]] && echo set || echo unset)"
echo "✅ Support Tracing: \"${tracing_enable:-false}\" (mode: ${tracing_mode:-error_only})"
echo "✅ Support LLM Gateway: \"${llm_gateway_enable:-false}\""
echo "✅ Grafana: enable=\"${grafana_enable:-true}\" (set grafana_enable=false in .env to disable)"
echo "✅ Ingress Name: \"$ingress\""
if [[ "$ingress" == "higress" ]]; then
  echo "✅ Cluster Name: \"$sub_domain\""
fi
echo "✅ Image Registry: \"$proxy_image_registry\""
echo "✅ Helm Registry: \"$helm_registry\""
echo "✅ CD Require Approval: \"$cd_require_approval\""
echo "✅ Install Node Agent: \"${install_node_agent:-y}\""
echo "✅ CSI Volume Handle: \"$csi_volume_handle\""
echo "✅ Node Agent GPU Driver: \"${node_agent_gpu_driver:-6.12.12}\""
echo "✅ Node Agent ROCm Version: \"${node_agent_rocm_version:-6.4}\""
echo "✅ Node Agent Toggles: net_bnxt_load_204=${node_agent_toggle_net_bnxt_load_204:-off}, net_ainic_load_205=${node_agent_toggle_net_ainic_load_205:-off}, net_ainic_devices_208=${node_agent_toggle_net_ainic_devices_208:-off}, sys_csi_wekafs_309=${node_agent_toggle_sys_csi_wekafs_309:-on}"
echo "✅ Auth mode: \"${auth_mode:-builtin}\""

# The console's sign-in at an OpenID Connect provider (sso.login, see docs/installation/install.md).
# oidc_login_* is the name .env uses. sso_login_* is accepted as the previous name. A running release
# keeps sso.login and a non-empty bridge allowlist when .env sets neither. A fresh install with the
# keys unset uses the chart defaults: sso.login off, allowlist []. An omitted auth.login_url is
# https://<sub_domain>.<domain>/login/password; a stored login URL is not kept.
#   oidc_login_enable        true | false                                 -> sso.login.enable
#   oidc_login_issuer        the provider's issuer; empty is the cluster host
#                           https://<sub_domain>.<domain>                 -> sso.login.issuer
#   oidc_login_client_id     the console's client id; empty is safe-console -> sso.login.client_id
#   oidc_login_redirect_uri  the console's callback; empty is
#                           https://<sub_domain>.<domain>/sso/callback    -> sso.login.redirect_uri
#   sso_secret              the Secret of the other SSO provider (default
#                           primus-safe-sso); empty removes it            -> sso.secret
#   sso_bridge_allowlist    JSON array of the other web apps (origin, optionally
#                           with a path prefix) that may receive an SSO code
#                           through the console, e.g.
#                           sso_bridge_allowlist='["https://app.example.com"]' -> sso.bridge_allowlist
SSO_LOGIN_ON="false"
if [[ -n "$oidc_login_enable" ]]; then
  if [[ "$oidc_login_enable" != "true" && "$oidc_login_enable" != "false" ]]; then
    echo "Error: oidc_login_enable in .env must be true or false" >&2
    exit 1
  fi
  SSO_LOGIN_ON="$oidc_login_enable"
  # The values are written with sed, '|' as the delimiter; '&' in a replacement is the matched text.
  unsafe_value='["|&\\[:space:]]'
  for key in oidc_login_issuer oidc_login_client_id oidc_login_redirect_uri; do
    value="${!key:-}"
    # Unset values stay empty here. The chart fills the cluster host, safe-console, and /sso/callback.
    if [[ -z "$value" ]]; then
      continue
    fi
    if [[ "$value" =~ $unsafe_value ]]; then
      echo "Error: $key in .env must not contain spaces, quotes, backslashes, '|' or '&'" >&2
      exit 1
    fi
  done
fi
if [[ "${sso_secret:-}" =~ [^a-z0-9.-] ]]; then
  echo "Error: sso_secret in .env must be the name of a Secret" >&2
  exit 1
fi
# Without the Secret, sso.login is the only provider the apiserver has; it refuses to start with neither.
if [[ "$sso_enable" == "true" && -n "${sso_secret+x}" && -z "$sso_secret" && "$SSO_LOGIN_ON" != "true" ]]; then
  echo "Error: sso_secret= (empty) in .env needs oidc_login_enable=true: the apiserver would have no SSO provider" >&2
  exit 1
fi
if [[ -n "${sso_bridge_allowlist+x}" ]]; then
  if [[ -z "${sso_bridge_allowlist//[[:space:]]/}" ]]; then
    sso_bridge_allowlist='[]'
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets sso_bridge_allowlist" >&2
    exit 1
  fi
  if ! jq -e 'type == "array" and all(.[]; type == "string" and length > 0)' <<<"$sso_bridge_allowlist" &> /dev/null; then
    echo "Error: sso_bridge_allowlist in .env is not a JSON array of non-empty strings" >&2
    exit 1
  fi
fi
# The path prefixes on the console's host that the console returns to after a sign-in another web
# app started (/login?redirect=<path>); see console.return_prefixes in the chart's values.yaml.
#   console_return_prefixes  JSON array of plain path prefixes, e.g.
#                            console_return_prefixes='["/dispatron","/autopilot","/binding","/blog-drafts","/claw-api"]'
#                            -> console.return_prefixes
# Left out, the running release keeps its list (resolve_console_return_prefixes), and a fresh install
# gets the apiserver's default; '[]' allows none.
if [[ -n "${console_return_prefixes+x}" ]]; then
  if [[ -z "${console_return_prefixes//[[:space:]]/}" ]]; then
    console_return_prefixes='[]'
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets console_return_prefixes" >&2
    exit 1
  fi
  if ! jq -e 'type == "array" and all(.[]; type == "string" and test("^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)+$"))' <<<"$console_return_prefixes" &> /dev/null; then
    echo "Error: console_return_prefixes in .env is not a JSON array of path prefixes such as \"/dispatron\"" >&2
    exit 1
  fi
fi
# Every proxy between a client and the apiserver: the ingress gateway and, for the console's host, the
# console's web Pods; see apiserver.trusted_proxies in the chart's values.yaml.
#   apiserver_trusted_proxies  JSON array of IP addresses or CIDRs, e.g.
#                              apiserver_trusted_proxies='["10.244.1.10","10.244.2.0/28"]'
#                              -> apiserver.trusted_proxies
# An IPv4 address is dotted decimal, an IPv6 address is hexadecimal groups whose last 32 bits may be
# dotted decimal; a CIDR adds /<prefix length>. An entry holds no whitespace.
# Left out, the running release keeps its list (resolve_trusted_proxies), and a fresh install trusts
# none; '[]' trusts none.
if [[ -n "${apiserver_trusted_proxies+x}" ]]; then
  if [[ -z "${apiserver_trusted_proxies//[[:space:]]/}" ]]; then
    apiserver_trusted_proxies='[]'
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets apiserver_trusted_proxies" >&2
    exit 1
  fi
  if ! jq -e '
      def octet: "(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])";
      def quad: octet + "(\\." + octet + "){3}";
      def v4: test("^" + quad + "(/(3[0-2]|[12]?[0-9]))?$");
      def v6addr: length > 0 and (split("::") as $h
        | [$h[] | select(length > 0) | split(":")[]] as $g
        | (if ($h[-1] | test("(^|:)" + quad + "$")) then 1 else 0 end) as $tail
        | (($g | length) + $tail) as $n
        | ($h | length) <= 2 and all($g[:($g | length) - $tail][]; test("^[0-9A-Fa-f]{1,4}$"))
          and (if ($h | length) == 2 then $n <= 7 else $n == 8 end));
      def v6: split("/") as $p
        | ($p | length) >= 1 and ($p | length) <= 2 and ($p[0] | v6addr)
          and (($p | length) == 1 or ($p[1] | test("^(12[0-8]|1[01][0-9]|[1-9]?[0-9])$")));
      type == "array" and all(.[]; type == "string" and length > 0 and (test("\\s") | not) and (v4 or v6))
    ' <<<"$apiserver_trusted_proxies" &> /dev/null; then
    echo "Error: apiserver_trusted_proxies in .env is not a JSON array of IP addresses or CIDRs such as \"10.244.2.0/28\"" >&2
    exit 1
  fi
fi
# The users that read every cluster's data plane as the Debug Agent, besides system administrators; see
# dataplane.debug_agent.users in the chart's values.yaml.
#   dataplane_debug_agent_users  JSON array of user ids, e.g.
#                                dataplane_debug_agent_users='["57938d0501931c23b57174e37b83b601"]'
#                                -> dataplane.debug_agent.users
# A user id holds no whitespace. Left out, the running release keeps its list (resolve_debug_agent_users),
# and a fresh install lists none; '[]' lists none.
if [[ -n "${dataplane_debug_agent_users+x}" ]]; then
  if [[ -z "${dataplane_debug_agent_users//[[:space:]]/}" ]]; then
    dataplane_debug_agent_users='[]'
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets dataplane_debug_agent_users" >&2
    exit 1
  fi
  if ! jq -e 'type == "array" and all(.[]; type == "string" and length > 0 and (test("\\s") | not))' <<<"$dataplane_debug_agent_users" &> /dev/null; then
    echo "Error: dataplane_debug_agent_users in .env is not a JSON array of user ids such as \"57938d0501931c23b57174e37b83b601\"" >&2
    exit 1
  fi
fi

# The clients that may run the read-only commands of the operations agent; see ops_agent in the chart's values.yaml.
#   ops_agent_client_ids      JSON array of client ids, e.g. ops_agent_client_ids='["svc-ops"]' -> ops_agent.client_ids
#   ops_agent_via_client_ids  JSON array of client ids -> ops_agent.via_client_ids
# A client id holds no whitespace. For a key left out, the running release keeps its list
# (resolve_ops_agent_clients), and a fresh install lists none; '[]' lists none.
for key in ops_agent_client_ids ops_agent_via_client_ids; do
  if [[ -z "${!key+x}" ]]; then
    continue
  fi
  if [[ -z "${!key//[[:space:]]/}" ]]; then
    printf -v "$key" '%s' '[]'
  fi
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets $key" >&2
    exit 1
  fi
  if ! jq -e 'type == "array" and all(.[]; type == "string" and length > 0 and (test("\\s") | not))' <<<"${!key}" &> /dev/null; then
    echo "Error: $key in .env is not a JSON array of client ids such as \"svc-ops\"" >&2
    exit 1
  fi
done

# The NICs of the workload templates per cluster (clusters.<id>.net in the chart's values.yaml). Every listed
# cluster gets its own templates; default_cluster names the one whose templates serve a cluster that is not listed.
#   cluster_nets     JSON object keyed by cluster id; each value holds ethernet_nic and/or rdma_nic, e.g.
#                    cluster_nets='{"ccs300":{"ethernet_nic":"bond0.2142","rdma_nic":"bnxt_re0,bnxt_re1"}}'
#                    -> clusters.ccs300.net.nccl_socket_ifname and nccl_ib_hca
#   default_cluster  one of the cluster_nets keys, required with cluster_nets -> default_cluster
if [[ -n "${cluster_nets:-}" ]]; then
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is required when .env sets cluster_nets" >&2
    exit 1
  fi
  if ! jq -e 'type == "object" and all(to_entries[]; (.key | (test("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$") and length <= 63)) and (.value | (type == "object" and length > 0 and ((keys - ["ethernet_nic","rdma_nic"]) | length == 0) and all(.[]; type == "string" and test("^[A-Za-z0-9._:,-]+$")))))' <<<"$cluster_nets" &> /dev/null; then
    echo "Error: cluster_nets in .env is not a JSON object of cluster id to {ethernet_nic, rdma_nic}" >&2
    exit 1
  fi
  if [[ -z "${default_cluster:-}" ]]; then
    echo "Error: default_cluster in .env is required with cluster_nets: name the cluster whose templates serve the others" >&2
    exit 1
  fi
  if ! jq -e --arg d "$default_cluster" 'has($d)' <<<"$cluster_nets" &> /dev/null; then
    echo "Error: default_cluster in .env must be one of the cluster_nets keys" >&2
    exit 1
  fi
fi
if [[ -n "${default_cluster:-}" && -z "${cluster_nets:-}" ]]; then
  echo "Error: default_cluster in .env needs cluster_nets" >&2
  exit 1
fi
# With cluster_nets, a NIC .env leaves out takes the default_cluster's value there: the global NIC follows it.
if [[ -n "${cluster_nets:-}" ]]; then
  ethernet_nic="${ethernet_nic:-$(jq -r --arg d "$default_cluster" '.[$d].ethernet_nic // empty' <<<"$cluster_nets")}"
  rdma_nic="${rdma_nic:-$(jq -r --arg d "$default_cluster" '.[$d].rdma_nic // empty' <<<"$cluster_nets")}"
  if [[ -z "$ethernet_nic" ]]; then
    echo "Error: ethernet_nic in .env is required: the default_cluster $default_cluster has none in cluster_nets" >&2
    exit 1
  fi
  if [[ -z "$rdma_nic" ]]; then
    echo "Error: rdma_nic in .env is required: the default_cluster $default_cluster has none in cluster_nets" >&2
    exit 1
  fi
fi
echo "✅ Ethernet nic: \"$ethernet_nic\""
echo "✅ Rdma nic: \"$rdma_nic\""

# resolve_user_dir_mounts sets USER_DIR_MOUNTS to the external_execution.user_dir_mounts the upgrade
# renders. external_user_dir_mounts in .env (true or false) wins. Without it the running release keeps
# its value: helm renders every value from the chart defaults and the files it is given, so a release
# whose switch was turned on (by hand or by an earlier .env) would go back to the chart's false on the
# next upgrade, and external Pods would again mount a hostpath volume whole, other users' directories
# included. A release that cannot be read stops the upgrade rather than guessing.
resolve_user_dir_mounts() {
  local releases live
  USER_DIR_MOUNTS=""
  if [[ -n "${external_user_dir_mounts:-}" ]]; then
    if [[ "$external_user_dir_mounts" != "true" && "$external_user_dir_mounts" != "false" ]]; then
      echo "Error: external_user_dir_mounts in .env is '$external_user_dir_mounts'; set it to true or false" >&2
      return 1
    fi
    USER_DIR_MOUNTS="$external_user_dir_mounts"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so external_execution.user_dir_mounts of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0 # nothing installed yet: the chart default applies
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its external_execution.user_dir_mounts is unknown" >&2
      return 1
    fi
    if ! USER_DIR_MOUNTS=$(jq -r '.external_execution.user_dir_mounts // empty | tostring' <<<"$live"); then
      echo "Error: cannot read external_execution.user_dir_mounts from the values of release $chart_name" >&2
      return 1
    fi
  else
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
      echo "Error: cannot read the values of release $chart_name, so its external_execution.user_dir_mounts is unknown" >&2
      return 1
    fi
    USER_DIR_MOUNTS=$(awk '/^external_execution:/ {a = 1; next} /^[^ #]/ {a = 0} a && /^  user_dir_mounts:/ {gsub(/["\047]/, "", $2); print $2; exit}' <<<"$live")
  fi
  # helm keeps a value set with --set-string as a string; anything but true or false is the chart default.
  if [[ "$USER_DIR_MOUNTS" != "true" && "$USER_DIR_MOUNTS" != "false" ]]; then
    USER_DIR_MOUNTS=""
  fi
}

# resolve_low_utilization sets LOW_UTILIZATION_ENABLE to the workload.low_utilization_enable the upgrade
# renders. workload_low_utilization_enable in .env (true or false) wins. Without it the running release
# keeps its value, as for resolve_user_dir_mounts: otherwise every upgrade would render the chart's false
# and job-manager would stop enforcing the workspaces' low GPU utilization policies. A release that
# cannot be read stops the upgrade rather than guessing.
resolve_low_utilization() {
  local releases live
  LOW_UTILIZATION_ENABLE=""
  if [[ -n "${workload_low_utilization_enable:-}" ]]; then
    if [[ "$workload_low_utilization_enable" != "true" && "$workload_low_utilization_enable" != "false" ]]; then
      echo "Error: workload_low_utilization_enable in .env is '$workload_low_utilization_enable'; set it to true or false" >&2
      return 1
    fi
    LOW_UTILIZATION_ENABLE="$workload_low_utilization_enable"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so workload.low_utilization_enable of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0 # nothing installed yet: the chart default applies
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its workload.low_utilization_enable is unknown" >&2
      return 1
    fi
    if ! LOW_UTILIZATION_ENABLE=$(jq -r '.workload.low_utilization_enable // empty | tostring' <<<"$live"); then
      echo "Error: cannot read workload.low_utilization_enable from the values of release $chart_name" >&2
      return 1
    fi
  else
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
      echo "Error: cannot read the values of release $chart_name, so its workload.low_utilization_enable is unknown" >&2
      return 1
    fi
    LOW_UTILIZATION_ENABLE=$(awk '/^workload:/ {a = 1; next} /^[^ #]/ {a = 0} a && /^  low_utilization_enable:/ {gsub(/["\047]/, "", $2); print $2; exit}' <<<"$live")
  fi
  if [[ "$LOW_UTILIZATION_ENABLE" != "true" && "$LOW_UTILIZATION_ENABLE" != "false" ]]; then
    LOW_UTILIZATION_ENABLE=""
  fi
}

# resolve_robust_management_cluster sets ROBUST_MANAGEMENT_CLUSTER to the robust.management_cluster the
# upgrade renders: the name of the Cluster CR SaFE runs in, the one cluster that may use the in-cluster
# Robust services. robust_management_cluster in .env wins. Without it the running release keeps its value:
# otherwise every upgrade would render the chart's empty value and, with several clusters, the management
# cluster could lose its Robust client. A release that cannot be read stops the upgrade rather than guessing.
resolve_robust_management_cluster() {
  local releases live
  ROBUST_MANAGEMENT_CLUSTER=""
  if [[ -n "${robust_management_cluster:-}" ]]; then
    if [[ ! "$robust_management_cluster" =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ ]]; then
      echo "Error: robust_management_cluster in .env is '$robust_management_cluster'; set it to the name of a Cluster CR" >&2
      return 1
    fi
    ROBUST_MANAGEMENT_CLUSTER="$robust_management_cluster"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so robust.management_cluster of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0 # nothing installed yet: the chart default applies
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its robust.management_cluster is unknown" >&2
      return 1
    fi
    if ! ROBUST_MANAGEMENT_CLUSTER=$(jq -r '.robust.management_cluster // empty | tostring' <<<"$live"); then
      echo "Error: cannot read robust.management_cluster from the values of release $chart_name" >&2
      return 1
    fi
  else
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
      echo "Error: cannot read the values of release $chart_name, so its robust.management_cluster is unknown" >&2
      return 1
    fi
    ROBUST_MANAGEMENT_CLUSTER=$(awk '/^robust:/ {a = 1; next} /^[^ #]/ {a = 0} a && /^  management_cluster:/ {gsub(/["\047]/, "", $2); print $2; exit}' <<<"$live")
  fi
  if [[ ! "$ROBUST_MANAGEMENT_CLUSTER" =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ ]]; then
    ROBUST_MANAGEMENT_CLUSTER=""
  fi
}

# resolve_console_return_prefixes sets CONSOLE_RETURN_PREFIXES to the console.return_prefixes (JSON) the
# upgrade renders, or "" for the apiserver's default. console_return_prefixes in .env wins. Without it the
# running release keeps its list: helm renders every value from the chart defaults and the files it is
# given, so a list set by hand would be dropped by the next upgrade, and the apps added to it would land
# on the console's 404 page after sign-in again. Without jq a release that has a list cannot carry it
# over, so the upgrade stops and asks for the key in .env.
resolve_console_return_prefixes() {
  local releases live
  CONSOLE_RETURN_PREFIXES=""
  if [[ -n "${console_return_prefixes+x}" ]]; then
    CONSOLE_RETURN_PREFIXES="$console_return_prefixes"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so console.return_prefixes of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name " <<<"$releases"; then
    return 0 # nothing installed yet: the apiserver's default applies
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its console.return_prefixes is unknown" >&2
      return 1
    fi
    if ! CONSOLE_RETURN_PREFIXES=$(jq -c '.console.return_prefixes // empty | select(type == "array")' <<<"$live"); then
      echo "Error: cannot read console.return_prefixes from the values of release $chart_name" >&2
      return 1
    fi
    return 0
  fi
  if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
    echo "Error: cannot read the values of release $chart_name, so its console.return_prefixes is unknown" >&2
    return 1
  fi
  if awk '/^console:/ {c = 1; next} /^[^ #]/ {c = 0} c && /^  return_prefixes:/ && !/: *null *$/ {found = 1} END {exit !found}' <<<"$live"; then
    echo "Error: release $chart_name runs with console.return_prefixes, which .env does not set, and without jq it" >&2
    echo "       cannot be carried over. Nothing has been changed. Add console_return_prefixes to .env" >&2
    echo "       (the live value is: helm -n $NAMESPACE get values $chart_name -o yaml, under console)." >&2
    return 1
  fi
}

# resolve_trusted_proxies sets TRUSTED_PROXIES to the apiserver.trusted_proxies (JSON) the upgrade
# renders, or "" for the chart's empty list. apiserver_trusted_proxies in .env wins. Without it the
# running release keeps its list; a comma separated string of that release is carried over as a list.
# Without jq a release that has a list cannot carry it over, so the upgrade stops and asks for jq.
resolve_trusted_proxies() {
  local releases live
  TRUSTED_PROXIES=""
  if [[ -n "${apiserver_trusted_proxies+x}" ]]; then
    TRUSTED_PROXIES="$apiserver_trusted_proxies"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so apiserver.trusted_proxies of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name[[:space:]]" <<<"$releases"; then
    return 0 # nothing installed yet: no proxy is trusted
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its apiserver.trusted_proxies is unknown" >&2
      return 1
    fi
    if ! TRUSTED_PROXIES=$(jq -c '.apiserver.trusted_proxies // empty
        | if type == "string" then [split(",")[] | gsub("^\\s+|\\s+$"; "") | select(length > 0)] else . end
        | select(type == "array" and length > 0)' <<<"$live"); then
      echo "Error: cannot read apiserver.trusted_proxies from the values of release $chart_name" >&2
      return 1
    fi
    return 0
  fi
  if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
    echo "Error: cannot read the values of release $chart_name, so its apiserver.trusted_proxies is unknown" >&2
    return 1
  fi
  if awk '/^apiserver:/ {a = 1; next} /^[^ #]/ {a = 0} a && /^  trusted_proxies:/ && !/: *(null|\[\]|"") *$/ {found = 1} END {exit !found}' <<<"$live"; then
    echo "Error: release $chart_name runs with apiserver.trusted_proxies, which .env does not set, and without jq it" >&2
    echo "       cannot be carried over. Nothing has been changed. Install jq and run the upgrade again." >&2
    return 1
  fi
}

# resolve_debug_agent_users sets DEBUG_AGENT_USERS to the dataplane.debug_agent.users (JSON) the upgrade
# renders, or "" for the chart's empty list. dataplane_debug_agent_users in .env wins. Without it the
# running release keeps its list; a comma separated string of that release is carried over as a list.
# Without jq a release that has a list cannot carry it over, so the upgrade stops and asks for jq.
resolve_debug_agent_users() {
  local releases live
  DEBUG_AGENT_USERS=""
  if [[ -n "${dataplane_debug_agent_users+x}" ]]; then
    DEBUG_AGENT_USERS="$dataplane_debug_agent_users"
    return 0
  fi
  if ! releases=$(helm -n "$NAMESPACE" list); then
    echo "Error: cannot list the helm releases in $NAMESPACE, so dataplane.debug_agent.users of the running release is unknown" >&2
    return 1
  fi
  if ! grep -q "^$chart_name[[:space:]]" <<<"$releases"; then
    return 0 # nothing installed yet: no user is listed
  fi
  if command -v jq &> /dev/null; then
    if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
      echo "Error: cannot read the values of release $chart_name, so its dataplane.debug_agent.users is unknown" >&2
      return 1
    fi
    if ! DEBUG_AGENT_USERS=$(jq -c '.dataplane.debug_agent.users // empty
        | if type == "string" then [split(",")[] | gsub("^\\s+|\\s+$"; "") | select(length > 0)] else . end
        | select(type == "array" and length > 0)' <<<"$live"); then
      echo "Error: cannot read dataplane.debug_agent.users from the values of release $chart_name" >&2
      return 1
    fi
    return 0
  fi
  if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
    echo "Error: cannot read the values of release $chart_name, so its dataplane.debug_agent.users is unknown" >&2
    return 1
  fi
  if awk '/^dataplane:/ {d = 1; next} /^[^ #]/ {d = 0; a = 0} d && /^  debug_agent:/ {a = 1; next} d && /^  [^ #]/ {a = 0}
      a && /^    users:/ && !/: *(null|\[\]|"") *$/ {found = 1} END {exit !found}' <<<"$live"; then
    echo "Error: release $chart_name runs with dataplane.debug_agent.users, which .env does not set, and without jq it" >&2
    echo "       cannot be carried over. Nothing has been changed. Install jq and run the upgrade again." >&2
    return 1
  fi
}

# resolve_ops_agent_clients sets OPS_AGENT_CLIENTS to the ops_agent values (JSON) the upgrade renders, or "" for the
# chart's empty lists. ops_agent_client_ids and ops_agent_via_client_ids in .env win, each for its own list. For one
# that .env leaves out the running release keeps its list. Without jq a release that has a list cannot carry it
# over, so the upgrade stops and asks for jq.
resolve_ops_agent_clients() {
  local releases live='{}'
  OPS_AGENT_CLIENTS=""
  if [[ -z "${ops_agent_client_ids+x}" || -z "${ops_agent_via_client_ids+x}" ]]; then
    if ! releases=$(helm -n "$NAMESPACE" list); then
      echo "Error: cannot list the helm releases in $NAMESPACE, so ops_agent of the running release is unknown" >&2
      return 1
    fi
    if grep -q "^$chart_name[[:space:]]" <<<"$releases"; then
      if ! command -v jq &> /dev/null; then
        if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o yaml); then
          echo "Error: cannot read the values of release $chart_name, so its ops_agent is unknown" >&2
          return 1
        fi
        if awk '/^ops_agent:/ {o = 1; next} /^[^ #]/ {o = 0}
            o && /^  (via_)?client_ids:/ && !/: *(null|\[\]|"") *$/ {found = 1} END {exit !found}' <<<"$live"; then
          echo "Error: release $chart_name runs with ops_agent clients, which .env does not set, and without jq they" >&2
          echo "       cannot be carried over. Nothing has been changed. Install jq and run the upgrade again." >&2
          return 1
        fi
        return 0
      fi
      if ! live=$(helm -n "$NAMESPACE" get values "$chart_name" -o json); then
        echo "Error: cannot read the values of release $chart_name, so its ops_agent is unknown" >&2
        return 1
      fi
    fi
  fi
  if ! command -v jq &> /dev/null; then
    return 0 # nothing installed yet, and .env sets neither list
  fi
  if ! OPS_AGENT_CLIENTS=$(jq -c --argjson ids "${ops_agent_client_ids:-null}" --argjson via "${ops_agent_via_client_ids:-null}" '
      def clients: if type == "string" then [split(",")[] | gsub("^\\s+|\\s+$"; "") | select(length > 0)] else . // [] end;
      def kept($k): .ops_agent[$k] | clients | select(length > 0) | {($k): .};
      (if $ids then {client_ids: $ids} else kept("client_ids") // {} end)
      + (if $via then {via_client_ids: $via} else kept("via_client_ids") // {} end)
      | select(length > 0)' <<<"$live"); then
    echo "Error: cannot read ops_agent from the values of release $chart_name" >&2
    return 1
  fi
}

# Before anything is changed: an upgrade that keeps auth_mode=external must not drop that release's auth settings.
check_live_auth
# ... and must not silently turn the per-user directories of external Pods off.
resolve_user_dir_mounts || exit 1
# ... and must not silently turn the low GPU utilization policies off.
resolve_low_utilization || exit 1
# ... and must not silently forget which cluster may use the in-cluster Robust services.
resolve_robust_management_cluster || exit 1
# ... and must not silently drop the console's return prefixes.
resolve_console_return_prefixes || exit 1
# ... and must not silently drop the apiserver's trusted proxies.
resolve_trusted_proxies || exit 1
if [[ -z "${apiserver_trusted_proxies+x}" && -z "$TRUSTED_PROXIES" ]]; then
  echo "Warning: apiserver.trusted_proxies is empty, so the client address of a request through the ingress gateway" >&2
  echo "         or the console is the address of that proxy (API key IP whitelist, audit log). Set" >&2
  echo "         apiserver_trusted_proxies in .env to the addresses of those proxies, or to '[]' to trust none." >&2
fi
# ... and must not silently drop the users that read the data planes as the Debug Agent.
resolve_debug_agent_users || exit 1
# ... and must not silently drop the clients of the operations agent.
resolve_ops_agent_clients || exit 1

echo

replicas=1
cpu=2000m
memory=4Gi
# Memory of the apiserver, set apart from the other components.
apiserver_memory=8Gi
if [[ "$cluster_scale" == "medium" ]]; then
  replicas=2
  cpu=4000m
  memory=8Gi
elif [[ "$cluster_scale" == "large" ]]; then
  replicas=2
  cpu=8000m
  memory=16Gi
  apiserver_memory=16Gi
fi
IMAGE_PULL_SECRET="$NAMESPACE-image"
S3_SECRET="$NAMESPACE-s3"
SSO_SECRET="$NAMESPACE-sso"

echo
echo "========================================="
echo "🔧 Step 2: upgrade primus-safe admin plane"
echo "========================================="

cd ../charts/
src_values_yaml="primus-safe/values.yaml"
if [ ! -f "$src_values_yaml" ]; then
  echo "Error: $src_values_yaml does not exist"
  exit 1
fi
values_yaml="primus-safe/.values.yaml"
cp "$src_values_yaml" "${values_yaml}"

safe_image=$(printf '%s\n' "$proxy_image_registry" | sed 's/[&/\]/\\&/g')
sed -i '/global:/,/^[a-z]/ s/image_registry: .*/image_registry: "'"$safe_image"'"/' "$values_yaml"
sed -i "s/csi_volume_handle: \".*\"/csi_volume_handle: \"$csi_volume_handle\"/" "$values_yaml"

sed -i "s/nccl_socket_ifname: \".*\"/nccl_socket_ifname: \"$ethernet_nic\"/" "$values_yaml"
sed -i "s/nccl_ib_hca: \".*\"/nccl_ib_hca: \"$rdma_nic\"/" "$values_yaml"
sed -i "s/^.*sub_domain:.*/  sub_domain: \"$sub_domain\"/" "$values_yaml"
sed -i "s/replicas: [0-9]*/replicas: $replicas/" "$values_yaml"
sed -i "s/^.*cpu:.*/  cpu: $cpu/" "$values_yaml"
sed -i "s/^.*memory:.*/  memory: $memory/" "$values_yaml"
sed -i "/^apiserver:/,/^[a-z]/ s/^  memory:.*/  memory: $apiserver_memory/" "$values_yaml"
sed -i "s/^.*storage_class:.*/  storage_class: \"$storage_class\"/" "$values_yaml"
sed -i '/opensearch:/,/^[a-z]/ s/enable: .*/enable: true/' "$values_yaml"
sed -i '/s3:/,/^[a-z]/ s/enable: .*/enable: '"$s3_enable"'/' "$values_yaml"
if [[ "$s3_enable" == "true" ]]; then
  sed -i '/^s3:/,/^[a-z]/ s#secret: ".*"#secret: "'"$S3_SECRET"'"#' "$values_yaml"
fi
# Post Training stays at the chart default (on) unless post_training_enable is set in .env. The chart has a validated
# image for gfx942 and gfx950; post_training_registry in .env can override the images. A workspace whose GPU
# architecture has no validated image keeps the legacy Post Train in the console.
if [[ -n "${post_training_enable:-}" ]]; then
  if [[ "$post_training_enable" != "true" && "$post_training_enable" != "false" ]]; then
    echo "Error: post_training_enable in .env must be true or false" >&2
    exit 1
  fi
  sed -i '/^post_training:/,/^[a-z]/ s/^  enabled: .*/  enabled: '"$post_training_enable"'/' "$values_yaml"
fi
# Grafana is required for the SaFE UI (training-workload dashboard, cluster
# GPU heatmap, log-based alerts overview). Default it to "on"; only opt-out
# when the operator explicitly sets grafana_enable=false in .env.
# The previous hard-coded `enable: false` was the reason every CD run kept
# deleting the live Grafana instance and left the /lens/grafana UI 504.
sed -i '/grafana:/,/^[a-z]/ s/enable: .*/enable: '"${grafana_enable:-true}"'/' "$values_yaml"
if [[ -n "${grafana_password:-}" ]]; then
  sed -i '/grafana:/,/^[a-z]/ s/password: .*/password: "'"$grafana_password"'"/' "$values_yaml"
fi
sed -i "s/image_pull_secret: \".*\"/image_pull_secret: \"$IMAGE_PULL_SECRET\"/" "$values_yaml"
sed -i "s/ingress: \".*\"/ingress: \"$ingress\"/" "$values_yaml"
# Anchored at the indentation of sso's own keys: sso.login has an enable of its own.
sed -i '/sso:/,/^[a-z]/ s/^  enable: .*/  enable: '"$sso_enable"'/' "$values_yaml"
if [[ "$sso_enable" == "true" ]]; then
  sed -i '/^sso:/,/^[a-z]/ s#^  secret: ".*"#  secret: "'"${sso_secret-$SSO_SECRET}"'"#' "$values_yaml"
fi
if [[ -n "${oidc_login_enable:-}" ]]; then
  sed -i -e '/^sso:/,/^[a-z]/ s|^    enable: .*|    enable: '"$oidc_login_enable"'|' \
    -e '/^sso:/,/^[a-z]/ s|^    issuer: .*|    issuer: "'"${oidc_login_issuer:-}"'"|' \
    -e '/^sso:/,/^[a-z]/ s|^    client_id: .*|    client_id: "'"${oidc_login_client_id:-}"'"|' \
    -e '/^sso:/,/^[a-z]/ s|^    redirect_uri: .*|    redirect_uri: "'"${oidc_login_redirect_uri:-}"'"|' "$values_yaml"
fi
sed -i '/^cd:/,/^[a-z]/ s/require_approval: .*/require_approval: '"$cd_require_approval"'/' "$values_yaml"

# Per-workspace optimization-task concurrency cap. Only override the chart
# default (1024) when optimize_max_concurrent is explicitly set in .env so a
# missing key leaves the default untouched.
if [[ -n "${optimize_max_concurrent:-}" ]]; then
  sed -i '/^model_optimization:/,/^[a-z]/ s/max_concurrent: .*/max_concurrent: '"$optimize_max_concurrent"'/' "$values_yaml"
fi

# Secret of extra CA certificates sandboxes must trust. Only set when
# sandbox_extra_ca_secret is in .env, so a site without it keeps the chart
# default and renders no extra CA.
if [[ -n "${sandbox_extra_ca_secret:-}" ]]; then
  sed -i '/^sandbox:/,/^[a-z]/ s/extra_ca_secret: .*/extra_ca_secret: "'"$sandbox_extra_ca_secret"'"/' "$values_yaml"
fi

# Secret whose keys sandboxes receive as environment variables. Synced whenever
# sandbox_env_secret is present in .env, so setting it empty turns the feature off.
if [[ -n "${sandbox_env_secret+x}" ]]; then
  # The only accepted name is the one the apiserver and resource-manager always reserve (the
  # chart refuses any other); checked here so values.yaml is never left holding one.
  if [[ -n "$sandbox_env_secret" && "$sandbox_env_secret" != "sandbox-env" ]]; then
    echo "Error: sandbox_env_secret '$sandbox_env_secret' is not supported: set it to sandbox-env or leave it empty" >&2
    exit 1
  fi
  sed -i '/^sandbox:/,/^[a-z]/ s/^  env_secret: .*/  env_secret: "'"$sandbox_env_secret"'"/' "$values_yaml"
fi

# Where the console's nginx redirects a browser opening the bare / of the console's host
# (web.root_redirect, e.g. /portal/). Only set when web_root_redirect is in .env, so a site
# without it keeps the console at /.
if [[ -n "${web_root_redirect:-}" ]]; then
  root_redirect=$(printf '%s\n' "$web_root_redirect" | sed 's/[&|\]/\\&/g')
  sed -i '/^web:/,/^[a-z]/ s|root_redirect: .*|root_redirect: "'"$root_redirect"'"|' "$values_yaml"
fi

# CICD runner concurrency (maxRunners per AutoscalingRunnerSet). Only override
# the chart default when cicd_max_runners is explicitly set in .env so a missing
# key leaves the chart default untouched. Takes effect for AutoscalingRunnerSets
# rendered/rebuilt after this deploy (job-manager re-renders from the template
# configmap); already-running runner sets keep their current cap until rebuild.
if [[ -n "${cicd_max_runners:-}" ]]; then
  sed -i '/^cicd:/,/^[a-z]/ s/max_runners: .*/max_runners: '"$cicd_max_runners"'/' "$values_yaml"
fi

# Prefer external_enable; keep external_execution_enabled as an alias.
if [[ -n "${external_enable:-${external_execution_enabled:-}}" ]]; then
  sed -i '/^external_execution:/,/^[a-z]/ s/enabled: .*/enabled: '"${external_enable:-$external_execution_enabled}"'/' "$values_yaml"
fi
if [[ -n "$USER_DIR_MOUNTS" ]]; then
  sed -i '/^external_execution:/,/^[a-z]/ s/user_dir_mounts: .*/user_dir_mounts: '"$USER_DIR_MOUNTS"'/' "$values_yaml"
fi
if [[ -n "$LOW_UTILIZATION_ENABLE" ]]; then
  sed -i '/^workload:/,/^[a-z]/ s/^  low_utilization_enable: .*/  low_utilization_enable: '"$LOW_UTILIZATION_ENABLE"'/' "$values_yaml"
fi
if [[ -n "$ROBUST_MANAGEMENT_CLUSTER" ]]; then
  sed -i '/^robust:/,/^[a-z]/ s/^  management_cluster: .*/  management_cluster: "'"$ROBUST_MANAGEMENT_CLUSTER"'"/' "$values_yaml"
fi

# Configure metrics port if defined in .env
if [[ -n "${metrics_port:-}" ]]; then
  sed -i '/^job_manager:/,/^[a-z]/ s/metrics_port: .*/metrics_port: '"$metrics_port"'/' "$values_yaml"
fi

# Configure tracing if defined in .env
if [[ "${tracing_enable:-false}" == "true" ]]; then
  sed -i '/^tracing:/,/^[a-z]/ s/enable: .*/enable: true/' "$values_yaml"
  if [[ -n "${tracing_mode:-}" ]]; then
    sed -i '/^tracing:/,/^[a-z]/ s/mode: .*/mode: "'"$tracing_mode"'"/' "$values_yaml"
  fi
  if [[ -n "${tracing_sampling_ratio:-}" ]]; then
    sed -i '/^tracing:/,/^[a-z]/ s/sampling_ratio: .*/sampling_ratio: "'"$tracing_sampling_ratio"'"/' "$values_yaml"
  fi
  if [[ -n "${tracing_otlp_endpoint:-}" ]]; then
    sed -i '/^tracing:/,/^[a-z]/ s#otlp_endpoint: .*#otlp_endpoint: "'"$tracing_otlp_endpoint"'"#' "$values_yaml"
  fi
fi

# Configure LLM Gateway secrets if defined in .env
if [[ -n "${llm_gateway_litellm_endpoint:-}" ]]; then
  sed -i "/^llm_gateway:/a\\
  litellm_endpoint: \"${llm_gateway_litellm_endpoint}\"\\
  litellm_admin_key: \"${llm_gateway_litellm_admin_key:-}\"\\
  litellm_team_id: \"${llm_gateway_litellm_team_id:-}\"\\
  shared_apim_key_hashes: \"${llm_gateway_shared_apim_key_hashes:-}\"\\
  shared_apim_user: \"${llm_gateway_shared_apim_user:-}\"" "$values_yaml"
fi

# Configure Langfuse proxy if defined in .env
if [[ "${langfuse_proxy_enable:-false}" == "true" ]]; then
  sed -i '/^langfuse_proxy:/,/^[a-z]/ s/enable: .*/enable: true/' "$values_yaml"
  if [[ -n "${langfuse_proxy_target:-}" ]]; then
    sed -i '/^langfuse_proxy:/,/^[a-z]/ s#target: .*#target: "'"$langfuse_proxy_target"'"#' "$values_yaml"
  fi
fi

# Configure proxy services if defined in .env
if [[ -n "${proxy_services:-}" ]]; then
  sed -i "/^proxy:/,/^[a-z_]*:/ { /^proxy:/! { /^[a-z_]*:/!d } }" "$values_yaml"
  sed -i "/^proxy:/a\\
  services: $proxy_services" "$values_yaml"
fi

write_auth_values "primus-safe/.auth-values.json"
write_sso_values "primus-safe/.sso-values.json"
write_console_values "primus-safe/.console-values.json"
write_trusted_proxy_values "primus-safe/.trusted-proxy-values.json"
write_debug_agent_values "primus-safe/.debug-agent-values.json"
write_ops_agent_values "primus-safe/.ops-agent-values.json"
write_cluster_net_values "primus-safe/.cluster-nets-values.json"
write_post_training_values "primus-safe/.post-training-values.json"
render_preflight "$values_yaml"

# Client id of the sandbox control plane, the act.sub of the workload assertion: sandbox_admission_actor, else the
# value of the identity client Secret key that the control plane Deployment agent-sandbox-system/agent-sandbox-controlplane
# names in IDENTITY_CLIENT_ID (agent-sandbox-identity-client and client_id when there is no such Deployment). With an
# actor, sandbox admission is on with the chart's assertion fields (charts/primus-safe/examples/agentsandbox-admission.yaml);
# sandbox_admission_enabled=false turns it off. Without one (no such Secret, a Deployment that names none, or a Secret
# without that key, which prints a warning) it stays off. A Deployment or Secret that cannot be read stops here, so an account without access never turns admission off;
# a console deployment reads them with the rights of cd-installer-rbac-sandbox.yaml. The key set URL and the issuer
# are the cluster host and are not set here.

# admission_read_failed <object> <error>: stops because <object> could not be read for the sandbox admission actor.
admission_read_failed() {
  echo "Error: cannot read $1 for the sandbox admission actor:" >&2
  echo "$2" >&2
  echo "Set sandbox_admission_actor in .env, or sandbox_admission_enabled=false to keep sandbox admission off." >&2
  echo "A console deployment needs bootstrap/cd-installer-rbac-sandbox.yaml, applied by an administrator." >&2
  exit 1
}

admission_actor="${sandbox_admission_actor:-}"
if [[ -z "$admission_actor" && "${sandbox_admission_enabled:-}" != "false" ]]; then
  admission_secret="agent-sandbox-identity-client"
  admission_key="client_id"
  if admission_out=$(kubectl -n agent-sandbox-system get deployment agent-sandbox-controlplane -o go-template='{{range .spec.template.spec.containers}}{{range .env}}{{if eq .name "IDENTITY_CLIENT_ID"}}{{with .valueFrom}}{{with .secretKeyRef}}{{.name}} {{.key}}{{end}}{{end}}{{end}}{{end}}{{end}}' 2>&1); then
    read -r admission_secret admission_key <<<"$admission_out" || true
  elif [[ "$admission_out" != *"(NotFound)"* ]]; then
    admission_read_failed "agent-sandbox-system/agent-sandbox-controlplane" "$admission_out"
  fi
  if [[ -n "$admission_secret" && ! "$admission_key" =~ ^[-._A-Za-z0-9]+$ ]]; then
    echo "Warning: IDENTITY_CLIENT_ID of agent-sandbox-system/agent-sandbox-controlplane names no Secret key; sandbox admission stays off" >&2
    admission_secret=""
  fi
  if [[ -n "$admission_secret" ]]; then
    if admission_out=$(kubectl -n agent-sandbox-system get secret "$admission_secret" \
      -o go-template="{{with .data}}{{with index . \"$admission_key\"}}{{base64decode .}}{{end}}{{end}}" 2>&1); then
      admission_actor="$admission_out"
      if [[ -z "$admission_actor" ]]; then
        echo "Warning: Secret agent-sandbox-system/$admission_secret has no $admission_key; sandbox admission stays off" >&2
      fi
    elif [[ "$admission_out" != *"(NotFound)"* ]]; then
      admission_read_failed "agent-sandbox-system/$admission_secret" "$admission_out"
    fi
  fi
fi
if [[ -n "$admission_actor" && ! "$admission_actor" =~ ^[A-Za-z0-9._:-]+$ ]]; then
  echo "Warning: the sandbox admission actor is not a client id; sandbox admission stays off" >&2
  admission_actor=""
fi
if [[ -n "$admission_actor" ]]; then
  sed -i '/^sandbox:/,/^[a-z]/ s/^    actor: .*/    actor: "'"$admission_actor"'"/' "$values_yaml"
fi
if [[ "${sandbox_admission_enabled:-}" == "false" ]]; then
  sed -i '/^sandbox:/,/^[a-z]/ s/^    enabled: .*/    enabled: false/' "$values_yaml"
fi

# Namespace that receives a copy of the e-mail relay submit Secret. Unset: primus-identity when that
# namespace exists, otherwise no copy. "none": no copy. Any other value must name an existing namespace.
relay_copy_ns="${email_relay_identity_namespace:-}"
if [[ -z "$relay_copy_ns" ]]; then
  if kubectl get namespace primus-identity >/dev/null 2>&1; then
    relay_copy_ns="primus-identity"
  else
    echo "Namespace primus-identity not found: the e-mail relay submit Secret is not copied"
  fi
elif [[ "$relay_copy_ns" == "none" ]]; then
  relay_copy_ns=""
elif [[ ! "$relay_copy_ns" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]]; then
  echo "Error: email_relay_identity_namespace in .env must be a namespace name or none" >&2
  exit 1
fi
if [[ -n "$relay_copy_ns" ]]; then
  sed -i '/^notification:/,/^[a-z]/ s/identity_namespace: .*/identity_namespace: "'"$relay_copy_ns"'"/' "$values_yaml"
fi
if [[ "${CALLED_BY_CD:-false}" == "true" ]]; then
  check_cd_cluster_objects "$values_yaml"
fi
sync_console_scim_route
if helm -n "$NAMESPACE" list | grep -q "^$chart_name "; then
  replace_or_create_each "$chart_name/crds"
  mkdir -p output
  helm template "$chart_name" -f "$values_yaml" -n "$NAMESPACE" "$chart_name" --output-dir ./output 1>/dev/null
  kubectl replace -f output/$chart_name/templates/rbac/role.yaml || kubectl create -f output/$chart_name/templates/rbac/role.yaml
  kubectl replace -f output/$chart_name/templates/webhooks/manifests.yaml || kubectl create -f output/$chart_name/templates/webhooks/manifests.yaml
  echo
  rm -rf output
fi
install_or_upgrade_helm_chart "$chart_name" "$values_yaml" "$AUTH_VALUES_FILE"
rm -f "$values_yaml" "$AUTH_VALUES_FILE"
# An administrator upgrade keeps the console deployment account in step with the chart.
if [[ "${CALLED_BY_CD:-false}" != "true" ]]; then
  kubectl apply -f ../bootstrap/cd-installer-rbac.yaml
  if kubectl get namespace agent-sandbox-system >/dev/null 2>&1; then
    kubectl apply -f ../bootstrap/cd-installer-rbac-sandbox.yaml
  fi
fi
sleep 10

echo
echo "========================================="
echo "🔧 Step 3: upgrade primus-safe cr"
echo "========================================="

src_values_yaml="primus-safe-cr/values.yaml"
if [ ! -f "$src_values_yaml" ]; then
  echo "Error: $src_values_yaml does not exist"
  exit 1
fi
values_yaml="primus-safe-cr/.values.yaml"
cp "$src_values_yaml" "${values_yaml}"

if [[ -n "${helm_registry:-}" ]]; then
  sed -i '/global:/,/^[a-z]/ s|helm_registry: .*|helm_registry: "'"$helm_registry"'"|' "$values_yaml"
fi
# proxy_image_registry may contain '/', so use '|' as the sed delimiter.
if [[ -n "${proxy_image_registry:-}" ]]; then
  sed -i '/global:/,/^[a-z]/ s|proxy_image_registry: .*|proxy_image_registry: "'"$proxy_image_registry"'"|' "$values_yaml"
fi
if [[ -n "${storage_class:-}" ]]; then
  sed -i '/global:/,/^[a-z]/ s|storage_class: .*|storage_class: "'"$storage_class"'"|' "$values_yaml"
fi
sed -i '/global:/,/^[a-z]/ s/sub_domain: .*/sub_domain: "'"$sub_domain"'"/' "$values_yaml"

install_or_upgrade_helm_chart "primus-safe-cr" "$values_yaml"
rm -f "$values_yaml"
cd ..


echo
echo "========================================="
echo "🔧 Step 4: upgrade primus-safe data plane"
echo "========================================="

if [[ "${CALLED_BY_CD:-false}" == "true" ]]; then
  echo "⏭️  Skipping node-agent upgrade (called by cd-deploy.sh)"
elif [[ "${install_node_agent:-y}" == "n" ]]; then
  echo "⏭️  Skipping node-agent upgrade (install_node_agent=n)"
else
  cd ./node-agent/charts/
  src_values_yaml="node-agent/values.yaml"
  if [ ! -f "$src_values_yaml" ]; then
    echo "Error: $src_values_yaml does not exist"
    exit 1
  fi
  values_yaml="node-agent/.values.yaml"
  cp "$src_values_yaml" "${values_yaml}"

  sed -i '/node_agent:/,/^[a-z]/ s/image_registry: .*/image_registry: "'"$safe_image"'"/' "$values_yaml"
  sed -i "s/nccl_socket_ifname: \".*\"/nccl_socket_ifname: \"$ethernet_nic\"/" "$values_yaml"
  sed -i "s/nccl_ib_hca: \".*\"/nccl_ib_hca: \"$rdma_nic\"/" "$values_yaml"
  sed -i "s/^.*sub_domain:.*/  sub_domain: \"$sub_domain\"/" "$values_yaml"
  sed -i "s/image_pull_secret: \".*\"/image_pull_secret: \"$IMAGE_PULL_SECRET\"/" "$values_yaml"
  sed -i "s/gpu_driver: \".*\"/gpu_driver: \"${node_agent_gpu_driver:-6.12.12}\"/" "$values_yaml"
  sed -i "s/rocm_version: \".*\"/rocm_version: \"${node_agent_rocm_version:-6.4}\"/" "$values_yaml"
  sed -i "s/net_bnxt_load_204: \".*\"/net_bnxt_load_204: \"${node_agent_toggle_net_bnxt_load_204:-off}\"/" "$values_yaml"
  sed -i "s/net_ainic_load_205: \".*\"/net_ainic_load_205: \"${node_agent_toggle_net_ainic_load_205:-off}\"/" "$values_yaml"
  sed -i "s/net_ainic_devices_208: \".*\"/net_ainic_devices_208: \"${node_agent_toggle_net_ainic_devices_208:-off}\"/" "$values_yaml"
  # WekaFS CSI container check defaults to "on" now that the script bug
  # (matched pod name, not container name) has been fixed upstream. Sites
  # that don't run WekaFS can disable it explicitly with
  # node_agent_toggle_sys_csi_wekafs_309=off in .env.
  sed -i "s/sys_csi_wekafs_309: \".*\"/sys_csi_wekafs_309: \"${node_agent_toggle_sys_csi_wekafs_309:-on}\"/" "$values_yaml"
  sed -i "s/disk_nfs_exist_check_402: \".*\"/disk_nfs_exist_check_402: \"${node_agent_toggle_disk_nfs_exist_check_402:-off}\"/" "$values_yaml"

  if [ -n "${node_agent_nfs_server:-}" ]; then
    sed -i "s|nfs_server: \".*\"|nfs_server: \"${node_agent_nfs_server}\"|" "$values_yaml"
  fi
  if [ -n "${node_agent_nfs_server_path:-}" ]; then
    sed -i "s|nfs_server_path: \".*\"|nfs_server_path: \"${node_agent_nfs_server_path}\"|" "$values_yaml"
  fi
  if [ -n "${node_agent_nfs_mount:-}" ]; then
    sed -i "s|nfs_mount: \".*\"|nfs_mount: \"${node_agent_nfs_mount}\"|" "$values_yaml"
  fi
  if [ -n "${node_agent_nfs_type:-}" ]; then
    sed -i "s|nfs_type: \".*\"|nfs_type: \"${node_agent_nfs_type}\"|" "$values_yaml"
  fi
  if [ -n "${node_agent_all_nfs_path:-}" ]; then
    sed -i "s|all_nfs_path: \".*\"|all_nfs_path: \"${node_agent_all_nfs_path}\"|" "$values_yaml"
  fi
  if [ -n "${node_agent_resolv_search_domain:-}" ]; then
    sed -i "s|resolv_search_domain: \".*\"|resolv_search_domain: \"${node_agent_resolv_search_domain}\"|" "$values_yaml"
  fi

  install_or_upgrade_helm_chart "node-agent" "$values_yaml"
  rm -f "$values_yaml"
fi

echo
echo "==============================="
echo "🔧 Step 5: All completed!"
echo "==============================="
