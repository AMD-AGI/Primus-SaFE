#!/bin/bash
#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Runs bootstrap/upgrade.sh against the real charts with a stand-in `helm` and `kubectl`, and checks
# what it does with the auth_*, sso_* and console_* keys of .env: they reach the rendered chart, and an upgrade never
# silently turns the external authentication, or the SSO settings, of the running release off.
#
# The stand-in `helm upgrade` runs the real `helm template` with the same chart and values files
# instead of installing, and the stand-in `kubectl` only records its calls, so a refused upgrade is
# seen to leave the cluster alone (no helm upgrade, no kubectl call at all). It answers the reads of the
# sandbox control plane Deployment and identity Secret by running the script's template on fixtures with the
# real kubectl, offline.
#
# Needs helm, jq and kubectl. Usage: bootstrap/tests/upgrade_auth_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SAFE_DIR="$(cd "$HERE/../.." && pwd)"
for tool in helm jq kubectl; do
  command -v "$tool" > /dev/null || { echo "$tool is required" >&2; exit 2; }
done
REAL_HELM="$(command -v helm)"
REAL_KUBECTL="$(command -v kubectl)"
export REAL_HELM REAL_KUBECTL

W="$(mktemp -d)"
trap 'rm -rf "$W"' EXIT
mkdir -p "$W/bin" "$W/bootstrap" "$W/charts"
cp -r "$SAFE_DIR/charts/primus-safe" "$SAFE_DIR/charts/primus-safe-cr" "$W/charts/"
cp "$SAFE_DIR/bootstrap/upgrade.sh" "$W/bootstrap/"

cat > "$W/bin/helm" <<'EOF'
#!/bin/bash
echo "helm $*" >> "$FAKE_LOG"
args=("$@")
if [[ "$1" == "-n" ]]; then shift 2; fi
case "$1" in
  list)
    [[ -z "${FAKE_LIST_FAIL:-}" ]] || exit 1
    if [[ -n "${FAKE_LIVE_VALUES:-}" && -n "${FAKE_LIST_TAB:-}" ]]; then
      # helm's table: the widest name of the column is followed by the tab alone
      printf 'NAME       \tNAMESPACE  \tREVISION\tSTATUS  \n'
      printf 'primus-safe\tprimus-safe\t7       \tdeployed\n'
    elif [[ -n "${FAKE_LIVE_VALUES:-}" ]]; then
      echo "NAME         NAMESPACE    REVISION  STATUS"
      echo "primus-safe  primus-safe  7         deployed"
    fi
    ;;
  get)
    [[ -z "${FAKE_GET_FAIL:-}" ]] || exit 1
    case "$*" in
      *"-o json"*) cat "$FAKE_LIVE_VALUES" ;;
      # helm get values -o yaml: sorted keys, a list at the indent of its key
      *"-o yaml"*) python3 - "$FAKE_LIVE_VALUES" <<'PY'
import json, sys
def scalar(v):
    if v is None: return "null"
    if v is True: return "true"
    if v is False: return "false"
    if isinstance(v, (int, float)): return str(v)
    return json.dumps(v) if v == "" or any(c in v for c in ':#{}[],&*!|>\'"%@`') else v
def flat(v): return "{}" if v == {} else "[]" if v == [] else scalar(v)
def emit(o, ind):
    pad = " " * ind
    if isinstance(o, dict):
        for k in sorted(o):
            v = o[k]
            if isinstance(v, (dict, list)) and v:
                print(f"{pad}{k}:")
                emit(v, ind + 2 if isinstance(v, dict) else ind)
            else:
                print(f"{pad}{k}: {flat(v)}")
    else:
        for item in o:
            if isinstance(item, dict) and item:
                for i, k in enumerate(sorted(item)):
                    lead = pad + ("- " if i == 0 else "  ")
                    v = item[k]
                    if isinstance(v, (dict, list)) and v:
                        print(f"{lead}{k}:")
                        emit(v, ind + 4 if isinstance(v, dict) else ind + 2)
                    else:
                        print(f"{lead}{k}: {flat(v)}")
            else:
                print(f"{pad}- {flat(item)}")
emit(json.load(open(sys.argv[1])), 0)
PY
        ;;
      *) exit 1 ;;
    esac
    ;;
  template)
    exec "$REAL_HELM" "${args[@]}"
    ;;
  upgrade)
    name="$3"; chart="$4"; shift 4
    files=()
    while (($#)); do
      if [[ "$1" == "-f" ]]; then files+=("$2"); shift; fi
      shift
    done
    if [[ "$name" == "primus-safe" ]]; then
      fargs=()
      for f in "${files[@]}"; do fargs+=(-f "$f"); done
      "$REAL_HELM" template "$name" "$chart" -n primus-safe "${fargs[@]}" > "$FAKE_OUT/rendered.yaml" || exit 1
      echo "${#files[@]}" > "$FAKE_OUT/value-files"
    fi
    ;;
esac
exit 0
EOF
# FAKE_INGRESS_OWNER is the <release>/<namespace> that `kubectl get ingress` reports; unset, it reports none.
# FAKE_NAMESPACES lists the namespaces that `kubectl get namespace` finds; unset, it finds none.
# FAKE_SANDBOX_CLIENT_ID is the client_id of the sandbox control plane identity Secret; unset, the Secret is missing.
# FAKE_SANDBOX_SECRET_FORBIDDEN refuses the read of that Secret.
# FAKE_SANDBOX_SECRET_NAME names that Secret; unset, agent-sandbox-identity-client.
# FAKE_SANDBOX_SECRET_KEY is the key of that Secret that holds the client id; unset, client_id.
# FAKE_CONTROLPLANE_SECRET_REF is the <secret>[:<key>] the control plane Deployment names in IDENTITY_CLIENT_ID
# (key client_id by default): "-" names none, "forbidden" refuses the read; unset, the Deployment is missing.
cat > "$W/bin/kubectl" <<'EOF'
#!/bin/bash
echo "kubectl $*" >> "$FAKE_LOG"
# render <fixture>: prints the fixture through the -o argument of this call, as the API server's object would be.
render() {
  local args=("${ARGS[@]}") i
  for ((i = 0; i < ${#args[@]}; i++)); do
    if [[ "${args[i]}" == "-o" ]]; then
      KUBECONFIG=/dev/null exec "$REAL_KUBECTL" label --local --dry-run=client -f "$1" fake=1 -o "${args[i + 1]}"
    fi
  done
  exit 1
}
ARGS=("$@")
if [[ " $* " == *" get deployment agent-sandbox-controlplane "* ]]; then
  case "${FAKE_CONTROLPLANE_SECRET_REF:-}" in
    "") echo 'Error from server (NotFound): deployments.apps "agent-sandbox-controlplane" not found' >&2; exit 1 ;;
    forbidden) echo 'Error from server (Forbidden): deployments.apps "agent-sandbox-controlplane" is forbidden' >&2; exit 1 ;;
    -) env_entry='{name: IDENTITY_CLIENT_ID, value: literal}' ;;
    *:*) env_entry="{name: IDENTITY_CLIENT_ID, valueFrom: {secretKeyRef: {name: ${FAKE_CONTROLPLANE_SECRET_REF%%:*}, key: ${FAKE_CONTROLPLANE_SECRET_REF#*:}}}}" ;;
    *) env_entry="{name: IDENTITY_CLIENT_ID, valueFrom: {secretKeyRef: {name: $FAKE_CONTROLPLANE_SECRET_REF, key: client_id}}}" ;;
  esac
  cat > "$FAKE_OUT/controlplane.yaml" <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: agent-sandbox-controlplane, namespace: agent-sandbox-system}
spec:
  selector: {matchLabels: {app: controlplane}}
  template:
    metadata: {labels: {app: controlplane}}
    spec:
      containers:
      - name: sidecar
        image: sidecar
        env: [{name: IDENTITY_CLIENT_ID, value: other-container}]
      - name: controlplane
        image: controlplane
        env:
        - {name: IDENTITY_INTROSPECT_URL, value: https://idp.example.com}
        - $env_entry
YAML
  render "$FAKE_OUT/controlplane.yaml"
fi
if [[ " $* " == *" get secret "* && " $* " != *" get secret ${FAKE_SANDBOX_SECRET_NAME:-agent-sandbox-identity-client} "* ]]; then
  echo 'Error from server (NotFound): secrets not found' >&2
  exit 1
fi
if [[ " $* " == *" get secret ${FAKE_SANDBOX_SECRET_NAME:-agent-sandbox-identity-client} "* ]]; then
  if [[ -n "${FAKE_SANDBOX_SECRET_FORBIDDEN:-}" ]]; then
    echo 'Error from server (Forbidden): secrets "agent-sandbox-identity-client" is forbidden' >&2
    exit 1
  fi
  if [[ -z "${FAKE_SANDBOX_CLIENT_ID:-}" ]]; then
    echo 'Error from server (NotFound): secrets "agent-sandbox-identity-client" not found' >&2
    exit 1
  fi
  cat > "$FAKE_OUT/identity-secret.yaml" <<YAML
apiVersion: v1
kind: Secret
metadata: {name: ${FAKE_SANDBOX_SECRET_NAME:-agent-sandbox-identity-client}, namespace: agent-sandbox-system}
data:
  ${FAKE_SANDBOX_SECRET_KEY:-client_id}: $(python3 -c 'import base64, sys; print(base64.b64encode(sys.argv[1].encode()).decode())' "$FAKE_SANDBOX_CLIENT_ID")
  client_secret: c2VjcmV0
YAML
  render "$FAKE_OUT/identity-secret.yaml"
fi
if [[ "$1 $2" == "get ingress" && -n "${FAKE_INGRESS_OWNER:-}" ]]; then
  echo "$FAKE_INGRESS_OWNER"
fi
if [[ "$1 $2" == "get namespace" ]]; then
  [[ " ${FAKE_NAMESPACES:-} " == *" $3 "* ]] || exit 1
fi
exit 0
EOF
printf '#!/bin/bash\nexit 0\n' > "$W/bin/sleep"
chmod +x "$W/bin/"*
# A PATH without jq, for a host that has helm and kubectl only.
mkdir -p "$W/nojq"
for tool in bash sed cp rm mkdir grep awk cat python3 env dirname; do
  ln -s "$(command -v "$tool")" "$W/nojq/$tool"
done
cp "$W/bin/helm" "$W/bin/kubectl" "$W/bin/sleep" "$W/nojq/"

BASE_ENV='ethernet_nic=eth0
rdma_nic=rdma0
cluster_scale=small
storage_class=local
s3_enable=false
sso_enable=false
ingress=nginx
sub_domain=test
proxy_image_registry=registry.example.com/proxy
helm_registry=registry.example.com
cd_require_approval=false
csi_volume_handle=h
install_node_agent=n'

AUTH_ENV="auth_mode=external
auth_login_url=https://idp.example.com/sign-in/start
auth_logout_url=/idp/api/v1/logout
auth_allow_oidc_only=false
auth_client_secret=safe-introspection
auth_identity_service_account=primus-identity/primus-identity
auth_authenticators='[{\"type\":\"oidc\",\"issuer\":\"https://idp.example.com\",\"audience\":\"primus-safe\"},{\"type\":\"builtin\"}]'
auth_group_mappings='[{\"group\":\"admins\",\"roles\":[\"system-admin\"]}]'
auth_key_actors='[\"client-a\"]'
auth_api_keys_url=/api/v1/apikeys
auth_api_keys_upstream=identity.idns.svc.cluster.local:8080
auth_connection=okta-amd
auth_accounts_url=/identity/#accounts
auth_keys_console_url=/identity/#keys
auth_scim_enabled=false
auth_scim_identity_url=
auth_scim_public_url=
auth_scim_token_secret=primus-safe-scim-token"

# What helm get values says for a release that is running with that auth setting.
LIVE_EXTERNAL='{"global":{"sub_domain":"test"},"auth":{"mode":"external","login_url":"https://idp.example.com/sign-in/start","client_secret":"safe-introspection","authenticators":[{"type":"oidc","issuer":"https://idp.example.com","audience":"primus-safe"},{"type":"builtin"}],"group_mappings":[{"group":"admins","roles":["system-admin"]}],"key_actors":["client-a"],"api_keys_upstream":"identity.idns.svc.cluster.local:8080","accounts_url":"/identity/#accounts","keys_console_url":"/identity/#keys"}}'
LIVE_BUILTIN='{"global":{"sub_domain":"test"},"auth":{"mode":"builtin","authenticators":[],"group_mappings":[],"login_url":""}}'

FAILS=0
CASE=0
# run_upgrade <live values json or ""> <extra .env lines>: runs upgrade.sh; leaves the log in $OUT/log,
# the exit code in $RC, the recorded cluster calls in $FAKE_LOG and the rendered chart in $OUT/rendered.yaml.
run_upgrade() {
  local live="$1" extra="$2"
  CASE=$((CASE + 1))
  OUT="$W/out$CASE"
  mkdir -p "$OUT"
  FAKE_OUT="$OUT"
  FAKE_LOG="$OUT/calls"
  : > "$FAKE_LOG"
  printf '%s\n%s\n' "${ENV_BASE:-$BASE_ENV}" "$extra" > "$W/bootstrap/.env"
  unset FAKE_LIVE_VALUES
  if [[ -n "$live" ]]; then
    printf '%s' "$live" > "$OUT/live.json"
    FAKE_LIVE_VALUES="$OUT/live.json"
  fi
  (
    cd "$W/bootstrap" && export FAKE_LOG FAKE_OUT FAKE_LIVE_VALUES CALLED_BY_CD=true && PATH="${RUN_PATH:-$W/bin:$PATH}" bash ./upgrade.sh
  ) > "$OUT/log" 2>&1
  RC=$?
}

ok() { echo "ok   - $1"; }
bad() { echo "FAIL - $1"; FAILS=$((FAILS + 1)); }
expect() { # expect <name> <command...>
  local name="$1"; shift
  if "$@" > /dev/null 2>&1; then ok "$name"; else bad "$name"; fi
}
refused() { # the upgrade stopped before it touched the cluster
  [[ $RC -ne 0 ]] && ! grep -q 'helm upgrade' "$FAKE_LOG" && ! grep -q '^kubectl' "$FAKE_LOG"
}
applied() { [[ $RC -eq 0 ]] && grep -q 'helm upgrade -i primus-safe ' "$FAKE_LOG" && [[ -s "$OUT/rendered.yaml" ]]; }
rendered() { grep -qxF -- "      $1" "$OUT/rendered.yaml"; }

# 1. No auth_* keys, nothing installed: the chart default, builtin; no second values file.
run_upgrade "" ""
expect "no auth keys, fresh install: applied" applied
expect "no auth keys, fresh install: builtin" rendered 'mode: "builtin"'
expect "no auth keys, fresh install: only the one values file" grep -qx 1 "$OUT/value-files"
expect "no auth keys, fresh install: login url" rendered 'login_url: "https://test.primus-safe.amd.com/login/password"'
expect "no auth keys, fresh install: scim public url" rendered '  public_url: "https://test.primus-safe.amd.com/scim/v2"'
expect "no auth keys, fresh install: default accounts page" rendered 'accounts_url: "/identity/#accounts"'
expect "no auth keys, fresh install: default API keys page" rendered 'keys_console_url: "/identity/#keys"'
expect "no auth keys, fresh install: default logout" rendered 'logout_url: "/identity/api/v1/logout"'

# 2. The auth_* keys reach the rendered chart, on a release that is not external yet.
run_upgrade "$LIVE_BUILTIN" "$AUTH_ENV"
expect "all auth keys: applied" applied
expect "all auth keys: mode" rendered 'mode: "external"'
expect "all auth keys: login_url" rendered 'login_url: "https://idp.example.com/sign-in/start"'
expect "all auth keys: logout_url" rendered 'logout_url: "/idp/api/v1/logout"'
expect "all auth keys: authenticators" rendered 'authenticators: [{"audience":"primus-safe","issuer":"https://idp.example.com","type":"oidc"},{"type":"builtin"}]'
expect "all auth keys: group_mappings" rendered 'group_mappings: [{"group":"admins","roles":["system-admin"]}]'
expect "all auth keys: client secret mounted into the apiserver" grep -qxF '            secretName: safe-introspection' "$OUT/rendered.yaml"
expect "all auth keys: key_actors reach the values" grep -qx 2 "$OUT/value-files"
expect "all auth keys: key_actors" rendered 'key_actors: ["client-a"]'
expect "all auth keys: the path of the provider's key route is reported" rendered 'api_keys_url: "/api/v1/apikeys"'
expect "all auth keys: the accounts page" rendered 'accounts_url: "/identity/#accounts"'
expect "all auth keys: the API keys page" rendered 'keys_console_url: "/identity/#keys"'
expect "all auth keys: the console's nginx gets the provider's service" grep -qxF '              value: "identity.idns.svc.cluster.local:8080"' "$OUT/rendered.yaml"
expect "all auth keys: the script prints no auth value" bash -c '! grep -q "idp.example.com" "$1"' _ "$OUT/log"
expect "all auth keys: the identity service account may write the client secret" grep -qxF '    name: "primus-identity"' "$OUT/rendered.yaml"
# Rendered with and without: only the auth segment differs.
no_rbac() { awk '/^---$/{sep = $0; next} /^# Source: /{rbac = ($0 ~ /identity-client-rbac.yaml$/)} !rbac {if (sep != "") print sep; print} {sep = ""}' "$1"; }
no_rbac "$OUT/rendered.yaml" > "$W/with-auth.yaml"
run_upgrade "" ""
diff_lines="$(diff <(no_rbac "$OUT/rendered.yaml") "$W/with-auth.yaml" | grep -E '^[<>]' | grep -vE 'mode:|authenticators:|group_mappings:|login_url:|logout_url:|key_actors:|api_keys_url:|api_keys_upstream:|accounts_url:|keys_console_url:|enabled:|API_KEYS_UPSTREAM|IDENTITY_URL|nginx proxies /api/v1/apikeys|value: "identity.idns.svc.cluster.local:8080"|env:$|auth-client-secret|mountPath: /etc/secrets/auth|readOnly: true|secretName: safe-introspection|"safe-introspection"|secret:$|optional: true|checksum/config:' || true)"
expect "rendering with and without the keys differs only in the auth segment" test -z "$diff_lines"
[[ -z "$diff_lines" ]] || echo "$diff_lines"

# 3. The running release is external and .env sets no auth_mode: that would render builtin, so it is refused.
# auth_mode=builtin is the explicit way back.
run_upgrade "$LIVE_EXTERNAL" ""
expect "live external, no auth keys: refused" refused
expect "live external, no auth keys: says why" grep -q 'does not set auth_mode' "$OUT/log"

# 4. One key missing is enough, here the one that grants the administrator roles.
run_upgrade "$LIVE_EXTERNAL" "$(grep -v '^auth_group_mappings' <<<"$AUTH_ENV")"
expect "live external, group_mappings missing: refused" refused
expect "live external, group_mappings missing: names it" grep -q 'does not set: auth_group_mappings$' "$OUT/log"

# 4b. The console's route to the identity provider is one of them: an upgrade must not drop it either.
run_upgrade "$LIVE_EXTERNAL" "$(grep -v '^auth_api_keys_upstream' <<<"$AUTH_ENV")"
expect "live external, api_keys_upstream missing: refused" refused
expect "live external, api_keys_upstream missing: names it" grep -q 'does not set: auth_api_keys_upstream$' "$OUT/log"

# 4c. So are the pages the console opens for accounts and API keys.
run_upgrade "$LIVE_EXTERNAL" "$(grep -v '^auth_accounts_url' <<<"$AUTH_ENV")"
expect "live external, accounts_url missing: refused" refused
expect "live external, accounts_url missing: names it" grep -q 'does not set: auth_accounts_url$' "$OUT/log"

# 5. Every key present: the upgrade goes through and renders what the release runs.
run_upgrade "$LIVE_EXTERNAL" "$AUTH_ENV"
expect "live external, all keys in .env: applied" applied
expect "live external, all keys in .env: still external" rendered 'mode: "external"'
expect "live external, empty public url: derived" rendered '  public_url: "https://test.primus-safe.amd.com/scim/v2"'

# 5b. A stored scim.enabled=false is not kept. Omitting the key renders the chart default, true.
#     An explicit false in .env still turns it off.
run_upgrade '{"auth":{"scim":{"enabled":false}}}' ""
expect "live scim off, key omitted: applied" applied
expect "live scim off, key omitted: enabled" rendered '  enabled: true'
run_upgrade '{"auth":{"scim":{"enabled":false}}}' 'auth_scim_enabled=false'
expect "live scim off, explicit false: applied" applied
expect "live scim off, explicit false: disabled" rendered '  enabled: false'

# 5c. The chart default SCIM token Secret name needs no .env key. On an external release a
# stored name that is not the chart default is one of the keys .env must restate.
run_upgrade '{"auth":{"mode":"external","authenticators":[{"type":"builtin"}],"scim":{"token_secret":"custom-scim-token"}}}' 'auth_mode=external
auth_authenticators='"'"'[{"type":"builtin"}]'"'"
expect "live external, custom scim token secret omitted: refused" refused
expect "live external, custom scim token secret omitted: names it" grep -q 'does not set:.*auth_scim_token_secret' "$OUT/log"
run_upgrade '{"auth":{"scim":{"token_secret":"primus-safe-scim-token"}}}' ""
expect "live default scim token secret, key omitted: applied" applied
expect "live default scim token secret, key omitted: chart default" rendered '  token_secret: "primus-safe-scim-token"'
run_upgrade '{"auth":{"scim":{"token_secret":"custom-scim-token"}}}' ""
expect "live custom scim token secret, key omitted: applied" applied
expect "live custom scim token secret, key omitted: chart default" rendered '  token_secret: "primus-safe-scim-token"'
run_upgrade '{"auth":{"scim":{"token_secret":"custom-scim-token"}}}' 'auth_scim_token_secret=custom-scim-token'
expect "live custom scim token secret, key set: applied" applied
expect "live custom scim token secret, key set: kept" rendered '  token_secret: "custom-scim-token"'

# 5d. The identity service account has a chart default and needs no .env key, even when the release stores it.
run_upgrade "$(jq -c '.auth.identity_service_account = "primus-identity/primus-identity"' <<<"$LIVE_EXTERNAL")" "$(grep -v '^auth_identity_service_account' <<<"$AUTH_ENV")"
expect "live external, identity service account omitted: applied" applied
expect "live external, identity service account omitted: chart default" grep -qxF '    name: "primus-identity"' "$OUT/rendered.yaml"

# 6. A key the release does not have is not demanded.
run_upgrade '{"auth":{"mode":"external","login_url":"https://idp.example.com/sign-in/start","authenticators":[{"type":"builtin"}],"group_mappings":[{"group":"admins","roles":["system-admin"]}],"scim":{"enabled":false}}}' 'auth_mode=external
auth_login_url=https://idp.example.com/sign-in/start
auth_authenticators='"'"'[{"type":"builtin"}]'"'"'
auth_group_mappings='"'"'[{"group":"admins","roles":["system-admin"]}]'"'"'
auth_scim_enabled=false'
expect "live external without optional keys: applied" applied

# 7. auth_mode=builtin is the deliberate way back: allowed, and the other keys still apply.
run_upgrade "$LIVE_EXTERNAL" "$(sed 's/^auth_mode=.*/auth_mode=builtin/' <<<"$AUTH_ENV")"
expect "break-glass, auth_mode=builtin: applied" applied
expect "break-glass, auth_mode=builtin: builtin" rendered 'mode: "builtin"'
expect "break-glass, auth_mode=builtin: the chain is kept for the way back" rendered 'authenticators: [{"audience":"primus-safe","issuer":"https://idp.example.com","type":"oidc"},{"type":"builtin"}]'
run_upgrade "$LIVE_EXTERNAL" 'auth_mode=builtin'
expect "break-glass with nothing else in .env: applied" applied
expect "break-glass with nothing else in .env: builtin" rendered 'mode: "builtin"'

# Higress: external with SCIM renders the console /scim/v2 route in this namespace. builtin deletes it.
SCIM_CHAIN='[{"type":"oidc","issuer":"https://idp.example.com","audience":"primus-safe"},{"type":"introspection","url":"https://idp.example.com/oauth/introspect","client_id":"safe-apiserver","client_secret_file":"/etc/secrets/auth/client-secret"},{"type":"builtin"}]'
SCIM_ON="$(sed -e 's/^auth_scim_enabled=false/auth_scim_enabled=true/' -e 's|^auth_scim_identity_url=.*|auth_scim_identity_url=https://idp.example.com|' -e "s|^auth_authenticators=.*|auth_authenticators='$SCIM_CHAIN'|" <<<"$AUTH_ENV")"
run_upgrade "$LIVE_EXTERNAL" "$AUTH_ENV"$'\ningress=higress'
expect "higress external: applied" applied
expect "higress external: no identity namespace" bash -c '! grep -q "namespace: primus-identity" "$1"' _ "$OUT/rendered.yaml"
expect "higress external, scim off: no console scim route" bash -c '! grep -q "name: primus-safe-scim" "$1"' _ "$OUT/rendered.yaml"
expect "higress external, scim off: deletes the console scim route" grep -qxF 'kubectl delete ingress primus-safe-scim -n primus-safe --ignore-not-found' "$FAKE_LOG"
run_upgrade "$LIVE_EXTERNAL" "$SCIM_ON"$'\ningress=higress'
expect "higress external, scim on: applied" applied
expect "higress external, scim on: console scim route" grep -qxF '  name: primus-safe-scim' "$OUT/rendered.yaml"
expect "higress external, scim on: scim path" grep -qxF '          - path: /scim/v2' "$OUT/rendered.yaml"
expect "higress external, scim on: apiserver service" grep -qxF '                name: primus-safe-apiserver' "$OUT/rendered.yaml"
expect "higress external, scim on: adopts an existing route" grep -q 'kubectl annotate ingress primus-safe-scim -n primus-safe' "$FAKE_LOG"
expect "higress external, scim on: does not delete the route" bash -c '! grep -q "kubectl delete ingress primus-safe-scim" "$1"' _ "$FAKE_LOG"
run_upgrade "$LIVE_EXTERNAL" $'auth_mode=builtin\ningress=higress'
expect "higress builtin: applied" applied
expect "higress builtin: deletes the console scim route" grep -qxF 'kubectl delete ingress primus-safe-scim -n primus-safe --ignore-not-found' "$FAKE_LOG"
run_upgrade "$LIVE_BUILTIN" ""
expect "nginx builtin: leaves the higress route alone" bash -c '! grep -q primus-safe-scim "$1"' _ "$FAKE_LOG"
# An Ingress of the same name that another release owns is neither adopted nor deleted.
FAKE_INGRESS_OWNER=other/other-ns run_upgrade "$LIVE_EXTERNAL" "$SCIM_ON"$'\ningress=higress'
expect "higress external, route of another release: refused" bash -c '[[ $1 -ne 0 ]] && ! grep -q "helm upgrade" "$2"' _ "$RC" "$FAKE_LOG"
expect "higress external, route of another release: not adopted" bash -c '! grep -q "kubectl annotate" "$1"' _ "$FAKE_LOG"
expect "higress external, route of another release: names the owner" grep -q 'owned by release other/other-ns' "$OUT/log"
FAKE_INGRESS_OWNER=other/other-ns run_upgrade "$LIVE_EXTERNAL" $'auth_mode=builtin\ningress=higress'
expect "higress builtin, route of another release: applied" applied
expect "higress builtin, route of another release: not deleted" bash -c '! grep -q "kubectl delete ingress" "$1"' _ "$FAKE_LOG"
FAKE_INGRESS_OWNER=primus-safe/primus-safe run_upgrade "$LIVE_EXTERNAL" "$SCIM_ON"$'\ningress=higress'
expect "higress external, route of this release: applied" applied

# 8. A release that is builtin has nothing to lose.
run_upgrade "$LIVE_BUILTIN" ""
expect "live builtin, no auth keys: applied" applied
expect "live builtin, no auth keys: builtin" rendered 'mode: "builtin"'
run_upgrade '{"global":{"sub_domain":"test"}}' ""
expect "an older release that has no auth values: applied" applied
run_upgrade 'null' ""
expect "a release with no user-supplied values: applied" applied

# 9. Could not tell is not "nothing to lose".
FAKE_GET_FAIL=1 run_upgrade "$LIVE_EXTERNAL" ""
expect "release values cannot be read: refused" refused
expect "release values cannot be read: says so" grep -q 'cannot read the values of release primus-safe' "$OUT/log"
FAKE_LIST_FAIL=1 run_upgrade "$LIVE_EXTERNAL" ""
expect "releases cannot be listed: refused" refused
expect "releases cannot be listed: says so" grep -q 'cannot list the helm releases' "$OUT/log"
# but an explicit mode needs no reading of the release's values (nor do explicit SSO settings, nor
# an explicit external_user_dir_mounts, nor explicit console_return_prefixes, robust_management_cluster,
# apiserver_trusted_proxies, dataplane_debug_agent_users or the two ops_agent keys)
FAKE_GET_FAIL=1 run_upgrade "$LIVE_EXTERNAL" "$AUTH_ENV
oidc_login_enable=false
sso_bridge_allowlist='[]'
external_user_dir_mounts=true
workload_low_utilization_enable=true
robust_management_cluster=tw-project2
console_return_prefixes='[]'
apiserver_trusted_proxies='[]'
dataplane_debug_agent_users='[]'
ops_agent_client_ids='[]'
ops_agent_via_client_ids='[]'"
expect "release values cannot be read, .env has every key: applied" applied

# 10. Values that cannot be used are refused before anything is changed.
run_upgrade "$LIVE_BUILTIN" "auth_authenticators=not-json"
expect "authenticators that are not JSON: refused" refused
expect "authenticators that are not JSON: says so" grep -q 'auth_authenticators in .env is not a JSON array' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "auth_key_actors='{\"a\":1}'"
expect "key_actors that is not an array: refused" refused
expect "key_actors that is not an array: says so" grep -q 'auth_key_actors in .env is not a JSON array' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "auth_mode=extrenal"
expect "a mode that is neither builtin nor external: refused" refused
expect "a mode that is neither builtin nor external: says so" grep -q 'auth_mode in .env must be builtin or external' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "auth_mode=external"
expect "external without a chain: refused" refused
expect "external without a chain: says why" grep -q 'needs a non-empty auth_authenticators' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "auth_key_actors="
expect "an empty key_actors is the empty list: applied" applied

# 10b. An external chain the apiserver would refuse at start-up is refused before anything is changed.
run_upgrade "$LIVE_BUILTIN" "$(grep -v '^auth_login_url' <<<"$AUTH_ENV")"
expect "external without a login url: applied" applied
expect "external without a login url: derived" rendered 'login_url: "https://test.primus-safe.amd.com/login/password"'
run_upgrade "$LIVE_BUILTIN" "$(sed 's|^auth_authenticators=.*|auth_authenticators='"'"'[{"type":"oidc","issuer":"https://idp.example.com","audience":"primus-safe"}]'"'"'|' <<<"$AUTH_ENV")"
expect "external with an oidc-only chain: refused" refused
expect "external with an oidc-only chain: says why" grep -q 'needs an introspection or builtin authenticator' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$(sed 's|^auth_group_mappings=.*|auth_group_mappings='"'"'[{"group":"readers","roles":["system-admin-readonly"]}]'"'"'|' <<<"$AUTH_ENV")"
expect "external without a system-admin group: refused" refused
expect "external without a system-admin group: says why" grep -q 'roles include system-admin' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$(sed 's/^auth_scim_enabled=false/auth_scim_enabled=true/' <<<"$AUTH_ENV")"
expect "external with scim and no identity url: refused" refused
expect "external with scim and no identity url: says why" grep -q 'auth_scim_identity_url cannot be resolved' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$(sed -e 's/^auth_scim_enabled=false/auth_scim_enabled=true/' -e 's|^auth_scim_identity_url=.*|auth_scim_identity_url=https://idp.example.com|' <<<"$AUTH_ENV")"
expect "external with scim, an identity url and no introspection client: refused" refused
expect "external with scim, an identity url and no introspection client: says why" grep -q 'no introspection authenticator in auth_authenticators has client_id' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$(sed -e 's/^auth_scim_enabled=false/auth_scim_enabled=true/' -e 's|^auth_scim_identity_url=.*|auth_scim_identity_url=https://idp.example.com|' -e "s|^auth_authenticators=.*|auth_authenticators='$SCIM_CHAIN'|" <<<"$AUTH_ENV")"
expect "external with scim, an identity url and an introspection client: applied" applied
expect "external with scim, an identity url and an introspection client: rendered" grep -qF 'identity_url: "https://idp.example.com"' "$OUT/rendered.yaml"
run_upgrade "$LIVE_BUILTIN" "$AUTH_ENV
auth_provider_client=true"
expect "auth_provider_client in .env: refused" refused
expect "auth_provider_client in .env: says it was removed" grep -q 'auth_provider_client was removed' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$(sed -e 's/^auth_allow_oidc_only=false/auth_allow_oidc_only=true/' -e 's|^auth_authenticators=.*|auth_authenticators='"'"'[{"type":"oidc","issuer":"https://idp.example.com","audience":"primus-safe"}]'"'"'|' <<<"$AUTH_ENV")"
expect "external with an oidc-only chain, allow_oidc_only on: applied" applied
expect "external with an oidc-only chain, allow_oidc_only on: rendered" rendered 'allow_oidc_only: true'
run_upgrade '{"auth":{"mode":"external","login_url":"https://idp.example.com/sign-in/start","authenticators":[{"type":"builtin"}],"group_mappings":[{"group":"admins","roles":["system-admin"]}],"provider_client":true}}' "$(grep -v '^auth_key_actors' <<<"$AUTH_ENV")"
expect "live external, provider_client true on the release: refused" refused
expect "live external, provider_client true on the release: names it" grep -q 'auth.provider_client=true, which was removed' "$OUT/log"
CONSOLE_LOGIN="oidc_login_enable=true
oidc_login_issuer=https://idp.example.com
oidc_login_client_id=console
oidc_login_redirect_uri=https://console.example.com/sso/callback
sso_bridge_allowlist='[]'"
run_upgrade "$LIVE_BUILTIN" "$AUTH_ENV
$CONSOLE_LOGIN"
expect "external, sso.login client id is no oidc audience: applied" applied
run_upgrade "$LIVE_BUILTIN" "$(sed 's|"audience":"primus-safe"|"audience":"console"|' <<<"$AUTH_ENV")
$CONSOLE_LOGIN"
expect "external, sso.login client id is an oidc audience: refused" refused
expect "external, sso.login client id is an oidc audience: names the chart's reason" grep -q 'oidc entry for audience "console", which is sso.login.client_id' "$OUT/log"

# 11. A host without jq: a release that is not external upgrades as it always did, and the break-glass
# needs no jq; an external release asks for it instead of guessing.
export NOJQ="$W/nojq"
RUN_PATH="$NOJQ" run_upgrade "$LIVE_BUILTIN" ""
expect "no jq, live builtin, no auth keys: applied" applied
expect "no jq, live builtin, no auth keys: builtin" rendered 'mode: "builtin"'
RUN_PATH="$NOJQ" run_upgrade '{"global":{"sub_domain":"test"}}' ""
expect "no jq, release without auth values: applied" applied
RUN_PATH="$NOJQ" run_upgrade "" ""
expect "no jq, fresh install: applied" applied
RUN_PATH="$NOJQ" run_upgrade "$LIVE_EXTERNAL" ""
expect "no jq, live external, no auth keys: refused" refused
expect "no jq, live external, no auth keys: says why" grep -q 'does not set auth_mode' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade "$LIVE_EXTERNAL" 'auth_mode=builtin'
expect "no jq, break-glass: applied" applied
expect "no jq, break-glass: builtin" rendered 'mode: "builtin"'
RUN_PATH="$NOJQ" run_upgrade "$LIVE_EXTERNAL" "$AUTH_ENV"
expect "no jq, every key in .env: refused, the values cannot be written" refused
expect "no jq, every key in .env: says why" grep -q 'jq is required when .env sets auth_' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade "$LIVE_BUILTIN" "auth_mode=extrenal"
expect "no jq, a mode that is neither: refused" refused

# The console's sign-in at an OIDC provider (oidc_login_*): off unless .env says so; then on, with the
# other provider's Secret kept or removed (sso_secret); and refused before anything is touched when
# a value is not usable.
SSO_ON="sso_enable=true"
run_upgrade "" "$SSO_ON"
expect "sso, no sso_login keys: applied" applied
expect "sso, no sso_login keys: sso.enable is true" rendered 'enable: true'
expect "sso, no sso_login keys: sso.login stays off" grep -qxF '        enable: false' "$OUT/rendered.yaml"
expect "sso, no sso_login keys: the sso Secret is mounted" grep -qxF '            secretName: primus-safe-sso' "$OUT/rendered.yaml"
SSO_LOGIN="oidc_login_enable=true
oidc_login_issuer=https://idp.example.com
oidc_login_client_id=console
oidc_login_redirect_uri=https://console.example.com/sso/callback"
run_upgrade "" "$SSO_ON
$SSO_LOGIN"
expect "sso_login: applied" applied
expect "sso_login: enabled" grep -qxF '        enable: true' "$OUT/rendered.yaml"
expect "sso_login: issuer" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
expect "sso_login: client id" grep -qxF '        client_id: "console"' "$OUT/rendered.yaml"
expect "sso_login: redirect uri" grep -qxF '        redirect_uri: "https://console.example.com/sso/callback"' "$OUT/rendered.yaml"
expect "sso_login: the other provider's Secret is still mounted" grep -qxF '            secretName: primus-safe-sso' "$OUT/rendered.yaml"
run_upgrade "" "$SSO_ON
$SSO_LOGIN
sso_secret="
expect "sso_login, sso_secret empty: applied" applied
expect "sso_login, sso_secret empty: no sso Secret is mounted" bash -c '! grep -q "sso-secret" "$1"' _ "$OUT/rendered.yaml"
expect "sso_login, sso_secret empty: sso stays enabled" rendered 'enable: true'
run_upgrade "" "$SSO_ON
oidc_login_enable=yes"
expect "oidc_login_enable neither true nor false: refused" refused
run_upgrade "" "$SSO_ON
oidc_login_enable=true"
expect "sso_login with no issuer, client id, or redirect: applied" applied
expect "sso_login with no issuer, client id, or redirect: issuer is the cluster host" grep -qxF '        issuer: "https://test.primus-safe.amd.com"' "$OUT/rendered.yaml"
expect "sso_login with no issuer, client id, or redirect: client id is safe-console" grep -qxF '        client_id: "safe-console"' "$OUT/rendered.yaml"
expect "sso_login with no issuer, client id, or redirect: redirect is the cluster callback" grep -qxF '        redirect_uri: "https://test.primus-safe.amd.com/sso/callback"' "$OUT/rendered.yaml"
run_upgrade "" "$SSO_ON
oidc_login_enable=true
oidc_login_issuer=https://idp.example.com"
expect "sso_login without a client id: applied" applied
expect "sso_login without a client id: issuer stays the one set" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
expect "sso_login without a client id: client id is safe-console" grep -qxF '        client_id: "safe-console"' "$OUT/rendered.yaml"
expect "sso_login without a client id: redirect is the cluster callback" grep -qxF '        redirect_uri: "https://test.primus-safe.amd.com/sso/callback"' "$OUT/rendered.yaml"
run_upgrade "" "$SSO_ON
$SSO_LOGIN
oidc_login_client_id='a|b'"
expect "sso_login with a '|' in a value: refused" refused

# A value that the sed replacement would mangle ('&' is the matched text there) is refused.
run_upgrade "" "$SSO_ON
$SSO_LOGIN
oidc_login_redirect_uri='https://console.example.com/sso/callback?a=1&b=2'"
expect "sso_login with a '&' in a value: refused" refused
expect "sso_login with a '&' in a value: says so" grep -q "oidc_login_redirect_uri in .env must not contain" "$OUT/log"
# The OIDC console sign-in is independent of sso_enable: the local connection runs with SSO off.
run_upgrade "" "$SSO_LOGIN"
expect "oidc_login_enable=true with sso_enable=false: applied" applied
expect "oidc_login_enable=true with sso_enable=false: sso.login on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
run_upgrade "" "sso_login_enable=true
sso_login_issuer=https://idp.example.com
sso_login_client_id=safe-console
sso_login_redirect_uri=https://console.example.com/sso/callback"
expect "sso_login_* is the previous name: applied" applied
expect "sso_login_* is the previous name: sso.login on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
expect "sso_login_* is the previous name: issuer" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
run_upgrade "" "oidc_login_enable=false"
expect "oidc_login_enable=false with sso_enable=false: applied" applied
# Removing the Secret leaves the apiserver without a provider unless sso.login is on.
run_upgrade "" "$SSO_ON
sso_secret="
expect "sso_secret empty without sso_login: refused" refused
expect "sso_secret empty without sso_login: says why" grep -q 'needs oidc_login_enable=true' "$OUT/log"

# sso_bridge_allowlist: a JSON array that reaches sso.bridge_allowlist, alone or next to the auth_* keys.
ALLOW="sso_bridge_allowlist='[\"http://localhost:5173\", \"http://127.0.0.1:5173\"]'"
run_upgrade "" "$SSO_ON
$ALLOW"
expect "bridge allowlist: applied" applied
expect "bridge allowlist: rendered" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
expect "bridge allowlist: a second values file" grep -qx 2 "$OUT/value-files"
run_upgrade "$LIVE_BUILTIN" "$SSO_ON
$AUTH_ENV
$ALLOW"
expect "bridge allowlist with auth keys: applied" applied
expect "bridge allowlist with auth keys: allowlist rendered" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
expect "bridge allowlist with auth keys: auth still rendered" rendered 'mode: "external"'
run_upgrade "" "$SSO_ON
sso_bridge_allowlist="
expect "empty bridge allowlist is the empty list: applied" applied
expect "empty bridge allowlist is the empty list: rendered" rendered 'bridge_allowlist: []'
run_upgrade "" "$SSO_ON
sso_bridge_allowlist=http://localhost:5173"
expect "bridge allowlist that is not JSON: refused" refused
expect "bridge allowlist that is not JSON: says so" grep -q 'sso_bridge_allowlist in .env is not a JSON array' "$OUT/log"
run_upgrade "" "$SSO_ON
sso_bridge_allowlist='[1]'"
expect "bridge allowlist with a non-string entry: refused" refused
RUN_PATH="$NOJQ" run_upgrade "" "$SSO_ON
$ALLOW"
expect "no jq, bridge allowlist: refused" refused
expect "no jq, bridge allowlist: asks for jq" grep -q 'jq is required when .env sets sso_bridge_allowlist' "$OUT/log"

# A release that runs with sso.login on or a bridge allowlist, and an .env that leaves them out,
# keeps those values. .env turns them off only by setting the keys.
LIVE_SSO='{"global":{"sub_domain":"test"},"sso":{"enable":true,"secret":"primus-safe-sso","bridge_allowlist":["http://localhost:5173","http://127.0.0.1:5173"],"login":{"enable":true,"issuer":"https://idp.example.com","client_id":"console","redirect_uri":"https://console.example.com/sso/callback"}}}'
LIVE_SSO_LOGIN_ONLY='{"sso":{"enable":true,"bridge_allowlist":[],"login":{"enable":true,"issuer":"https://idp.example.com"}}}'
LIVE_SSO_ALLOW_ONLY='{"sso":{"enable":true,"bridge_allowlist":["http://localhost:5173"],"login":{"enable":false}}}'
LIVE_SSO_OFF='{"sso":{"enable":true,"bridge_allowlist":[],"login":{"enable":false,"issuer":""}}}'
# .env turns the login on and sets the allowlist but omits the issuer, client id and redirect URI: they keep the live values.
run_upgrade "$LIVE_SSO" "$SSO_ON
oidc_login_enable=true
sso_bridge_allowlist='[\"http://localhost:5173\"]'"
expect "jq, .env sets login and allowlist only: applied" applied
expect "jq, .env sets login and allowlist only: issuer kept" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
expect "jq, .env sets login and allowlist only: client kept" grep -qxF '        client_id: "console"' "$OUT/rendered.yaml"
expect "jq, .env sets login and allowlist only: redirect kept" grep -qxF '        redirect_uri: "https://console.example.com/sso/callback"' "$OUT/rendered.yaml"
expect "jq, .env sets login and allowlist only: allowlist from .env" rendered 'bridge_allowlist: ["http://localhost:5173"]'
for jqmode in jq nojq; do
  rp=""; [[ "$jqmode" == "nojq" ]] && rp="$NOJQ"
  RUN_PATH="${rp:-}" run_upgrade "$LIVE_SSO" "$SSO_ON"
  if [[ "$jqmode" == "jq" ]]; then
    expect "$jqmode, live sso.login and allowlist, .env without them: applied" applied
    expect "$jqmode, live sso.login and allowlist, .env without them: login on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
    expect "$jqmode, live sso.login and allowlist, .env without them: allowlist kept" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
    expect "$jqmode, live sso.login and allowlist, .env without them: issuer kept" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
    expect "$jqmode, live sso.login and allowlist, .env without them: client kept" grep -qxF '        client_id: "console"' "$OUT/rendered.yaml"
    expect "$jqmode, live sso.login and allowlist, .env without them: redirect kept" grep -qxF '        redirect_uri: "https://console.example.com/sso/callback"' "$OUT/rendered.yaml"
  else
    expect "$jqmode, live sso.login and allowlist, .env without them: refused" refused
  fi
  RUN_PATH="${rp:-}" run_upgrade "$LIVE_SSO_LOGIN_ONLY" "$SSO_ON"
  if [[ "$jqmode" == "jq" ]]; then
    expect "$jqmode, live sso.login only: applied" applied
    expect "$jqmode, live sso.login only: login on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
    expect "$jqmode, live sso.login only: issuer kept" grep -qxF '        issuer: "https://idp.example.com"' "$OUT/rendered.yaml"
  else
    expect "$jqmode, live sso.login only: refused" refused
    expect "$jqmode, live sso.login only: names the issuer" grep -q 'sso.login issuer, client_id and redirect_uri' "$OUT/log"
  fi
  RUN_PATH="${rp:-}" run_upgrade "$LIVE_SSO_ALLOW_ONLY" "$SSO_ON"
  if [[ "$jqmode" == "jq" ]]; then
    expect "$jqmode, live allowlist only: applied" applied
    expect "$jqmode, live allowlist only: allowlist kept" rendered 'bridge_allowlist: ["http://localhost:5173"]'
  else
    expect "$jqmode, live allowlist only: refused" refused
  fi
  RUN_PATH="${rp:-}" run_upgrade "$LIVE_SSO_OFF" "$SSO_ON"
  expect "$jqmode, live sso.login off and no allowlist: applied" applied
  RUN_PATH="${rp:-}" run_upgrade "$LIVE_SSO" "$SSO_ON
oidc_login_enable=false"
  if [[ "$jqmode" == "jq" ]]; then
    expect "$jqmode, live allowlist, .env turns sso.login off and leaves the allowlist out: applied" applied
    expect "$jqmode, live allowlist, .env turns sso.login off and leaves the allowlist out: allowlist kept" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
  else
    expect "$jqmode, live allowlist, .env turns sso.login off and leaves the allowlist out: refused" refused
  fi
done
# helm keeps a value set with --set-string as a string. That still counts as on.
for jqmode in jq nojq; do
  rp=""; [[ "$jqmode" == "nojq" ]] && rp="$NOJQ"
  RUN_PATH="${rp:-}" run_upgrade '{"sso":{"enable":true,"login":{"enable":"true"}}}' "$SSO_ON"
  if [[ "$jqmode" == "jq" ]]; then
    expect "$jqmode, live sso.login.enable is the string \"true\", .env omits it: login on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
  else
    expect "$jqmode, live sso.login.enable is the string \"true\", .env omits it: refused" refused
  fi
done
saved_base="$BASE_ENV"
BASE_ENV=$(grep -v '^sso_enable=' <<<"$saved_base")
run_upgrade "" ""
expect "sso_enable omitted: applied" applied
expect "sso_enable omitted: chart default true" rendered 'enable: true'
BASE_ENV="$saved_base"
FAKE_GET_FAIL=1 run_upgrade "$LIVE_SSO" "$SSO_ON"
expect "live SSO values cannot be read: refused" refused
run_upgrade "$LIVE_SSO" "$SSO_ON
$SSO_LOGIN
$ALLOW"
expect "live sso.login and allowlist, .env carries them: applied" applied
expect "live sso.login and allowlist, .env carries them: sso.login stays on" grep -qxF '        enable: true' "$OUT/rendered.yaml"
expect "live sso.login and allowlist, .env carries them: allowlist kept" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
run_upgrade "$LIVE_SSO" "$SSO_ON
oidc_login_enable=false
sso_bridge_allowlist='[]'"
expect "live sso.login and allowlist, dropped on purpose: applied" applied
expect "live sso.login and allowlist, dropped on purpose: sso.login off" grep -qxF '        enable: false' "$OUT/rendered.yaml"
expect "live sso.login and allowlist, dropped on purpose: allowlist empty" rendered 'bridge_allowlist: []'

# external_execution.user_dir_mounts: .env wins, otherwise the running release keeps its value, so an
# upgrade never silently goes back to external Pods mounting a hostpath volume whole.
UDM_ON='      user_dir_mounts: true'
UDM_OFF='      user_dir_mounts: false'
run_upgrade "" ""
expect "user_dir_mounts, fresh install: applied" applied
expect "user_dir_mounts, fresh install: chart default false" grep -qxF "$UDM_OFF" "$OUT/rendered.yaml"
for jqmode in jq nojq; do
  rp=""; [[ "$jqmode" == "nojq" ]] && rp="$NOJQ"
  RUN_PATH="${rp:-}" run_upgrade '{"external_execution":{"enabled":true,"user_dir_mounts":true}}' ""
  expect "$jqmode, live user_dir_mounts on, no .env key: applied" applied
  expect "$jqmode, live user_dir_mounts on, no .env key: stays on" grep -qxF "$UDM_ON" "$OUT/rendered.yaml"
  RUN_PATH="${rp:-}" run_upgrade '{"external_execution":{"user_dir_mounts":"true"}}' ""
  expect "$jqmode, live user_dir_mounts is the string \"true\": stays on" grep -qxF "$UDM_ON" "$OUT/rendered.yaml"
  RUN_PATH="${rp:-}" run_upgrade '{"external_execution":{"enabled":true}}' ""
  expect "$jqmode, live release without the value: chart default false" grep -qxF "$UDM_OFF" "$OUT/rendered.yaml"
done
run_upgrade '{"external_execution":{"user_dir_mounts":true}}' 'external_user_dir_mounts=false'
expect "live on, .env external_user_dir_mounts=false: applied" applied
expect "live on, .env external_user_dir_mounts=false: off on purpose" grep -qxF "$UDM_OFF" "$OUT/rendered.yaml"
run_upgrade '{"external_execution":{"user_dir_mounts":false}}' 'external_user_dir_mounts=true'
expect "live off, .env external_user_dir_mounts=true: on" grep -qxF "$UDM_ON" "$OUT/rendered.yaml"
run_upgrade "" 'external_user_dir_mounts=yes'
expect "external_user_dir_mounts=yes: refused" refused
expect "external_user_dir_mounts=yes: names the key" grep -q 'external_user_dir_mounts in .env is' "$OUT/log"
FAKE_GET_FAIL=1 run_upgrade '{"external_execution":{"user_dir_mounts":true}}' ""
expect "live user_dir_mounts cannot be read: refused" refused

# workload.low_utilization_enable: .env wins, otherwise the running release keeps its value, so an
# upgrade never silently stops enforcing the low GPU utilization policies.
low_util() { grep -qE "^ +low_utilization_enable: $1\$" "$OUT/rendered.yaml"; }
run_upgrade "" ""
expect "low_utilization, fresh install: chart default false" low_util false
for jqmode in jq nojq; do
  rp=""; [[ "$jqmode" == "nojq" ]] && rp="$NOJQ"
  RUN_PATH="${rp:-}" run_upgrade '{"workload":{"low_utilization_enable":true}}' ""
  expect "$jqmode, live low_utilization on, no .env key: applied" applied
  expect "$jqmode, live low_utilization on, no .env key: stays on" low_util true
  RUN_PATH="${rp:-}" run_upgrade '{"workload":{"ttl_second":60}}' ""
  expect "$jqmode, live release without the value: chart default false" low_util false
done
run_upgrade '{"workload":{"low_utilization_enable":false}}' 'workload_low_utilization_enable=true'
expect "live off, .env workload_low_utilization_enable=true: applied" applied
expect "live off, .env workload_low_utilization_enable=true: on" low_util true
run_upgrade '{"workload":{"low_utilization_enable":true}}' 'workload_low_utilization_enable=false'
expect "live on, .env workload_low_utilization_enable=false: applied" applied
expect "live on, .env workload_low_utilization_enable=false: off on purpose" low_util false
run_upgrade "" 'workload_low_utilization_enable=yes'
expect "workload_low_utilization_enable=yes: refused" refused
expect "workload_low_utilization_enable=yes: names the key" grep -q 'workload_low_utilization_enable in .env is' "$OUT/log"
FAKE_GET_FAIL=1 run_upgrade '{"workload":{"low_utilization_enable":true}}' "external_user_dir_mounts=false"
expect "live low_utilization cannot be read: refused" refused

# robust.management_cluster: .env wins, otherwise the running release keeps its value, so an upgrade
# never silently leaves the management cluster without its Robust client on a multi-cluster install.
mgmt_cluster() { grep -qE "^ +management_cluster: \"$1\"\$" "$OUT/rendered.yaml"; }
no_mgmt_cluster() { ! grep -q 'management_cluster:' "$OUT/rendered.yaml"; }
run_upgrade "" ""
expect "management cluster, fresh install: applied" applied
expect "management cluster, fresh install: not set" no_mgmt_cluster
for jqmode in jq nojq; do
  rp=""; [[ "$jqmode" == "nojq" ]] && rp="$NOJQ"
  RUN_PATH="${rp:-}" run_upgrade '{"robust":{"management_cluster":"tw-project2"}}' ""
  expect "$jqmode, live management cluster, no .env key: applied" applied
  expect "$jqmode, live management cluster, no .env key: kept" mgmt_cluster tw-project2
  RUN_PATH="${rp:-}" run_upgrade '{"workload":{"ttl_second":60}}' ""
  expect "$jqmode, live release without the value: not set" no_mgmt_cluster
done
run_upgrade '{"robust":{"management_cluster":"tw-project2"}}' 'robust_management_cluster=crusoe'
expect "live management cluster, .env robust_management_cluster: applied" applied
expect "live management cluster, .env robust_management_cluster: wins" mgmt_cluster crusoe
run_upgrade "" 'robust_management_cluster="Bad Name"'
expect "robust_management_cluster='Bad Name': refused" refused
expect "robust_management_cluster='Bad Name': names the key" grep -q 'robust_management_cluster in .env is' "$OUT/log"
FAKE_GET_FAIL=1 run_upgrade '{"robust":{"management_cluster":"tw-project2"}}' "$AUTH_ENV
oidc_login_enable=false
sso_bridge_allowlist='[]'
external_user_dir_mounts=false
workload_low_utilization_enable=false"
expect "live management cluster cannot be read: refused" refused
expect "live management cluster cannot be read: says so" grep -q 'robust.management_cluster is unknown' "$OUT/log"

# console.return_prefixes: .env wins (a JSON array of path prefixes); otherwise the running release keeps
# its list, so an upgrade never silently sends an app added to it back to the console's 404 page.
CRP='console_return_prefixes='"'"'["/dispatron","/autopilot","/binding","/blog-drafts","/claw-api"]'"'"
CRP_RENDERED='return_prefixes: ["/dispatron","/autopilot","/binding","/blog-drafts","/claw-api"]'
no_return_prefixes() { ! grep -q 'return_prefixes:' "$OUT/rendered.yaml"; }
run_upgrade "" ""
expect "return prefixes, fresh install: applied" applied
expect "return prefixes, fresh install: left to the apiserver's default" no_return_prefixes
run_upgrade "" "$CRP"
expect "return prefixes from .env: applied" applied
expect "return prefixes from .env: rendered" rendered "$CRP_RENDERED"
run_upgrade "" "console_return_prefixes="
expect "empty return prefixes is the empty list: rendered" rendered 'return_prefixes: []'
for bad in '/claw-api' '["/"]' '["claw-api"]' '["/claw-api/"]' '["/a/../b"]' '["//evil.example.net"]' '[1]'; do
  run_upgrade "" "console_return_prefixes='$bad'"
  expect "return prefixes $bad: refused" refused
  expect "return prefixes $bad: says so" grep -q 'console_return_prefixes in .env is not a JSON array of path prefixes' "$OUT/log"
done
RUN_PATH="$NOJQ" run_upgrade "" "$CRP"
expect "no jq, return prefixes: refused" refused
expect "no jq, return prefixes: asks for jq" grep -q 'jq is required when .env sets console_return_prefixes' "$OUT/log"
LIVE_CRP='{"console":{"access_contact":"x","return_prefixes":["/dispatron","/autopilot","/binding","/blog-drafts","/claw-api"]}}'
run_upgrade "$LIVE_CRP" ""
expect "live return prefixes, no .env key: applied" applied
expect "live return prefixes, no .env key: kept" rendered "$CRP_RENDERED"
run_upgrade '{"console":{"return_prefixes":[]}}' ""
expect "live empty return prefixes, no .env key: kept empty" rendered 'return_prefixes: []'
run_upgrade '{"console":{"access_contact":"x"}}' ""
expect "live release without return prefixes: left to the apiserver's default" no_return_prefixes
run_upgrade "$LIVE_CRP" "console_return_prefixes='[\"/dispatron\"]'"
expect "live return prefixes, .env wins: rendered" rendered 'return_prefixes: ["/dispatron"]'
RUN_PATH="$NOJQ" run_upgrade "$LIVE_CRP" ""
expect "no jq, live return prefixes, no .env key: refused" refused
expect "no jq, live return prefixes, no .env key: names the key" grep -q 'Add console_return_prefixes to .env' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade '{"console":{"access_contact":"x"}}' ""
expect "no jq, live release without return prefixes: applied" applied
FAKE_GET_FAIL=1 run_upgrade "$LIVE_CRP" "external_user_dir_mounts=false
workload_low_utilization_enable=false"
expect "live return prefixes cannot be read: refused" refused

# apiserver.trusted_proxies: .env wins (a JSON array of IP addresses or CIDRs); otherwise the running
# release keeps its list, and a fresh install trusts none.
ATP='apiserver_trusted_proxies='"'"'["10.0.0.0/8","172.16.0.1","fd00::/8"]'"'"
ATP_RENDERED='trusted_proxies: ["10.0.0.0/8","172.16.0.1","fd00::/8"]'
ATP_EMPTY_WARNING='Warning: apiserver.trusted_proxies is empty'
run_upgrade "" ""
expect "trusted proxies, fresh install: applied" applied
expect "trusted proxies, fresh install: none" rendered 'trusted_proxies: []'
expect "trusted proxies, fresh install: says the list is empty" grep -q "$ATP_EMPTY_WARNING" "$OUT/log"
run_upgrade "" "$ATP"
expect "trusted proxies from .env: applied" applied
expect "trusted proxies from .env: rendered" rendered "$ATP_RENDERED"
expect "trusted proxies from .env: no warning" bash -c '! grep -q "$1" "$2"' _ "$ATP_EMPTY_WARNING" "$OUT/log"
run_upgrade "" "apiserver_trusted_proxies="
expect "empty trusted proxies is the empty list: rendered" rendered 'trusted_proxies: []'
expect "empty trusted proxies in .env: no warning" bash -c '! grep -q "$1" "$2"' _ "$ATP_EMPTY_WARNING" "$OUT/log"
run_upgrade "" "apiserver_trusted_proxies='[\"::1\",\"2001:db8::1/128\",\"1:2:3:4:5:6:7:8\",\"0.0.0.0/0\"]'"
expect "trusted proxies, IPv6 and prefix bounds: rendered" rendered 'trusted_proxies: ["::1","2001:db8::1/128","1:2:3:4:5:6:7:8","0.0.0.0/0"]'
run_upgrade "" "apiserver_trusted_proxies='[\"::ffff:10.1.2.3\",\"64:ff9b::10.1.2.3/96\",\"0:0:0:0:0:ffff:10.1.2.3\"]'"
expect "trusted proxies, IPv6 with a dotted decimal tail: rendered" rendered 'trusted_proxies: ["::ffff:10.1.2.3","64:ff9b::10.1.2.3/96","0:0:0:0:0:ffff:10.1.2.3"]'
for bad in '10.0.0.0/8' '["gateway"]' '["10.0.0.0/8 "]' '["10.0.0/8"]' '[1]' '{"a":"10.0.0.1"}' \
  '["10.0.0.0/33"]' '["999.999.999.999"]' '["10.1.2.3",""]' '["fd00::/129"]' '[":"]' '["1:2"]' '["1::2::3"]' \
  '["1\n::2"]' '["fd00:1\n::/64"]' '["10.1.2.3\n"]' '["1.2.3.4::"]' '["1.2.3.4::1"]' '["::1.2.3.256"]' \
  '["1:2:3:4:5:6:7:1.2.3.4"]'; do
  run_upgrade "" "apiserver_trusted_proxies='$bad'"
  expect "trusted proxies $bad: refused" refused
  expect "trusted proxies $bad: says so" grep -q 'apiserver_trusted_proxies in .env is not a JSON array of IP addresses or CIDRs' "$OUT/log"
done
RUN_PATH="$NOJQ" run_upgrade "" "$ATP"
expect "no jq, trusted proxies: refused" refused
expect "no jq, trusted proxies: asks for jq" grep -q 'jq is required when .env sets apiserver_trusted_proxies' "$OUT/log"
LIVE_ATP='{"apiserver":{"replicas":2,"trusted_proxies":["10.0.0.0/8","172.16.0.1","fd00::/8"]}}'
run_upgrade "$LIVE_ATP" ""
expect "live trusted proxies, no .env key: applied" applied
expect "live trusted proxies, no .env key: kept" rendered "$ATP_RENDERED"
expect "live trusted proxies, no .env key: no warning" bash -c '! grep -q "$1" "$2"' _ "$ATP_EMPTY_WARNING" "$OUT/log"
FAKE_LIST_TAB=1 run_upgrade "$LIVE_ATP" ""
expect "live trusted proxies, release row with a tab: kept" rendered "$ATP_RENDERED"
run_upgrade '{"apiserver":{"replicas":2,"trusted_proxies":"10.0.0.0/8, 172.16.0.1,fd00::/8"}}' ""
expect "live trusted proxies as a comma separated string: kept as a list" rendered "$ATP_RENDERED"
run_upgrade '{"apiserver":{"replicas":2,"trusted_proxies":[]}}' ""
expect "live empty trusted proxies, no .env key: none" rendered 'trusted_proxies: []'
expect "live empty trusted proxies, no .env key: says the list is empty" grep -q "$ATP_EMPTY_WARNING" "$OUT/log"
run_upgrade "$LIVE_ATP" "apiserver_trusted_proxies='[\"10.1.2.3\"]'"
expect "live trusted proxies, .env wins: rendered" rendered 'trusted_proxies: ["10.1.2.3"]'
run_upgrade "$LIVE_ATP" "apiserver_trusted_proxies='[]'"
expect "live trusted proxies, .env empties the list: rendered" rendered 'trusted_proxies: []'
RUN_PATH="$NOJQ" run_upgrade "$LIVE_ATP" ""
expect "no jq, live trusted proxies, no .env key: refused" refused
expect "no jq, live trusted proxies, no .env key: asks for jq" grep -q 'Install jq and run the upgrade again' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade '{"apiserver":{"replicas":2,"trusted_proxies":"10.0.0.0/8,172.16.0.1"}}' ""
expect "no jq, live trusted proxies as a string, no .env key: refused" refused
RUN_PATH="$NOJQ" run_upgrade '{"apiserver":{"replicas":2,"trusted_proxies":[]}}' ""
expect "no jq, live release without trusted proxies: applied" applied
RUN_PATH="$NOJQ" run_upgrade '{"apiserver":{"replicas":2,"trusted_proxies":""}}' ""
expect "no jq, live empty string of trusted proxies: applied" applied
FAKE_GET_FAIL=1 run_upgrade "$LIVE_ATP" "$AUTH_ENV
oidc_login_enable=false
sso_bridge_allowlist='[]'
external_user_dir_mounts=true
workload_low_utilization_enable=true
robust_management_cluster=tw-project2
console_return_prefixes='[]'"
expect "live trusted proxies cannot be read: refused" refused
expect "live trusted proxies cannot be read: says so" grep -q 'apiserver.trusted_proxies is unknown' "$OUT/log"

# dataplane.debug_agent.users: .env wins (a JSON array of user ids); otherwise the running release keeps
# its list, and a fresh install lists none. rate and burst stay the chart's values.
debug_agent_has() { # debug_agent_has <line>: the rendered dataplane.debug_agent holds that line
  awk '/^      debug_agent:$/ {a = 1; next} a && !/^        / {a = 0} a' "$OUT/rendered.yaml" | grep -qxF -- "        $1"
}
DAU='dataplane_debug_agent_users='"'"'["57938d0501931c23b57174e37b83b601","user-b"]'"'"
DAU_RENDERED='users: ["57938d0501931c23b57174e37b83b601","user-b"]'
run_upgrade "" ""
expect "debug agent users, fresh install: applied" applied
expect "debug agent users, fresh install: none" debug_agent_has 'users: []'
expect "debug agent users, fresh install: chart rate" debug_agent_has 'rate: 5'
expect "debug agent users, fresh install: chart burst" debug_agent_has 'burst: 5'
run_upgrade "" "$DAU"
expect "debug agent users from .env: applied" applied
expect "debug agent users from .env: rendered" debug_agent_has "$DAU_RENDERED"
expect "debug agent users from .env: chart rate" debug_agent_has 'rate: 5'
expect "debug agent users from .env: chart burst" debug_agent_has 'burst: 5'
run_upgrade "" "dataplane_debug_agent_users="
expect "empty debug agent users is the empty list: applied" applied
expect "empty debug agent users is the empty list: rendered" debug_agent_has 'users: []'
for bad in 'user-a' '"user-a"' '{"a":"user-a"}' '[1]' '["user-a",""]' '["user a"]' '["user-a\n"]'; do
  run_upgrade "" "dataplane_debug_agent_users='$bad'"
  expect "debug agent users $bad: refused" refused
  expect "debug agent users $bad: says so" grep -q 'dataplane_debug_agent_users in .env is not a JSON array of user ids' "$OUT/log"
done
RUN_PATH="$NOJQ" run_upgrade "" "$DAU"
expect "no jq, debug agent users: refused" refused
expect "no jq, debug agent users: asks for jq" grep -q 'jq is required when .env sets dataplane_debug_agent_users' "$OUT/log"
LIVE_DAU='{"apiserver":{"replicas":2},"dataplane":{"debug_agent":{"users":["57938d0501931c23b57174e37b83b601","user-b"]}}}'
run_upgrade "$LIVE_DAU" ""
expect "live debug agent users, no .env key: applied" applied
expect "live debug agent users, no .env key: kept" debug_agent_has "$DAU_RENDERED"
expect "live debug agent users, no .env key: chart rate" debug_agent_has 'rate: 5'
FAKE_LIST_TAB=1 run_upgrade "$LIVE_DAU" ""
expect "live debug agent users, release row with a tab: kept" debug_agent_has "$DAU_RENDERED"
run_upgrade '{"dataplane":{"debug_agent":{"users":"57938d0501931c23b57174e37b83b601, user-b,"}}}' ""
expect "live debug agent users as a comma separated string: kept as a list" debug_agent_has "$DAU_RENDERED"
run_upgrade '{"dataplane":{"debug_agent":{"users":"user-a"}}}' ""
expect "live debug agent users as one string: kept as a list" debug_agent_has 'users: ["user-a"]'
for live in '{"dataplane":{"debug_agent":{"users":[]}}}' '{"dataplane":{"debug_agent":{"users":""}}}' \
  '{"dataplane":{"debug_agent":{"users":null}}}' '{"dataplane":{"debug_agent":{"rate":5}}}' \
  '{"dataplane":{"debug_agent":null}}' '{"dataplane":null}' '{"apiserver":{"replicas":2}}'; do
  run_upgrade "$live" ""
  expect "live $live, no .env key: applied" applied
  expect "live $live, no .env key: none" debug_agent_has 'users: []'
  RUN_PATH="$NOJQ" run_upgrade "$live" ""
  expect "no jq, live $live, no .env key: applied" applied
done
run_upgrade "$LIVE_DAU" "dataplane_debug_agent_users='[\"user-c\"]'"
expect "live debug agent users, .env wins: rendered" debug_agent_has 'users: ["user-c"]'
run_upgrade "$LIVE_DAU" "dataplane_debug_agent_users='[]'"
expect "live debug agent users, .env empties the list: rendered" debug_agent_has 'users: []'
RUN_PATH="$NOJQ" run_upgrade "$LIVE_DAU" ""
expect "no jq, live debug agent users, no .env key: refused" refused
expect "no jq, live debug agent users, no .env key: asks for jq" grep -q 'runs with dataplane.debug_agent.users' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade '{"dataplane":{"debug_agent":{"users":"user-a,user-b"}}}' ""
expect "no jq, live debug agent users as a string, no .env key: refused" refused
RUN_PATH="$NOJQ" run_upgrade '{"dataplane":{"alerts":{"users":["user-a"]},"debug_agent":{"rate":5},"viewers":{"users":["user-b"]}},"other":{"debug_agent":{"users":["user-c"]}}}' ""
expect "no jq, users of other keys only: applied" applied
FAKE_GET_FAIL=1 run_upgrade "$LIVE_DAU" "$AUTH_ENV
oidc_login_enable=false
sso_bridge_allowlist='[]'
external_user_dir_mounts=true
workload_low_utilization_enable=true
robust_management_cluster=tw-project2
console_return_prefixes='[]'
apiserver_trusted_proxies='[]'"
expect "live debug agent users cannot be read: refused" refused
expect "live debug agent users cannot be read: says so" grep -q 'dataplane.debug_agent.users is unknown' "$OUT/log"

# ops_agent: each list of .env (a JSON array of client ids) wins; a list that .env leaves out stays as the running
# release has it, and a fresh install lists none.
ops_agent_is() { # ops_agent_is <client_ids> <via_client_ids>: the rendered ops_agent holds these lists
  [[ "$(awk '/^    ops_agent:$/ {a = 1; next} a && !/^      / {a = 0} a' "$OUT/rendered.yaml")" == \
    "      client_ids: $1
      via_client_ids: $2" ]]
}
OPS='ops_agent_client_ids='"'"'["svc-ops"]'"'"
VIA='ops_agent_via_client_ids='"'"'["svc-claw"]'"'"
run_upgrade "" ""
expect "ops agent, fresh install: none" ops_agent_is '[]' '[]'
run_upgrade "" "$OPS
$VIA"
expect "ops agent from .env: applied" applied
expect "ops agent from .env: rendered" ops_agent_is '["svc-ops"]' '["svc-claw"]'
run_upgrade "" "ops_agent_client_ids="
expect "empty ops agent clients are the empty list" ops_agent_is '[]' '[]'
for bad in 'svc-ops' '{"a":"svc-ops"}' '[1]' '["svc-ops",""]' '["svc ops"]'; do
  for key in ops_agent_client_ids ops_agent_via_client_ids; do
    run_upgrade "" "$key='$bad'"
    expect "$key $bad: refused" refused
    expect "$key $bad: says so" grep -q "$key in .env is not a JSON array of client ids" "$OUT/log"
  done
done
LIVE_OPS='{"ops_agent":{"client_ids":["svc-ops"],"via_client_ids":["svc-claw"]}}'
run_upgrade "$LIVE_OPS" ""
expect "live ops agent, no .env key: applied" applied
expect "live ops agent, no .env key: kept" ops_agent_is '["svc-ops"]' '["svc-claw"]'
run_upgrade "$LIVE_OPS" 'ops_agent_client_ids='"'"'["svc-new"]'"'"
expect "live ops agent, one .env key: only that list changes" ops_agent_is '["svc-new"]' '["svc-claw"]'
run_upgrade "$LIVE_OPS" "ops_agent_client_ids='[]'
ops_agent_via_client_ids='[]'"
expect "live ops agent, .env empties the lists" ops_agent_is '[]' '[]'
run_upgrade '{"ops_agent":{"client_ids":"svc-a, svc-b"}}' ""
expect "live ops agent as a comma separated string: kept as a list" ops_agent_is '["svc-a","svc-b"]' '[]'
for live in '{"ops_agent":{"client_ids":[]}}' '{"ops_agent":null}' '{"apiserver":{"replicas":2}}'; do
  run_upgrade "$live" ""
  expect "live $live, no .env key: none" ops_agent_is '[]' '[]'
  RUN_PATH="$NOJQ" run_upgrade "$live" ""
  expect "no jq, live $live, no .env key: applied" applied
done
RUN_PATH="$NOJQ" run_upgrade "" "$OPS"
expect "no jq, ops agent in .env: refused" refused
RUN_PATH="$NOJQ" run_upgrade "$LIVE_OPS" ""
expect "no jq, live ops agent: refused" refused
expect "no jq, live ops agent: asks for jq" grep -q 'runs with ops_agent clients' "$OUT/log"

# cluster_nets: per-cluster NICs reach the rendered workload templates. Every listed cluster has its own templates,
# and default_cluster names the one whose templates serve a cluster that is not listed.
CN='cluster_nets='"'"'{"crusoe":{"ethernet_nic":"eth9","rdma_nic":"rdma8,rdma9"},"ccs300":{"ethernet_nic":"bond0.2142","rdma_nic":"bnxt_re0,bnxt_re1"},"half":{"rdma_nic":"mlx5_0"}}'"'"
DC="default_cluster=crusoe"
template_has() { # template_has <template name> <string>: the rendered ConfigMap of that name holds the string
  python3 - "$OUT/rendered.yaml" "$1" "$2" <<'PY'
import sys
docs = open(sys.argv[1]).read().split("\n---\n")
sys.exit(0 if any("\n  name: " + sys.argv[2] + "\n" in d and sys.argv[3] in d for d in docs) else 1)
PY
}
template_lacks() { # template_lacks <template name> <string>: the rendered ConfigMap of that name does not hold the string
  python3 - "$OUT/rendered.yaml" "$1" "$2" <<'PY'
import sys
docs = open(sys.argv[1]).read().split("\n---\n")
sys.exit(0 if any("\n  name: " + sys.argv[2] + "\n" in d and sys.argv[3] not in d for d in docs) else 1)
PY
}
no_unlabeled_template() { ! grep -qx '  name: amd-pytorch-job-template' "$OUT/rendered.yaml"; }
no_cluster_template() { ! grep -q 'name: amd-pytorch-job-template-' "$OUT/rendered.yaml"; }
run_upgrade "" ""
expect "cluster nets unset: applied" applied
expect "cluster nets unset: no per-cluster template" no_cluster_template
run_upgrade "" "$CN
$DC"
expect "cluster nets: applied" applied
expect "cluster nets: no unlabeled template is rendered" no_unlabeled_template
expect "cluster nets: crusoe is the default template" template_has amd-pytorch-job-template-crusoe 'primus-safe.workload.default: "true"'
expect "cluster nets: ccs300 is not the default template" template_lacks amd-pytorch-job-template-ccs300 'primus-safe.workload.default'
expect "cluster nets: ccs300 socket interface" template_has amd-pytorch-job-template-ccs300 'value: "bond0.2142"'
expect "cluster nets: ccs300 ib hca" template_has amd-pytorch-job-template-ccs300 'value: "bnxt_re0,bnxt_re1"'
expect "cluster nets: ccs300 label" template_has amd-pytorch-job-template-ccs300 'primus-safe.cluster.id: "ccs300"'
expect "cluster nets: crusoe socket interface" template_has amd-pytorch-job-template-crusoe 'value: "eth9"'
expect "cluster nets: crusoe ib hca" template_has amd-pytorch-job-template-crusoe 'value: "rdma8,rdma9"'
expect "cluster nets: a NIC left out keeps the default" template_has amd-pytorch-job-template-half 'value: "eth0"'
expect "cluster nets: a NIC set is used" template_has amd-pytorch-job-template-half 'value: "mlx5_0"'
for bad in '[]' '"crusoe"' '{"Crusoe":{"rdma_nic":"a"}}' '{"a":{}}' '{"a":"eth0"}' '{"a":{"other":"x"}}' '{"a":{"rdma_nic":"a b"}}' '{"a":{"rdma_nic":1}}'; do
  run_upgrade "" "cluster_nets='$bad'
$DC"
  expect "cluster nets $bad: refused" refused
  expect "cluster nets $bad: says so" grep -q 'cluster_nets in .env is not a JSON object' "$OUT/log"
done
run_upgrade "" "$CN"
expect "cluster nets without default_cluster: refused" refused
expect "cluster nets without default_cluster: says so" grep -q 'default_cluster in .env is required with cluster_nets' "$OUT/log"
run_upgrade "" "$CN
default_cluster=nope"
expect "default_cluster not listed: refused" refused
expect "default_cluster not listed: says so" grep -q 'default_cluster in .env must be one of the cluster_nets keys' "$OUT/log"
run_upgrade "" "$DC"
expect "default_cluster without cluster_nets: refused" refused
expect "default_cluster without cluster_nets: says so" grep -q 'default_cluster in .env needs cluster_nets' "$OUT/log"
RUN_PATH="$NOJQ" run_upgrade "" "$CN
$DC"
expect "no jq, cluster nets: refused" refused
expect "no jq, cluster nets: asks for jq" grep -q 'jq is required when .env sets cluster_nets' "$OUT/log"
# ethernet_nic and rdma_nic that .env leaves out take the default_cluster's values in cluster_nets.
CN2='cluster_nets='"'"'{"crusoe":{"ethernet_nic":"eth9","rdma_nic":"rdma8,rdma9"},"bare":{"ethernet_nic":"bond9"},"solo":{"rdma_nic":"mlx9"}}'"'"
NO_NIC_ENV="$(grep -vE '^(ethernet|rdma)_nic=' <<<"$BASE_ENV")"
ENV_BASE="$NO_NIC_ENV" run_upgrade "" "$CN2
$DC"
expect "nics left out of .env: applied" applied
expect "nics left out of .env: a missing rdma_nic takes the default cluster's" template_has amd-pytorch-job-template-bare 'value: "rdma8,rdma9"'
expect "nics left out of .env: a missing ethernet_nic takes the default cluster's" template_has amd-pytorch-job-template-solo 'value: "eth9"'
expect "nics left out of .env: the cluster's own NIC is kept" template_has amd-pytorch-job-template-bare 'value: "bond9"'
CN_NO_ETH='cluster_nets='"'"'{"crusoe":{"rdma_nic":"rdma0"}}'"'"
ENV_BASE="$NO_NIC_ENV" run_upgrade "" "$CN_NO_ETH
$DC"
expect "nics left out of .env, default cluster has no ethernet_nic: refused" refused
expect "nics left out of .env, default cluster has no ethernet_nic: says so" grep -q 'ethernet_nic in .env is required' "$OUT/log"
run_upgrade "$LIVE_BUILTIN" "$SSO_ON
$AUTH_ENV
$ALLOW
$CRP"
expect "return prefixes with auth keys and allowlist: applied" applied
expect "return prefixes with auth keys and allowlist: prefixes rendered" rendered "$CRP_RENDERED"
expect "return prefixes with auth keys and allowlist: allowlist rendered" rendered 'bridge_allowlist: ["http://localhost:5173","http://127.0.0.1:5173"]'
expect "return prefixes with auth keys and allowlist: auth rendered" rendered 'mode: "external"'

# sandbox_admission_actor turns on the whole assertion check, not only enabled and actor.
admission_has() { awk '/^      admission:$/ {f = 1; next} f && !/^        / {f = 0} f' "$OUT/rendered.yaml" | grep -qxF -- "        $1"; }
export FAKE_SANDBOX_CLIENT_ID=svc-from-secret
run_upgrade "" "sandbox_admission_actor=svc-test"
expect "sandbox admission actor: applied" applied
expect "sandbox admission actor: enabled" admission_has 'enabled: true'
expect "sandbox admission actor: actor" admission_has 'actor: "svc-test"'
expect "sandbox admission actor: creator" admission_has 'creator: "system:serviceaccount:agent-sandbox-system:agent-sandbox-controlplane"'
expect "sandbox admission actor: audience" admission_has 'audience: "agent-sandbox-admission"'
expect "sandbox admission actor: token_type" admission_has 'token_type: "assertion+jwt"'
expect "sandbox admission actor: algorithm" admission_has 'algorithm: "ES256"'
expect "sandbox admission actor: detail_type" admission_has 'detail_type: "agent-sandbox-workload"'
expect "sandbox admission actor: annotation" admission_has 'annotation: "agent-sandbox.io/identity-attestation"'
expect "sandbox admission actor: every kind" admission_has 'kind: ""'
# Without sandbox_admission_actor the client id of the sandbox control plane identity Secret is the actor.
run_upgrade "" ""
expect "sandbox admission secret actor: applied" applied
expect "sandbox admission secret actor: enabled" admission_has 'enabled: true'
expect "sandbox admission secret actor: actor" admission_has 'actor: "svc-from-secret"'
FAKE_SANDBOX_CLIENT_ID='svc"bad'
run_upgrade "" ""
expect "sandbox admission malformed secret actor: applied" applied
expect "sandbox admission malformed secret actor: stays off" admission_has 'enabled: false'
unset FAKE_SANDBOX_CLIENT_ID
run_upgrade "" ""
expect "no sandbox admission actor: applied" applied
expect "no sandbox admission actor: stays off" admission_has 'enabled: false'
expect "no sandbox admission actor: no actor" admission_has 'actor: ""'
run_upgrade "" "sandbox_admission_actor=svc-test
sandbox_admission_enabled=false"
expect "sandbox admission turned off: applied" applied
expect "sandbox admission turned off: stays off" admission_has 'enabled: false'
# A refused read of the identity Secret stops the upgrade instead of turning admission off.
export FAKE_SANDBOX_SECRET_FORBIDDEN=1
run_upgrade "" ""
upgrade_stopped() { [[ $RC -ne 0 ]] && ! grep -q 'helm upgrade' "$FAKE_LOG" && grep -q 'sandbox_admission_actor' "$OUT/log"; }
expect "sandbox admission secret refused: stopped" upgrade_stopped
run_upgrade "" "sandbox_admission_actor=svc-test"
expect "sandbox admission secret refused, actor in .env: applied" applied
expect "sandbox admission secret refused, actor in .env: enabled" admission_has 'enabled: true'
run_upgrade "" "sandbox_admission_enabled=false"
expect "sandbox admission secret refused, turned off: applied" applied
expect "sandbox admission secret refused, turned off: stays off" admission_has 'enabled: false'
unset FAKE_SANDBOX_SECRET_FORBIDDEN

# The control plane Deployment names the identity client Secret; one that names none keeps admission off.
export FAKE_SANDBOX_CLIENT_ID=svc-renamed FAKE_SANDBOX_SECRET_NAME=claw-identity FAKE_CONTROLPLANE_SECRET_REF=claw-identity
run_upgrade "" ""
expect "sandbox admission renamed secret: applied" applied
expect "sandbox admission renamed secret: enabled" admission_has 'enabled: true'
expect "sandbox admission renamed secret: actor" admission_has 'actor: "svc-renamed"'
FAKE_CONTROLPLANE_SECRET_REF=-
run_upgrade "" ""
expect "sandbox admission no identity client: applied" applied
expect "sandbox admission no identity client: stays off" admission_has 'enabled: false'
expect "sandbox admission no identity client: no secret read" bash -c '! grep -q "get secret" "$1"' _ "$FAKE_LOG"
FAKE_CONTROLPLANE_SECRET_REF=forbidden
run_upgrade "" ""
expect "sandbox admission deployment refused: stopped" upgrade_stopped
# The Deployment names the key of the client id too; a Secret without that key keeps admission off and says so.
export FAKE_CONTROLPLANE_SECRET_REF=claw-identity:id FAKE_SANDBOX_SECRET_KEY=id
run_upgrade "" ""
expect "sandbox admission renamed key: applied" applied
expect "sandbox admission renamed key: actor" admission_has 'actor: "svc-renamed"'
FAKE_SANDBOX_SECRET_KEY=client_id
run_upgrade "" ""
expect "sandbox admission missing key: applied" applied
expect "sandbox admission missing key: stays off" admission_has 'enabled: false'
expect "sandbox admission missing key: warns" grep -q 'Secret agent-sandbox-system/claw-identity has no id' "$OUT/log"
unset FAKE_SANDBOX_CLIENT_ID FAKE_SANDBOX_SECRET_NAME FAKE_SANDBOX_SECRET_KEY FAKE_CONTROLPLANE_SECRET_REF

# The chart reads enabled as a string too, and a change of the webhooks config rolls the webhooks pods.
chart_admission() { "$REAL_HELM" template t "$W/charts/primus-safe" -n primus-safe "$@" > "$W/chart.yaml"; }
chart_has() { awk '/^      admission:$/ {f = 1; next} f && !/^        / {f = 0} f' "$W/chart.yaml" | grep -qxF -- "        $1"; }
webhooks_checksum() { awk '/^# Source: primus-safe\/templates\/webhooks\/deployment.yaml$/ {f = 1} f && /checksum\/config:/ {print $2; exit}' "$W/chart.yaml"; }
chart_admission --set sandbox.admission.actor=svc-x --set-string sandbox.admission.enabled=false
expect "chart: enabled \"false\" string stays off" chart_has 'enabled: false'
chart_admission
OFF_SUM="$(webhooks_checksum)"
chart_admission --set sandbox.admission.actor=svc-x
ON_SUM="$(webhooks_checksum)"
expect "chart: webhooks pods carry a config checksum" test -n "$OFF_SUM"
expect "chart: an admission change changes the checksum" test "$OFF_SUM" != "$ON_SUM"

echo
if ((FAILS > 0)); then
  echo "$FAILS check(s) failed; logs are in $W until this shell exits"
  trap - EXIT
  exit 1
fi
echo "all checks passed"
