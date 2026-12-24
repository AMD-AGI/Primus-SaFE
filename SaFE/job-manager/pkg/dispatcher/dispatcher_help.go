/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/apikey"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	safecrypto "github.com/AMD-AIG-AIMA/SAFE/common/pkg/crypto"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/maps"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

const (
	SharedMemoryVolume = "shared-memory"
	Launcher           = "/bin/sh /shared-data/launcher.sh"
	// RayGangSchedulingLabel makes KubeRay create a PodGroup for the RayCluster with
	// minMember of the head plus all worker replicas and label its Pods with it.
	RayGangSchedulingLabel = "ray.io/gang-scheduling-enabled"

	sandboxAuthPublicKeyEnvName = "ENVD_AUTH_PUBLIC_KEY"
	sandboxSecretPublicPemKey   = "public.pem"
	// grantIDLabel is the Agent Sandbox grant that owns this Workload.
	grantIDLabel = "agent-sandbox.io/grant-id"
	// sandboxIDLabel is the sandbox id the Router puts in the envd JWT.
	sandboxIDLabel = "agent-sandbox.io/sandbox-id"
	envdBinVolume  = "envd-bin"
	envdBinMount   = "/shared/bin"
	// envdInjectorScript copies the envd binary into the shared volume. It is the
	// Sandbox template's envd-injector script; a test keeps the two in step.
	// The signing key goes to uid 1000. A user namespace that maps one uid has
	// no uid 1000: that is the root-mapped namespace apptainer --fakeroot gives
	// a root container on an Autopilot user-mode node, where every container of
	// the Pod runs as that one root and reads the key as its owner. Only there
	// may the chown fail.
	envdInjectorScript = `set -e
cp /envd /shared/bin/envd
cp /tmux /shared/bin/tmux 2>/dev/null || true
cp /iptables /shared/bin/iptables
cp /iptables /shared/bin/ip6tables
ln -sf iptables /shared/bin/iptables-legacy
ln -sf ip6tables /shared/bin/ip6tables-legacy
cp /musl-ld.so /shared/bin/ld-musl-x86_64.so.1
ln -sf ld-musl-x86_64.so.1 /shared/bin/libc.musl-x86_64.so.1 2>/dev/null || true
( cp /amd-root-ca.crt /amd-issuing-ca.crt /amd-bundle.pem /setup-amd-ca.sh /shared/bin/ \
  && chmod +x /shared/bin/setup-amd-ca.sh ) 2>/dev/null || true
for f in /etc/secrets/*/signing-key.pem; do
  if [ -f "$f" ]; then
    umask 077
    cp "$f" /run/signing-key/signing-key.pem
    if ! chown 1000:1000 /run/signing-key/signing-key.pem; then
      { read -r first outside ids && ! read -r more; } < /proc/self/uid_map && [ "$first" = 0 ] && [ "$ids" = 1 ] || exit 1
    fi
    chmod 0400 /run/signing-key/signing-key.pem
    break
  fi
done
if [ -n "${SIGNING_KEY_REQUIRED-}" ] && [ ! -f /run/signing-key/signing-key.pem ]; then
  echo "signing key secret is not mounted" >&2
  exit 1
fi`
	// envdStartupScript starts envd in the main container. It is the Sandbox
	// template's startup command (PATH setup, work directory, CA setup, the
	// signing key file, and the SANDBOX_STARTUP snippet); a test keeps the two in step.
	// A PEM in the environment is written mode 0400 to HYPERLOOM_SIGNING_KEY_FILE,
	// defaulting to tmpfs, then removed from the environment. The file is never under /app.
	// HYPERLOOM_SIGNING_KEY_FILE is unset when no key file is there, so a Sandbox
	// created without a signing key does not name a key it lacks.
	// SANDBOX_STARTUP and envd, and so every command envd starts, run under umask
	// 002, set after the key is written under its own umask 077: a file or
	// directory a session creates is writable by the group of the directory it
	// lands in, which keeps a directory operators share through a setgid group
	// shared; elsewhere the group is the creator's primary group.
	envdStartupScript = `__sandbox_path_rest="${PATH-}:"'/shared/bin:/home/sandbox/.local/bin:/usr/local/bin:/usr/bin:/bin:/sbin:'; __sandbox_path=; while [ -n "$__sandbox_path_rest" ]; do __sandbox_path_dir="${__sandbox_path_rest%%:*}"; __sandbox_path_rest="${__sandbox_path_rest#*:}"; case "$__sandbox_path_dir" in */../*|*/..) ;; /*) case ":$__sandbox_path:" in *":$__sandbox_path_dir:"*) ;; *) __sandbox_path="${__sandbox_path:+$__sandbox_path:}$__sandbox_path_dir" ;; esac ;; esac; done; PATH="$__sandbox_path"; export PATH; unset __sandbox_path_rest __sandbox_path_dir __sandbox_path; mkdir -p /app /app/work && /shared/bin/setup-amd-ca.sh && if [ -n "${HYPERLOOM_SIGNING_KEY_PEM-}" ]; then keyfile="${HYPERLOOM_SIGNING_KEY_FILE:-/dev/shm/hyperloom-signing-key.pem}"; case "$keyfile" in /app|/app/*) echo "signing key path is under /app" >&2; exit 1;; esac; mkdir -p "$(dirname "$keyfile")"; umask 077; printf '%s\n' "$HYPERLOOM_SIGNING_KEY_PEM" > "$keyfile"; chmod 0400 "$keyfile"; unset HYPERLOOM_SIGNING_KEY_PEM; export HYPERLOOM_SIGNING_KEY_FILE="$keyfile"; fi && if [ ! -f "${HYPERLOOM_SIGNING_KEY_FILE-}" ]; then unset HYPERLOOM_SIGNING_KEY_FILE; fi && umask 002 && if [ -n "${SANDBOX_STARTUP-}" ]; then eval "$SANDBOX_STARTUP"; fi && exec /shared/bin/envd --port=8080 --workspace=/app`
	// sessionIDAnnotation is the downward-API field envd compares with the Router token.
	sessionIDAnnotation          = "runtime.agent-sandbox.io/session-id"
	sandboxIdleTimeoutAnnotation = "runtime.agent-sandbox.io/idle-timeout"
	sessionIdentityVolume        = "envd-session-identity"
	sessionIdentityMount         = "/var/run/agent-sandbox/session"
	sessionIdentityFile          = "session-id"
	// signingKeyVolume is a tmpfs copy of the private key. The secret itself stays on the init container.
	signingKeyVolume = "signing-key"
	signingKeyMount  = "/run/signing-key"
	signingKeyFile   = "/run/signing-key/signing-key.pem"
	signingKeyEnv    = "HYPERLOOM_SIGNING_KEY_FILE"

	// inferaNodeCountField is the flat IDEP ServiceSpec field carrying the node
	// count of a multi-node role's LeaderWorkerSet group. Written by
	// normalizeInferaIDEP on create and by updateInferaNodeCount on sync.
	inferaNodeCountField = "numberOfNodes"
	// inferaSkipReadinessField is the IDEP ServiceSpec field that suppresses
	// the operator's readiness probe. Written by applyInferaRoleFields on
	// create.
	inferaSkipReadinessField = "skipReadinessProbe"
	// inferaReadinessPortMin/Max bound the random readiness port given to each
	// worker slot. On hostNetwork it shares the node's port space, so the range
	// sits below the kernel's ephemeral range and clear of the kubelet ports,
	// the NodePort range, the engine's defaults and the [20000,30000) band
	// generateRandomPort draws job ports from.
	inferaReadinessPortMin = 12000
	inferaReadinessPortMax = 20000
	// inferaReadinessPortRetries caps the draws for one free port.
	inferaReadinessPortRetries = 200
)

// initializeObject modifies various aspects of a Kubernetes object during workload creation.
// It applies labels, node selectors, container configurations, volumes, and other settings.
// based on the admin workload specification and workspace configuration.
func initializeObject(obj *unstructured.Unstructured,
	workload *v1.Workload, workspace *v1.Workspace, resourceSpec *v1.ResourceSpec, resourceId int) error {
	if len(resourceSpec.PrePaths) > 0 {
		_, found, err := jobutils.NestedField(obj.Object, resourceSpec.PrePaths)
		if err != nil || !found {
			// A Sandbox has one resource spec, so a missing pod is a malformed template,
			// not an absent optional role. Refuse it rather than skip the posture below.
			if commonworkload.IsSandBox(workload) {
				return sandboxMissingPodError(resourceSpec, err)
			}
			return nil
		}
	}

	var err error

	path := podSpecPath(workload, resourceSpec,
		"affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if err = modifyRequiredNodeAffinity(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify nodeSelectorTerms: %v", err.Error())
	}
	if v1.IsRetryingOnOriginal(workload) || v1.GetNodesAffinity(workload) == common.NodesAffinityPreferred {
		path = podSpecPath(workload, resourceSpec,
			"affinity", "nodeAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
		if err = modifyPreferredNodeAffinity(obj, workload, path); err != nil {
			return fmt.Errorf("failed to modify preferredNodeAffinity: %v", err.Error())
		}
	}
	if v1.IsRequireNodeSpread(workload) {
		path = podSpecPath(workload, resourceSpec,
			"affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
		if err = modifyPodAntiAffinity(obj, workload, path); err != nil {
			return fmt.Errorf("failed to modify podAntiAffinity: %v", err.Error())
		}
	}
	path = podSpecPath(workload, resourceSpec, "containers")
	if err = modifyContainers(obj, workload, workspace, path, resourceId); err != nil {
		return fmt.Errorf("failed to modify main container: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "volumes")
	if err = modifyVolumes(obj, workload, workspace, path); err != nil {
		return fmt.Errorf("failed to modify volumes: %v", err.Error())
	}
	// Mirror the persistent shared-filesystem mounts onto the pod's init
	// containers so a Docker daemon running as an init container (the CICD dind
	// sidecar) can resolve `docker run -v <path>` bind mounts. The matching
	// pod-level volumes were just added by modifyVolumes; only the volumeMounts
	// need to be applied here. This is a no-op for kinds without init containers.
	path = podSpecPath(workload, resourceSpec, "initContainers")
	if err = modifyInitContainerVolumeMounts(obj, workload, workspace, path); err != nil {
		return fmt.Errorf("failed to modify init containers: %v", err.Error())
	}
	// After the mounts above, so a Docker daemon sidecar added here copies the main container's
	// final mounts, and before the external block, which checks the resulting pod.
	if err = applyDockerInPod(obj, workload, resourceSpec, resourceId); err != nil {
		return fmt.Errorf("failed to apply docker in pod: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "imagePullSecrets")
	if err = modifyImageSecrets(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify image secrets: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "priorityClassName")
	if err = modifyPriorityClass(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify priority: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "serviceAccountName")
	if err = modifyServiceAccountName(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify sa: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "hostNetwork")
	if err = modifyHostNetwork(obj, workload, path, resourceId); err != nil {
		return fmt.Errorf("failed to modify host network: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "tolerations")
	if err = modifyTolerations(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify tolerations: %v", err.Error())
	}
	path = podSpecPath(workload, resourceSpec, "hostAliases")
	if err = modifyHostAliases(obj, workload, path); err != nil {
		return fmt.Errorf("failed to modify host aliases: %v", err.Error())
	}
	if isExternalWorkload(workload) {
		// External tasks normally need no execution-cluster credential. Infera's
		// kubernetes discovery is the exception: workers patch their Pod annotation and
		// the router list/watches Pods via the in-cluster API, which requires the
		// projected ServiceAccount token (operator provisions <idep>-disc).
		path = podSpecPath(workload, resourceSpec, "automountServiceAccountToken")
		automount := inferaUsesK8sDiscovery(workload, obj)
		if err = jobutils.SetNestedField(obj.Object, automount, path); err != nil {
			return fmt.Errorf("failed to set service account token automount: %v", err.Error())
		}
		// Host namespaces are node privileges the provider refuses, except hostNetwork
		// when ForceHostNetwork is set, for whole-node RDMA gangs, or for external
		// Infera/Dynamo roles that request RDMA. Set them here so earlier
		// modifyHostNetwork (and later modifyHostPid) cannot leak hostPID/hostIPC.
		path = podSpecPath(workload, resourceSpec, "hostNetwork")
		if err = jobutils.SetNestedField(obj.Object, externalHostNetworkEnabled(workload, resourceId), path); err != nil {
			return fmt.Errorf("failed to set host network for external: %v", err.Error())
		}
		path = podSpecPath(workload, resourceSpec, "hostPID")
		if err = jobutils.SetNestedField(obj.Object, false, path); err != nil {
			return fmt.Errorf("failed to disable host PID for external: %v", err.Error())
		}
		path = podSpecPath(workload, resourceSpec, "hostIPC")
		if err = jobutils.SetNestedField(obj.Object, false, path); err != nil {
			return fmt.Errorf("failed to disable host IPC for external: %v", err.Error())
		}
		// Do not set podSpec.preemptionPolicy. The PriorityClass admission controller
		// fills Never from the external PriorityClass onto the Pod.
		if err = applyExternalVirtualKubeletToleration(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalSchedulerAffinity(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalBookingToleration(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalConsumeProvisioningRequest(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalContainerSecurity(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalVolumePolicy(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalEnvRewrite(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalCommEnv(obj, workload, *resourceSpec); err != nil {
			return err
		}
		if err = applyExternalNodePin(obj, workload, *resourceSpec, resourceId); err != nil {
			return err
		}
		if err = checkExternalPodHostPaths(obj, workload, workspace, *resourceSpec); err != nil {
			return err
		}
		if err = validateExternalPodShape(obj, workload, *resourceSpec); err != nil {
			return err
		}
	}
	if commonworkload.IsApplication(workload) {
		path = []string{"spec", "strategy"}
		if err = modifyStrategy(obj, workload, path); err != nil {
			return fmt.Errorf("failed to modify strategy: %v", err.Error())
		}
		path = []string{"spec", "selector"}
		if err = modifySelector(obj, workload, path); err != nil {
			return fmt.Errorf("failed to modify selector: %v", err.Error())
		}
	}
	// External pods must not gain hostPID/hostIPC from privileged workloads; the
	// external block already forced both false above.
	if !isExternalWorkload(workload) {
		if err = modifyHostPid(obj, workload, resourceSpec); err != nil {
			return fmt.Errorf("failed to modify by opsjob: %v", err.Error())
		}
	}
	// Last, so nothing above can widen a Sandbox's security posture again. On the
	// external path this runs after applyExternalContainerSecurity, so the result is
	// the external strip (no runAsUser/runAsGroup, no added capabilities) followed by
	// the Sandbox's virtual-kubelet posture (no seccomp profile, capabilities only with
	// the egress sidecar, hostNetwork false even when externalHostNetworkEnabled set
	// it). validateExternalPodShape above checks container count, ephemeral containers
	// and the integer requests of the main container with the egress sidecar that
	// enforceSandboxPodSecurity added; the posture changes none of them.
	if err = applySandboxPodSecurity(obj, workload, resourceSpec); err != nil {
		return fmt.Errorf("failed to apply sandbox pod security: %v", err.Error())
	}
	return nil
}

// modifyRequiredNodeAffinity updates node selector terms in the object's node affinity configuration.
// It adds custom match expressions based on the workload specification.
func modifyRequiredNodeAffinity(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	nodeSelectorTerms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	expression := buildRequiredMatchExpression(workload)
	if len(expression) == 0 {
		return nil
	}
	// Terms are ORed, so every platform constraint (workspace confinement, customer
	// labels, provider-approved hostnames) is ANDed into every term: a term without
	// one would match nodes outside it, e.g. another workspace's nodes.
	if nodeSelectorTerms, err = andIntoEveryTerm(nodeSelectorTerms, expression, nil); err != nil {
		return err
	}
	if err = jobutils.SetNestedField(obj.Object, nodeSelectorTerms, path); err != nil {
		return err
	}
	return nil
}

// dispatchNodeReadTimeout bounds the best-effort DB read for previous-dispatch
// nodes so dispatching never blocks on the database.
const dispatchNodeReadTimeout = 5 * time.Second

// platformKeyReadTimeout bounds the best-effort DB read for user platform keys.
const platformKeyReadTimeout = 5 * time.Second

// platformKeyDeps are the DB reads used by platformKeyForUser. Tests replace them by assignment.
var (
	platformDBEnabled = commonconfig.IsDBEnable
	platformDBClient  = dbclient.NewClient
	platformKeyLookup = lookupPlatformKey
)

// lookupPlatformKey returns an existing platform key, and creates one only when
// config.PlatformKeyCreationAllowed reports that minting is allowed.
func lookupPlatformKey(ctx context.Context, db dbclient.Interface, userId, userName string) (string, error) {
	return apikey.GetOrCreatePlatformKey(ctx, db, userId, userName, commonconfig.PlatformKeyCreationAllowed())
}

// platformKeyForUser returns the plaintext platform API key for the workload owner.
// Best-effort: returns empty string when DB is disabled, the client is unavailable,
// or lookup/creation fails. In external mode a missing key is not created.
func platformKeyForUser(workload *v1.Workload) string {
	if !platformDBEnabled() {
		return ""
	}
	userId := v1.GetUserId(workload)
	if userId == "" {
		return ""
	}
	db := platformDBClient()
	if db == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), platformKeyReadTimeout)
	defer cancel()
	key, err := platformKeyLookup(ctx, db, userId, v1.GetUserName(workload))
	if err != nil {
		klog.ErrorS(err, "failed to get/create platform key for workload env",
			"userId", userId, "workload", workload.Name)
		return ""
	}
	return key
}

// platformKeyForUserFn is a seam so tests can stub the platform key lookup by
// assignment. gomonkey cannot reliably re-patch the cross-package apikey/db
// chain across many tests in a single package run, which made env-injection
// tests flaky; a package var override is deterministic.
var platformKeyForUserFn = platformKeyForUser

// cicdAPIKey decrypts the API key of a CICD scale set or github runner from the encrypted
// annotation written at CreateWorkload. A missing or undecryptable annotation fails the workload.
func cicdAPIKey(workload *v1.Workload) (string, error) {
	enc := v1.GetAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation)
	if enc == "" {
		return "", commonerrors.NewBadRequest("CICD workload is missing the encrypted API key annotation")
	}
	cryptoClient := safecrypto.NewCrypto()
	if cryptoClient == nil {
		return "", commonerrors.NewInternalError("crypto is not available")
	}
	plain, err := cryptoClient.Decrypt(enc)
	if err != nil {
		klog.ErrorS(err, "failed to decrypt CICD API key annotation", "workload", workload.Name)
		return "", commonerrors.NewBadRequest("failed to decrypt the CICD API key annotation")
	}
	if strings.TrimSpace(plain) == "" {
		return "", commonerrors.NewBadRequest("CICD encrypted API key annotation is empty")
	}
	return plain, nil
}

// cicdWorkloadWithParentAPIKey returns a copy of an EphemeralRunner or UnifiedJob workload carrying the
// encrypted API key annotation of its scale set (source), so its pod gets the same USER_APIKEY.
// The key is copied only when both workloads have the same user id. Other workloads, a workload of
// another user, or a scale set without the annotation are returned unchanged.
func cicdWorkloadWithParentAPIKey(workload, source *v1.Workload) *v1.Workload {
	if source == nil || (!commonworkload.IsCICDEphemeralRunner(workload) && workload.SpecKind() != common.UnifiedJobKind) {
		return workload
	}
	if userId := v1.GetUserId(workload); userId == "" || userId != v1.GetUserId(source) {
		return workload
	}
	enc := v1.GetAnnotation(source, v1.UserEncryptedAPIKeyAnnotation)
	if enc == "" {
		return workload
	}
	derived := workload.DeepCopy()
	v1.SetAnnotation(derived, v1.UserEncryptedAPIKeyAnnotation, enc)
	return derived
}

// unifiedJobScaleSet returns the scale set named in a UnifiedJob's SCALE_RUNNER_SET_ID when it is a
// scale set of the same workspace and cluster, else nil. Read errors other than NotFound are returned.
func unifiedJobScaleSet(ctx context.Context, reader client.Reader, workload *v1.Workload) (*v1.Workload, error) {
	if workload.SpecKind() != common.UnifiedJobKind {
		return nil, nil
	}
	name := workload.GetEnv(common.ScaleRunnerSetID)
	if name == "" {
		return nil, nil
	}
	parent := &v1.Workload{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, parent); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !commonworkload.IsCICDScalingRunnerSet(parent) || parent.Spec.Workspace != workload.Spec.Workspace ||
		v1.GetClusterId(parent) != v1.GetClusterId(workload) {
		return nil, nil
	}
	return parent, nil
}

// dispatchNodesAt returns the admin nodes assigned at the given dispatch index,
// preferring the DB workload_dispatch_node table and falling back to the etcd
// Status.Nodes. Best-effort: a missing db client (e.g. DB disabled) or any query
// error falls back to Status.Nodes.
func dispatchNodesAt(workload *v1.Workload, idx int) []string {
	if idx < 0 {
		return nil
	}
	if commonconfig.IsDBEnable() {
		if db := dbclient.NewClient(); db != nil {
			ctx, cancel := context.WithTimeout(context.Background(), dispatchNodeReadTimeout)
			defer cancel()
			if rows, err := db.ListWorkloadDispatchNodes(
				ctx, workload.Name, string(workload.UID),
			); err == nil && len(rows) > 0 {
				all := dbclient.DispatchNodesToV1(rows)
				if idx < len(all) {
					return all[idx]
				}
				return nil
			}
		}
	}
	if idx < len(workload.Status.Nodes) {
		return workload.Status.Nodes[idx]
	}
	return nil
}

// modifyPreferredNodeAffinity adds preferredDuringSchedulingIgnoredDuringExecution terms: it prefers
// the specified nodes or, when there are none, the nodes of the previous dispatch attempt, which
// helps workloads to be rescheduled on the same nodes, and, when the workload asks for preferred
// affinity, avoids the excluded nodes without making the exclusion a hard requirement.
func modifyPreferredNodeAffinity(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	var nodes []string
	preferred := v1.GetNodesAffinity(workload) == common.NodesAffinityPreferred
	if preferred {
		nodes = commonworkload.GetSpecifiedNodes(workload)
	}
	if len(nodes) == 0 && v1.IsRetryingOnOriginal(workload) {
		dispatchCnt := v1.GetWorkloadDispatchCnt(workload)
		if dispatchCnt > 0 {
			nodes = dispatchNodesAt(workload, dispatchCnt-1)
		}
	}
	var newTerms []interface{}
	if len(nodes) > 0 {
		newTerms = append(newTerms, buildPreferredHostnameTerm("In", nodes))
	}
	// Excluded nodes are hard unless preferred affinity is requested; see buildRequiredMatchExpression.
	if preferred && !userHostnameConstraintsDropped(workload) {
		if excluded := strings.Fields(workload.Spec.CustomerLabels[common.ExcludedNodes]); len(excluded) > 0 {
			newTerms = append(newTerms, buildPreferredHostnameTerm("NotIn", excluded))
		}
	}
	if len(newTerms) == 0 {
		return nil
	}

	preferredTerms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	preferredTerms = append(preferredTerms, newTerms...)
	return jobutils.SetNestedField(obj.Object, preferredTerms, path)
}

// buildPreferredHostnameTerm creates a preferred node affinity term matching the given
// hostnames with the given operator (In or NotIn).
func buildPreferredHostnameTerm(operator string, nodes []string) map[string]interface{} {
	nodeValues := make([]interface{}, len(nodes))
	for i, node := range nodes {
		nodeValues[i] = node
	}
	return map[string]interface{}{
		"weight": int64(100),
		"preference": map[string]interface{}{
			"matchExpressions": []interface{}{
				map[string]interface{}{
					"key":      v1.K8sHostName,
					"operator": operator,
					"values":   nodeValues,
				},
			},
		},
	}
}

// modifyPodAntiAffinity adds pod anti-affinity configuration to spread pods across nodes.
// It configures requiredDuringSchedulingIgnoredDuringExecution with topology key kubernetes.io/hostname.
func modifyPodAntiAffinity(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	podAntiAffinityTerms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	antiAffinityTerm := map[string]interface{}{
		"labelSelector": map[string]interface{}{
			"matchLabels": map[string]interface{}{
				v1.WorkloadIdLabel: workload.Name,
			},
		},
		"topologyKey": "kubernetes.io/hostname",
	}
	podAntiAffinityTerms = append(podAntiAffinityTerms, antiAffinityTerm)
	if err = jobutils.SetNestedField(obj.Object, podAntiAffinityTerms, path); err != nil {
		return err
	}
	return nil
}

// modifyContainers configures the containers of a workload with environment variables,
// volume mounts, security context, ports, and health checks based on the workload specification.
func modifyContainers(obj *unstructured.Unstructured,
	workload *v1.Workload, workspace *v1.Workspace, path []string, resourceId int) error {
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return fmt.Errorf("failed to find container with path: %v", path)
	}

	env, err := buildEnvironment(workload, workspace, resourceId)
	if err != nil {
		return err
	}
	mainContainerName := commonworkload.GetMainContainer(workload, workload.Spec.Kind, resourceId)
	for i := range containers {
		container := containers[i].(map[string]interface{})
		modifyEnv(container, env, commonworkload.IsEnabledHostNetwork(workload, resourceId))
		modifyEnvFrom(container, workload)
		modifyVolumeMounts(container, workload, workspace, resourceId)
		modifyPrivilegedSecurity(container, workload)
		name := jobutils.NestedStringSilently(container, []string{"name"})
		if name == mainContainerName {
			if workload.Spec.JobPort > 0 {
				newPorts := buildPorts(workload)
				if existingPorts, ok := container["ports"].([]interface{}); ok {
					container["ports"] = append(existingPorts, newPorts...)
				} else {
					container["ports"] = newPorts
				}
			}
			if healthz := buildHealthCheck(workload.Spec.Liveness); healthz != nil {
				container["livenessProbe"] = healthz
			}
			if healthz := buildHealthCheck(workload.Spec.Readiness); healthz != nil {
				container["readinessProbe"] = healthz
			}
		}
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	return nil
}

// modifyEnv updates environment variables in the main container.
// It handles special network interface names when host networking is not enabled.
func modifyEnv(container map[string]interface{}, envs []interface{}, isHostNetwork bool) {
	if len(envs) == 0 && isHostNetwork {
		return
	}
	var currentEnv []interface{}
	envObjs, ok := container["env"]
	if ok {
		currentEnv = envObjs.([]interface{})
	}

	currentNameSet := sets.NewSet()
	for i := range currentEnv {
		envObj := currentEnv[i].(map[string]interface{})
		name, ok := envObj["name"]
		if !ok {
			continue
		}
		nameStr := name.(string)
		currentNameSet.Insert(nameStr)
		if !isHostNetwork {
			if stringutil.StrCaseEqual(nameStr, "NCCL_SOCKET_IFNAME") ||
				stringutil.StrCaseEqual(nameStr, "GLOO_SOCKET_IFNAME") {
				envObj["value"] = "eth0"
			}
		}
	}
	for i := range envs {
		envObj := envs[i].(map[string]interface{})
		name, ok := envObj["name"]
		if !ok {
			continue
		}
		nameStr := name.(string)
		if currentNameSet.Has(nameStr) {
			continue
		}
		currentEnv = append(currentEnv, envs[i])
	}
	container["env"] = currentEnv
}

// modifyVolumeMounts configures volume mounts for the container based on workspace and workload specifications.
// It includes shared memory volumes, workspace volumes, host path volumes and secret with default-type of workload.
func modifyVolumeMounts(container map[string]interface{}, workload *v1.Workload, workspace *v1.Workspace, resourceId int) {
	var volumeMounts []interface{}
	volumeMountObjs, ok := container["volumeMounts"]
	if ok {
		volumeMounts = volumeMountObjs.([]interface{})
	}

	if workload.Spec.Resources[resourceId].SharedMemory != "" {
		volumeMounts = append(volumeMounts, buildVolumeMount(SharedMemoryVolume, "/dev/shm", "",
			"", false, false))
	}

	volumeMounts = append(volumeMounts, buildPersistentVolumeMounts(workload, workspace)...)

	for _, secret := range workload.Spec.Secrets {
		if secret.Type != v1.SecretGeneral || isSandboxSigningSecret(workload, secret) {
			continue
		}
		mountPath := fmt.Sprintf("%s/%s", common.SecretPath, secret.Id)
		volumeMount := buildVolumeMount(secret.Id, mountPath, "", "", true, false)
		volumeMounts = append(volumeMounts, volumeMount)
	}
	container["volumeMounts"] = volumeMounts
}

// modifyEnvFrom exposes the general secrets marked asEnv to the container as environment variables.
// The sandbox signing key is skipped for the same reason modifyVolumeMounts skips it: it must never
// reach the main containers, even if its entry is marked asEnv.
func modifyEnvFrom(container map[string]interface{}, workload *v1.Workload) {
	var sources []interface{}
	for _, secret := range workload.Spec.Secrets {
		if secret.AsEnv && secret.Type == v1.SecretGeneral && !isSandboxSigningSecret(workload, secret) {
			sources = append(sources, map[string]interface{}{
				"secretRef": map[string]interface{}{"name": secret.Id},
			})
		}
	}
	if len(sources) == 0 {
		return
	}
	existing, _ := container["envFrom"].([]interface{})
	container["envFrom"] = append(existing, sources...)
}

// isSandboxSigningSecret reports the private key whose secret name is the workload name.
func isSandboxSigningSecret(workload *v1.Workload, secret v1.SecretEntity) bool {
	return workload != nil && secret.Type == v1.SecretGeneral && secret.Id != "" && secret.Id == workload.Name
}

// signingSecretMounts mounts that key read-only for the init container copy.
func signingSecretMounts(workload *v1.Workload) []interface{} {
	var mounts []interface{}
	if workload == nil {
		return mounts
	}
	for _, secret := range workload.Spec.Secrets {
		if !isSandboxSigningSecret(workload, secret) {
			continue
		}
		mountPath := fmt.Sprintf("%s/%s", common.SecretPath, secret.Id)
		mounts = append(mounts, buildVolumeMount(secret.Id, mountPath, "", "", true, false))
	}
	return mounts
}

// buildPersistentVolumeMounts returns the volume mounts for the persistent
// shared filesystems attached to a workload: workspace PVC/hostPath volumes
// and Spec.Hostpath entries. It mirrors the persistent subset of
// modifyVolumeMounts (the ephemeral /dev/shm mount and secrets are omitted) and
// deliberately reuses the same volume-name id generation so the mounts it
// produces match the pod-level volumes added by modifyVolumes exactly. It is
// shared between the main containers (modifyVolumeMounts) and the init
// containers (modifyInitContainerVolumeMounts) so both see the same persistent
// bind-mount sources.
func buildPersistentVolumeMounts(workload *v1.Workload, workspace *v1.Workspace) []interface{} {
	var volumeMounts []interface{}
	maxId := 0
	if workspace != nil && v1.IsEnableWorkspaceStorage(workload) {
		for _, vol := range workspace.Spec.Volumes {
			readonly := vol.AccessMode == corev1.ReadOnlyMany || v1.IsWorkspaceStorageReadOnly(workload)
			if vol.Id > maxId {
				maxId = vol.Id
			}
			if !workspaceVolumeAppliesTo(vol, workload) {
				continue
			}
			if vol.MountPath != "" {
				if mounts, replaced, err := externalUserDirMounts(workload, vol); replaced {
					// modifyVolumes refuses the workload when err is set.
					if err == nil {
						for _, m := range mounts {
							volumeMounts = append(volumeMounts,
								buildVolumeMount(m.name, m.mountPath, "", "", m.readOnly, false))
						}
					}
					continue
				}
				// External pods mount the approved root without subPath; USER_DATA_PATH
				// still points at the per-user directory for the program.
				enableUserDir := vol.EnableUserDir && !isExternalWorkload(workload)
				volumeMount := buildVolumeMount(vol.GenFullVolumeId(), vol.MountPath, vol.SubPath,
					v1.GetUserId(workload), readonly, enableUserDir)
				volumeMounts = append(volumeMounts, volumeMount)
			}
		}
	}
	for _, hostpath := range workload.Spec.Hostpath {
		maxId++
		volumeName := v1.GenFullVolumeId(v1.HOSTPATH, maxId)
		_, subPath, readOnly := hostPathSource(workload, workspace, hostpath)
		readOnly = readOnly || v1.IsReadOnlyHostPath(workload, hostpath) ||
			sandboxHostPathReadOnly(workload, workspace, hostpath) ||
			(v1.IsWorkspaceStorageReadOnly(workload) && hostPathInWorkspaceVolume(workspace, hostpath))
		volumeMount := buildVolumeMount(volumeName, hostpath, subPath, "", readOnly, false)
		// A read-only entry of a sandbox, or one its annotation makes read-only, is read-only on the
		// cluster's own nodes with the mounts below it, where the node's runtime supports it.
		if readOnly && !isExternalWorkload(workload) &&
			(commonworkload.IsSandBox(workload) || v1.IsReadOnlyHostPath(workload, hostpath)) {
			volumeMount.(map[string]interface{})["recursiveReadOnly"] = string(corev1.RecursiveReadOnlyIfPossible)
		}
		volumeMounts = append(volumeMounts, volumeMount)
	}
	sortVolumeMountsByDepth(volumeMounts)
	return volumeMounts
}

// sandboxHostPathReadOnly reports whether a sandbox mounts a spec.hostpath entry read-only: every
// entry except the ones v1.WorkloadHostPathReadWriteAnnotation lists, and every entry a sandbox
// may not mount read-write in its workspace (commonworkload.SandboxReadWriteHostPath).
func sandboxHostPathReadOnly(workload *v1.Workload, workspace *v1.Workspace, hostpath string) bool {
	return commonworkload.IsSandBox(workload) &&
		(!v1.IsReadWriteHostPath(workload, hostpath) ||
			!commonworkload.SandboxReadWriteHostPath(workspace, hostpath))
}

// hostPathInWorkspaceVolume reports whether a spec.hostpath entry equals, lies under or contains the
// directory a hostpath volume of the workspace mounts, whichever scopes the volume names. A workload
// with read-only workspace storage mounts such an entry read-only, so that it cannot write the
// workspace's shared filesystem through spec.hostpath either.
func hostPathInWorkspaceVolume(workspace *v1.Workspace, hostpath string) bool {
	if workspace == nil {
		return false
	}
	cleaned := filepath.Clean(hostpath)
	for _, vol := range workspace.Spec.Volumes {
		if vol.Type != v1.HOSTPATH || strings.TrimSpace(vol.HostPath) == "" {
			continue
		}
		if cleaned == "/" || pathsOverlap(cleaned, filepath.Clean(vol.HostPath)) {
			return true
		}
	}
	return false
}

// sortVolumeMountsByDepth orders mounts so that an ancestor mount path always
// precedes any mount nested inside it. The kubelet mounts a container's
// volumeMounts in list order, so a nested mount listed before its ancestor is
// set up first and then has the ancestor mounted over it. The pair that makes
// this concrete is the sandbox layout produced by buildVolumeMount with
// EnableUserDir: a read-write /shared_nfs/users/{user_id} nested inside a
// read-only /shared_nfs. Emitted in the wrong order the writable window is
// lost and every write into it fails with EROFS, even though the pod spec
// says readOnly: false.
//
// A mount path nested inside another is always the longer string, so ordering
// by path length is enough to guarantee ancestors come first; the sort is
// stable so mounts that are not nested keep the order the caller built them
// in, which keeps the volume-name ids lining up with modifyVolumes.
func sortVolumeMountsByDepth(volumeMounts []interface{}) {
	sort.SliceStable(volumeMounts, func(i, j int) bool {
		return len(volumeMountPath(volumeMounts[i])) < len(volumeMountPath(volumeMounts[j]))
	})
}

// volumeMountPath returns the mountPath of a volume mount built by
// buildVolumeMount, or "" if the entry is not the expected shape.
func volumeMountPath(volumeMount interface{}) string {
	m, ok := volumeMount.(map[string]interface{})
	if !ok {
		return ""
	}
	mountPath, _ := m["mountPath"].(string)
	return mountPath
}

// modifyInitContainerVolumeMounts mirrors the persistent shared-filesystem
// volume mounts onto every init container in the pod. On containerized (dind /
// Docker-out-of-Docker) CICD runners the Docker daemon runs as an init
// container (the dind sidecar) and resolves `docker run -v <host-path>:<ctr>`
// bind mounts against its own filesystem. The dispatcher injects
// workspace/hostPath volumes into spec.containers and pod-level spec.volumes
// but not into spec.initContainers, so without this the daemon cannot see
// /apps, /wekafs, JuiceFS, etc. and bind mounts silently resolve to empty
// directories.
//
// The matching pod-level volumes are added by modifyVolumes; here we only add
// the volumeMounts. Ephemeral mounts (/dev/shm) and ordinary secrets are
// skipped. The sandbox signing secret is mounted so the injector can copy it.
// Kinds without init containers are a
// no-op. Duplicate mounts are not de-duplicated: the API server will reject the
// pod so the misconfiguration surfaces loudly instead of being masked.
func modifyInitContainerVolumeMounts(obj *unstructured.Unstructured,
	workload *v1.Workload, workspace *v1.Workspace, path []string) error {
	initContainers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	persistentMounts := buildPersistentVolumeMounts(workload, workspace)
	persistentMounts = append(persistentMounts, signingSecretMounts(workload)...)
	if len(persistentMounts) == 0 {
		return nil
	}
	for i := range initContainers {
		c, ok := initContainers[i].(map[string]interface{})
		if !ok {
			continue
		}
		// Layer copy containers see only their own emptyDir.
		if name, _ := c["name"].(string); strings.HasPrefix(name, sandboxLayerVolume) {
			continue
		}
		var volumeMounts []interface{}
		if existing, ok := c["volumeMounts"].([]interface{}); ok {
			volumeMounts = existing
		}
		volumeMounts = append(volumeMounts, persistentMounts...)
		c["volumeMounts"] = volumeMounts
		initContainers[i] = c
	}
	return jobutils.SetNestedField(obj.Object, initContainers, path)
}

// workspaceVolumeAppliesTo reports whether a workspace volume is mounted into the workload: a volume
// that lists scopes is mounted only into workloads of those scopes, whatever the workload asks for,
// and a volume with requiresPrivilegedGrant only into workloads the apiserver marked as created with
// the workload/privileged grant (commonworkload.WorkspaceVolumeMountedInto). The volume ids still
// count towards the hostpath volume numbering, so skipping a volume does not renumber the
// workload's own hostpath volumes.
func workspaceVolumeAppliesTo(vol v1.WorkspaceVolume, workload *v1.Workload) bool {
	return commonworkload.WorkspaceVolumeMountedInto(&vol, workload)
}

// hostPathSource returns the hostPath volume source and the mount subPath for one of a workload's
// spec.hostpath entries, and whether the workspace shows the entry only read-only. Admission lets a
// workload mount, without the workload/privileged grant, only entries under a root its workspace
// declares for the workload's scope (commonworkload.DeclaredHostPathRoot: below a hostpath volume's
// hostPath joined with its subPath, and outside its user directories), but that check is lexical:
// a symlink under the root, which any workload mounting the root can create, could still point
// anywhere on the node or into the user directories. So the pod mounts the declared root and
// reaches the entry through subPath, which the kubelet resolves inside the root and refuses when it
// escapes it; and the entry is mounted read-only when every volume that declares it is read-only
// (ReadOnlyMany). External pods (whose provider refuses subPath; modifyVolumes refuses their
// entries below a volume's hostPath unless user directories are mounted for external Pods) keep the
// entry as the hostPath source, read-only on the same terms. Entries under no declared root
// (granted by workload/privileged, or admitted before roots were enforced) keep the entry as the
// hostPath source, except in a sandbox, which modifyVolumes refuses (checkSandboxHostPath).
func hostPathSource(workload *v1.Workload, workspace *v1.Workspace, hostpath string) (string, string, bool) {
	declared := commonworkload.DeclaredHostPathRoot(workspace, commonworkload.GetScope(workload), hostpath)
	switch {
	case declared.Root == "":
		return hostpath, "", false
	case isExternalWorkload(workload):
		return hostpath, "", declared.ReadOnly || prewarmModelDirMounted(workload)
	default:
		return declared.Root, declared.Sub, declared.ReadOnly
	}
}

// emptyNodeVolumes replaces the hostPath volumes of a template by empty volumes, which the containers mount
// in the same places.
func emptyNodeVolumes(volumes []interface{}) {
	for i := range volumes {
		if vol, ok := volumes[i].(map[string]interface{}); ok && vol["hostPath"] != nil {
			delete(vol, "hostPath")
			vol["emptyDir"] = map[string]interface{}{}
		}
	}
}

// checkPrivilegedVolumeHostPath refuses to mount a hostpath entry that reaches a workspace volume
// with requiresPrivilegedGrant (commonworkload.PrivilegedVolumeOverlapping) into a workload whose
// creator was not found to hold the workload/privileged grant: neither privileged nor marked by
// the apiserver with WorkloadHostPathAuthzAnnotation. The apiserver and the webhook refuse such an
// entry when it is added, but a workload created before the volume required the grant still
// carries it, and an update that keeps it is not judged again.
func checkPrivilegedVolumeHostPath(workload *v1.Workload, workspace *v1.Workspace, hostpath string) error {
	if v1.IsPrivileged(workload) || v1.GetAnnotation(workload, v1.WorkloadHostPathAuthzAnnotation) == v1.TrueStr {
		return nil
	}
	if reason := commonworkload.PrivilegedVolumeRefusal(workspace, []string{hostpath},
		commonworkload.WorkloadPrivilegedGrant); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// prewarmModelDirMounted reports whether the workload is the pod of a model prewarm job on an external
// node, which may mount its model directory below the declared root, read-only. The webhook sets the
// mark only for a verified job, and no request can set it.
func prewarmModelDirMounted(workload *v1.Workload) bool {
	return v1.GetAnnotation(workload, v1.WorkloadModelPrewarmDirAnnotation) == v1.TrueStr
}

// checkExternalHostPath refuses an external workload's hostpath entry that lies below the hostPath
// of a hostpath volume of its workspace (commonworkload.HostPathVolumeRoot, the root the provider
// approves). The provider refuses subPath, so such an entry could only be mounted as its own
// hostPath, and a symlink under the root would then reach any path on the node.
//
// With external_execution.user_dir_mounts on, the provider admits a path below an approved root and
// mounts it without following symlinks, so such an entry is allowed and mounted as its own hostPath
// (read-only under a read-only volume, and for a Sandbox unless sandboxHostPathReadOnly finds it
// read-write); checkExternalPodHostPaths keeps it out of the user directories.
func checkExternalHostPath(workload *v1.Workload, workspace *v1.Workspace, hostpath string) error {
	if !isExternalWorkload(workload) || userDirMountsEnabled(workload) || prewarmModelDirMounted(workload) {
		return nil
	}
	root, sub := commonworkload.HostPathVolumeRoot(workspace, commonworkload.GetScope(workload), hostpath)
	if root != "" && sub != "" {
		return fmt.Errorf("hostpath %q of an external workload is below the "+
			"declared root %q; an external workload can mount only the declared root itself", hostpath, root)
	}
	return nil
}

// checkSandboxHostPath refuses to mount a hostpath entry of a sandbox that its workspace does not
// declare for sandboxes (commonworkload.DeclaredHostPathRoot). The webhook refuses such an entry
// when the sandbox is created, but the workspace can stop declaring it afterwards, and an entry
// under no declared root would be mounted as its own hostPath, without the subPath that keeps a
// symlink inside the root.
func checkSandboxHostPath(workload *v1.Workload, workspace *v1.Workspace, hostpath string) error {
	if !commonworkload.IsSandBox(workload) ||
		commonworkload.DeclaredHostPathRoot(workspace, v1.SandboxScope, hostpath).Root != "" {
		return nil
	}
	return fmt.Errorf("hostpath %q of the sandbox is not declared by workspace %s", hostpath, workload.Spec.Workspace)
}

// modifyVolumes adds volume definitions to the Kubernetes object based on workspace and workload specifications.
func modifyVolumes(obj *unstructured.Unstructured, workload *v1.Workload, workspace *v1.Workspace, path []string) error {
	volumes, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}

	maxId := 0
	hasNewVolume := false
	if v1.IsNodeVolumesOff(workload) {
		emptyNodeVolumes(volumes)
		hasNewVolume = len(volumes) > 0
	}
	if workspace != nil && v1.IsEnableWorkspaceStorage(workload) {
		for _, vol := range workspace.Spec.Volumes {
			if vol.Id > maxId {
				maxId = vol.Id
			}
			if !workspaceVolumeAppliesTo(vol, workload) {
				continue
			}
			if mounts, replaced, err := externalUserDirMounts(workload, vol); err != nil {
				return err
			} else if replaced {
				for _, m := range mounts {
					volumes = append(volumes, buildHostPathVolume(m.name, m.hostPath, m.hostType))
				}
				hasNewVolume = true
				continue
			}
			volumeName := vol.GenFullVolumeId()
			var volume interface{}
			if vol.Type == v1.HOSTPATH {
				volume = buildHostPathVolume(volumeName, vol.HostPath, "Directory")
			} else {
				volume = buildPvcVolume(volumeName)
			}
			volumes = append(volumes, volume)
			hasNewVolume = true
		}
	}
	for _, hostpath := range workload.Spec.Hostpath {
		maxId++
		volumeName := v1.GenFullVolumeId(v1.HOSTPATH, maxId)
		if err = checkExternalHostPath(workload, workspace, hostpath); err != nil {
			return err
		}
		if err = checkPrivilegedVolumeHostPath(workload, workspace, hostpath); err != nil {
			return err
		}
		if err = checkSandboxHostPath(workload, workspace, hostpath); err != nil {
			return err
		}
		source, _, _ := hostPathSource(workload, workspace, hostpath)
		volumes = append(volumes, buildHostPathVolume(volumeName, source, "Directory"))
		hasNewVolume = true
	}
	for _, secret := range workload.Spec.Secrets {
		if secret.Type == v1.SecretGeneral {
			volumes = append(volumes, buildSecretVolume(secret.Id))
			hasNewVolume = true
		}
	}
	if !hasNewVolume {
		return nil
	}
	if err = jobutils.SetNestedField(obj.Object, volumes, path); err != nil {
		return err
	}
	return nil
}

// modifyImageSecrets adds image pull secrets to the Kubernetes object based on workload configuration.
func modifyImageSecrets(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	secrets, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if len(workload.Spec.Secrets) == 0 {
		return nil
	}
	for _, s := range workload.Spec.Secrets {
		if s.Type == v1.SecretImage {
			secrets = append(secrets, buildImageSecret(s.Id))
		}
	}
	if err = jobutils.SetNestedField(obj.Object, secrets, path); err != nil {
		return err
	}
	return nil
}

// modifyPrivilegedSecurity configures the security context for OpsJob operations and privileged workloads.
// For OpsJob types, runs as root user. For privileged workloads, also sets privileged mode.
func modifyPrivilegedSecurity(container map[string]interface{}, workload *v1.Workload) {
	if v1.GetOpsJobType(workload) == "" && !v1.IsPrivileged(workload) {
		return
	}
	// run as root
	securityContext := map[string]interface{}{
		"runAsUser":  int64(0),
		"runAsGroup": int64(0),
	}
	if v1.IsPrivileged(workload) {
		securityContext["privileged"] = true
	}
	container["securityContext"] = securityContext
}

// modifyPriorityClass sets the priority class for the workload based on its specification.
func modifyPriorityClass(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	priorityClass := commonworkload.GeneratePriorityClass(workload)
	if err := jobutils.SetNestedField(obj.Object, priorityClass, path); err != nil {
		return err
	}
	return nil
}

// modifyServiceAccountName sets the service account name for the workload based on its specification.
func modifyServiceAccountName(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	if v1.GetOpsJobType(workload) == string(v1.OpsJobCDType) {
		if err := jobutils.SetNestedField(obj.Object, common.PrimusSafeName, path); err != nil {
			return err
		}
	}
	if commonworkload.IsCICDGithubRunner(workload) {
		if err := jobutils.SetNestedField(obj.Object, common.GithubRunnerServiceAccount, path); err != nil {
			return err
		}
	}
	return nil
}

// modifyHostNetwork enables or disables host networking based on workload rdma-resource.
func modifyHostNetwork(obj *unstructured.Unstructured, workload *v1.Workload, path []string, resourceId int) error {
	isEnableHostNetwork := commonworkload.IsEnabledHostNetwork(workload, resourceId)
	if err := jobutils.SetNestedField(obj.Object, isEnableHostNetwork, path); err != nil {
		return err
	}
	return nil
}

// modifyHostPid configures host PID and IPC settings for OpsJob preflight operations.
func modifyHostPid(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	if !v1.IsPrivileged(workload) {
		return nil
	}
	path := podSpecPath(workload, resourceSpec, "hostPID")
	if err := jobutils.SetNestedField(obj.Object, true, path); err != nil {
		return err
	}
	path = podSpecPath(workload, resourceSpec, "hostIPC")
	if err := jobutils.SetNestedField(obj.Object, true, path); err != nil {
		return err
	}
	return nil
}

// modifyStrategy configures deployment update strategy for Deployment workloads.
func modifyStrategy(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	if workload.SpecKind() != common.DeploymentKind {
		return nil
	}
	rollingUpdate := buildStrategy(workload)
	if len(rollingUpdate) == 0 {
		return nil
	}
	if err := jobutils.SetNestedField(obj.Object, rollingUpdate, path); err != nil {
		return err
	}
	return nil
}

// modifySelector sets the selector for service objects to match the workload.
func modifySelector(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	selector := buildSelector(workload)
	if len(selector) == 0 {
		return nil
	}
	if err := jobutils.SetNestedField(obj.Object, selector, path); err != nil {
		return err
	}
	return nil
}

// modifyHostAliases adds the cluster's configured /etc/hosts entries, which let a
// container resolve a registry its cluster's DNS does not (Save Image uploads from inside
// the container). hostAliases is a Pod field every node type honours, a kubelet's and a
// virtual kubelet's alike. Entries the template already has are kept.
func modifyHostAliases(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	cfg, ok, err := commonconfig.GetSaveImageCluster(v1.GetClusterId(workload))
	if err != nil {
		return err
	}
	if !ok || len(cfg.HostAliases) == 0 {
		return nil
	}
	aliases, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	for _, a := range cfg.HostAliases {
		if a.IP == "" || len(a.Hostnames) == 0 {
			continue
		}
		hostnames := make([]interface{}, 0, len(a.Hostnames))
		for _, h := range a.Hostnames {
			hostnames = append(hostnames, h)
		}
		aliases = append(aliases, map[string]interface{}{"ip": a.IP, "hostnames": hostnames})
	}
	return jobutils.SetNestedField(obj.Object, aliases, path)
}

// modifyTolerations adds tolerations to tolerate all taints when IsTolerateAll is enabled or tolerate sticky node taints
func modifyTolerations(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	// External pods must not carry a keyless Exists toleration (R4). Match the webhook:
	// clear the flag and continue so stock objects (or workspaces labeled external later)
	// still dispatch.
	if isExternalWorkload(workload) && workload.Spec.IsTolerateAll {
		workload.Spec.IsTolerateAll = false
	}
	if !workload.Spec.IsTolerateAll && !v1.IsRetryingOnOriginal(workload) {
		return nil
	}
	var tolerations []interface{}
	if workload.Spec.IsTolerateAll {
		tolerations = []interface{}{
			map[string]interface{}{
				"operator": "Exists",
			},
		}
	} else {
		taintKey := commonfaults.GenerateTaintKey(v1.StickyNodesMonitorId)
		tolerations = []interface{}{
			map[string]interface{}{
				"key":      taintKey,
				"operator": "Equal",
				"value":    workload.Name,
			},
		}
	}
	if err := jobutils.SetNestedField(obj.Object, tolerations, path); err != nil {
		return err
	}
	return nil
}

// buildCommands constructs the command array for executing the workload entry point.
func buildCommands(workload *v1.Workload, id int) []interface{} {
	entryPoint := buildEntryPoint(workload, id)
	if entryPoint == "" {
		return nil
	}
	if commonworkload.IsRayJob(workload) {
		return []interface{}{entryPoint}
	}
	// Only launcher workloads: exec so launcher.sh becomes PID 1 (see launcher.sh). CICD and
	// other raw shell entrypoints must stay plain -c without exec to preserve multi-command scripts.
	if workload.SpecKind() == common.CICDGithubRunnerKind {
		return []interface{}{"/bin/sh", "-c", entryPoint}
	}
	// A raw script runs under a stop signal forwarder. The entry point stays the last element,
	// which isEntrypointChanged compares.
	if workload.SpecKind() == common.CICDScaleRunnerSetKind {
		return []interface{}{"/bin/sh", "-c", stopSignalForwarder, "sh", entryPoint}
	}
	return []interface{}{"/bin/sh", "-c", "exec " + entryPoint}
}

// stopSignalForwarder runs its first argument as a shell script in a child shell. A container's
// PID 1 drops a signal it has no handler for, so a TERM is forwarded once to the process group
// the script runs in. The forwarder then waits until every other process of the group has
// ended, since the exit of PID 1 kills them, and exits with the script's code.
const stopSignalForwarder = `stopped=
trap 'stopped=1; trap "" TERM; kill -s TERM 0 2>/dev/null' TERM
/bin/sh -c "$1" &
pid=$!
wait "$pid"
rc=$?
while kill -0 "$pid" 2>/dev/null; do wait "$pid"; rc=$?; done
group_alive() {
  read -r s < "/proc/$$/stat" || return 1
  set -- ${s##*) }
  g=$3
  for f in /proc/[0-9]*/stat; do
    [ "$f" = "/proc/$$/stat" ] && continue
    read -r s 2>/dev/null < "$f" || continue
    set -- ${s##*) }
    [ "$1" != Z ] && [ "$3" = "$g" ] && return 0
  done
  return 1
}
if [ -n "$stopped" ]; then
  while group_alive; do sleep 0.2 2>/dev/null || sleep 1; done
fi
exit "$rc"`

// buildEntryPoint constructs the command entry point for a workload.
func buildEntryPoint(workload *v1.Workload, id int) string {
	if commonworkload.IsCICDGithubRunner(workload) {
		return githubRunnerEntryPoint(workload, id)
	}
	if len(workload.Spec.EntryPoints) <= id || workload.Spec.EntryPoints[id] == "" {
		if id > 0 && commonworkload.IsRayJob(workload) {
			return Launcher
		}
		return ""
	}

	result := ""
	switch workload.SpecKind() {
	case common.CICDScaleRunnerSetKind:
		result = workload.Spec.EntryPoints[id]
	default:
		result = Launcher + " " + workload.Spec.EntryPoints[id]
	}
	return result
}

func githubRunnerEntryPoint(_ *v1.Workload, _ int) string {
	return commonworkload.GithubRunnerStartScript()
}

func launcherEntryPayload(ep string) (string, bool) {
	const marker = "/shared-data/launcher.sh"
	i := strings.Index(ep, marker)
	if i < 0 {
		return "", false
	}
	payload := strings.TrimSpace(ep[i+len(marker):])
	payload = strings.Trim(payload, `'"`)
	return payload, true
}

// entrypointsEqual compares two entrypoint strings, treating launcher-style
// commands with quoted vs unquoted base64 payload as equivalent, and
// treating legacy /bin/sh launcher prefix the same as /bin/bash.
func entrypointsEqual(newEp, oldEp string) bool {
	if newEp == oldEp {
		return true
	}
	pNew, okNew := launcherEntryPayload(newEp)
	pOld, okOld := launcherEntryPayload(oldEp)
	if okNew && okOld {
		return pNew == pOld
	}
	prefix := Launcher + " "
	if strings.HasPrefix(newEp, prefix) && strings.HasPrefix(oldEp, prefix) {
		newPayload := strings.Trim(strings.TrimPrefix(newEp, prefix), "'")
		oldPayload := strings.Trim(strings.TrimPrefix(oldEp, prefix), "'")
		return newPayload == oldPayload
	}
	return false
}

// inferaLauncherFlags returns the launcher flags normalizeInferaIDEP grafts
// onto the Resources[id] slot's command on top of buildCommands: the sglang
// disaggregation flags for a prefill/decode role, and the multi-node flags for
// a role declared multi-node with more than one node. It returns "" for a role
// that gets neither - frontend, and a worker that is not multi-node - whose
// rendered command is therefore exactly what buildCommands produces.
//
// The concatenation order matches normalizeInferaIDEP, which runs
// applyInferaRoleFields before appendSglangMultinodeArgs. The two flag sets
// share no flag name, so appending them in one pass drops the same
// user-declared flags (stripUserDeclaredFlags) that two passes would.
func inferaLauncherFlags(adminWorkload *v1.Workload, id int) string {
	if !commonworkload.IsInferaDeployment(adminWorkload) || id >= len(adminWorkload.Spec.Resources) {
		return ""
	}
	roles := commonworkload.GetInferaServiceRoles(adminWorkload)
	if id >= len(roles) {
		return ""
	}
	role := roles[id]
	flags := make([]string, 0, 2)
	switch role {
	case common.DynamoRolePrefill, common.DynamoRoleDecode:
		flags = append(flags, sglangDisaggFlags(role, commonworkload.GetInferaKVTransferBackend(adminWorkload)))
	}
	if n := adminWorkload.Spec.Resources[id].Replica; n > 1 &&
		commonworkload.IsInferaMultinodeRole(adminWorkload, role) {
		flags = append(flags, sglangMultinodeFlags(n))
	}
	return strings.Join(flags, " ")
}

// expectedCommands returns the command the object should carry for
// Resources[id]: buildCommands, plus for an InferaDeployment the flags
// normalizeInferaIDEP injects on top of it. Rebuilding an IDEP command through
// here is what lets the sync path apply an entrypoint edit without dropping
// the disaggregation and multi-node flags the Workload spec does not describe.
func expectedCommands(adminWorkload *v1.Workload, id int) []interface{} {
	cmds := buildCommands(adminWorkload, id)
	flags := inferaLauncherFlags(adminWorkload, id)
	if len(cmds) == 0 || flags == "" {
		return cmds
	}
	if out, ok := appendLauncherArgs(cmds, flags); ok {
		return out
	}
	return cmds
}

// expectedEntryPoint is the read side of expectedCommands: the entry the
// rendered command is compared against by isEntrypointChanged. Keeping the two
// in step is what keeps a steady-state IDEP from reporting drift on every
// reconcile.
func expectedEntryPoint(adminWorkload *v1.Workload, id int) string {
	ep := buildEntryPoint(adminWorkload, id)
	flags := inferaLauncherFlags(adminWorkload, id)
	if ep == "" || flags == "" {
		return ep
	}
	if out, ok := appendLauncherFlags(ep, flags); ok {
		return out
	}
	return ep
}

// buildObjectLabels creates a map of labels for object tracking.
//
// An external workload's labels also carry primus-safe.user.id, the id of the workload's creator
// (the Workload's own label, which the apiserver sets from the authenticated user and the
// webhook keeps immutable). The provider admits a hostPath below a per-user root only for a Pod
// whose label names that user, so the value is SaFE's alone: every caller writes these labels
// over what the template carried, and the workload's other labels are copied only without the
// primus-safe. prefix. It is empty when the workload has none, which the provider reads as no
// user, rather than left to whatever the template said.
func buildObjectLabels(workload *v1.Workload) map[string]interface{} {
	result := map[string]interface{}{
		v1.WorkloadIdLabel:          getRootWorkloadId(workload),
		v1.WorkloadDispatchCntLabel: buildDispatchCount(workload),
	}
	if workload.UID != "" {
		result[v1.WorkloadUidLabel] = string(workload.UID)
	}
	for key, value := range workload.Labels {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
			result[key] = value
		}
	}
	if v1.GetGroupId(workload) != "" {
		result[v1.GroupIdLabel] = v1.GetGroupId(workload)
	}
	if isExternalWorkload(workload) {
		result[v1.UserIdLabel] = v1.GetUserId(workload)
	}
	return result
}

// buildObjectAnnotations creates a map of annotations for object tracking.
// WorkloadTimeoutSecondsAnnotation is never copied from the workload: buildPodAnnotations
// derives it from the workload's timeout.
func buildObjectAnnotations(workload *v1.Workload) map[string]interface{} {
	result := make(map[string]interface{})
	for key, value := range workload.Annotations {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) && key != v1.WorkloadTimeoutSecondsAnnotation {
			result[key] = value
		}
	}
	if v1.GetUserName(workload) != "" {
		result[v1.UserNameAnnotation] = v1.GetUserName(workload)
	}
	if account := v1.GetUserAccount(workload); account != "" {
		result[v1.UserAccountAnnotation] = account
	}
	return result
}

// buildPodLabels creates a map of labels for pod of k8s object.
func buildPodLabels(workload *v1.Workload) map[string]interface{} {
	result := buildObjectLabels(workload)
	result[v1.K8sObjectIdLabel] = workload.Name
	if isExternalWorkload(workload) {
		result[v1.ExternalExecutionLabel] = v1.TrueStr
	}
	return result
}

// buildPodIdentityLabels returns the labels that tell the workspace and the kind of a Pod's
// workload. Unlike buildPodLabels they are written only when the object is created
// (addPodIdentityLabels): the sync path keeps the Pod template a running object has, since
// adding labels to it would restart its Pods.
func buildPodIdentityLabels(workload *v1.Workload) map[string]interface{} {
	result := make(map[string]interface{}, 2)
	if workload.Spec.Workspace != "" {
		result[v1.WorkspaceIdLabel] = workload.Spec.Workspace
	}
	if kind := workload.SpecKind(); kind != "" {
		result[v1.WorkloadKindLabel] = kind
	}
	return result
}

// addPodIdentityLabels adds buildPodIdentityLabels to the Pod templates of an object that is
// about to be created, wherever buildPodLabels went: the template metadata updateMetadata
// writes, a DynamoGraphDeployment service's labels and an InferaDeployment role's podLabels.
// A label already there keeps its value; selectors are not touched. A MonarchMesh has no Pod
// template: its Pods take the object's labels, which are left as they are.
func addPodIdentityLabels(obj *unstructured.Unstructured, workload *v1.Workload, rt *v1.ResourceTemplate) error {
	identity := buildPodIdentityLabels(workload)
	if len(identity) == 0 || commonworkload.IsMonarchMesh(workload) {
		return nil
	}
	if commonworkload.IsInferaDeployment(workload) {
		for i := range commonworkload.GetInferaServiceRoles(workload) {
			slotPath := []string{"spec", "services", "role" + strconv.Itoa(i)}
			if err := addMissingLabels(obj, slotPath, append(slotPath, "podLabels"), identity); err != nil {
				return err
			}
		}
		return nil
	}
	if commonworkload.IsDynamoDeployment(workload) {
		for i := range commonworkload.GetDynamoServiceRoles(workload) {
			slotPath := []string{"spec", "services", "role" + strconv.Itoa(i)}
			if err := addMissingLabels(obj, slotPath, append(slotPath, "labels"), identity); err != nil {
				return err
			}
		}
	}
	if rt == nil {
		return nil
	}
	for i, t := range rt.Spec.ResourceSpecs {
		if i >= len(workload.Spec.Resources) {
			break
		}
		templatePath := t.TemplatePath()
		labelsPath := append(append([]string{}, templatePath...), "metadata", "labels")
		if err := addMissingLabels(obj, templatePath, labelsPath, identity); err != nil {
			return err
		}
	}
	return nil
}

// addMissingLabels sets the labels missing from the map at labelsPath, when the object has
// parentPath (an empty parentPath is the object itself).
func addMissingLabels(obj *unstructured.Unstructured, parentPath, labelsPath []string, labels map[string]interface{}) error {
	if len(parentPath) > 0 {
		_, found, err := jobutils.NestedMap(obj.Object, parentPath)
		if err != nil || !found {
			return err
		}
	}
	existing, _, err := jobutils.NestedMap(obj.Object, labelsPath)
	if err != nil {
		return err
	}
	if existing == nil {
		existing = make(map[string]interface{}, len(labels))
	}
	for k, v := range labels {
		if _, ok := existing[k]; !ok {
			existing[k] = v
		}
	}
	return jobutils.SetNestedField(obj.Object, existing, labelsPath)
}

// buildPodAnnotations creates a map of annotations for pod of k8s object.
func buildPodAnnotations(workload *v1.Workload, resourceId int) map[string]interface{} {
	result := buildObjectAnnotations(workload)
	result[v1.ResourceIdAnnotation] = strconv.Itoa(resourceId)
	// States how long the pod needs to run, so capacity scheduling can place it on a node that lives
	// that long. It is the timeout as written, on every dispatch including failover.
	if seconds, ok := commonworkload.DeclaredTimeoutSeconds(workload); ok {
		result[v1.WorkloadTimeoutSecondsAnnotation] = strconv.FormatInt(seconds, 10)
	}
	mainContainerName := commonworkload.GetMainContainer(workload, workload.SpecKind(), resourceId)
	if mainContainerName != "" {
		result[v1.MainContainerAnnotation] = mainContainerName
	}
	// Carries Autopilot identifiers onto the execution pod for post-bind recheck.
	for key, value := range externalPodAnnotations(workload) {
		result[key] = value
	}
	return result
}

// buildEnvironment creates environment variables for the workload container.
// CICD scale sets, github runners and ephemeral runners require the encrypted API key annotation;
// an ephemeral runner carries its scale set's annotation (cicdWorkloadWithParentAPIKey).
func buildEnvironment(workload *v1.Workload, workspace *v1.Workspace, resourceId int) ([]interface{}, error) {
	var result []interface{}
	if resourceId >= 0 && resourceId < len(workload.Spec.Resources) && workload.Spec.Resources[resourceId].HasGpu() {
		if workload.GetEnv("AINIC_DRIVER_VERSION") != "" {
			result = addEnvVar(result, workload, "NCCL_IB_GID_INDEX", "1")
			result = addEnvVar(result, workload, "NCCL_DMABUF_ENABLE", "0")
			result = addEnvVar(result, workload, "NCCL_MAX_P2P_CHANNELS", "56")
			result = addEnvVar(result, workload, "NET_OPTIONAL_RECV_COMPLETION", "1")
			result = addEnvVar(result, workload, "NCCL_IB_USE_INLINE", "1")
			result = addEnvVar(result, workload, "RCCL_GDR_FLUSH_GPU_MEM_NO_RELAXED_ORDERING", "0")
			result = addEnvVar(result, workload, "NCCL_GDR_FLUSH_DISABLE", "1")
			result = addEnvVar(result, workload, "NCCL_IGNORE_CPU_AFFINITY", "1")
			result = addEnvVar(result, workload, "LD_LIBRARY_PATH", "/opt/amd-anp/build:/opt/rccl/build/release:/opt/rocm/lib")
		} else {
			result = addEnvVar(result, workload, "NCCL_IB_GID_INDEX", "3")
		}
		result = addEnvVar(result, workload, "GPUS_PER_NODE", workload.Spec.Resources[resourceId].GPU)
	}

	// The hang check reads the kubelet pod log layout under /var/log, which external pods and
	// pods without node volumes do not have; supervising them would report healthy jobs as hung.
	if workload.Spec.IsSupervised && !isExternalWorkload(workload) && !v1.IsNodeVolumesOff(workload) {
		result = addEnvVar(result, workload, "ENABLE_SUPERVISE", v1.TrueStr)
		if commonconfig.GetWorkloadHangCheckInterval() > 0 {
			result = addEnvVar(result, workload, "HANG_CHECK_INTERVAL",
				strconv.Itoa(commonconfig.GetWorkloadHangCheckInterval()))
		}
	}
	result = addEnvVar(result, workload, "WORKLOAD_ID", getRootWorkloadId(workload))
	result = addEnvVar(result, workload, "MAIN_CONTAINER_NAME",
		commonworkload.GetMainContainer(workload, workload.SpecKind(), resourceId))
	result = addEnvVar(result, workload, "WORKLOAD_KIND", workload.SpecKind())
	result = addEnvVar(result, workload, "WORKSPACE", workload.Spec.Workspace)
	result = addEnvVar(result, workload, "SAFE_WORKSPACE", workload.Spec.Workspace)
	result = addEnvVar(result, workload, "DISPLAY_NAME", v1.GetDisplayName(workload))
	result = addEnvVar(result, workload, "DISPATCH_COUNT", strconv.Itoa(v1.GetWorkloadDispatchCnt(workload)+1))
	// USER_ID is skipped if already set via Spec.Env. CICD scale sets, github runners and
	// ephemeral runners require the encrypted API key annotation; a UnifiedJob takes its scale set's
	// annotation and falls back to the DB lookup without one.
	result = addEnvVar(result, workload, jobutils.UserIdEnv, v1.GetUserId(workload))
	if commonworkload.IsCICDProxyRoot(workload) || commonworkload.IsCICDEphemeralRunner(workload) {
		apiKey, err := cicdAPIKey(workload)
		if err != nil {
			return nil, err
		}
		result = addEnvVar(result, workload, jobutils.UserApiKeyEnv, apiKey)
	} else if workload.SpecKind() == common.UnifiedJobKind {
		if v1.GetAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation) != "" {
			apiKey, err := cicdAPIKey(workload)
			if err != nil {
				return nil, err
			}
			result = addEnvVar(result, workload, jobutils.UserApiKeyEnv, apiKey)
		} else if platformKey := platformKeyForUserFn(workload); platformKey != "" {
			result = addEnvVar(result, workload, jobutils.UserApiKeyEnv, platformKey)
		}
	}
	if commonworkload.IsAuthoring(workload) {
		result = addEnvVar(result, workload, jobutils.AdminControlPlaneEnv, v1.GetAdminControlPlane(workload))
	}
	if workspace != nil && v1.IsEnableWorkspaceStorage(workload) {
		for _, vol := range workspace.Spec.Volumes {
			if vol.EnableUserDir && workspaceVolumeAppliesTo(vol, workload) {
				if userDirLeftOut(workload, vol) {
					break
				}
				userDir := vol.MountPath + "/" + generateUserDir(v1.GetUserId(workload))
				result = addEnvVar(result, workload, jobutils.UserDataEnv, userDir)
				break
			}
		}
	}
	return result, nil
}

func addEnvVar(result []interface{}, workload *v1.Workload, name, value string) []interface{} {
	if len(workload.Spec.Env) > 0 {
		if _, ok := workload.Spec.Env[name]; ok {
			return result
		}
	}
	return append(result, map[string]interface{}{
		"name":  name,
		"value": value,
	})
}

// buildPorts constructs port definitions for the pytorch-job container.
func buildPorts(workload *v1.Workload) []interface{} {
	jobPort := map[string]interface{}{
		"containerPort": int64(workload.Spec.JobPort),
		"protocol":      "TCP",
		"name":          common.PytorchJobPortName,
	}
	return []interface{}{jobPort}
}

// buildHealthCheck creates a health check probe configuration.
func buildHealthCheck(healthz *v1.HealthCheck) map[string]interface{} {
	if healthz == nil {
		return nil
	}
	probe := map[string]interface{}{
		"failureThreshold":    int64(healthz.FailureThreshold),
		"initialDelaySeconds": int64(healthz.InitialDelaySeconds),
		"periodSeconds":       int64(healthz.PeriodSeconds),
		"httpGet": map[string]interface{}{
			"path": healthz.Path,
			"port": int64(healthz.Port),
		},
	}
	if healthz.TimeoutSeconds > 0 {
		probe["timeoutSeconds"] = int64(healthz.TimeoutSeconds)
	}
	return probe
}

// buildVolumeMount creates a volume mount definition.
func buildVolumeMount(name, mountPath, subPath, userId string, readOnly, enableUserDir bool) interface{} {
	userDir := generateUserDir(userId)
	if enableUserDir {
		if subPath == "" {
			subPath = userDir
		} else {
			subPath += "/" + userDir
		}
		mountPath += "/" + userDir
	}
	volMount := map[string]interface{}{
		"mountPath": mountPath,
		"name":      name,
		"readOnly":  readOnly,
	}
	if subPath != "" {
		volMount["subPath"] = subPath
	}
	return volMount
}

// buildHostPathVolume creates a host path volume definition.
func buildHostPathVolume(volumeName, hostPath, hostPathType string) interface{} {
	return map[string]interface{}{
		"hostPath": map[string]interface{}{
			"path": hostPath,
			"type": hostPathType,
		},
		"name": volumeName,
	}
}

// buildPvcVolume creates a persistent volume claim volume definition.
func buildPvcVolume(volumeName string) interface{} {
	return map[string]interface{}{
		"persistentVolumeClaim": map[string]interface{}{
			"claimName": volumeName,
		},
		"name": volumeName,
	}
}

// buildSecretVolume creates a volume definition for a Kubernetes secret.
// This allows containers to mount the secret data as a volume.
func buildSecretVolume(secretName string) interface{} {
	return map[string]interface{}{
		"secret": map[string]interface{}{
			"secretName": secretName,
		},
		"name": secretName,
	}
}

// buildRequiredMatchExpression creates node selector match expressions based on workload specifications.
func buildRequiredMatchExpression(workload *v1.Workload) []interface{} {
	var result []interface{}
	// Virtual nodes do not carry the SaFE workspace label; external pods are confined by
	// the provider-approved hostnames below.
	if workload.Spec.Workspace != corev1.NamespaceDefault && !isExternalWorkload(workload) {
		result = append(result, map[string]interface{}{
			"key":      v1.WorkspaceIdLabel,
			"operator": "In",
			"values":   []interface{}{workload.Spec.Workspace},
		})
	}
	for key, val := range workload.Spec.CustomerLabels {
		// On the claim path, user hostname constraints are dropped so they cannot AND with
		// the provider-approved set. On the kube-scheduler path they are kept (R3).
		if userHostnameConstraintsDropped(workload) && isHostNodeConstraint(key) {
			continue
		}
		var values []interface{}
		parts := strings.Fields(val)
		for i := range parts {
			values = append(values, parts[i])
		}
		operator := "In"
		if key == common.ExcludedNodes {
			// With preferred affinity the excluded nodes are a preferred term instead
			// (see modifyPreferredNodeAffinity), so a node that is the only one with free
			// capacity can still be used.
			if v1.GetNodesAffinity(workload) == common.NodesAffinityPreferred {
				continue
			}
			key = v1.K8sHostName
			operator = "NotIn"
		} else if key == v1.K8sHostName || key == common.SpecifiedNodes {
			affinity, ok := workload.Annotations[v1.NodesAffinityAnnotation]
			if ok && affinity != common.NodesAffinityRequired {
				continue
			}
			key = v1.K8sHostName
		}
		result = append(result, map[string]interface{}{
			"key":      key,
			"operator": operator,
			"values":   values,
		})
	}
	// Confine the pod to the virtual nodes the provider approved for this claim. Required
	// affinity rather than spec.nodeName: the execution cluster scheduler must still do the
	// binding, and the provider verifies that actual binding before it starts the task.
	// User hostname constraints are omitted above so they cannot AND with this set.
	// The provider's VK admission also pins on matchFields metadata.name
	// (applied in applyExternalNodePin).
	if nodes := externalApprovedNodes(workload); len(nodes) > 0 {
		values := make([]interface{}, 0, len(nodes))
		for i := range nodes {
			values = append(values, nodes[i])
		}
		result = append(result, map[string]interface{}{
			"key":      v1.K8sHostName,
			"operator": "In",
			"values":   values,
		})
	}
	return result
}

// isHostNodeConstraint reports customer labels that select or exclude nodes by hostname.
func isHostNodeConstraint(key string) bool {
	return key == common.ExcludedNodes || key == v1.K8sHostName || key == common.SpecifiedNodes
}

// userHostnameConstraintsDropped reports whether user hostname constraints are ignored for the
// workload: on the external claim path the pod is confined to the provider-approved nodes, so a
// user constraint must not AND with that set. The kube-scheduler path keeps them.
func userHostnameConstraintsDropped(workload *v1.Workload) bool {
	return isExternalWorkload(workload) && !isKubeSchedulerPlacement(workload)
}

// buildSharedMemoryVolume creates an emptyDir volume with memory medium for shared memory.
func buildSharedMemoryVolume(sizeLimit string) interface{} {
	return map[string]interface{}{
		"emptyDir": map[string]interface{}{
			"medium":    string(corev1.StorageMediumMemory),
			"sizeLimit": sizeLimit,
		},
		"name": SharedMemoryVolume,
	}
}

// buildStrategy creates deployment strategy configuration.
func buildStrategy(workload *v1.Workload) map[string]interface{} {
	// Guard against nil Service: Workload.Spec.Service is *Service and
	// many workload kinds (e.g. RayJob without an externally-exposed
	// service) omit it entirely. Dereferencing a nil Service panics
	// the workload controller's reconcile loop.
	if workload == nil || workload.Spec.Service == nil {
		return nil
	}
	keys := []string{"maxSurge", "maxUnavailable"}
	rollingUpdate := make(map[string]interface{})
	for _, key := range keys {
		if v, ok := workload.Spec.Service.Extends[key]; ok && v != "" {
			rollingUpdate[key] = v
		}
	}
	if len(rollingUpdate) == 0 {
		return nil
	}
	return map[string]interface{}{
		"type":          "RollingUpdate",
		"rollingUpdate": rollingUpdate,
	}
}

// buildSelector creates label selector for matching pods.
func buildSelector(workload *v1.Workload) map[string]interface{} {
	return map[string]interface{}{
		"matchLabels": map[string]interface{}{
			v1.K8sObjectIdLabel: workload.Name,
		},
	}
}

// buildImageSecret creates an image pull secret reference.
func buildImageSecret(secretId string) interface{} {
	return map[string]interface{}{
		"name": secretId,
	}
}

// convertEnvsToStringMap extracts name-value pairs from environment variable definitions.
func convertEnvsToStringMap(envs []interface{}) map[string]string {
	result := make(map[string]string)
	for _, e := range envs {
		env, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		name, ok := env["name"]
		if !ok {
			continue
		}
		value, ok := env["value"]
		if !ok {
			continue
		}
		result[name.(string)] = value.(string)
	}
	return result
}

// expectedReplica returns the replica count for Resources[id] as it appears in
// the target object. It is Resources[id].Replica, except for an Infera
// multi-node role, whose count is the node count of a single LeaderWorkerSet
// group: normalizeInferaIDEP carries that in the flat numberOfNodes field and
// sets replicas to 1. updateReplica and the drift check both take the value
// from here.
//
// The node count itself reaches the object twice: as numberOfNodes, which
// updateInferaNodeCount keeps in step, and inside the launcher's --nnodes flag,
// which expectedCommands rebuilds. Both have to move together.
func expectedReplica(adminWorkload *v1.Workload, id int) int64 {
	if id >= len(adminWorkload.Spec.Resources) {
		return 0
	}
	replica := int64(adminWorkload.Spec.Resources[id].Replica)
	if !commonworkload.IsInferaDeployment(adminWorkload) || replica <= 1 {
		return replica
	}
	roles := commonworkload.GetInferaServiceRoles(adminWorkload)
	if id < len(roles) && commonworkload.IsInferaMultinodeRole(adminWorkload, roles[id]) {
		klog.V(4).InfoS("infera multi-node role pins replicas=1; node count is fixed at create time",
			"workload", adminWorkload.Name, "role", roles[id], "nodes", replica)
		return 1
	}
	return replica
}

// updateReplica updates the replica count in the unstructured object.
func updateReplica(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, id int) error {
	if err := updateInferaNodeCount(adminWorkload, obj, resourceSpec, id); err != nil {
		return err
	}
	if len(resourceSpec.ReplicasPaths) == 0 {
		return nil
	}
	replica := expectedReplica(adminWorkload, id)
	path := resourceSpec.ReplicasPath()
	if err := jobutils.SetNestedField(obj.Object, replica, path); err != nil {
		return err
	}
	if err := updateMinReplicas(obj, resourceSpec, replica); err != nil {
		return err
	}
	if err := updateMaxReplicas(obj, resourceSpec, replica); err != nil {
		return err
	}
	return nil
}

// updateInferaNodeCount keeps an IDEP slot's numberOfNodes in step with
// Resources[id].Replica for a multi-node role.
//
// normalizeInferaIDEP writes the field on create only, but the same node count
// also reaches the object through the launcher's --nnodes flag, which the sync
// path rebuilds (expectedCommands). Scaling a multi-node role would otherwise
// leave a LeaderWorkerSet group of the old size running --nnodes with the new
// one: the rendezvous never completes, and because replicas stays pinned at 1
// the next reconcile sees no drift, so the broken state is stable and silent.
//
// The field is removed rather than set to 1 when the role is no longer
// multi-node or has scaled down to a single node, which is the shape
// normalizeInferaIDEP produces for that case.
func updateInferaNodeCount(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, id int) error {
	if !commonworkload.IsInferaDeployment(adminWorkload) || id >= len(adminWorkload.Spec.Resources) {
		return nil
	}
	path := resourceSpec.Path(inferaNodeCountField)
	roles := commonworkload.GetInferaServiceRoles(adminWorkload)
	n := adminWorkload.Spec.Resources[id].Replica
	if n <= 1 || id >= len(roles) || !commonworkload.IsInferaMultinodeRole(adminWorkload, roles[id]) {
		return jobutils.RemoveNestedField(obj.Object, path)
	}
	return jobutils.SetNestedField(obj.Object, int64(n), path)
}

// updateMaxReplicas updates the max-replicas in the unstructured object. only for ray-job
// The current job's max-replicas is equal to its replicas, meaning elastic Ray clusters are not supported.
func updateMaxReplicas(obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, replica int64) error {
	if len(resourceSpec.MaxReplicasPaths) == 0 {
		return nil
	}
	return jobutils.SetNestedField(obj.Object, replica, resourceSpec.MaxReplicasPath())
}

// updateMinReplicas updates the min-replicas(for job, it's completions count) in the unstructured object. only for job or ray-job
// The current job's min-replicas is equal to its replicas, meaning all tasks run concurrently and all must succeed.
func updateMinReplicas(obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, replica int64) error {
	if len(resourceSpec.MinReplicasPaths) == 0 {
		return nil
	}
	return jobutils.SetNestedField(obj.Object, replica, resourceSpec.MinReplicasPath())
}

func updateCICDScaleSet(obj *unstructured.Unstructured,
	adminWorkload *v1.Workload, workspace *v1.Workspace, rt *v1.ResourceTemplate) error {
	if len(rt.Spec.ResourceSpecs) == 0 {
		return fmt.Errorf("no resource template found")
	}
	adminWorkload = cicdProxyWorkload(adminWorkload, adminWorkload, obj)
	if err := updateCICDGithub(adminWorkload, obj); err != nil {
		return err
	}
	if err := updateCICDProxy(obj, adminWorkload); err != nil {
		return err
	}
	if err := updateCICDScaleSetEnvs(obj, adminWorkload, workspace, rt.Spec.ResourceSpecs[0]); err != nil {
		return err
	}
	if err := constrainCICDListener(obj, adminWorkload); err != nil {
		return err
	}
	return nil
}

// cicdListenerContainer is the name ARC gives the listener container; a
// listenerTemplate entry must match it to be merged rather than appended.
const cicdListenerContainer = "listener"

// constrainCICDListener holds the listener to the same nodes as the runners it
// serves. It sits outside the pod spec the rest of the dispatch writes, so
// without this it lands on whatever node the cluster picks -- observed on a
// production workspace's node, and on one tainted for reclaim, where losing it
// stops the scale set from being handed any work at all.
func constrainCICDListener(obj *unstructured.Unstructured, workload *v1.Workload) error {
	base := []string{"spec", "listenerTemplate", "spec"}
	// listenerTemplate is a PodTemplateSpec, so writing anything under it means
	// satisfying a PodSpec: containers is required and each entry needs a name.
	// ARC merges this one into the listener it builds by that name rather than
	// adding a second container, so the entry carries nothing else.
	containers, found, err := jobutils.NestedSlice(obj.Object, append(base, "containers"))
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		containers = []interface{}{map[string]interface{}{"name": cicdListenerContainer}}
		if err = jobutils.SetNestedField(obj.Object, containers, append(base, "containers")); err != nil {
			return err
		}
	}
	path := append(base,
		"affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if err = replaceRequiredNodeAffinity(obj, workload, path); err != nil {
		return fmt.Errorf("failed to constrain the listener to the workspace: %v", err.Error())
	}
	return nil
}

func replaceRequiredNodeAffinity(obj *unstructured.Unstructured, workload *v1.Workload, path []string) error {
	desired := buildRequiredMatchExpression(workload)
	if len(desired) == 0 {
		return nil
	}
	sort.SliceStable(desired, func(i, j int) bool {
		leftExpression, _ := desired[i].(map[string]interface{})
		rightExpression, _ := desired[j].(map[string]interface{})
		left, _ := leftExpression["key"].(string)
		right, _ := rightExpression["key"].(string)
		return left < right
	})
	terms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	managedKeys := make(map[string]struct{}, len(desired))
	for _, entry := range desired {
		expression, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		if key, ok := expression["key"].(string); ok {
			managedKeys[key] = struct{}{}
		}
	}
	// Reconciled repeatedly, so the managed keys are replaced rather than appended; and
	// like the pod path, in every term, since one term without them lets the listener
	// onto any node it matches.
	if terms, err = andIntoEveryTerm(terms, desired, managedKeys); err != nil {
		return err
	}
	return jobutils.SetNestedField(obj.Object, terms, path)
}

// andIntoEveryTerm ANDs exprs into every required node selector term. Terms are ORed,
// so a constraint present in only some of them does not hold. Expressions whose key is
// in replaceKeys are dropped from each term first. With no terms, the result is a single
// term holding exprs.
func andIntoEveryTerm(terms, exprs []interface{}, replaceKeys map[string]struct{}) ([]interface{}, error) {
	if len(terms) == 0 {
		terms = []interface{}{map[string]interface{}{}}
	}
	for i := range terms {
		term, ok := terms[i].(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("nodeSelectorTerms[%d]: expected an object", i)
		}
		existing, _ := term["matchExpressions"].([]interface{})
		expressions := make([]interface{}, 0, len(existing)+len(exprs))
		for _, entry := range existing {
			if expression, ok := entry.(map[string]interface{}); ok {
				key, _ := expression["key"].(string)
				if _, replaced := replaceKeys[key]; replaced {
					continue
				}
			}
			expressions = append(expressions, entry)
		}
		for _, entry := range exprs {
			expressions = append(expressions, runtime.DeepCopyJSONValue(entry))
		}
		term["matchExpressions"] = expressions
		terms[i] = term
	}
	return terms, nil
}

// updateCICDEphemeralRunner updates the CICD ephemeral runner configuration
func updateCICDEphemeralRunner(ctx context.Context, clientSets *syncer.ClusterClientSets,
	obj *unstructured.Unstructured, adminWorkload, source *v1.Workload, rt *v1.ResourceTemplate) error {
	if len(rt.Spec.ResourceSpecs) == 0 {
		return fmt.Errorf("no resource template found")
	}
	if err := updateCICDGithub(adminWorkload, obj); err != nil {
		return err
	}
	if err := updateCICDProxy(obj, source); err != nil {
		return err
	}
	relay, err := configureCICDProxyRelay(obj, adminWorkload, source, rt.Spec.ResourceSpecs[0])
	if err != nil {
		return err
	}
	// ARC appends its own http_proxy from proxySecretRef after rendering the template.
	if relay {
		unstructured.RemoveNestedField(obj.Object, "spec", "proxySecretRef")
	}
	// Set owner reference to the parent scale runner if CICDScaleRunnerIdLabel is present
	if scaleRunnerId := v1.GetLabel(adminWorkload, v1.CICDScaleRunnerIdLabel); scaleRunnerId != "" && clientSets != nil {
		if !commonutils.HasOwnerReferences(obj, scaleRunnerId) {
			ownerObj, err := jobutils.GetObject(ctx,
				clientSets.ClientFactory(), scaleRunnerId, adminWorkload.Spec.Workspace, rt.ToSchemaGVK())
			if err != nil {
				return fmt.Errorf("failed to get owner scale runner: %v", err.Error())
			}
			ownerRef := metav1.OwnerReference{
				APIVersion:         ownerObj.GetAPIVersion(),
				Kind:               ownerObj.GetKind(),
				Name:               ownerObj.GetName(),
				UID:                ownerObj.GetUID(),
				BlockOwnerDeletion: pointer.Bool(true),
				Controller:         pointer.Bool(true),
			}
			obj.SetOwnerReferences([]metav1.OwnerReference{ownerRef})
			if !relay {
				if err = inheritCICDProxySecretRef(obj, ownerObj); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// updateGithubRunner injects registration URL, secret id, pool labels and the
// per-pod credential directory used across restarts.
func updateGithubRunner(obj *unstructured.Unstructured,
	adminWorkload *v1.Workload, workspace *v1.Workspace, rt *v1.ResourceTemplate) error {
	if len(rt.Spec.ResourceSpecs) == 0 {
		return fmt.Errorf("no resource template found")
	}
	if v1.GetGithubSecretId(adminWorkload) == "" || len(adminWorkload.Spec.Env) == 0 ||
		adminWorkload.Spec.Env[common.GithubConfigUrl] == "" {
		return fmt.Errorf("github config is not set")
	}
	stateRoot, err := githubRunnerStateRoot(adminWorkload, workspace)
	if err != nil {
		return err
	}
	adminWorkload = cicdProxyWorkload(adminWorkload, adminWorkload, obj)
	containers, path, err := getContainers(adminWorkload, obj, rt.Spec.ResourceSpecs[0])
	if err != nil {
		return err
	}
	envs := maps.Copy(adminWorkload.Spec.Env)
	envs[jobutils.GithubSecretEnv] = v1.GetGithubSecretId(adminWorkload)
	envs[common.GithubRunnerStateRoot] = stateRoot
	if strings.TrimSpace(envs[common.RunnerLabels]) == "" {
		envs[common.RunnerLabels] = v1.GetDisplayName(adminWorkload)
	}
	owner := commonworkload.GithubRunnerOwner(adminWorkload)
	mainContainerName := commonworkload.GetMainContainer(adminWorkload, adminWorkload.SpecKind(), 0)
	for i := range containers {
		container := containers[i].(map[string]interface{})
		updateContainerEnv(envs, container, nil)
		if name, _ := container["name"].(string); name == mainContainerName {
			if owner != "" {
				setEnvValue(container, "SAFE_RUNNER_OWNER", owner)
			}
			if commonworkload.ExternalRunnerOwner(adminWorkload) != "" {
				// The scheduler owns deregistration on external capacity.
				continue
			}
			lifecycle, _ := container["lifecycle"].(map[string]interface{})
			if lifecycle == nil {
				lifecycle = map[string]interface{}{}
			}
			lifecycle["preStop"] = githubRunnerLifecycle()["preStop"]
			container["lifecycle"] = lifecycle
		}
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	saPath := podSpecPath(adminWorkload, &rt.Spec.ResourceSpecs[0], "serviceAccountName")
	if err = jobutils.SetNestedField(obj.Object, common.GithubRunnerServiceAccount, saPath); err != nil {
		return err
	}
	// Create path: initializeObject/modifyVolumes appends SecretGeneral mounts.
	// Update path: initializeObject does not run, so rewrite mounts in place.
	if githubRunnerHasSecretVolume(obj, adminWorkload, rt.Spec.ResourceSpecs[0]) {
		if err = syncGithubRunnerSecretMounts(obj, adminWorkload, rt.Spec.ResourceSpecs[0]); err != nil {
			return err
		}
	}
	if err = applyGithubRunnerPodSecurityContext(obj, adminWorkload, workspace, rt.Spec.ResourceSpecs[0]); err != nil {
		return err
	}
	relay, err := configureCICDProxyRelay(obj, adminWorkload, adminWorkload, rt.Spec.ResourceSpecs[0])
	if err != nil {
		return err
	}
	if relay {
		return nil
	}
	return applyGithubRunnerDirectProxy(obj, adminWorkload, rt.Spec.ResourceSpecs[0])
}

func applyGithubRunnerDirectProxy(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if !commonworkload.IsCICDProxyManaged(workload) {
		return nil
	}
	config, err := commonworkload.ParseCICDProxy(workload.Spec.Env)
	if err != nil || config == nil || config.URL == "" || config.CredentialSecret != "" {
		return err
	}
	containers, path, err := getContainers(workload, obj, resourceSpec)
	if err != nil {
		return err
	}
	endpoint := map[string]string{cicdProxyHTTPEnv: config.URL, cicdProxyHTTPSEnv: config.URL}
	applyCICDProxyNoProxy(endpoint, workload, config)
	if err = applyCICDProxyEndpoint(containers, workload, endpoint, nil); err != nil {
		return err
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	initPath := podSpecPath(workload, &resourceSpec, "initContainers")
	initContainers, found, err := jobutils.NestedSlice(obj.Object, initPath)
	if err != nil || !found {
		return err
	}
	if err = applyCICDProxyEndpoint(initContainers, workload, endpoint, nil); err != nil {
		return err
	}
	return jobutils.SetNestedField(obj.Object, initContainers, initPath)
}

func githubRunnerLifecycle() map[string]interface{} {
	return map[string]interface{}{
		"preStop": map[string]interface{}{
			"exec": map[string]interface{}{
				"command": []interface{}{"/bin/sh", "-c", commonworkload.GithubRunnerStopScript()},
			},
		},
	}
}

func githubRunnerHasSecretVolume(obj *unstructured.Unstructured,
	workload *v1.Workload, resourceSpec v1.ResourceSpec) bool {
	secretIDs := make(map[string]struct{}, len(workload.Spec.Secrets))
	for _, secret := range workload.Spec.Secrets {
		if secret.Type == v1.SecretGeneral {
			secretIDs[secret.Id] = struct{}{}
		}
	}
	if len(secretIDs) == 0 {
		return false
	}
	volumes, found, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &resourceSpec, "volumes"))
	if err != nil || !found {
		return false
	}
	for _, volume := range volumes {
		volumeMap, ok := volume.(map[string]interface{})
		if !ok {
			continue
		}
		if _, hasSecret := volumeMap["secret"]; !hasSecret {
			continue
		}
		name, _ := volumeMap["name"].(string)
		if name == cicdProxyCredentialVol {
			continue
		}
		if _, managed := secretIDs[name]; managed {
			return true
		}
	}
	containers, found, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &resourceSpec, "containers"))
	if err != nil || !found {
		return false
	}
	for _, entry := range containers {
		container, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		mounts, _ := container["volumeMounts"].([]interface{})
		for _, mount := range mounts {
			mountMap, ok := mount.(map[string]interface{})
			if !ok {
				continue
			}
			mountPath, _ := mountMap["mountPath"].(string)
			if strings.HasPrefix(mountPath, common.SecretPath+"/") {
				return true
			}
		}
	}
	return false
}

// githubRunnerStateRoot scopes runner state to the workload UID across pod restarts, so a resumed
// workload does not reuse a removed registration.
func githubRunnerStateRoot(workload *v1.Workload, workspace *v1.Workspace) (string, error) {
	mountPath, err := githubRunnerWritableMountPath(workload, workspace)
	if err != nil {
		return "", err
	}
	root := mountPath + "/github-runners/" + workload.Name
	if owner := commonworkload.GithubRunnerOwner(workload); owner != "" {
		root += "/" + owner
	}
	return root, nil
}

func githubRunnerWritableMountPath(workload *v1.Workload, workspace *v1.Workspace) (string, error) {
	if workspace == nil || !v1.IsEnableWorkspaceStorage(workload) {
		return "", fmt.Errorf("github runner requires workspace storage")
	}
	vol, ok := pickWritableWorkspaceVolume(workload, workspace)
	if !ok || vol.MountPath == "" {
		return "", fmt.Errorf("github runner requires a writable workspace volume")
	}
	path := vol.MountPath
	if vol.EnableUserDir {
		path = path + "/" + generateUserDir(v1.GetUserId(workload))
	}
	return path, nil
}

// githubRunnerPFSSupplementalGroup grants access to pre-provisioned PFS paths
// without asking kubelet to change ownership across a shared filesystem.
const githubRunnerPFSSupplementalGroup = int64(1000)

func workspaceHasWritablePFS(workload *v1.Workload, workspace *v1.Workspace) bool {
	vol, ok := pickWritableWorkspaceVolume(workload, workspace)
	return ok && vol.Type == v1.PFS
}

func applyGithubRunnerPodSecurityContext(obj *unstructured.Unstructured, workload *v1.Workload,
	workspace *v1.Workspace, resourceSpec v1.ResourceSpec) error {
	if !workspaceHasWritablePFS(workload, workspace) {
		return nil
	}
	path := podSpecPath(workload, &resourceSpec, "securityContext")
	securityContext, found, err := jobutils.NestedMap(obj.Object, path)
	if err != nil {
		return err
	}
	if !found {
		securityContext = map[string]interface{}{}
	}
	// fsGroup can make kubelet recursively change every file on a shared PFS.
	// Remove values from older StatefulSets and rely on the provisioned group.
	delete(securityContext, "fsGroup")
	delete(securityContext, "fsGroupChangePolicy")
	groups, _ := securityContext["supplementalGroups"].([]interface{})
	if !containsSupplementalGroup(groups, githubRunnerPFSSupplementalGroup) {
		securityContext["supplementalGroups"] = append(groups, githubRunnerPFSSupplementalGroup)
	}
	return jobutils.SetNestedField(obj.Object, securityContext, path)
}

// containsSupplementalGroup compares group IDs by numeric value so JSON
// round-trips (float64 / json.Number) do not append a duplicate.
func containsSupplementalGroup(groups []interface{}, want int64) bool {
	for _, group := range groups {
		id, ok := supplementalGroupID(group)
		if ok && id == want {
			return true
		}
	}
	return false
}

func supplementalGroupID(group interface{}) (int64, bool) {
	switch v := group.(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			f, ferr := v.Float64()
			if ferr != nil {
				return 0, false
			}
			return int64(f), true
		}
		return n, true
	default:
		return 0, false
	}
}

func pickWritableWorkspaceVolume(workload *v1.Workload, workspace *v1.Workspace) (v1.WorkspaceVolume, bool) {
	var first v1.WorkspaceVolume
	foundFirst := false
	for _, vol := range workspace.Spec.Volumes {
		if vol.AccessMode == corev1.ReadOnlyMany || strings.TrimSpace(vol.MountPath) == "" ||
			!workspaceVolumeAppliesTo(vol, workload) {
			continue
		}
		if vol.Type == v1.PFS {
			return vol, true
		}
		if !foundFirst {
			first = vol
			foundFirst = true
		}
	}
	return first, foundFirst
}

// syncGithubRunnerSecretMounts rebuilds dispatcher-managed general Secret
// volumes and mounts so a registration-token rotation reaches the StatefulSet.
func syncGithubRunnerSecretMounts(obj *unstructured.Unstructured,
	workload *v1.Workload, resourceSpec v1.ResourceSpec) error {
	desired := make([]v1.SecretEntity, 0, len(workload.Spec.Secrets))
	secretTypeByID := make(map[string]v1.SecretType, len(workload.Spec.Secrets))
	for _, secret := range workload.Spec.Secrets {
		secretTypeByID[secret.Id] = secret.Type
		if secret.Type == v1.SecretGeneral {
			desired = append(desired, secret)
		}
	}

	containers, containerPath, err := getContainers(workload, obj, resourceSpec)
	if err != nil {
		return err
	}
	managedNames := make(map[string]struct{}, len(secretTypeByID))
	for name := range secretTypeByID {
		managedNames[name] = struct{}{}
	}
	for i := range containers {
		container := containers[i].(map[string]interface{})
		mounts, _ := container["volumeMounts"].([]interface{})
		for _, mount := range mounts {
			mountMap, ok := mount.(map[string]interface{})
			if !ok {
				continue
			}
			mountPath, _ := mountMap["mountPath"].(string)
			if strings.HasPrefix(mountPath, common.SecretPath+"/") {
				name, _ := mountMap["name"].(string)
				managedNames[name] = struct{}{}
			}
		}
	}

	volumePath := podSpecPath(workload, &resourceSpec, "volumes")
	volumes, _, err := jobutils.NestedSlice(obj.Object, volumePath)
	if err != nil {
		return err
	}
	filteredVolumes := make([]interface{}, 0, len(volumes)+len(desired))
	for _, volume := range volumes {
		volumeMap, ok := volume.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := volumeMap["name"].(string)
		if _, hasSecret := volumeMap["secret"]; hasSecret {
			if _, managed := managedNames[name]; managed {
				if secretType, exists := secretTypeByID[name]; exists && secretType != v1.SecretGeneral {
					filteredVolumes = append(filteredVolumes, volume)
				}
				continue
			}
		}
		filteredVolumes = append(filteredVolumes, volume)
	}
	for _, secret := range desired {
		filteredVolumes = append(filteredVolumes, buildSecretVolume(secret.Id))
	}
	if err = jobutils.SetNestedField(obj.Object, filteredVolumes, volumePath); err != nil {
		return err
	}

	for i := range containers {
		container := containers[i].(map[string]interface{})
		mounts, _ := container["volumeMounts"].([]interface{})
		filteredMounts := make([]interface{}, 0, len(mounts)+len(desired))
		for _, mount := range mounts {
			mountMap, ok := mount.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := mountMap["name"].(string)
			if _, managed := managedNames[name]; managed {
				if secretType, exists := secretTypeByID[name]; exists && secretType != v1.SecretGeneral {
					filteredMounts = append(filteredMounts, mount)
				}
				continue
			}
			filteredMounts = append(filteredMounts, mount)
		}
		for _, secret := range desired {
			filteredMounts = append(filteredMounts, buildVolumeMount(
				secret.Id, common.SecretPath+"/"+secret.Id, "", "", true, false))
		}
		container["volumeMounts"] = filteredMounts
	}
	return jobutils.SetNestedField(obj.Object, containers, containerPath)
}

// inheritCICDProxySecretRef points the runner at the proxy Secret its owner already built.
// ARC dereferences proxySecretRef without checking spec.proxy, so the fields must move together.
func inheritCICDProxySecretRef(obj, owner *unstructured.Unstructured) error {
	proxy, found, err := unstructured.NestedMap(obj.Object, "spec", "proxy")
	if err != nil {
		return err
	}
	ref := ""
	if found && len(proxy) > 0 {
		if ref, _, err = unstructured.NestedString(owner.Object, "spec", "proxySecretRef"); err != nil {
			return err
		}
	}
	if ref == "" {
		unstructured.RemoveNestedField(obj.Object, "spec", "proxySecretRef")
		return nil
	}
	return unstructured.SetNestedField(obj.Object, ref, "spec", "proxySecretRef")
}

func updateCICDGithub(adminWorkload *v1.Workload, obj *unstructured.Unstructured) error {
	specObject, ok, err := jobutils.NestedMap(obj.Object, []string{"spec"})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("failed to find object with path: [spec]")
	}
	if v1.GetGithubSecretId(adminWorkload) == "" || len(adminWorkload.Spec.Env) == 0 ||
		adminWorkload.Spec.Env[common.GithubConfigUrl] == "" {
		return fmt.Errorf("github config is not set")
	}

	specObject["githubConfigSecret"] = v1.GetGithubSecretId(adminWorkload)
	specObject["githubConfigUrl"] = adminWorkload.Spec.Env[common.GithubConfigUrl]
	if commonworkload.IsCICDEphemeralRunner(adminWorkload) {
		if runnerSetId := v1.GetCICDRunnerScaleSetId(adminWorkload); runnerSetId != "" {
			specObject["runnerScaleSetId"], err = strconv.ParseInt(runnerSetId, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid runner scale set id %s", runnerSetId)
			}
		} else {
			return fmt.Errorf("runner scale set id is not set")
		}
	}
	if err = jobutils.SetNestedField(obj.Object, specObject, []string{"spec"}); err != nil {
		return err
	}
	return nil
}

// updateCICDScaleSetEnvs configures environment variables for CICD workloads based on unified build settings.
// When unified build is enabled, it updates all containers with NFS paths and environment variables,
// When unified build is disabled, it keeps only the main container with environment variables.
func updateCICDScaleSetEnvs(obj *unstructured.Unstructured,
	adminWorkload *v1.Workload, workspace *v1.Workspace, resourceSpec v1.ResourceSpec) error {
	containers, path, err := getContainers(adminWorkload, obj, resourceSpec)
	if err != nil {
		return err
	}
	envs := maps.Copy(adminWorkload.Spec.Env)
	envs[jobutils.UserIdEnv] = v1.GetUserId(adminWorkload)
	// CICD scale sets have their own env path (not buildEnvironment). The API key
	// comes from the encrypted annotation written at CreateWorkload.
	apiKey, err := cicdAPIKey(adminWorkload)
	if err != nil {
		return err
	}
	envs[jobutils.UserApiKeyEnv] = apiKey
	envs[jobutils.PriorityEnv] = strconv.Itoa(adminWorkload.Spec.Priority)
	envs[jobutils.WorkspaceIdEnv] = adminWorkload.Spec.Workspace
	envs[jobutils.AdminControlPlaneEnv] = v1.GetAdminControlPlane(adminWorkload)
	envs[jobutils.GithubSecretEnv] = v1.GetGithubSecretId(adminWorkload)
	envs[common.ScaleRunnerSetID] = adminWorkload.Name
	if v1.IsForceHostNetwork(adminWorkload) {
		envs[jobutils.ForcedHostNetworkEnv] = v1.TrueStr
	}

	val := ""
	if len(adminWorkload.Spec.Env) > 0 {
		val, _ = adminWorkload.Spec.Env[common.UnifiedJobEnable]
	}
	if val == v1.TrueStr {
		pfsPath := getNfsPathFromWorkspace(adminWorkload, workspace)
		if pfsPath == "" {
			return fmt.Errorf("failed to get NFS path from workspace")
		}
		envs[jobutils.NfsPathEnv] = pfsPath + "/cicd"
		envs[jobutils.NfsInputEnv] = UnifiedJobInput
		envs[jobutils.NfsOutputEnv] = UnifiedJobOutput
		// When unified build is enabled, update all containers with envs
		for i := range containers {
			container := containers[i].(map[string]interface{})
			updateContainerEnv(envs, container, v1.GetEnvToBeRemoved(adminWorkload))
		}
		if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
			return err
		}
	} else {
		mainContainerName := commonworkload.GetMainContainer(adminWorkload, adminWorkload.SpecKind(), 0)
		// When unified build is disabled, keep only main container with resource variables
		for i := range containers {
			container := containers[i].(map[string]interface{})
			name := jobutils.NestedStringSilently(container, []string{"name"})
			if name == mainContainerName {
				updateContainerEnv(envs, container, v1.GetEnvToBeRemoved(adminWorkload))
				// Keep only the main container and remove other container
				newContainers := []interface{}{container}
				return jobutils.SetNestedField(obj.Object, newContainers, path)
			}
		}
		return fmt.Errorf("no main container found")
	}
	return nil
}

// updateRayJob sets the rayjob submitter entrypoint and, for an externally executed
// workload, enables KubeRay gang scheduling.
func updateRayJob(obj *unstructured.Unstructured, adminWorkload *v1.Workload) error {
	jobEntryPoint := adminWorkload.GetEnv(common.RayJobEntrypoint)
	if jobEntryPoint == "" {
		return fmt.Errorf("rayjob submitter entrypoint is not set")
	}

	path := []string{"spec"}
	specObject, ok, err := jobutils.NestedMap(obj.Object, path)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("failed to find object with path: %v", path)
	}
	// Prefix exec so decoded ENTRYPOINT replaces the job driver shell as PID 1 (see launcher.sh).
	specObject["entrypoint"] = "exec " + Launcher + " '" + jobEntryPoint + "'"
	if err = jobutils.SetNestedField(obj.Object, specObject, path); err != nil {
		return err
	}
	if !isExternalWorkload(adminWorkload) {
		return nil
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[RayGangSchedulingLabel] = v1.TrueStr
	obj.SetLabels(labels)
	return nil
}

// updateMonarchMesh updates the monarch-job configuration
func updateMonarchMesh(obj *unstructured.Unstructured, adminWorkload *v1.Workload) error {
	controllerutil.AddFinalizer(obj, v1.MonarchMeshFinalizer)
	path := []string{"spec"}
	specObject, ok, err := jobutils.NestedMap(obj.Object, path)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("failed to find object with path: %v", path)
	}
	specObject["port"] = int64(common.MonarchMeshPortNum)
	if err = jobutils.SetNestedField(obj.Object, specObject, path); err != nil {
		return err
	}
	return nil
}

// normalizeDynamoDGD finalizes a freshly-rendered DGD object so the upstream
// Dynamo operator accepts it. The dispatcher's generic flow populates the five
// role-agnostic slots (services.role0..role4) with image / env / resources /
// replicas; this function reshapes those slots into the role-aware structure
// the operator expects.
//
// Concretely it:
//   - sets services.role<i>.serviceName to the role-based key (Frontend /
//     Worker / PrefillWorker / DecodeWorker / Planner / Epp) so kubectl
//     and downstream observability can identify the role without renaming
//     the map key
//   - injects componentType / subComponentType / role-specific env per role
//   - moves containers[name=main] into extraPodSpec.mainContainer because the
//     DGD operator treats containers[] as sidecars and only mainContainer
//     overrides image/command/args/env on the framework-generated container
//     (see dynamo/deploy/operator/internal/dynamo/graph.go line ~1014)
//   - injects multinode.numberOfNodes when annotation
//     primus-safe.dynamo.multinode.<role> is set
//   - propagates backendFramework from annotation to spec.backendFramework
//
// NB: we intentionally do NOT rename services.role<i> map keys to the
// role-based key. The dispatcher's syncWorkloadToObject path (reconcile after
// a status conflict) re-fetches the K8s DGD and walks ResourceTemplate
// prePaths (which are hard-coded to role0..role4). Renaming the slot makes
// dispatcher unable to find the slot on subsequent reconciles, producing
// "failed to find container with path: [spec services role0 extraPodSpec
// containers]" errors. The DGD operator treats spec.services as a free-form
// map and uses componentType / serviceName, not the key, to route logic.
//
// Errors here imply a programming bug or a corrupt rendered object; the webhook
// (validateDynamoDeployment) rejects malformed inputs before they reach the
// dispatcher.
func normalizeDynamoDGD(obj *unstructured.Unstructured, adminWorkload *v1.Workload) error {
	roles := commonworkload.GetDynamoServiceRoles(adminWorkload)
	if len(roles) == 0 {
		return fmt.Errorf("dynamo deployment %s has no service roles", adminWorkload.Name)
	}
	kvBackend := commonworkload.GetDynamoKVTransferBackend(adminWorkload)
	backendFramework := commonworkload.GetDynamoBackendFramework(adminWorkload)

	if err := jobutils.SetNestedField(obj.Object, backendFramework,
		[]string{"spec", "backendFramework"}); err != nil {
		return fmt.Errorf("set spec.backendFramework: %w", err)
	}

	services, found, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	if err != nil {
		return fmt.Errorf("get spec.services: %w", err)
	}
	if !found {
		return fmt.Errorf("spec.services not found in rendered DGD %s", adminWorkload.Name)
	}

	for i, role := range roles {
		slotKey := "role" + strconv.Itoa(i)
		slot, ok := services[slotKey].(map[string]interface{})
		if !ok {
			return fmt.Errorf("dynamo slot %s missing or wrong type", slotKey)
		}

		// Tag the slot with its role-based name via the DGD ServiceName field
		// (DynamoComponentDeploymentSharedSpec.ServiceName). This preserves
		// human-readable role naming in kubectl/dashboards without renaming
		// the map key (which would break dispatcher reconcile, see above).
		slot["serviceName"] = dynamoServiceKey(role)

		// Stamp SaFE pod-tracking labels (incl. WorkloadIdLabel) onto the
		// per-service Labels (DynamoComponentDeploymentSharedSpec.Labels). The
		// Dynamo operator copies component.Labels onto the generated
		// deployment and its pods (see operator graph.go), so the job-manager
		// pod syncer can associate DGD child pods (role0/role1/...) to this
		// workload via WorkloadIdLabel and populate Status.Pods ->
		// GetWorkload.pods. Without this the pods carry only nvidia.com/*
		// labels and never appear in GetWorkload.pods, so the multi_node
		// Dynamo backend cannot discover worker pod IPs. (updateMetadata
		// writes the same labels under <templatePath>/metadata/labels, but the
		// operator does not turn that into pod labels for DGD.)
		slotLabels, _ := slot["labels"].(map[string]interface{})
		if slotLabels == nil {
			slotLabels = map[string]interface{}{}
		}
		for k, v := range buildPodLabels(adminWorkload) {
			slotLabels[k] = v
		}
		slot["labels"] = slotLabels

		applyDynamoRoleFields(slot, role, kvBackend)

		// Multi-node: for a role listed in multinode-roles, the node count is
		// Resources[i].Replica. Inject sglang multi-node flags into the launcher
		// payload BEFORE containers are folded into mainContainer (same ordering
		// as appendSglangDisaggArgs).
		multinodeNodes := 0
		if commonworkload.IsDynamoMultinodeRole(adminWorkload, role) &&
			i < len(adminWorkload.Spec.Resources) {
			if n := adminWorkload.Spec.Resources[i].Replica; n > 1 {
				multinodeNodes = n
				appendSglangMultinodeArgs(slot, n)
			}
		}

		if err := convertContainersToMainContainer(slot); err != nil {
			return fmt.Errorf("convert containers->mainContainer for role %s: %w", role, err)
		}

		// A multi-node role becomes one LeaderWorkerSet group of numberOfNodes
		// pods, so force replicas=1: the generic flow set replicas to the
		// per-role Replica, which for a multinode role means node count (carried
		// by numberOfNodes), not Deployment group count.
		if multinodeNodes > 1 {
			slot["multinode"] = map[string]interface{}{
				"numberOfNodes": int64(multinodeNodes),
			}
			slot["replicas"] = int64(1)
		}

		services[slotKey] = slot
	}
	if err := jobutils.SetNestedField(obj.Object, services,
		[]string{"spec", "services"}); err != nil {
		return fmt.Errorf("set spec.services: %w", err)
	}
	return nil
}

// normalizeInferaIDEP is the Infera analogue of normalizeDynamoDGD.
// It finalizes a freshly-rendered InferaDeployment (infera.amd.com/v1alpha1)
// so the standalone Infera operator can reconcile it. Like the dynamo path
// it operates on the role-agnostic slots services.role0..role4 produced by the
// generic dispatcher flow, rewriting each slot in place.
//
// Differences from normalizeDynamoDGD (driven by the IDEP CRD shape, see
// deploy/operator/api/v1alpha1/inferadeployment_types.go):
//   - componentType is the IDEP enum server|worker (not Frontend/Main); the
//     disaggregation role is the flat field `role` (mixed|prefill|decode),
//     there is no subComponentType.
//   - multi-node uses the flat field `numberOfNodes` (not multinode.numberOfNodes).
//   - the per-service pod is carried verbatim in extraPodSpec.containers
//     (ServiceSpec.ExtraPodSpec is a core/v1 PodSpec consumed as-is by the
//     operator), so we do NOT fold containers -> mainContainer.
//
// The map key role<i> is intentionally preserved (renaming it would break the
// dispatcher's path-based child tracking, identical rationale to the dynamo
// path); the operator names child workloads <idep>-role<i>.
func normalizeInferaIDEP(obj *unstructured.Unstructured, adminWorkload *v1.Workload) error {
	roles := commonworkload.GetInferaServiceRoles(adminWorkload)
	if len(roles) == 0 {
		return fmt.Errorf("infera deployment %s has no service roles", adminWorkload.Name)
	}
	kvBackend := commonworkload.GetInferaKVTransferBackend(adminWorkload)
	backendFramework := commonworkload.GetInferaBackendFramework(adminWorkload)

	if err := jobutils.SetNestedField(obj.Object, backendFramework,
		[]string{"spec", "backendFramework"}); err != nil {
		return fmt.Errorf("set spec.backendFramework: %w", err)
	}

	services, found, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	if err != nil {
		return fmt.Errorf("get spec.services: %w", err)
	}
	if !found {
		return fmt.Errorf("spec.services not found in rendered IDEP %s", adminWorkload.Name)
	}

	// A creator-set port reaches every container through the shared env and is
	// what sync keeps writing, so it takes precedence over a random one.
	_, creatorReadinessPort := adminWorkload.Spec.Env[common.InferaReadinessPortEnv]
	usedReadinessPorts := inferaReservedHostPorts()

	for i, role := range roles {
		slotKey := "role" + strconv.Itoa(i)
		slot, ok := services[slotKey].(map[string]interface{})
		if !ok {
			return fmt.Errorf("infera slot %s missing or wrong type", slotKey)
		}

		// Stamp SaFE pod-tracking labels so the job-manager pod syncer can
		// associate IDEP child pods to this workload. The IDEP ExtraPodSpec is a
		// bare corev1.PodSpec (no metadata), so labels set under
		// extraPodSpec.metadata are pruned by the CRD schema and never reach the
		// pod. Carry them on the IDEP ServiceSpec.podLabels field instead; the
		// operator merges podLabels onto the rendered pod template.
		labels := map[string]interface{}{}
		if existing, ok := slot["podLabels"].(map[string]interface{}); ok {
			for k, v := range existing {
				labels[k] = v
			}
		}
		for k, v := range buildPodLabels(adminWorkload) {
			labels[k] = v
		}
		slot["podLabels"] = labels

		// ExtraPodSpec has no metadata. Carry pod annotations (site account,
		// resource id, external claim keys) on ServiceSpec.podAnnotations so
		// the operator can merge them onto the rendered pod template.
		annos := map[string]interface{}{}
		if existing, ok := slot["podAnnotations"].(map[string]interface{}); ok {
			for k, v := range existing {
				annos[k] = v
			}
		}
		for k, v := range buildPodAnnotations(adminWorkload, i) {
			annos[k] = v
		}
		slot["podAnnotations"] = annos

		applyInferaRoleFields(slot, role, kvBackend,
			commonworkload.IsInferaIdleRole(adminWorkload, role))
		if role != common.DynamoRoleFrontend && !creatorReadinessPort {
			port, err := randomInferaReadinessPort(usedReadinessPorts)
			if err != nil {
				return err
			}
			setInferaReadinessPort(slot, slotKey, port)
		}

		// Multi-node: node count is Resources[i].Replica, carried by the flat
		// numberOfNodes field; force replicas=1 (one LeaderWorkerSet group).
		if commonworkload.IsInferaMultinodeRole(adminWorkload, role) &&
			i < len(adminWorkload.Spec.Resources) {
			if n := adminWorkload.Spec.Resources[i].Replica; n > 1 {
				appendSglangMultinodeArgs(slot, n)
				slot[inferaNodeCountField] = int64(n)
				slot["replicas"] = int64(1)
			}
		}

		services[slotKey] = slot
	}
	if err := jobutils.SetNestedField(obj.Object, services,
		[]string{"spec", "services"}); err != nil {
		return fmt.Errorf("set spec.services: %w", err)
	}
	return nil
}

// applyInferaRoleFields sets the IDEP componentType (server|worker) and the
// worker disaggregation role (mixed|prefill|decode) on a slot, and appends the
// sglang disaggregation flags for prefill/decode (reusing the dynamo helper,
// which operates on extraPodSpec.containers[main] — the same pre-fold shape the
// IDEP operator consumes).
func applyInferaRoleFields(slot map[string]interface{}, role, kvBackend string, idle bool) {
	switch role {
	case common.DynamoRoleFrontend:
		slot["componentType"] = "server"
		delete(slot, "role")
	case common.DynamoRoleWorker:
		slot["componentType"] = "worker"
		slot["role"] = "mixed"
	case common.DynamoRolePrefill:
		slot["componentType"] = "worker"
		slot["role"] = "prefill"
		appendSglangDisaggArgs(slot, "prefill", kvBackend)
	case common.DynamoRoleDecode:
		slot["componentType"] = "worker"
		slot["role"] = "decode"
		appendSglangDisaggArgs(slot, "decode", kvBackend)
	}
	if idle && slot["componentType"] == "worker" {
		setInferaWorkerReadinessSkip(slot)
	}
}

// setInferaWorkerReadinessSkip tells the Infera operator NOT to inject its
// readiness probe on a worker ServiceSpec. Applied only to a role named by
// idle-roles: such a worker deploys IDLE (mn-idle.sh) and its engine is
// SSH-launched out-of-band by restart-server afterwards, so it never
// registers and never opens the readiness port the probe targets — leaving
// readyReplicas=0 and the InferaDeployment stuck in "pending" (which blocks
// create-infera's wait-for-Running).
//
// A worker that does serve must not get this: workers roll surge-first, and
// with no probe every pod counts as Ready the moment it is Running, so the
// rollout retires the pod that is still serving.
func setInferaWorkerReadinessSkip(slot map[string]interface{}) {
	slot[inferaSkipReadinessField] = true
}

// inferaReservedHostPorts returns SaFE's fixed host ports, which other
// hostNetwork workloads bind on the node, as the initial set of ports a
// readiness port must avoid.
func inferaReservedHostPorts() map[int]struct{} {
	return commonworkload.FixedHostPorts()
}

// randomInferaReadinessPort picks a port in [inferaReadinessPortMin,
// inferaReadinessPortMax) not yet in used, and records it there. It gives up
// after inferaReadinessPortRetries draws.
func randomInferaReadinessPort(used map[int]struct{}) (int, error) {
	for i := 0; i < inferaReadinessPortRetries; i++ {
		port := inferaReadinessPortMin + rand.Intn(inferaReadinessPortMax-inferaReadinessPortMin)
		if _, taken := used[port]; !taken {
			used[port] = struct{}{}
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free infera readiness port after %d attempts", inferaReadinessPortRetries)
}

// setInferaReadinessPort sets INFERA_READINESS_PORT on a slot's main container.
// The worker binds that port and the operator probes it.
func setInferaReadinessPort(slot map[string]interface{}, slotKey string, port int) {
	extra, _ := slot["extraPodSpec"].(map[string]interface{})
	containers, _ := extra["containers"].([]interface{})
	found := false
	for i, c := range containers {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name != "main" {
			continue
		}
		updateContainerEnv(map[string]string{common.InferaReadinessPortEnv: strconv.Itoa(port)}, m, nil)
		containers[i] = m
		found = true
	}
	if !found {
		klog.Warningf("infera slot %s has no main container; readiness port %d not set", slotKey, port)
		return
	}
	extra["containers"] = containers
	slot["extraPodSpec"] = extra
}

// dynamoServiceKey maps the SaFE role string to the conventional DGD service
// key. The casing mirrors the upstream sglang examples (dynamo/examples/sglang)
// and is what the operator's frontend sidecar logic / rolling-update
// controller expect when discovering services by name.
func dynamoServiceKey(role string) string {
	switch role {
	case common.DynamoRoleFrontend:
		return "Frontend"
	case common.DynamoRoleWorker:
		return "Worker"
	case common.DynamoRolePrefill:
		return "PrefillWorker"
	case common.DynamoRoleDecode:
		return "DecodeWorker"
	case common.DynamoRolePlanner:
		return "Planner"
	case common.DynamoRoleEpp:
		return "Epp"
	default:
		return role
	}
}

// applyDynamoRoleFields sets componentType / subComponentType / role-specific
// env on a DGD service slot. componentType drives the operator's per-service
// logic (Frontend gets a Service + HTTP probe, Main gets a worker Deployment,
// Planner gets the autoscaling planner, etc.). subComponentType distinguishes
// prefill vs decode within the Main type and triggers the operator's
// disaggregation wiring.
func applyDynamoRoleFields(slot map[string]interface{}, role, kvBackend string) {
	switch role {
	case common.DynamoRoleFrontend:
		slot["componentType"] = "Frontend"
		delete(slot, "subComponentType")
	case common.DynamoRoleWorker:
		slot["componentType"] = "Main"
		delete(slot, "subComponentType")
	case common.DynamoRolePrefill:
		slot["componentType"] = "Main"
		slot["subComponentType"] = "prefill"
		appendSglangDisaggArgs(slot, "prefill", kvBackend)
	case common.DynamoRoleDecode:
		slot["componentType"] = "Main"
		slot["subComponentType"] = "decode"
		appendSglangDisaggArgs(slot, "decode", kvBackend)
	case common.DynamoRolePlanner:
		slot["componentType"] = "Planner"
		delete(slot, "subComponentType")
	case common.DynamoRoleEpp:
		slot["componentType"] = "EPP"
		delete(slot, "subComponentType")
	}
}

// appendSglangDisaggArgs appends the sglang disaggregation flags
// (--disaggregation-mode/--disaggregation-transfer-backend/
// --disaggregation-bootstrap-port) to the main container's launcher-encoded
// command. dynamo.sglang parses these via argparse; it does NOT read
// SGLANG_DISAGGREGATION_* env vars (only SGLANG_DISAGGREGATION_IB_DEVICE is
// env-driven). Env-only injection therefore leaves disaggregation_mode='null'
// and silently degrades to aggregated.
//
// The container command is already in launcher form at this point
// (`/bin/sh -c "exec /bin/sh /shared-data/launcher.sh <base64>"`) because
// normalizeDynamoDGD runs after initializeObject/buildCommands. We rewrite
// only the trailing base64 payload, leaving the launcher prefix untouched.
//
// Idempotency is enforced per-flag inside appendLauncherArgs via
// stripUserDeclaredFlags: any of --disaggregation-mode /
// --disaggregation-transfer-backend / --disaggregation-bootstrap-port already
// supplied by the user is preserved verbatim, and only the remaining flags
// are appended. dynamo.sglang's argparse rejects duplicates and would crash
// the worker on startup otherwise.
func appendSglangDisaggArgs(slot map[string]interface{}, mode, kvBackend string) {
	extra, _ := slot["extraPodSpec"].(map[string]interface{})
	if extra == nil {
		return
	}
	containers, _ := extra["containers"].([]interface{})
	for i, c := range containers {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name != "main" {
			continue
		}
		cmd, _ := m["command"].([]interface{})
		newCmd, ok := appendLauncherArgs(cmd, sglangDisaggFlags(mode, kvBackend))
		if !ok {
			continue
		}
		m["command"] = newCmd
		containers[i] = m
	}
	extra["containers"] = containers
	slot["extraPodSpec"] = extra
}

// sglangDisaggFlags formats the sglang disaggregation flags as a single
// argument string ready to be appended after a user-supplied entry. Bootstrap
// port is the SaFE-wide convention (common.DynamoBootstrapPort).
func sglangDisaggFlags(mode, kvBackend string) string {
	return fmt.Sprintf(
		"--disaggregation-mode %s --disaggregation-transfer-backend %s --disaggregation-bootstrap-port %d",
		mode, kvBackend, common.DynamoBootstrapPort,
	)
}

// appendSglangMultinodeArgs appends the sglang multi-node flags
// (--nnodes/--node-rank/--dist-init-addr) to the main container's
// launcher-encoded command, mirroring appendSglangDisaggArgs. The LWS
// environment variables $LWS_WORKER_INDEX / $LWS_LEADER_ADDRESS are left as
// literal shell references: launcher.sh decodes the payload into .run.sh and
// runs it with bash, so the shell expands them at container start (the kubelet
// $(VAR) form would not work because the names are hidden inside the base64
// payload). Per-flag dedup in appendLauncherArgs preserves any of these flags
// the user already supplied.
func appendSglangMultinodeArgs(slot map[string]interface{}, numNodes int) {
	extra, _ := slot["extraPodSpec"].(map[string]interface{})
	if extra == nil {
		return
	}
	containers, _ := extra["containers"].([]interface{})
	for i, c := range containers {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name != "main" {
			continue
		}
		cmd, _ := m["command"].([]interface{})
		newCmd, ok := appendLauncherArgs(cmd, sglangMultinodeFlags(numNodes))
		if !ok {
			continue
		}
		m["command"] = newCmd
		containers[i] = m
	}
	extra["containers"] = containers
	slot["extraPodSpec"] = extra
}

// sglangMultinodeFlags formats the sglang multi-node flags. node-rank and the
// leader address are LWS-injected env vars expanded by the launcher's bash;
// the rendezvous port is the SaFE-wide convention
// (common.DynamoMultinodeDistInitPort).
func sglangMultinodeFlags(numNodes int) string {
	return fmt.Sprintf(
		"--nnodes %d --node-rank $LWS_WORKER_INDEX --dist-init-addr $LWS_LEADER_ADDRESS:%d",
		numNodes, common.DynamoMultinodeDistInitPort,
	)
}

// appendLauncherArgs appends extraFlags to the base64 payload of a
// launcher-style command slice (produced by buildCommands). Returns the
// updated command and true on success. Returns (nil, false) when the command
// is not in launcher form (e.g. CICD raw shell), letting the caller skip the
// slot without error. Per-flag dedup via stripUserDeclaredFlags drops any
// "--name value" pair from extraFlags whose --name already appears in the
// user payload, so the caller can pass the full flag set unconditionally.
func appendLauncherArgs(cmd []interface{}, extraFlags string) ([]interface{}, bool) {
	if len(cmd) < 3 {
		return nil, false
	}
	full, ok := cmd[2].(string)
	if !ok {
		return nil, false
	}
	rewritten, ok := appendLauncherFlags(full, extraFlags)
	if !ok {
		return nil, false
	}
	out := make([]interface{}, len(cmd))
	copy(out, cmd)
	out[2] = rewritten
	return out, true
}

// appendLauncherFlags is the string half of appendLauncherArgs: it appends
// extraFlags to the base64 payload of a single launcher-style entry
// (`[exec ]/bin/sh /shared-data/launcher.sh <base64>`), leaving the launcher
// prefix untouched. Returns ("", false) when the entry is not in launcher form
// or its payload does not decode, so callers can fall back to the entry as-is.
func appendLauncherFlags(full, extraFlags string) (string, bool) {
	payload, ok := launcherEntryPayload(full)
	if !ok || payload == "" {
		return "", false
	}
	decoded := stringutil.Base64Decode(payload)
	if decoded == "" {
		return "", false
	}
	filtered := stripUserDeclaredFlags(extraFlags, decoded)
	if filtered == "" {
		return full, true
	}
	decoded = strings.TrimRight(decoded, "\n")
	newPayload := stringutil.Base64Encode(decoded + " " + filtered)
	// Splice the new payload in where the old one sat, keeping whatever
	// surrounds it. launcherEntryPayload trims the quotes off a quoted payload,
	// so dropping the tail here would return an entry with an opening quote and
	// no closing one.
	at := strings.LastIndex(full, payload)
	if at < 0 {
		return "", false
	}
	return full[:at] + newPayload + full[at+len(payload):], true
}

// stripUserDeclaredFlags returns extraFlags with any "--name value" pair
// removed when --name is already present in payload. Both inputs are
// space-separated argparse-style strings; long-form flags are assumed to
// take exactly one value, which is sufficient for the disaggregation flags
// SaFE injects today (--disaggregation-mode / --disaggregation-transfer-backend
// / --disaggregation-bootstrap-port). dynamo.sglang's argparse rejects
// duplicate flags and would crash on startup, so this dedup is required to
// safely handle users who supply only some of the disagg flags.
func stripUserDeclaredFlags(extraFlags, payload string) string {
	fields := strings.Fields(extraFlags)
	kept := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		name := fields[i]
		if strings.HasPrefix(name, "--") && i+1 < len(fields) {
			if strings.Contains(payload, name+" ") ||
				strings.HasSuffix(strings.TrimSpace(payload), name) {
				i++
				continue
			}
			kept = append(kept, name, fields[i+1])
			i++
			continue
		}
		kept = append(kept, name)
	}
	return strings.Join(kept, " ")
}

// convertContainersToMainContainer moves the main container (the one named
// "main" produced by the SaFE template) into extraPodSpec.mainContainer.
// The DGD operator treats extraPodSpec.containers[] as additional sidecars and
// only inspects mainContainer to override image / command / args / env on the
// framework-generated primary container. See dynamo/deploy/operator/internal/
// dynamo/graph.go around line 1014.
func convertContainersToMainContainer(slot map[string]interface{}) error {
	extra, _ := slot["extraPodSpec"].(map[string]interface{})
	if extra == nil {
		return nil
	}
	containers, _ := extra["containers"].([]interface{})
	var main map[string]interface{}
	remaining := make([]interface{}, 0, len(containers))
	for _, c := range containers {
		m, ok := c.(map[string]interface{})
		if !ok {
			remaining = append(remaining, c)
			continue
		}
		if name, _ := m["name"].(string); name == "main" && main == nil {
			main = m
			continue
		}
		remaining = append(remaining, c)
	}
	if main != nil {
		extra["mainContainer"] = main
	}
	if len(remaining) == 0 {
		delete(extra, "containers")
	} else {
		extra["containers"] = remaining
	}
	slot["extraPodSpec"] = extra
	return nil
}

// injectSandboxEnvdAuthPublicKey loads public PEM from a data-plane Secret (config: sandbox namespace/secret) into workload env.
// A Workload with egressControlAnnotation always gets the Secret's key, since the egress sidecar trusts it.
func injectSandboxEnvdAuthPublicKey(ctx context.Context, clientSets *syncer.ClusterClientSets, adminWorkload *v1.Workload) error {
	if adminWorkload.GetEnv(sandboxAuthPublicKeyEnvName) != "" &&
		v1.GetAnnotation(adminWorkload, egressControlAnnotation) != v1.TrueStr {
		return nil
	}
	ns := commonconfig.GetSandboxNamespace()
	secName := commonconfig.GetSandboxSecret()
	if ns == "" || secName == "" {
		return fmt.Errorf("the sandbox is not enabled")
	}
	factory := clientSets.ClientFactory()
	if factory == nil || !factory.IsValid() {
		return fmt.Errorf("data plane client factory is not available")
	}
	secret, err := factory.ClientSet().CoreV1().Secrets(ns).Get(ctx, secName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get sandbox auth secret %s/%s: %w", ns, secName, err)
	}
	raw, ok := secret.Data[sandboxSecretPublicPemKey]
	if !ok || len(raw) == 0 {
		return fmt.Errorf("secret %s/%s has no data key %q", ns, secName, sandboxSecretPublicPemKey)
	}
	pemStr := string(raw)
	if !strings.HasPrefix(strings.TrimSpace(pemStr), "-----BEGIN") {
		decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(pemStr))
		if decErr != nil {
			return fmt.Errorf("decode %q in secret %s/%s: %w", sandboxSecretPublicPemKey, ns, secName, decErr)
		}
		pemStr = string(decoded)
	}
	if adminWorkload.Spec.Env == nil {
		adminWorkload.Spec.Env = make(map[string]string)
	}
	adminWorkload.Spec.Env[sandboxAuthPublicKeyEnvName] = pemStr
	return nil
}

// updateSandbox updates the sandbox-job configuration by sandbox template (legacy compatibility)
func (r *DispatcherReconciler) updateSandbox(ctx context.Context, clientSets *syncer.ClusterClientSets,
	obj *unstructured.Unstructured, adminWorkload *v1.Workload, workspace *v1.Workspace, rt *v1.ResourceTemplate) error {

	if err := injectSandboxEnvdAuthPublicKey(ctx, clientSets, adminWorkload); err != nil {
		return err
	}

	v1.SetLabel(adminWorkload, "runtime.agent-sandbox.io/user.id", v1.GetUserId(adminWorkload))
	v1.SetLabel(adminWorkload, "runtime.agent-sandbox.io/sandbox-name", adminWorkload.Name)
	v1.SetAnnotation(adminWorkload, "runtime.agent-sandbox.io/user.name", v1.GetUserName(adminWorkload))
	v1.SetAnnotation(adminWorkload, "runtime.agent-sandbox.io/session-id", adminWorkload.Name)
	if err := r.setSandboxIdleTimeout(ctx, adminWorkload); err != nil {
		return err
	}

	if len(rt.Spec.ResourceSpecs) == 0 {
		return fmt.Errorf("no resource specs found")
	}
	if v1.GetLabel(adminWorkload, grantIDLabel) == "" {
		return nil
	}
	for i := range rt.Spec.ResourceSpecs {
		spec := &rt.Spec.ResourceSpecs[i]
		if len(spec.PrePaths) > 0 {
			_, found, err := jobutils.NestedField(obj.Object, spec.PrePaths)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
		}
		if err := ensureSandboxLayers(obj, adminWorkload, workspace, spec); err != nil {
			return err
		}
		if err := requireSandboxSigningKey(obj, adminWorkload, spec); err != nil {
			return err
		}
	}
	return nil
}

// setSandboxIdleTimeout writes the idle timeout that resolves for the workload's user and kind.
// A policy that sets no timeout removes the one an earlier dispatch wrote.
func (r *DispatcherReconciler) setSandboxIdleTimeout(ctx context.Context, w *v1.Workload) error {
	effective, err := commonpolicy.Load(ctx, r.Client, w.Spec.Workspace)
	if err != nil {
		return err
	}
	teams, err := commonpolicy.UserTeams(ctx, r.Client, v1.GetUserId(w))
	if err != nil {
		return err
	}
	switch idle, bound := effective.IdleTime(v1.GetUserId(w), teams, w.SpecKind()); {
	case idle != "":
		v1.SetAnnotation(w, sandboxIdleTimeoutAnnotation, idle)
	case bound != nil:
		v1.RemoveAnnotation(w, sandboxIdleTimeoutAnnotation)
	}
	return nil
}

// agentSandboxPyTorch reports a PyTorchJob created for an Agent Sandbox grant.
// A training job can set sandbox-name; grant-id is the marker the sandbox service owns.
func agentSandboxPyTorch(workload *v1.Workload) bool {
	return workload != nil && workload.SpecKind() == common.PytorchJobKind &&
		v1.GetLabel(workload, grantIDLabel) != ""
}

// applyAgentSandboxPyTorch injects the data-plane envd public key and the session
// identity file. Without the key, envd accepts every request. Without the file,
// envd rejects the Router token.
func (r *DispatcherReconciler) applyAgentSandboxPyTorch(ctx context.Context, clientSets *syncer.ClusterClientSets,
	obj *unstructured.Unstructured, adminWorkload *v1.Workload, workspace *v1.Workspace, rt *v1.ResourceTemplate) error {
	if err := injectSandboxEnvdAuthPublicKey(ctx, clientSets, adminWorkload); err != nil {
		return err
	}
	sandboxID := v1.GetLabel(adminWorkload, sandboxIDLabel)
	if sandboxID == "" {
		return fmt.Errorf("agent sandbox workload %s has no sandbox id", adminWorkload.Name)
	}
	v1.SetLabel(adminWorkload, "runtime.agent-sandbox.io/user.id", v1.GetUserId(adminWorkload))
	v1.SetAnnotation(adminWorkload, "runtime.agent-sandbox.io/user.name", v1.GetUserName(adminWorkload))
	// Keep the sandbox id the creator wrote. The Workload name is a different string.
	v1.SetAnnotation(adminWorkload, sessionIDAnnotation, sandboxID)
	if workspace != nil {
		if err := r.setSandboxIdleTimeout(ctx, adminWorkload); err != nil {
			return err
		}
	}
	if rt == nil || len(rt.Spec.ResourceSpecs) == 0 {
		return fmt.Errorf("no resource specs found")
	}
	for i := range rt.Spec.ResourceSpecs {
		spec := &rt.Spec.ResourceSpecs[i]
		if len(spec.PrePaths) > 0 {
			_, found, err := jobutils.NestedField(obj.Object, spec.PrePaths)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
		}
		if err := tightenSandboxPod(obj, adminWorkload, spec); err != nil {
			return err
		}
		if err := ensureEnvD(obj, adminWorkload, spec); err != nil {
			return err
		}
		if err := ensureScheduledNodeName(obj, adminWorkload, spec); err != nil {
			return err
		}
		if err := ensureSessionIdentity(obj, adminWorkload, spec); err != nil {
			return err
		}
		if err := requireSandboxSigningKey(obj, adminWorkload, spec); err != nil {
			return err
		}
	}
	return nil
}

// tightenSandboxPod drops the training template's host paths and SYS_PTRACE.
// Those are not part of a sandbox pod.
func tightenSandboxPod(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil {
		return err
	}
	volumesPath := podSpecPath(workload, resourceSpec, "volumes")
	volumes, _, _ := jobutils.NestedSlice(obj.Object, volumesPath)
	dropped := map[string]struct{}{}
	kept := make([]interface{}, 0, len(volumes))
	for _, item := range volumes {
		raw, ok := item.(map[string]interface{})
		if !ok {
			kept = append(kept, item)
			continue
		}
		if _, host := raw["hostPath"]; host {
			if name, _ := raw["name"].(string); name != "" {
				dropped[name] = struct{}{}
			}
			continue
		}
		kept = append(kept, item)
	}
	if len(dropped) > 0 {
		if err = jobutils.SetNestedField(obj.Object, kept, volumesPath); err != nil {
			return err
		}
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		dropCapability(container, "SYS_PTRACE")
		if len(dropped) > 0 {
			container["volumeMounts"] = withoutMounts(container["volumeMounts"], dropped)
		}
		containers[i] = container
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// ensureEnvD installs envd from the injector image and makes it the container process.
func ensureEnvD(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	image := commonconfig.GetSandboxEnvdInjectorImage()
	if image == "" {
		return fmt.Errorf("sandbox envd injector image is not configured")
	}
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil {
		return err
	}
	mount := map[string]interface{}{"name": envdBinVolume, "mountPath": envdBinMount}
	keyMount := map[string]interface{}{"name": signingKeyVolume, "mountPath": signingKeyMount}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		mounts, _ := container["volumeMounts"].([]interface{})
		if !hasNamedItem(mounts, envdBinVolume) {
			mounts = append(mounts, mount)
		}
		if !hasNamedItem(mounts, signingKeyVolume) {
			mounts = append(mounts, keyMount)
		}
		container["volumeMounts"] = mounts
		container["command"] = []interface{}{"/bin/sh", "-c"}
		container["args"] = []interface{}{envdStartupScript}
		setEnvValue(container, signingKeyEnv, signingKeyFile)
		containers[i] = container
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	initPath := podSpecPath(workload, resourceSpec, "initContainers")
	inits, _, _ := jobutils.NestedSlice(obj.Object, initPath)
	if !hasNamedItem(inits, "envd-injector") {
		inits = append(inits, map[string]interface{}{
			"name":            "envd-injector",
			"image":           image,
			"imagePullPolicy": "IfNotPresent",
			"command":         []interface{}{"sh", "-c", envdInjectorScript},
			"volumeMounts":    []interface{}{mount, keyMount},
		})
	} else {
		for i := range inits {
			init, ok := inits[i].(map[string]interface{})
			if !ok || init["name"] != "envd-injector" {
				continue
			}
			mounts, _ := init["volumeMounts"].([]interface{})
			if !hasNamedItem(mounts, envdBinVolume) {
				mounts = append(mounts, mount)
			}
			if !hasNamedItem(mounts, signingKeyVolume) {
				mounts = append(mounts, keyMount)
			}
			init["volumeMounts"] = mounts
			init["command"] = []interface{}{"sh", "-c", envdInjectorScript}
			inits[i] = init
		}
	}
	if err = jobutils.SetNestedField(obj.Object, inits, initPath); err != nil {
		return err
	}
	volumesPath := podSpecPath(workload, resourceSpec, "volumes")
	volumes, _, _ := jobutils.NestedSlice(obj.Object, volumesPath)
	if !hasNamedItem(volumes, envdBinVolume) {
		volumes = append(volumes, map[string]interface{}{
			"name":     envdBinVolume,
			"emptyDir": map[string]interface{}{},
		})
	}
	if !hasNamedItem(volumes, signingKeyVolume) {
		volumes = append(volumes, map[string]interface{}{
			"name": signingKeyVolume,
			"emptyDir": map[string]interface{}{
				"medium":    "Memory",
				"sizeLimit": "1Mi",
			},
		})
	}
	return jobutils.SetNestedField(obj.Object, volumes, volumesPath)
}

// pointSigningKeyFile points HYPERLOOM_SIGNING_KEY_FILE at the tmpfs copy.
// The creator's path is the secret mount, and that mount is only on the init container.
func pointSigningKeyFile(obj *unstructured.Unstructured, workload *v1.Workload, rt *v1.ResourceTemplate) error {
	if rt == nil {
		return nil
	}
	for i := range rt.Spec.ResourceSpecs {
		spec := &rt.Spec.ResourceSpecs[i]
		if len(spec.PrePaths) > 0 {
			_, found, err := jobutils.NestedField(obj.Object, spec.PrePaths)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
		}
		containers, path, err := getContainers(workload, obj, *spec)
		if err != nil {
			return err
		}
		for j := range containers {
			container, ok := containers[j].(map[string]interface{})
			if !ok {
				continue
			}
			setEnvValue(container, signingKeyEnv, signingKeyFile)
			containers[j] = container
		}
		if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
			return err
		}
	}
	return nil
}

// setEnvValue sets one container env entry, replacing a value the caller already wrote.
func setEnvValue(container map[string]interface{}, name, value string) {
	envs, _ := container["env"].([]interface{})
	for i, item := range envs {
		env, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if got, _ := env["name"].(string); got == name {
			envs[i] = map[string]interface{}{"name": name, "value": value}
			container["env"] = envs
			return
		}
	}
	container["env"] = append(envs, map[string]interface{}{"name": name, "value": value})
}

// ensureScheduledNodeName sets NODE_NAME from the scheduled node, matching the Sandbox template.
func ensureScheduledNodeName(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil {
		return err
	}
	nodeEnv := map[string]interface{}{
		"name": "NODE_NAME",
		"valueFrom": map[string]interface{}{
			"fieldRef": map[string]interface{}{"fieldPath": "spec.nodeName"},
		},
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		envs, _ := container["env"].([]interface{})
		if hasEnvName(envs, "NODE_NAME") {
			continue
		}
		container["env"] = append(envs, nodeEnv)
		containers[i] = container
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

func hasEnvName(envs []interface{}, name string) bool {
	for _, item := range envs {
		env, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if got, _ := env["name"].(string); got == name {
			return true
		}
	}
	return false
}

func dropCapability(container map[string]interface{}, name string) {
	security, _ := container["securityContext"].(map[string]interface{})
	if security == nil {
		return
	}
	caps, _ := security["capabilities"].(map[string]interface{})
	if caps == nil {
		return
	}
	add, _ := caps["add"].([]interface{})
	kept := make([]interface{}, 0, len(add))
	for _, item := range add {
		if got, _ := item.(string); got == name {
			continue
		}
		kept = append(kept, item)
	}
	caps["add"] = kept
}

func withoutMounts(raw interface{}, dropped map[string]struct{}) []interface{} {
	mounts, _ := raw.([]interface{})
	kept := make([]interface{}, 0, len(mounts))
	for _, item := range mounts {
		mount, ok := item.(map[string]interface{})
		if !ok {
			kept = append(kept, item)
			continue
		}
		name, _ := mount["name"].(string)
		if _, skip := dropped[name]; skip {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

// ensureSessionIdentity mounts the pod annotation that envd reads as its session id.
func ensureSessionIdentity(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil {
		return err
	}
	mount := map[string]interface{}{
		"name":      sessionIdentityVolume,
		"mountPath": sessionIdentityMount,
		"readOnly":  true,
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		mounts, _ := container["volumeMounts"].([]interface{})
		if !hasNamedItem(mounts, sessionIdentityVolume) {
			container["volumeMounts"] = append(mounts, mount)
		}
		containers[i] = container
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	volumesPath := podSpecPath(workload, resourceSpec, "volumes")
	volumes, _, _ := jobutils.NestedSlice(obj.Object, volumesPath)
	if hasNamedItem(volumes, sessionIdentityVolume) {
		return nil
	}
	volumes = append(volumes, map[string]interface{}{
		"name": sessionIdentityVolume,
		"downwardAPI": map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{
					"path": sessionIdentityFile,
					"fieldRef": map[string]interface{}{
						"fieldPath": "metadata.annotations['" + sessionIDAnnotation + "']",
					},
				},
			},
		},
	})
	return jobutils.SetNestedField(obj.Object, volumes, volumesPath)
}

// hasNamedItem reports whether a volume or mount list already contains name.
func hasNamedItem(items []interface{}, name string) bool {
	for _, item := range items {
		raw, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if got, _ := raw["name"].(string); got == name {
			return true
		}
	}
	return false
}

// updateMetadata updates the template metadata annotations in the unstructured object.
func updateMetadata(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, id int) error {
	if commonworkload.IsMonarchMesh(adminWorkload) {
		return nil
	}
	// IDEP's extraPodSpec is a bare corev1.PodSpec with no metadata field; the
	// CRD schema prunes anything written to extraPodSpec.metadata.
	// normalizeInferaIDEP carries labels and annotations on the slot's
	// podLabels and podAnnotations fields instead, at create time.
	if commonworkload.IsInferaDeployment(adminWorkload) {
		return nil
	}
	if len(resourceSpec.TemplatePath()) > 0 {
		_, found, err := jobutils.NestedMap(obj.Object, resourceSpec.TemplatePath())
		if err != nil || !found {
			return err
		}
	}

	labelsPath := append(resourceSpec.TemplatePath(), "metadata", "labels")
	existing, _, _ := jobutils.NestedMap(obj.Object, labelsPath)
	if existing == nil {
		existing = make(map[string]interface{})
	}
	for k, v := range buildPodLabels(adminWorkload) {
		existing[k] = v
	}
	if err := jobutils.SetNestedField(obj.Object, existing, labelsPath); err != nil {
		return err
	}

	if id2, ok := v1.GetResourceId(adminWorkload); ok {
		id = id2
	}
	annoPath := append(resourceSpec.TemplatePath(), "metadata", "annotations")
	existingAnno, _, _ := jobutils.NestedMap(obj.Object, annoPath)
	if existingAnno == nil {
		existingAnno = make(map[string]interface{})
	}
	// The template states the timeout only as buildPodAnnotations derives it now.
	delete(existingAnno, v1.WorkloadTimeoutSecondsAnnotation)
	for k, v := range buildPodAnnotations(adminWorkload, id) {
		existingAnno[k] = v
	}
	if err := jobutils.SetNestedField(obj.Object, existingAnno, annoPath); err != nil {
		return err
	}
	return nil
}

// updateContainers updates all container configurations in the unstructured object.
// For each container, it updates environment variables. For the main container,
// it also updates resources, image, and command based on the workload spec.
func updateContainers(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, id int) error {
	containers, path, err := getContainers(adminWorkload, obj, resourceSpec)
	if err != nil {
		return err
	}

	mainContainerName := commonworkload.GetMainContainer(adminWorkload, adminWorkload.SpecKind(), id)
	res := &adminWorkload.Spec.Resources[id]
	resourceList, err := quantity.CvtToResourceList(res.CPU, res.Memory, res.GPU,
		res.GPUName, res.EphemeralStorage, res.RdmaResource, 1.0/float64(len(containers)))
	if err != nil {
		return err
	}

	resources := make(map[string]interface{})
	for key, val := range resourceList {
		resources[string(key)] = val.String()
	}
	// The limits are the requests, except that EphemeralStorageLimit, when set,
	// raises the ephemeral-storage limit above the request the pod is scheduled with.
	limits := resources
	approvedVector := false
	// The reservation was granted against the provider's approved vector. Using the
	// workload request instead would let a rounded or padded Spec disagree with the
	// claim, and VK admission refuses anything that is not an exact match.
	if isExternalWorkload(adminWorkload) && !isKubeSchedulerPlacement(adminWorkload) {
		approved, approvedErr := externalApprovedResourceMap(adminWorkload, externalRoleUnitKey(adminWorkload, id))
		if approvedErr != nil {
			return approvedErr
		}
		if approved != nil {
			resources = approved
			limits = approved
			approvedVector = true
		}
		// The approved vector has no RDMA field; a gang member receives the node's RDMA
		// devices by requesting them.
		if name := commonconfig.GetRdmaName(); name != "" && isExternalGang(adminWorkload) && res.RdmaResource != "" {
			resources[name] = res.RdmaResource
		}
	}
	if res.EphemeralStorageLimit != "" && !approvedVector {
		limitList, err := quantity.CvtToResourceList("", "", "", "",
			res.EphemeralStorageLimit, "", 1.0/float64(len(containers)))
		if err != nil {
			return err
		}
		limits = make(map[string]interface{}, len(resources))
		for key, val := range resources {
			limits[key] = val
		}
		if q, ok := limitList[corev1.ResourceEphemeralStorage]; ok {
			limits[string(corev1.ResourceEphemeralStorage)] = q.String()
		}
	}
	// A prewarm pod reads the model into the page cache, which the kernel charges to the memory of the
	// container. A memory limit below the model size would reclaim the pages while they are read.
	if commonworkload.IsModelPrewarm(adminWorkload) {
		withoutMemory := make(map[string]interface{}, len(limits))
		for key, val := range limits {
			if key != string(corev1.ResourceMemory) {
				withoutMemory[key] = val
			}
		}
		limits = withoutMemory
	}

	for i := range containers {
		container := containers[i].(map[string]interface{})
		updateContainerEnv(adminWorkload.Spec.Env, container, v1.GetEnvToBeRemoved(adminWorkload))
		container["resources"] = map[string]interface{}{
			"limits":   limits,
			"requests": resources,
		}
		name := jobutils.NestedStringSilently(container, []string{"name"})
		if name == mainContainerName {
			if len(adminWorkload.Spec.Images) > id && adminWorkload.Spec.Images[id] != "" {
				container["image"] = adminWorkload.Spec.Images[id]
			}
			// Claim path: use the digest the provider resolved at claim time.
			// Kube-scheduler path: Autopilot VK pins tags at bind (schedCheckImage).
			if !isKubeSchedulerPlacement(adminWorkload) {
				if approved := externalApprovedImage(adminWorkload, externalRoleUnitKey(adminWorkload, id)); approved != "" {
					container["image"] = approved
				}
			}
			// expectedCommands, not buildCommands: an IDEP command carries the
			// disaggregation and multi-node flags normalizeInferaIDEP grafts on
			// top of the launcher payload, which Workload.Spec.EntryPoints does
			// not describe. Rebuilding through expectedCommands re-grafts them,
			// so an entrypoint or image edit reaches the object without
			// degrading a PD deployment to aggregated. On the create path the
			// flags are then a no-op for normalizeInferaIDEP, whose per-flag
			// dedup sees them already present.
			// An Agent Sandbox PyTorchJob runs envd. Its entry point must not replace that command.
			if cmds := expectedCommands(adminWorkload, id); len(cmds) > 0 && !agentSandboxPyTorch(adminWorkload) {
				container["command"] = cmds
			}
		}
	}
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	return syncGithubRunnerExternalsImage(adminWorkload, obj, resourceSpec, id)
}

const githubRunnerDindExternalsInit = "init-dind-externals"

// syncGithubRunnerExternalsImage copies the runner image onto init-dind-externals.
// That init copies /home/runner/externals into a volume dind and the runner both
// mount, so a mismatched tag leaves Docker jobs on a different runner toolkit.
func syncGithubRunnerExternalsImage(adminWorkload *v1.Workload, obj *unstructured.Unstructured,
	resourceSpec v1.ResourceSpec, id int) error {
	if !commonworkload.IsCICDGithubRunner(adminWorkload) {
		return nil
	}
	if len(adminWorkload.Spec.Images) <= id || adminWorkload.Spec.Images[id] == "" {
		return nil
	}
	image := adminWorkload.Spec.Images[id]
	path := podSpecPath(adminWorkload, &resourceSpec, "initContainers")
	initContainers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	changed := false
	for i := range initContainers {
		container, ok := initContainers[i].(map[string]interface{})
		if !ok {
			continue
		}
		if jobutils.NestedStringSilently(container, []string{"name"}) != githubRunnerDindExternalsInit {
			continue
		}
		container["image"] = image
		initContainers[i] = container
		changed = true
	}
	if !changed {
		return nil
	}
	return jobutils.SetNestedField(obj.Object, initContainers, path)
}

// updateContainerEnv updates environment variables in the container.
func updateContainerEnv(envs map[string]string, container map[string]interface{}, toBeRemovedKeys []string) {
	if len(envs) == 0 && len(toBeRemovedKeys) == 0 {
		return
	}
	var existingEnvs []interface{}
	if obj, ok := container["env"]; ok {
		existingEnvs = obj.([]interface{})
	}

	toBeRemovedKeySet := sets.NewSetByKeys(toBeRemovedKeys...)
	isChanged := false
	updatedEnvs := make([]interface{}, 0, len(existingEnvs))
	existingEnvNames := sets.NewSet()
	for _, envItem := range existingEnvs {
		env, ok := envItem.(map[string]interface{})
		if !ok {
			continue
		}
		name, ok := env["name"]
		if !ok {
			continue
		}
		nameStr := name.(string)
		if toBeRemovedKeySet.Has(nameStr) {
			isChanged = true
			continue
		}
		existingEnvNames.Insert(nameStr)

		if newValue, exists := envs[nameStr]; exists {
			if valueFrom, ok := env["valueFrom"].(map[string]interface{}); ok && valueFrom["fieldRef"] != nil {
				updatedEnvs = append(updatedEnvs, envItem)
				continue
			}
			currentValue, valueOk := env["value"]
			if !valueOk || newValue != currentValue {
				isChanged = true
				updatedEnvs = append(updatedEnvs, map[string]interface{}{
					"name":  nameStr,
					"value": newValue,
				})
			} else {
				updatedEnvs = append(updatedEnvs, envItem)
			}
		} else {
			updatedEnvs = append(updatedEnvs, envItem)
		}
	}

	for key, val := range envs {
		if !existingEnvNames.Has(key) {
			isChanged = true
			updatedEnvs = append(updatedEnvs, map[string]interface{}{
				"name":  key,
				"value": val,
			})
		}
	}
	if isChanged {
		container["env"] = updatedEnvs
	}
}

// updateSharedMemory updates the shared memory volume configuration.
func updateSharedMemory(adminWorkload *v1.Workload, obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, id int) error {
	if adminWorkload.Spec.Resources[id].SharedMemory == "" {
		return nil
	}
	path := podSpecPath(adminWorkload, &resourceSpec, "volumes")
	volumes, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found {
		sharedMemoryVolume := buildSharedMemoryVolume(adminWorkload.Spec.Resources[id].SharedMemory)
		volumes = []interface{}{sharedMemoryVolume}
		if err = jobutils.SetNestedField(obj.Object, volumes, path); err != nil {
			return err
		}
		return nil
	}

	sharedMemory := jobutils.GetMemoryStorageVolume(volumes)
	if sharedMemory != nil {
		sharedMemory["sizeLimit"] = adminWorkload.Spec.Resources[id].SharedMemory
		if err = jobutils.SetNestedField(obj.Object, volumes, path); err != nil {
			return err
		}
	} else {
		volumes = append(volumes, buildSharedMemoryVolume(adminWorkload.Spec.Resources[id].SharedMemory))
		if err = jobutils.SetNestedField(obj.Object, volumes, path); err != nil {
			return err
		}
	}
	return nil
}

// updateHostNetwork updates the host network configuration.
func updateHostNetwork(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec, resourceId int) error {
	path := podSpecPath(adminWorkload, &resourceSpec, "hostNetwork")
	if isExternalWorkload(adminWorkload) {
		// External: RDMA gang, or Infera/Dynamo/Atom engine roles with RDMA.
		return jobutils.SetNestedField(obj.Object, externalHostNetworkEnabled(adminWorkload, resourceId), path)
	}
	return modifyHostNetwork(obj, adminWorkload, path, resourceId)
}

// updatePriorityClass updates the priority class configuration.
func updatePriorityClass(adminWorkload *v1.Workload,
	obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec) error {
	path := podSpecPath(adminWorkload, &resourceSpec, "priorityClassName")
	return modifyPriorityClass(obj, adminWorkload, path)
}

// getContainers retrieves the containers slice and its path from the unstructured object based on the resource specification.
// Returns the containers slice, the path to the containers field, and an error if the operation fails or no containers are found.
func getContainers(adminWorkload *v1.Workload, obj *unstructured.Unstructured, resourceSpec v1.ResourceSpec) ([]interface{}, []string, error) {
	path := podSpecPath(adminWorkload, &resourceSpec, "containers")
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return nil, nil, err
	}
	if !found || len(containers) == 0 {
		return nil, nil, fmt.Errorf("failed to find container with path: %v", path)
	}
	return containers, path, nil
}

// validateExternalPodShape refuses pod shapes the provider's VK cannot admit.
// Init containers are allowed (run in order before main); ephemeral containers are not.
func validateExternalPodShape(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	containers, _, err := getContainers(workload, obj, resourceSpec)
	if err != nil {
		return err
	}
	// The claim approves one resource vector for the unit, and devices cannot be split
	// across containers, so only the main container can carry it.
	if len(containers) != 1 {
		return fmt.Errorf("external capacity requires exactly one container, got %d", len(containers))
	}
	ephemeralPath := podSpecPath(workload, &resourceSpec, "ephemeralContainers")
	if eps, found, _ := jobutils.NestedSlice(obj.Object, ephemeralPath); found && len(eps) > 0 {
		return fmt.Errorf("external capacity does not support ephemeral containers")
	}
	counted := []interface{}{containers[0]}
	inits, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &resourceSpec, "initContainers"))
	if err != nil {
		return err
	}
	for _, item := range inits {
		if init, ok := item.(map[string]interface{}); ok && init["name"] == egressSidecarName {
			counted = append(counted, init)
		}
	}
	if err = validateExternalIntegerRequests(counted...); err != nil {
		return err
	}
	// Image digests are pinned by Autopilot VK at bind (schedCheckImage); SaFE accepts tags.
	return nil
}

// validateExternalIntegerRequests requires whole-core CPU and whole-MiB memory on what
// the given containers request between them: the main container (requests and limits
// already equal from modifyResources) and, in a Sandbox that has one, the egress sidecar.
func validateExternalIntegerRequests(containers ...interface{}) error {
	const mib int64 = 1024 * 1024
	var cpu, memory resource.Quantity
	for _, container := range containers {
		c, ok := container.(map[string]interface{})
		if !ok {
			continue
		}
		resources, _ := c["resources"].(map[string]interface{})
		requests, _ := resources["requests"].(map[string]interface{})
		if raw, ok := requests[string(corev1.ResourceCPU)]; ok {
			s := fmt.Sprint(raw)
			q, err := resource.ParseQuantity(s)
			if err != nil {
				return fmt.Errorf("cpu request %q: %w", s, err)
			}
			cpu.Add(q)
		}
		if raw, ok := requests[string(corev1.ResourceMemory)]; ok {
			s := fmt.Sprint(raw)
			q, err := resource.ParseQuantity(s)
			if err != nil {
				return fmt.Errorf("memory request %q: %w", s, err)
			}
			memory.Add(q)
		}
	}
	if cpu.MilliValue()%1000 != 0 {
		return fmt.Errorf("external capacity requires whole-core CPU, got %q", cpu.String())
	}
	if memory.Value()%mib != 0 {
		return fmt.Errorf("external capacity requires whole-MiB memory, got %q", memory.String())
	}
	return nil
}

// applyExternalContainerSecurity forces the privilege posture the provider measures
// under: no privilege escalation, no privileged bit, no added capabilities. Applied to
// main and init containers on the external path only. Container-level runAsUser/runAsGroup
// are cleared so the provider can fill identity from primus-safe.user.account; init
// keeps no runAs so preprocess stays on its image default user.
// Which added capabilities a virtual-kubelet node admits depends on its runtime and
// its site's policy, so init containers keep none either. A Sandbox's egress sidecar
// gets its own afterwards, from applySandboxPodSecurity.
func applyExternalContainerSecurity(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if err := stripExternalContainerPrivileges(obj, workload, resourceSpec, "containers"); err != nil {
		return err
	}
	return stripExternalContainerPrivileges(obj, workload, resourceSpec, "initContainers")
}

// stripExternalContainerPrivileges clears privileged bits and added capabilities on the
// named container list. Missing lists are a no-op.
func stripExternalContainerPrivileges(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec, field string) error {
	path := podSpecPath(workload, &resourceSpec, field)
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return nil
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		sc, _ := container["securityContext"].(map[string]interface{})
		if sc == nil {
			sc = map[string]interface{}{}
		}
		sc["allowPrivilegeEscalation"] = false
		sc["privileged"] = false
		delete(sc, "runAsUser")
		delete(sc, "runAsGroup")
		// A prewarm pod reads model files that the submitter account may not be able to read.
		// Whether the provider allows the identity is up to the provider.
		if field == "containers" && commonworkload.IsModelPrewarm(workload) {
			sc["runAsUser"] = int64(0)
		}
		if caps, _ := sc["capabilities"].(map[string]interface{}); caps != nil {
			delete(caps, "add")
			if len(caps) == 0 {
				delete(sc, "capabilities")
			} else {
				sc["capabilities"] = caps
			}
		}
		container["securityContext"] = sc
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// externalNodeFailureTolerationSeconds is how long a pod remains after its node
// is tainted NotReady or Unreachable. It matches the 300s kube-apiserver
// default the clusters run with, and is declared rather than inherited so an
// apiserver with a shorter --default-*-toleration-seconds cannot shorten it.
// The Autopilot virtual kubelet derives each task's execution lease from this
// value: anything under grace + 40s (70s for the 30s default grace) leaves a
// partitioned task killed before it could be safely replaced, and it emits a
// PartitionToleranceTooShort Warning. A short virtual-kubelet blip must not
// evict a long-running GPU pod.
const externalNodeFailureTolerationSeconds int64 = 300

// applyExternalVirtualKubeletToleration adds tolerations for the provider's virtual-node
// taints so kube-scheduler can place the pod on an external VK. Both the community
// key and the legacy SaFE key are added during the dual-key transition. NotReady
// and Unreachable are tolerated only for externalNodeFailureTolerationSeconds.
func applyExternalVirtualKubeletToleration(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	path := podSpecPath(workload, &resourceSpec, "tolerations")
	tolerations, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, raw := range tolerations {
		t, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if key, _ := t["key"].(string); key != "" {
			have[key] = true
		}
	}
	for _, key := range v1.ExternalVirtualKubeletTaintKeys() {
		if have[key] {
			continue
		}
		tolerations = append(tolerations, map[string]interface{}{
			"key":      key,
			"operator": "Exists",
			"effect":   "NoSchedule",
		})
	}
	for _, key := range []string{corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable} {
		if have[key] {
			continue
		}
		tolerations = append(tolerations, map[string]interface{}{
			"key":               key,
			"operator":          "Exists",
			"effect":            "NoExecute",
			"tolerationSeconds": externalNodeFailureTolerationSeconds,
		})
	}
	return jobutils.SetNestedField(obj.Object, tolerations, path)
}

// applyExternalSchedulerAffinity writes workspace In for the kube-scheduler path.
// Current and legacy provider label keys stay OR'd so pods still match VK nodes
// during the Autopilot rename window. Lease remaining is expressed via
// the pod's timeout-seconds annotation (Autopilot), not absolute lease-end affinity. When the
// template already has nodeSelectorTerms, workspace constraints are ANDed into
// every term so user specified_nodes / excluded_nodes / custom labels cannot be bypassed.
func applyExternalSchedulerAffinity(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if !isKubeSchedulerPlacement(workload) {
		return nil
	}
	path := podSpecPath(workload, &resourceSpec, "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	terms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	ws := ""
	if workload != nil {
		ws = workload.Spec.Workspace
	}
	selectorTerms := commonworkload.ExternalWorkspaceAffinityTerms(ws)
	if len(terms) == 0 {
		terms = selectorTerms
	} else {
		terms = commonworkload.MergeExternalWorkspaceAffinity(terms, selectorTerms)
	}
	return jobutils.SetNestedField(obj.Object, terms, path)
}

// applyExternalBookingToleration adds the ProvisioningRequest booking toleration for gangs.
func applyExternalBookingToleration(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if !isKubeSchedulerPlacement(workload) || !isExternalGang(workload) {
		return nil
	}
	prName := workload.Status.ExternalExecution.ProvisioningRequest
	if prName == "" {
		return fmt.Errorf("workload %s missing provisioningRequest for booking toleration", workload.Name)
	}
	bookingValue := workload.Spec.Workspace + "." + prName
	path := podSpecPath(workload, &resourceSpec, "tolerations")
	tolerations, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	for _, raw := range tolerations {
		t, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if t["key"] == v1.ExternalProvisioningRequestTaint && t["value"] == bookingValue {
			return nil
		}
	}
	tolerations = append(tolerations, map[string]interface{}{
		"key":      v1.ExternalProvisioningRequestTaint,
		"operator": string(corev1.TolerationOpEqual),
		"value":    bookingValue,
		"effect":   "NoSchedule",
	})
	return jobutils.SetNestedField(obj.Object, tolerations, path)
}

// applyExternalConsumeProvisioningRequest annotates gang pods with the PR they consume.
func applyExternalConsumeProvisioningRequest(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if !isKubeSchedulerPlacement(workload) || !isExternalGang(workload) {
		return nil
	}
	prName := workload.Status.ExternalExecution.ProvisioningRequest
	if prName == "" {
		return fmt.Errorf("workload %s missing provisioningRequest for consume annotation", workload.Name)
	}
	annoPath := append(resourceSpec.TemplatePath(), "metadata", "annotations")
	existingAnno, _, err := jobutils.NestedMap(obj.Object, annoPath)
	if err != nil {
		return err
	}
	if existingAnno == nil {
		existingAnno = make(map[string]interface{})
	}
	existingAnno[v1.ConsumeProvisioningRequestAnnotation] = prName
	return jobutils.SetNestedField(obj.Object, existingAnno, annoPath)
}

// applyExternalVolumePolicy rewrites volumes/mounts the provider refuses without changing
// stock templates: /var/log hostPath becomes emptyDir, and enableUserDir subPath mounts
// are flattened to the volume root (USER_DATA_PATH still points at the user directory).
func applyExternalVolumePolicy(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	volPath := podSpecPath(workload, &resourceSpec, "volumes")
	volumes, found, err := jobutils.NestedSlice(obj.Object, volPath)
	if err != nil {
		return err
	}
	hostPathByName := map[string]string{}
	if found {
		for i := range volumes {
			vol, ok := volumes[i].(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := vol["name"].(string)
			if hp, _ := vol["hostPath"].(map[string]interface{}); hp != nil {
				p, _ := hp["path"].(string)
				if p == "/var/log" || strings.HasPrefix(p, "/var/log/") {
					delete(vol, "hostPath")
					vol["emptyDir"] = map[string]interface{}{}
					continue
				}
				if name != "" {
					hostPathByName[name] = p
				}
			}
		}
		if err = jobutils.SetNestedField(obj.Object, volumes, volPath); err != nil {
			return err
		}
	}
	if err = stripExternalVolumeMountSubPaths(obj, workload, resourceSpec, "containers", hostPathByName); err != nil {
		return err
	}
	return stripExternalVolumeMountSubPaths(obj, workload, resourceSpec, "initContainers", hostPathByName)
}

// stripExternalVolumeMountSubPaths removes subPath/subPathExpr the provider refuses on
// approved roots. When a mount used enableUserDir (mountPath ended under the host root),
// the mountPath is reset to that hostPath root.
func stripExternalVolumeMountSubPaths(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec, field string, hostPathByName map[string]string) error {
	path := podSpecPath(workload, &resourceSpec, field)
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return nil
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		mounts, _ := container["volumeMounts"].([]interface{})
		if len(mounts) == 0 {
			continue
		}
		for j := range mounts {
			m, ok := mounts[j].(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			root := hostPathByName[name]
			if root == "" {
				// PVC/NFS and other non-hostPath mounts keep subPath isolation.
				continue
			}
			if _, has := m["subPath"]; !has {
				if _, hasExpr := m["subPathExpr"]; !hasExpr {
					continue
				}
			}
			delete(m, "subPath")
			delete(m, "subPathExpr")
			m["mountPath"] = root
		}
		container["volumeMounts"] = mounts
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// applyExternalEnvRewrite replaces control-plane Service DNS names that cannot resolve
// on the cluster hosting virtual nodes. In-cluster URLs keep their path/query; the host
// is swapped to the public control-plane base. WORKLOAD_MANAGER_URL is left unchanged:
// agent-sandbox runs on the execution cluster, so its Service DNS must stay local.
// Atom prefill and decode endpoints stay on the execution-cluster Service as well.
func applyExternalEnvRewrite(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	base := externalControlPlaneBaseURL()
	if base == "" {
		return nil
	}
	if err := rewriteExternalContainerEnvs(obj, workload, resourceSpec, "containers", base); err != nil {
		return err
	}
	return rewriteExternalContainerEnvs(obj, workload, resourceSpec, "initContainers", base)
}

// externalSiteCommEnvs are fabric settings a gang member takes from the node's site
// configuration rather than from the SaFE templates.
var externalSiteCommEnvs = []string{
	"NCCL_SOCKET_IFNAME", "GLOO_SOCKET_IFNAME", "NCCL_IB_HCA", "NCCL_IB_GID_INDEX",
	"NCCL_IB_QPS_PER_CONNECTION", "NCCL_CROSS_NIC", "NCCL_IB_SL",
}

// applyExternalCommEnv adjusts collective-communication env on external main containers:
// a gang drops externalSiteCommEnvs so the node's site configuration applies, and every
// external pod gets a permissive git safe.directory. Env from the workload spec is applied
// afterwards and still takes effect.
func applyExternalCommEnv(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec) error {
	if !isExternalWorkload(workload) {
		return nil
	}
	path := podSpecPath(workload, &resourceSpec, "containers")
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil || !found {
		return err
	}
	gang := isExternalGang(workload)
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		envs, _ := container["env"].([]interface{})
		kept := make([]interface{}, 0, len(envs)+3)
		hasGitCount, hasGitKey, hasGitValue := false, false, false
		for _, raw := range envs {
			env, _ := raw.(map[string]interface{})
			name, _ := env["name"].(string)
			if gang && slices.Contains(externalSiteCommEnvs, name) {
				continue
			}
			switch name {
			case "GIT_CONFIG_COUNT":
				hasGitCount = true
			case "GIT_CONFIG_KEY_0":
				hasGitKey = true
			case "GIT_CONFIG_VALUE_0":
				hasGitValue = true
			}
			kept = append(kept, raw)
		}
		if !hasGitCount {
			kept = append(kept, map[string]interface{}{"name": "GIT_CONFIG_COUNT", "value": "1"})
		}
		if !hasGitKey {
			kept = append(kept, map[string]interface{}{"name": "GIT_CONFIG_KEY_0", "value": "safe.directory"})
		}
		if !hasGitValue {
			kept = append(kept, map[string]interface{}{"name": "GIT_CONFIG_VALUE_0", "value": "*"})
		}
		container["env"] = kept
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// externalControlPlaneBaseURL builds https://<sub_domain>.<domain> from global config.
func externalControlPlaneBaseURL() string {
	host := strings.TrimSpace(commonconfig.GetSystemHost())
	if host == "" {
		return ""
	}
	return "https://" + host
}

// rewriteExternalContainerEnvs rewrites in-cluster Service URLs on the named container list.
func rewriteExternalContainerEnvs(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec, field, base string) error {
	path := podSpecPath(workload, &resourceSpec, field)
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return nil
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		envs, _ := container["env"].([]interface{})
		if len(envs) == 0 {
			continue
		}
		isRelay := container["name"] == cicdProxyRelayContainer && commonworkload.IsCICD(workload)
		for j := range envs {
			env, ok := envs[j].(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := env["name"].(string)
			val, _ := env["value"].(string)
			if val == "" || !strings.Contains(val, ".svc.cluster.local") {
				continue
			}
			// These endpoints address Services on the execution cluster.
			if name == "WORKLOAD_MANAGER_URL" ||
				name == common.AtomPrefillEndpointEnv ||
				name == common.AtomDecodeEndpointEnv ||
				(isRelay && (name == "PROXY_UPSTREAM_HOST" || name == common.ProxyUrl)) {
				continue
			}
			env["value"] = rewriteClusterLocalURL(val, base)
		}
		container["env"] = envs
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// rewriteClusterLocalURL swaps the host of an in-cluster Service URL for the public base.
func rewriteClusterLocalURL(raw, base string) string {
	// Keep path/query when present; drop the internal Service host and port.
	if idx := strings.Index(raw, "://"); idx >= 0 {
		rest := raw[idx+3:]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return strings.TrimRight(base, "/") + rest[slash:]
		}
	}
	return base
}

// applyExternalNodePin writes required matchFields metadata.name so the provider's
// VK can verify the unit is constrained to the approved virtual node of its role.
func applyExternalNodePin(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec v1.ResourceSpec, resourceId int) error {
	// Kube-scheduler path uses workspace affinity instead of claim host pins (R3).
	if isKubeSchedulerPlacement(workload) {
		return nil
	}
	nodes := externalRoleNodes(workload, resourceId)
	if len(nodes) == 0 {
		return nil
	}
	path := podSpecPath(workload, &resourceSpec, "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	terms, _, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	// Terms are ORed, so the pin has to be in every one of them; a single unpinned term
	// would let the pod land on any node it matches. Existing matchFields are kept and
	// ANDed with the pin. A metadata.name selector takes exactly one value, so each
	// approved node gets its own copy of every term.
	if len(terms) == 0 {
		terms = []interface{}{map[string]interface{}{}}
	}
	pinned := make([]interface{}, 0, len(terms)*len(nodes))
	for i := range terms {
		term, ok := terms[i].(map[string]interface{})
		if !ok {
			term = map[string]interface{}{}
		}
		fields, _ := term["matchFields"].([]interface{})
		for _, node := range nodes {
			copied := make(map[string]interface{}, len(term)+1)
			for k, v := range term {
				copied[k] = v
			}
			copied["matchFields"] = append(append([]interface{}{}, fields...), map[string]interface{}{
				"key":      "metadata.name",
				"operator": "In",
				"values":   []interface{}{node},
			})
			pinned = append(pinned, copied)
		}
	}
	return jobutils.SetNestedField(obj.Object, pinned, path)
}

// externalApprovedResourceMap turns the claim's approved ResourceVector into the
// requests=limits map written onto the pod. Only resources the claim named appear.
// Values come from status placements so dispatch can bind requests=limits.
func externalApprovedResourceMap(workload *v1.Workload, unitKey string) (map[string]interface{}, error) {
	state := workload.Status.ExternalExecution
	if state == nil {
		return nil, fmt.Errorf("workload %s has no external claim for resource binding", workload.Name)
	}
	var placement *v1.WorkloadExternalPlacement
	for i := range state.Placements {
		if state.Placements[i].UnitKey == unitKey {
			placement = &state.Placements[i]
			break
		}
	}
	if placement == nil {
		return nil, fmt.Errorf("workload %s has no external placement for unit %s", workload.Name, unitKey)
	}
	resources := map[string]interface{}{}
	if placement.CPUMillis > 0 {
		resources[string(corev1.ResourceCPU)] = fmt.Sprintf("%dm", placement.CPUMillis)
	}
	if placement.MemoryBytes > 0 {
		resources[string(corev1.ResourceMemory)] = fmt.Sprintf("%d", placement.MemoryBytes)
	}
	if placement.ScratchBytes > 0 {
		resources[string(corev1.ResourceEphemeralStorage)] = fmt.Sprintf("%d", placement.ScratchBytes)
	}
	if placement.GPUCount > 0 && placement.GPUResource != "" {
		resources[placement.GPUResource] = strconv.Itoa(int(placement.GPUCount))
	}
	if len(resources) == 0 {
		return nil, fmt.Errorf("workload %s placement for unit %s approved no resources",
			workload.Name, unitKey)
	}
	return resources, nil
}

// getNfsPathFromWorkspace retrieves the NFS path from the workspace's volumes.
// It prioritizes PFS type volumes, otherwise falls back to the first available volume's mount path.
func getNfsPathFromWorkspace(workload *v1.Workload, workspace *v1.Workspace) string {
	if !v1.IsEnableWorkspaceStorage(workload) {
		return ""
	}
	result := ""
	var first *v1.WorkspaceVolume
	for i, vol := range workspace.Spec.Volumes {
		if !workspaceVolumeAppliesTo(vol, workload) {
			continue
		}
		if first == nil {
			first = &workspace.Spec.Volumes[i]
		}
		if vol.Type == v1.PFS {
			result = vol.MountPath
			break
		}
	}
	if result == "" && first != nil {
		result = first.MountPath
	}
	return result
}

func getRootWorkloadId(workload *v1.Workload) string {
	rootWorkloadId := v1.GetRootWorkloadId(workload)
	if rootWorkloadId == "" {
		rootWorkloadId = workload.Name
	}
	return rootWorkloadId
}

// buildDispatchCount generates the dispatch count as a string.
func buildDispatchCount(w *v1.Workload) string {
	// The count for the first dispatch is 1, so it needs to be incremented by 1 here.
	return strconv.Itoa(v1.GetWorkloadDispatchCnt(w) + 1)
}

// podSpecPath resolves the absolute path to this resource spec's pod spec,
// followed by fields. The location comes from the ResourceTemplate's
// podSpecPaths, which the readers in jobutils resolve from the same field, so
// both sides address the same node of the object. Each call returns a fresh
// slice.
func podSpecPath(w *v1.Workload, resourceSpec *v1.ResourceSpec, fields ...string) []string {
	return commonworkload.ResolvePodSpecPath(resourceSpec, w.SpecKind(), fields...)
}

func generateUserDir(userId string) string {
	return v1.UserDirsPath + "/" + userId
}
