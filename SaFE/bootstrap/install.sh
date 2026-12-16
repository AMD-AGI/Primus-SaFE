#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -euo pipefail
if ! command -v helm &> /dev/null; then
  echo "Error: helm command not found. Please install it first."
  exit 1
fi

if ! command -v kubectl &> /dev/null; then
  echo "Error: kubectl command not found. Please install it first."
  exit 1
fi

# Optional settings that have no prompt: read from the environment (for example
# `sandbox_env_secret=sandbox-env ./install.sh`) and saved to .env, so upgrade.sh keeps them.
# See docs/installation/upgrade.md for each.
sandbox_extra_ca_secret="${sandbox_extra_ca_secret:-}"
sandbox_env_secret="${sandbox_env_secret:-}"
sandbox_admission_actor="${sandbox_admission_actor:-}"
sandbox_admission_enabled="${sandbox_admission_enabled:-}"
# The only accepted name is the one the apiserver and resource-manager always reserve (the chart
# refuses any other); checked here, before anything is installed.
if [[ -n "$sandbox_env_secret" && "$sandbox_env_secret" != "sandbox-env" ]]; then
  echo "Error: sandbox_env_secret '$sandbox_env_secret' is not supported: set it to sandbox-env or leave it empty" >&2
  exit 1
fi
web_root_redirect="${web_root_redirect:-}"
workload_low_utilization_enable="${workload_low_utilization_enable:-}"
if [[ -n "$workload_low_utilization_enable" && "$workload_low_utilization_enable" != "true" && "$workload_low_utilization_enable" != "false" ]]; then
  echo "Error: workload_low_utilization_enable is '$workload_low_utilization_enable'; set it to true or false" >&2
  exit 1
fi
# Name of the Cluster CR SaFE runs in (robust.management_cluster); empty lets SaFE work it out.
robust_management_cluster="${robust_management_cluster:-}"
if [[ -n "$robust_management_cluster" && ! "$robust_management_cluster" =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ ]]; then
  echo "Error: robust_management_cluster is '$robust_management_cluster'; set it to the name of a Cluster CR" >&2
  exit 1
fi

# Do not modify the value of namespace
NAMESPACE="primus-safe"

# Create namespace if it doesn't exist (ignore error if already exists)
kubectl create namespace "$NAMESPACE" 2>/dev/null || true

get_input_with_default() {
  local prompt="$1"
  local default_value="$2"
  local input
  read -rp "$prompt" input
  input=$(echo "$input" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  if [ -z "$input" ]; then
      echo "$default_value"
  else
      echo "$input"
  fi
}

get_secret_input_with_default() {
  local prompt="$1"
  local default_value="$2"
  local input
  read -rsp "$prompt" input
  printf '\n' >&2
  input=$(echo "$input" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  if [ -z "$input" ]; then
      echo "$default_value"
  else
      echo "$input"
  fi
}

convert_to_boolean() {
  local value="$1"
  if [[ "$value" == "y" ]]; then
      echo "true"
  else
      echo "false"
  fi
}

# Record an introspection client Secret that already exists in this namespace.
# The chart mounts auth.client_secret from this namespace.
ensure_identity_auth_secret() {
  local target="primus-safe-auth-client"
  if kubectl get secret "$target" -n "$NAMESPACE" >/dev/null 2>&1; then
    echo "Auth client secret $target is present in namespace \"$NAMESPACE\"."
    auth_client_secret_installed="$target"
  fi
}

ensure_opensearch_secret() {
  local secret_name="$1"
  local username="$2"
  local password="$3"

  if kubectl get secret "$secret_name" -n "$NAMESPACE" >/dev/null 2>&1; then
    echo "⚠️ OpenSearch secret $secret_name already exists in namespace \"$NAMESPACE\", keeping existing secret."
    return
  fi

  kubectl create secret generic "$secret_name" \
    --namespace="$NAMESPACE" \
    --from-literal=username="$username" \
    --from-literal=password="$password" \
    --dry-run=client -o yaml | kubectl apply -f - \
    && kubectl label secret "$secret_name" -n "$NAMESPACE" primus-safe.secret.type=opensearch primus-safe.display.name="$secret_name" --overwrite
  echo "✅ OpenSearch secret($secret_name) created in namespace \"$NAMESPACE\""
}

ensure_higress_tls_secret() {
  if [[ "$ingress" != "higress" ]] || [[ -z "$sub_domain" ]]; then
    return
  fi

  local tls_secret="default"
  local domain="primus-safe.amd.com"
  local console_host="${sub_domain}.${domain}"
  local apiserver_host="apiserver.${console_host}"
  local tls_crt=""
  local tls_key=""

  if kubectl get secret "$tls_secret" -n "$NAMESPACE" >/dev/null 2>&1; then
    tls_crt=$(kubectl get secret "$tls_secret" -n "$NAMESPACE" -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)
    tls_key=$(kubectl get secret "$tls_secret" -n "$NAMESPACE" -o jsonpath='{.data.tls\.key}' 2>/dev/null || true)
    if [[ -n "$tls_crt" ]] && [[ -n "$tls_key" ]]; then
      echo "⚠️ TLS secret $tls_secret already exists in namespace \"$NAMESPACE\", keeping existing certificate."
      return
    fi
    echo "⚠️ TLS secret $tls_secret exists but is missing tls.crt or tls.key, regenerating..."
  fi

  if ! command -v openssl &> /dev/null; then
    echo "Error: openssl command not found. It is required to generate Higress TLS secret '$tls_secret'."
    exit 1
  fi

  local tmpdir
  tmpdir=$(mktemp -d)
  cat > "$tmpdir/openssl.cnf" <<EOF
[req]
distinguished_name = req_distinguished_name
prompt = no

[req_distinguished_name]
CN = ${console_host}

[v3_req]
subjectAltName = @alt_names

[alt_names]
DNS.1 = ${console_host}
DNS.2 = ${apiserver_host}
EOF

  openssl req -x509 -nodes -newkey rsa:2048 -days 3650 \
    -keyout "$tmpdir/tls.key" \
    -out "$tmpdir/tls.crt" \
    -subj "/CN=${console_host}" \
    -config "$tmpdir/openssl.cnf" \
    -extensions v3_req >/dev/null 2>&1

  kubectl create secret tls "$tls_secret" \
    --namespace="$NAMESPACE" \
    --cert="$tmpdir/tls.crt" \
    --key="$tmpdir/tls.key" \
    --dry-run=client -o yaml | kubectl apply -f -
  rm -rf "$tmpdir"
  echo "✅ TLS secret($tls_secret) created for ${console_host} and ${apiserver_host}"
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

install_or_upgrade_helm_chart() {
  local chart_name="$1"
  local values_yaml="$2"
  local chart_path="./$chart_name"

  # Check if release exists but is not in deployed state (failed/pending-install)
  if helm list -n "$NAMESPACE" -q | grep -qx "$chart_name"; then
    local status=$(helm status "$chart_name" -n "$NAMESPACE" -o json 2>/dev/null | grep -o '"status":"[^"]*"' | cut -d'"' -f4)
    if [ "$status" != "deployed" ]; then
      echo "⚠️  Release $chart_name exists in '$status' state, cleaning up..."
      helm uninstall "$chart_name" -n "$NAMESPACE" --no-hooks 2>/dev/null || true
    fi
  fi

  helm upgrade --install "$chart_name" "$chart_path" -n "$NAMESPACE" -f $values_yaml --create-namespace
  echo "✅ $chart_name installed in namespace("$NAMESPACE")"
  echo
}

echo "============================"
echo "🔧 Step 1: Input Parameters"
echo "============================"

shopt -s nocasematch

default_ethernet_nic="eno0"
default_rdma_nic="rdma0,rdma1,rdma2,rdma3,rdma4,rdma5,rdma6,rdma7"
default_cluster_scale="small"
default_storage_class="local-path"

ethernet_nic=$(get_input_with_default "Enter ethernet nic($default_ethernet_nic): " "$default_ethernet_nic")
rdma_nic=$(get_input_with_default "Enter rdma nic($default_rdma_nic): " "$default_rdma_nic")
cluster_scale=$(get_input_with_default "Enter cluster scale, choose 'small/medium/large' ($default_cluster_scale): " "$default_cluster_scale")
storage_class=$(get_input_with_default "Enter storage class($default_storage_class): " "$default_storage_class")
lens_enable="false"

support_s3=$(get_input_with_default "Support S3 ? (y/n): " "n")
s3_enable=$(convert_to_boolean "$support_s3")
s3_endpoint=""
s3_bucket=""
s3_access_key=""
s3_secret_key=""
if [[ "$s3_enable" == "true" ]]; then
  s3_endpoint=$(get_input_with_default "Enter S3 endpoint (empty to disable S3): " "")
  s3_bucket=$(get_input_with_default "Enter S3 bucket(empty to disable S3): " "")
  s3_access_key=$(get_input_with_default "Enter S3 access-key(empty to disable S3): " "")
  s3_secret_key=$(get_input_with_default "Enter S3 secret-key(empty to disable S3): " "")
fi

build_image_secret=$(get_input_with_default "Create image pull secret ? (y/n): " "n")
image_registry=""
image_username=""
image_password=""
if [[ "$build_image_secret" == "y" ]]; then
  image_registry=$(get_input_with_default "Enter image registry (e.g. registry.example.com): " "")
  image_username=$(get_input_with_default "Enter image registry username: " "")
  image_password=$(get_input_with_default "Enter image registry password: " "")
fi

ingress=$(get_input_with_default "Enter the ingress name (nginx/higress): " "nginx")
sub_domain=""
if [[ "$ingress" == "higress" ]]; then
  sub_domain=$(get_input_with_default "Enter cluster name(lowercase with hyphen): " "amd")
fi

support_sso=$(get_input_with_default "Support SSO ? (y/n): " "n")
sso_enable=$(convert_to_boolean "$support_sso")
sso_endpoint=""
sso_client_id=""
sso_client_secret=""
sso_redirect_uri=""
if [[ "$sso_enable" == "true" ]]; then
  sso_endpoint=$(get_input_with_default "Enter SSO endpoint (empty to disable SSO): " "")
  sso_client_id=$(get_input_with_default "Enter SSO client id(empty to disable SSO): " "")
  sso_client_secret=$(get_input_with_default "Enter SSO client secret(empty to disable SSO): " "")
  sso_redirect_uri=$(get_input_with_default "Enter SSO redirect uri(empty to disable SSO): " "")
fi

opensearch_secret="primus-safe-opensearch-config"
opensearch_username=$(get_input_with_default "Enter OpenSearch username (empty if not required): " "")
opensearch_password=$(get_secret_input_with_default "Enter OpenSearch password (empty if not required): " "")

csi_volume_handle=$(get_input_with_default "Enter csi volume handle? (empty to disable pfs for workspace): " "")
install_node_agent=$(get_input_with_default "install node-agent ? (y/n): " "n")

helm_registry="registry-1.docker.io"
proxy_image_registry=""
if [[ -n "$sub_domain" ]]; then
  harbor_host="harbor.${sub_domain}.primus-safe.amd.com"
  if kubectl get ns harbor &>/dev/null && \
     kubectl get ep -n harbor harbor-core -o jsonpath='{.subsets[0].addresses[0].ip}' &>/dev/null 2>&1; then
    helm_registry="${harbor_host}/proxy"
    proxy_image_registry="${harbor_host}/proxy"
    echo "✅ Harbor detected at ${harbor_host}, using proxy cache mode"
  else
    echo "✅ Harbor not detected, using public registry mode"
  fi
fi

echo "✅ Ethernet nic: \"$ethernet_nic\""
echo "✅ Rdma nic: \"$rdma_nic\""
echo "✅ Cluster Scale: \"$cluster_scale\""
echo "✅ Storage Class: \"$storage_class\""
echo "✅ Robust data-plane: managed via AddonTemplate"
echo "✅ Support Primus-s3: \"$s3_enable\""
if [[ "$s3_enable" == "true" ]]; then
  echo "✅ S3 Endpoint: \"$s3_endpoint\""
  echo "✅ S3 Bucket: \"$s3_bucket\""
  echo "✅ S3 Access Key: \"$s3_access_key\""
  echo "✅ S3 Secret Key: \"$s3_secret_key\""
fi
if [[ "$build_image_secret" == "y" ]]; then
  echo "✅ Image registry: \"$image_registry\""
  echo "✅ Image username: \"$image_username\""
fi
echo "✅ Ingress Name: \"$ingress\""
if [[ "$ingress" == "higress" ]]; then
  echo "✅ Cluster Name: \"$sub_domain\""
fi
if [[ "$sso_enable" == "true" ]]; then
  echo "✅ SSO Endpoint: \"$sso_endpoint\""
  echo "✅ SSO Client ID: \"$sso_client_id\""
  echo "✅ SSO Client Secret: \"$sso_client_secret\""
  echo "✅ SSO Redirect URI: \"$sso_redirect_uri\""
fi
echo "✅ OpenSearch Secret: \"$opensearch_secret\""
echo "✅ CSI Volume Handle: \"$csi_volume_handle\""
echo "✅ Helm Registry: \"$helm_registry\""
echo "✅ Image Registry: \"$proxy_image_registry\""
echo "✅ Sandbox Extra CA Secret: \"$sandbox_extra_ca_secret\""
echo "✅ Sandbox Env Secret: \"$sandbox_env_secret\""
echo "✅ Web Root Redirect: \"$web_root_redirect\""
echo "✅ Sandbox Admission Actor: \"$sandbox_admission_actor\""
echo "✅ Sandbox Admission Enabled: \"$sandbox_admission_enabled\""
echo "✅ Low Utilization Enable: \"${workload_low_utilization_enable:-false}\""
echo "✅ Robust Management Cluster: \"$robust_management_cluster\""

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

echo
echo "============================================================="
echo "🔧 Step 2: generate image-pull-secret, s3-secret, sso-secret"
echo "============================================================="

IMAGE_PULL_SECRET="$NAMESPACE-image"
if kubectl get secret "$IMAGE_PULL_SECRET" -n "$NAMESPACE" >/dev/null 2>&1; then
  echo "⚠️ Image pull secret $IMAGE_PULL_SECRET already exists in namespace \"$NAMESPACE\", overwriting..."
fi
if [[ "$build_image_secret" == "y" ]] && [[ -n "$image_registry" ]] && [[ -n "$image_username" ]] && [[ -n "$image_password" ]]; then
  kubectl create secret docker-registry "$IMAGE_PULL_SECRET" \
    --docker-server="$image_registry" \
    --docker-username="$image_username" \
    --docker-password="$image_password" \
    --namespace="$NAMESPACE" \
    --dry-run=client -o yaml | kubectl apply -f - \
    && kubectl label secret "$IMAGE_PULL_SECRET" -n "$NAMESPACE" primus-safe.secret.type=image primus-safe.display.name="$IMAGE_PULL_SECRET" --overwrite
  echo "✅ Image pull secret($IMAGE_PULL_SECRET) created in namespace \"$NAMESPACE\""
else
  kubectl create secret generic "$IMAGE_PULL_SECRET" \
    --namespace="$NAMESPACE" \
    --from-literal=.dockerconfigjson='{}' \
    --type=kubernetes.io/dockerconfigjson \
    --dry-run=client -o yaml | kubectl apply -f - \
    && kubectl label secret "$IMAGE_PULL_SECRET" -n "$NAMESPACE" primus-safe.secret.type=image primus-safe.display.name="$IMAGE_PULL_SECRET" --overwrite
  echo "✅ Empty Image pull secret($IMAGE_PULL_SECRET) created in namespace \"$NAMESPACE\""
fi

S3_SECRET="$NAMESPACE-s3"
if kubectl get secret "$S3_SECRET" -n "$NAMESPACE" >/dev/null 2>&1; then
  echo "⚠️ Image pull secret $S3_SECRET already exists in namespace \"$NAMESPACE\", overwriting..."
fi
if [[ "$s3_enable" == "true" ]] && [[ -n "$s3_endpoint" ]] && [[ -n "$s3_bucket" ]] && [[ -n "$s3_access_key" ]] && [[ -n "$s3_secret_key" ]]; then
  kubectl create secret generic $S3_SECRET \
    --namespace=$NAMESPACE \
    --from-literal=access_key="$s3_access_key" \
    --from-literal=bucket="$s3_bucket" \
    --from-literal=endpoint="$s3_endpoint" \
    --from-literal=secret_key="$s3_secret_key" \
    --dry-run=client -o yaml | kubectl apply -f -
  echo "✅ S3 secret($S3_SECRET) created in namespace \"$NAMESPACE\""
else
  s3_enable="false"
fi

SSO_SECRET="$NAMESPACE-sso"
if kubectl get secret "$SSO_SECRET" -n "$NAMESPACE" >/dev/null 2>&1; then
  echo "⚠️ Image pull secret $SSO_SECRET already exists in namespace \"$NAMESPACE\", overwriting..."
fi
if [[ "$sso_enable" == "true" ]] && [[ -n "$sso_endpoint" ]] && [[ -n "$sso_client_id" ]] && [[ -n "$sso_client_secret" ]] && [[ -n "$sso_redirect_uri" ]]; then
  kubectl create secret generic $SSO_SECRET \
    --namespace=$NAMESPACE \
    --from-literal=id="$sso_client_id" \
    --from-literal=secret="$sso_client_secret" \
    --from-literal=endpoint="$sso_endpoint" \
    --from-literal=redirect_uri="$sso_redirect_uri" \
    --dry-run=client -o yaml | kubectl apply -f -
  echo "✅ SSO secret($SSO_SECRET) created in namespace \"$NAMESPACE\""
else
  sso_enable="false"
fi

ensure_opensearch_secret "$opensearch_secret" "$opensearch_username" "$opensearch_password"
auth_client_secret_installed=""
ensure_identity_auth_secret
ensure_higress_tls_secret

echo
echo "========================================="
echo "🔧 Step 3: install grafana-operator"
echo "========================================="

cd ../charts/
src_values_yaml="grafana-operator/values.yaml"
if [ ! -f "$src_values_yaml" ]; then
  echo "Error: $src_values_yaml does not exist"
  exit 1
fi
values_yaml="grafana-operator/.values.yaml"
cp "$src_values_yaml" "${values_yaml}"

sed -i "s/imagePullSecrets: \[\]/imagePullSecrets:\n  - name: $IMAGE_PULL_SECRET/" "$values_yaml"
install_or_upgrade_helm_chart "grafana-operator" "$values_yaml"
rm -f "$values_yaml"

echo
echo "========================================="
echo "🔧 Step 4: install primus-safe admin plane"
echo "========================================="

src_values_yaml="primus-safe/values.yaml"
if [ ! -f "$src_values_yaml" ]; then
  echo "Error: $src_values_yaml does not exist"
  exit 1
fi
values_yaml="primus-safe/.values.yaml"
cp "$src_values_yaml" "${values_yaml}"

sed -i "s/csi_volume_handle: \".*\"/csi_volume_handle: \"$csi_volume_handle\"/" "$values_yaml"
sed -i "s/nccl_socket_ifname: \".*\"/nccl_socket_ifname: \"$ethernet_nic\"/" "$values_yaml"
sed -i "s/nccl_ib_hca: \".*\"/nccl_ib_hca: \"$rdma_nic\"/" "$values_yaml"
sed -i "s/replicas: [0-9]*/replicas: $replicas/" "$values_yaml"
sed -i "s/^.*cpu:.*/  cpu: $cpu/" "$values_yaml"
sed -i "s/^.*memory:.*/  memory: $memory/" "$values_yaml"
sed -i "/^apiserver:/,/^[a-z]/ s/^  memory:.*/  memory: $apiserver_memory/" "$values_yaml"
sed -i "s/^.*storage_class:.*/  storage_class: \"$storage_class\"/" "$values_yaml"
sed -i "s/^.*sub_domain:.*/  sub_domain: \"$sub_domain\"/" "$values_yaml"
sed -i '/opensearch:/,/^[a-z]/ s/enable: .*/enable: true/' "$values_yaml"
sed -i '/s3:/,/^[a-z]/ s/enable: .*/enable: '"$s3_enable"'/' "$values_yaml"
if [[ "$s3_enable" == "true" ]]; then
  sed -i '/^s3:/,/^[a-z]/ s#secret: ".*"#secret: "'"$S3_SECRET"'"#' "$values_yaml"
fi
sed -i '/grafana:/,/^[a-z]/ s/enable: .*/enable: false/' "$values_yaml"
sed -i "s/image_pull_secret: \".*\"/image_pull_secret: \"$IMAGE_PULL_SECRET\"/" "$values_yaml"
sed -i "s/ingress: \".*\"/ingress: \"$ingress\"/" "$values_yaml"
if kubectl get secret primus-safe-auth-client -n "$NAMESPACE" >/dev/null 2>&1; then
  sed -i 's/^  client_secret: .*/  client_secret: "primus-safe-auth-client"/' "$values_yaml"
fi
sed -i '/sso:/,/^[a-z]/ s/enable: .*/enable: '"$sso_enable"'/' "$values_yaml"
if [[ "$sso_enable" == "true" ]]; then
  sed -i '/^sso:/,/^[a-z]/ s#secret: ".*"#secret: "'"$SSO_SECRET"'"#' "$values_yaml"
fi
# The same as upgrade.sh, so a fresh install honours them too.
if [[ -n "$sandbox_extra_ca_secret" ]]; then
  sed -i '/^sandbox:/,/^[a-z]/ s/extra_ca_secret: .*/extra_ca_secret: "'"$sandbox_extra_ca_secret"'"/' "$values_yaml"
fi
if [[ -n "$sandbox_env_secret" ]]; then
  sed -i '/^sandbox:/,/^[a-z]/ s/^  env_secret: .*/  env_secret: "'"$sandbox_env_secret"'"/' "$values_yaml"
fi
if [[ -n "$web_root_redirect" ]]; then
  root_redirect=$(printf '%s\n' "$web_root_redirect" | sed 's/[&|\]/\\&/g')
  sed -i '/^web:/,/^[a-z]/ s|root_redirect: .*|root_redirect: "'"$root_redirect"'"|' "$values_yaml"
fi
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
if [[ -n "$workload_low_utilization_enable" ]]; then
  sed -i '/^workload:/,/^[a-z]/ s/^  low_utilization_enable: .*/  low_utilization_enable: '"$workload_low_utilization_enable"'/' "$values_yaml"
fi
if [[ -n "$robust_management_cluster" ]]; then
  sed -i '/^robust:/,/^[a-z]/ s/^  management_cluster: .*/  management_cluster: "'"$robust_management_cluster"'"/' "$values_yaml"
fi

install_or_upgrade_helm_chart "primus-pgo" "$values_yaml"
echo "⏳ Waiting for Postgres Operator pod..."
for i in {1..30}; do
  if kubectl get pods -n "$NAMESPACE" | grep "primus-pgo"| grep -q "Running"; then
    echo "✅ Postgres Operator is running."
    break
  fi
  echo "⏳ [$i/30] Waiting for postgres-operator..."
  sleep 5
done
echo

chart_name="primus-safe"
if helm list -n "$NAMESPACE" -q | grep -qx "$chart_name"; then
  status=$(helm status "$chart_name" -n "$NAMESPACE" -o json 2>/dev/null | grep -o '"status":"[^"]*"' | cut -d'"' -f4)
  if [ "$status" = "deployed" ]; then
    replace_or_create_each "$chart_name/crds"
    mkdir -p output
    helm template "$chart_name" -f "$values_yaml" -n "$NAMESPACE" "$chart_name" --output-dir ./output 1>/dev/null
    kubectl replace -f output/$chart_name/templates/rbac/role.yaml
    kubectl replace -f output/$chart_name/templates/webhooks/manifests.yaml
    echo
    rm -rf output
  fi
fi
install_or_upgrade_helm_chart "$chart_name" "$values_yaml"
rm -f "$values_yaml"
# The console deployment account (see cd-installer-rbac.yaml) is granted with the chart.
kubectl apply -f ../bootstrap/cd-installer-rbac.yaml
if kubectl get namespace agent-sandbox-system >/dev/null 2>&1; then
  kubectl apply -f ../bootstrap/cd-installer-rbac-sandbox.yaml
fi
sleep 10

echo
echo "========================================="
echo "🔧 Step 5: upgrade primus-safe cr"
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


if [[ "$install_node_agent" == "y" ]]; then
  echo
  echo "========================================="
  echo "🔧 Step 6: install primus-safe data plane"
  echo "========================================="

  cd ./node-agent/charts/
  src_values_yaml="node-agent/values.yaml"
  if [ ! -f "$src_values_yaml" ]; then
    echo "Error: $src_values_yaml does not exist"
    exit 1
  fi
  values_yaml="node-agent/.values.yaml"
  cp "$src_values_yaml" "${values_yaml}"

  sed -i "s/nccl_socket_ifname: \".*\"/nccl_socket_ifname: \"$ethernet_nic\"/" "$values_yaml"
  sed -i "s/nccl_ib_hca: \".*\"/nccl_ib_hca: \"$rdma_nic\"/" "$values_yaml"
  sed -i "s/image_pull_secret: \".*\"/image_pull_secret: \"$IMAGE_PULL_SECRET\"/" "$values_yaml"
  sed -i "s/^.*sub_domain:.*/  sub_domain: \"$sub_domain\"/" "$values_yaml"

  install_or_upgrade_helm_chart "node-agent" "$values_yaml"
  rm -f "$values_yaml"
  cd ../../
fi

echo
echo "========================================="
echo "🔧 Step 7: All completed!"
echo "========================================="

cd ./bootstrap
cat > .env <<EOF
ethernet_nic=$ethernet_nic
rdma_nic=$rdma_nic
cluster_scale=$cluster_scale
storage_class=$storage_class
lens_enable=false
s3_enable=$s3_enable
sso_enable=$sso_enable
ingress=$ingress
sub_domain=$sub_domain
install_node_agent=$install_node_agent
csi_volume_handle=$csi_volume_handle
helm_registry=$helm_registry
proxy_image_registry=$proxy_image_registry
node_agent_gpu_driver=6.12.12
node_agent_rocm_version=6.4
node_agent_nfs_server=
node_agent_nfs_server_path=
node_agent_nfs_mount=
node_agent_nfs_type=
node_agent_all_nfs_path=
node_agent_toggle_net_bnxt_load_204=off
node_agent_toggle_net_ainic_load_205=off
node_agent_toggle_net_ainic_devices_208=off
node_agent_toggle_sys_csi_wekafs_309=off
node_agent_resolv_search_domain=
metrics_port=8000
sandbox_extra_ca_secret=$sandbox_extra_ca_secret
sandbox_env_secret=$sandbox_env_secret
web_root_redirect=$web_root_redirect
sandbox_admission_actor=$admission_actor
sandbox_admission_enabled=$sandbox_admission_enabled
workload_low_utilization_enable=$workload_low_utilization_enable
robust_management_cluster=$robust_management_cluster
EOF
if [[ -n "$auth_client_secret_installed" ]]; then
  printf 'auth_client_secret=%s\n' "$auth_client_secret_installed" >> .env
fi
