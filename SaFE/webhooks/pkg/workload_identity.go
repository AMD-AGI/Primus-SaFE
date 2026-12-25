/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

const (
	// workspaceResource is the resource of the workspace membership check.
	workspaceResource = "workspaces"
	// workspaceUseVerb is the verb of the workspace membership check.
	workspaceUseVerb = "use"
	// workspacePrivilegedVerb is the verb held by those who may create privileged workloads in a workspace.
	workspacePrivilegedVerb = "privileged"
	// workspaceHighPriorityVerb is the verb held by those who may create high priority workloads in a workspace.
	workspaceHighPriorityVerb = "high-priority"
	// workspaceLongRuntimeVerb is the verb held by those who may set a timeout above the runtime limit of the policies in a workspace.
	workspaceLongRuntimeVerb = "long-runtime"
	// jwksTTL is how long a fetched key set is kept. A key the set does not contain is fetched again at once.
	jwksTTL = 5 * time.Minute
	// jwksBodyLimit caps the key set document.
	jwksBodyLimit = 1 << 16
	// sandboxKeyScope is the scope an API key limited to scopes needs for a sandbox Workload.
	sandboxKeyScope = "sandbox.api"
)

// errUnknownKID is returned when the assertion names a key the current set does not contain.
var errUnknownKID = errors.New("signature key is not in the key set")

// cachedJWKS is the last key set fetched for one URL.
type cachedJWKS struct {
	url string
	set jose.JSONWebKeySet
	at  time.Time
}

var (
	jwksMu     sync.Mutex
	jwksCached cachedJWKS
	jwksClient = &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 2 {
				return fmt.Errorf("identity jwks: too many redirects")
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("identity jwks: redirect from https to %s is refused", req.URL.Scheme)
			}
			return validateJWKSURL(req.URL.String())
		},
	}
)

// identityClaims is the part of the identity assertion the admission check reads.
type identityClaims struct {
	jwt.Claims
	Act struct {
		Sub string `json:"sub"`
	} `json:"act"`
	Groups []string `json:"groups"`
	Teams  []string `json:"teams"`
	// KeyScope is the key_scope claim as it was sent: the space-separated scopes of the API key the assertion is
	// about. Nil: the claim is absent, and the credential has no scopes.
	KeyScope             json.RawMessage  `json:"key_scope,omitempty"`
	AuthorizationDetails []map[string]any `json:"authorization_details"`
}

// sandboxRuntimeCheckedKey marks the context of a create whose timeout checkRuntimeExtension has checked.
type sandboxRuntimeCheckedKey struct{}

// isSandboxCreator reports whether sandbox admission is on and the request comes from the sandbox control plane.
func isSandboxCreator(req admission.Request) bool {
	if !commonconfig.IsSandboxAdmissionEnable() {
		return false
	}
	creator := commonconfig.GetSandboxAdmissionConfig().Creator
	return creator != "" && req.UserInfo.Username == creator
}

// validateSandboxIdentity verifies the identity assertion of a Workload created by the sandbox control plane
// and checks that the asserted user may use the Workload's workspace, for a privileged Workload, one of a
// kind whose template runs a privileged container or one marked for the Docker daemon of Docker in Pod,
// create privileged workloads there, for high priority, hold
// high-priority there, and for a timeout above the policy runtime limit, hold long-runtime there. The
// sandbox control plane may not write the other authorization marks of the apiserver. Other requesters
// pass unchecked.
func (v *WorkloadValidator) validateSandboxIdentity(ctx context.Context, req admission.Request,
	workload, oldWorkload *v1.Workload) error {
	if !isSandboxCreator(req) {
		return nil
	}
	cfg := commonconfig.GetSandboxAdmissionConfig()
	if err := rejectAuthorizationMarks(workload, oldWorkload); err != nil {
		return err
	}
	if cfg.Annotation == "" {
		return commonerrors.NewForbidden("sandbox admission annotation is not configured")
	}
	token := v1.GetAnnotation(workload, cfg.Annotation)
	if token == "" {
		return commonerrors.NewForbidden(fmt.Sprintf("annotation %s is required", cfg.Annotation))
	}
	oldToken := ""
	if oldWorkload != nil {
		oldToken = v1.GetAnnotation(oldWorkload, cfg.Annotation)
	}
	claims, err := verifyIdentityAssertion(ctx, cfg, token, token == oldToken, workload)
	if err != nil {
		return commonerrors.NewForbidden(fmt.Sprintf("identity assertion is invalid: %v", err))
	}
	if err = v.checkWorkspaceAccess(ctx, claims, workload.Spec.Workspace); err != nil {
		return err
	}
	// The Docker in Pod mark records the same grant, so the sandbox control plane may set it for a
	// user who holds it. A kind whose template runs a privileged container takes the grant too.
	if commonworkload.RunsPrivileged(workload) || v.dockerInPodMarkTakesGrant(ctx, workload, oldWorkload) {
		if err = v.checkWorkspacePrivileged(ctx, claims, workload.Spec.Workspace); err != nil {
			return err
		}
	}
	if err = v.checkHighPriority(ctx, claims, workload, oldWorkload); err != nil {
		return err
	}
	return v.checkRuntimeExtension(ctx, claims, workload, oldWorkload)
}

// dockerInPodMarkTakesGrant reports whether the Docker in Pod mark of the workload takes the
// privileged grant in this request: always when the request writes the mark, and on an update
// that keeps it where Docker in Pod takes the grant, which a workspace with external capacity is
// not. A workspace that cannot be read counts as one where it does.
func (v *WorkloadValidator) dockerInPodMarkTakesGrant(ctx context.Context, workload, oldWorkload *v1.Workload) bool {
	if !v1.HasAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) {
		return false
	}
	mark := v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation)
	if oldWorkload == nil || v1.GetAnnotation(oldWorkload, v1.WorkloadDockerInPodAuthzAnnotation) != mark {
		return true
	}
	workspace, err := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	if err != nil {
		return true
	}
	return commonworkload.DockerInPodNeedsGrant(workload, workspace)
}

// authorizationMarks are the annotations the apiserver sets once it has authorized what they allow, and
// that the webhook, the dispatcher or the scheduler then trust. WorkloadDockerInPodAuthzAnnotation is not
// among them: validateSandboxIdentity checks the grant it records.
var authorizationMarks = []string{
	v1.WorkloadRuntimeExtendedByAnnotation,
	v1.WorkloadHostPathAuthzAnnotation,
	v1.WorkloadPrivilegedVolumesAuthzAnnotation,
	v1.WorkloadCICDPrivilegedAuthzAnnotation,
	v1.WorkloadUserDirMountsOffAnnotation,
	v1.WorkloadLowUtilExemptAnnotation,
	v1.WorkloadDirectoryKeyAnnotation,
}

// rejectAuthorizationMarks refuses a Workload on which the request adds or changes an authorization mark.
// The sandbox control plane does not go through the apiserver checks the marks record, so it may not write
// them. A mark an update keeps as it is, or removes, is allowed.
func rejectAuthorizationMarks(workload, oldWorkload *v1.Workload) error {
	for _, key := range authorizationMarks {
		mark := v1.GetAnnotation(workload, key)
		if mark == "" || (oldWorkload != nil && mark == v1.GetAnnotation(oldWorkload, key)) {
			continue
		}
		return commonerrors.NewForbidden(fmt.Sprintf("annotation %s may not be set by the sandbox control plane", key))
	}
	return nil
}

// checkHighPriority checks, for a create at high priority or an update that raises the priority to high,
// that the asserted user holds high-priority in the workspace.
func (v *WorkloadValidator) checkHighPriority(ctx context.Context, claims *identityClaims,
	workload, oldWorkload *v1.Workload) error {
	if workload.Spec.Priority < common.HighPriorityInt ||
		(oldWorkload != nil && oldWorkload.Spec.Priority >= common.HighPriorityInt) {
		return nil
	}
	allowed, err := v.reviewWorkspaceVerb(ctx, claims, workload.Spec.Workspace, workspaceHighPriorityVerb)
	if err != nil {
		return commonerrors.NewInternalError(fmt.Sprintf(
			"high-priority grant of user %q could not be checked, retry later: %v", claims.Subject, err))
	}
	if !allowed {
		return commonerrors.NewForbidden(fmt.Sprintf(
			"high priority in workspace %q requires the workload/high-priority grant, which user %q does not hold",
			workload.Spec.Workspace, claims.Subject))
	}
	return nil
}

// checkRuntimeExtension checks, for a create with a timeout above the policy runtime limit or an update that
// raises the timeout above it, that the asserted user holds long-runtime in the workspace. An update that
// keeps or lowers the timeout, and a timeout within the limit, need no grant. The limit is resolved from
// spec.workspace, which is immutable and matches the assertion, not from the workspace label.
func (v *WorkloadValidator) checkRuntimeExtension(ctx context.Context, claims *identityClaims,
	workload, oldWorkload *v1.Workload) error {
	if oldWorkload != nil && runtimeSeconds(workload) <= runtimeSeconds(oldWorkload) {
		return nil
	}
	ceiling, _, err := commonpolicy.RuntimeCeiling(ctx, v.Client, v1.GetUserId(workload), workload.Spec.Workspace,
		workload.SpecKind())
	if err != nil {
		return err
	}
	if ceiling <= 0 || (!isUnlimitedRuntime(workload) && workload.GetTimeout() <= ceiling) {
		return nil
	}
	allowed, err := v.reviewWorkspaceVerb(ctx, claims, workload.Spec.Workspace, workspaceLongRuntimeVerb)
	if err != nil {
		return commonerrors.NewInternalError(fmt.Sprintf(
			"long-runtime grant of user %q could not be checked, retry later: %v", claims.Subject, err))
	}
	if !allowed {
		commonpolicy.RejectionsTotal.WithLabelValues(workload.Spec.Workspace, commonpolicy.RejectTimeout).Inc()
		return commonerrors.NewForbidden(fmt.Sprintf(
			"timeout above the limit of %d seconds in workspace %q requires the workload/long-runtime grant, "+
				"which user %q does not hold", ceiling, workload.Spec.Workspace, claims.Subject))
	}
	return nil
}

// isUnlimitedRuntime reports whether the Workload has no timeout.
func isUnlimitedRuntime(workload *v1.Workload) bool {
	return workload.Spec.Timeout == nil || *workload.Spec.Timeout <= 0
}

// runtimeSeconds is the Workload timeout in seconds, with no timeout counted as the longest.
func runtimeSeconds(workload *v1.Workload) int {
	if isUnlimitedRuntime(workload) {
		return math.MaxInt
	}
	return *workload.Spec.Timeout
}

// verifyIdentityAssertion checks the assertion signature, header, standard claims, subject, actor, key scope and
// the authorization detail against the Workload. A token that an UPDATE keeps is checked one second before its
// expiry, so a later update is not refused because the token has since expired. A key id the cached set
// does not contain is fetched once more, so a key rotation is accepted before the cache expires.
func verifyIdentityAssertion(ctx context.Context, cfg commonconfig.SandboxAdmissionConfig, token string, unchanged bool,
	workload *v1.Workload) (*identityClaims, error) {
	if cfg.Issuer == "" || cfg.Actor == "" || (strings.TrimSpace(cfg.JWKS) == "" && cfg.JWKSURL == "") {
		return nil, fmt.Errorf("identity verification is not configured")
	}
	keys, fromURL, err := admissionKeys(ctx, cfg, false)
	if err != nil {
		return nil, err
	}
	claims, err := checkAssertion(keys, cfg, token, unchanged, workload)
	if err == nil || !fromURL || !errors.Is(err, errUnknownKID) {
		return claims, err
	}
	keys, _, err = admissionKeys(ctx, cfg, true)
	if err != nil {
		return nil, err
	}
	return checkAssertion(keys, cfg, token, unchanged, workload)
}

// admissionKeys returns the key set cfg names. Inline JSON is used as given. A URL is fetched and kept
// for jwksTTL; force fetches again. fromURL reports that a missing key id can be retried against the URL.
func admissionKeys(ctx context.Context, cfg commonconfig.SandboxAdmissionConfig, force bool) (jose.JSONWebKeySet, bool, error) {
	if strings.TrimSpace(cfg.JWKS) != "" {
		var keys jose.JSONWebKeySet
		if err := json.Unmarshal([]byte(cfg.JWKS), &keys); err != nil || len(keys.Keys) == 0 {
			return jose.JSONWebKeySet{}, false, fmt.Errorf("identity jwks is not readable")
		}
		return keys, false, nil
	}
	if !force {
		jwksMu.Lock()
		fresh := jwksCached.url == cfg.JWKSURL && time.Since(jwksCached.at) < jwksTTL && len(jwksCached.set.Keys) > 0
		set := jwksCached.set
		jwksMu.Unlock()
		if fresh {
			return set, true, nil
		}
	}
	set, err := fetchJWKS(ctx, cfg.JWKSURL, cfg.CAFile)
	if err != nil {
		jwksMu.Lock()
		defer jwksMu.Unlock()
		if jwksCached.url == cfg.JWKSURL && len(jwksCached.set.Keys) > 0 {
			return jwksCached.set, true, nil
		}
		return jose.JSONWebKeySet{}, true, err
	}
	jwksMu.Lock()
	jwksCached = cachedJWKS{url: cfg.JWKSURL, set: set, at: time.Now()}
	jwksMu.Unlock()
	return set, true, nil
}

// fetchJWKS reads the key set at raw, which must pass validateJWKSURL, and the body is capped.
// caFile, when set, is a PEM bundle added to the system trust store. Verification stays on.
func fetchJWKS(ctx context.Context, raw, caFile string) (jose.JSONWebKeySet, error) {
	if err := validateJWKSURL(raw); err != nil {
		return jose.JSONWebKeySet{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return jose.JSONWebKeySet{}, err
	}
	client, err := jwksHTTPClient(caFile)
	if err != nil {
		return jose.JSONWebKeySet{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return jose.JSONWebKeySet{}, fmt.Errorf("identity jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return jose.JSONWebKeySet{}, fmt.Errorf("identity jwks: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, jwksBodyLimit))
	if err != nil {
		return jose.JSONWebKeySet{}, fmt.Errorf("identity jwks: %w", err)
	}
	var keys jose.JSONWebKeySet
	if err = json.Unmarshal(body, &keys); err != nil || len(keys.Keys) == 0 {
		return jose.JSONWebKeySet{}, fmt.Errorf("identity jwks is not readable")
	}
	return keys, nil
}

// inClusterSuffixes are the DNS suffixes of Services inside the cluster.
var inClusterSuffixes = []string{".svc", ".svc.cluster.local"}

// validateJWKSURL reports an error when raw is not a URL the key set may be read from. https is accepted
// anywhere; http only for an in-cluster Service name.
func validateJWKSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("identity jwks url is not valid")
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && isInClusterHost(strings.ToLower(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("identity jwks url must be https, or http to an in-cluster service")
}

// isInClusterHost reports whether host is a Service DNS name. IP literals and zone identifiers are not.
func isInClusterHost(host string) bool {
	if strings.ContainsAny(host, ":%") || net.ParseIP(host) != nil {
		return false
	}
	for _, suffix := range inClusterSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// checkAssertion checks one assertion against keys.
func checkAssertion(keys jose.JSONWebKeySet, cfg commonconfig.SandboxAdmissionConfig, token string, unchanged bool,
	workload *v1.Workload) (*identityClaims, error) {
	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.SignatureAlgorithm(cfg.Algorithm)})
	if err != nil {
		return nil, fmt.Errorf("token is not a signed JWT with algorithm %s", cfg.Algorithm)
	}
	header := tok.Headers[0]
	if typ, _ := header.ExtraHeaders[jose.HeaderType].(string); typ != cfg.TokenType {
		return nil, fmt.Errorf("token type is not %s", cfg.TokenType)
	}
	if header.KeyID != "" && len(keys.Key(header.KeyID)) == 0 {
		return nil, errUnknownKID
	}
	candidates := keys.Keys
	if header.KeyID != "" {
		candidates = keys.Key(header.KeyID)
	}
	var claims identityClaims
	verified := false
	for _, key := range candidates {
		claims = identityClaims{}
		if tok.Claims(key, &claims) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return nil, fmt.Errorf("signature does not verify")
	}
	if claims.Expiry == nil {
		return nil, fmt.Errorf("exp is missing")
	}
	now := time.Now()
	if unchanged {
		now = claims.Expiry.Time().Add(-time.Second)
	}
	// iat is not part of the check, so a small clock difference does not refuse a fresh token.
	claims.IssuedAt = nil
	expected := jwt.Expected{Issuer: cfg.Issuer, AnyAudience: []string{cfg.Audience}, Time: now}
	if err = claims.ValidateWithLeeway(expected, 0); err != nil {
		return nil, fmt.Errorf("claims are not valid: %v", err)
	}
	if claims.Subject == "" || claims.Subject != v1.GetUserId(workload) {
		return nil, fmt.Errorf("sub does not match label %s", v1.UserIdLabel)
	}
	if claims.Act.Sub != cfg.Actor {
		return nil, fmt.Errorf("act.sub is not the sandbox control plane")
	}
	if err = checkKeyScope(claims.KeyScope); err != nil {
		return nil, err
	}
	gpus, err := workloadGpuCount(workload)
	if err != nil {
		return nil, err
	}
	if !hasMatchingDetail(claims.AuthorizationDetails, cfg, workload, gpus) {
		return nil, fmt.Errorf("no authorization detail of type %s matches the workload", cfg.DetailType)
	}
	return &claims, nil
}

// checkKeyScope accepts an absent key_scope claim, and a string whose space-separated scopes include sandboxKeyScope.
func checkKeyScope(claim json.RawMessage) error {
	if claim == nil {
		return nil
	}
	var scopes *string
	if err := json.Unmarshal(claim, &scopes); err != nil || scopes == nil {
		return fmt.Errorf("key_scope is not a string")
	}
	if !slices.Contains(strings.Split(*scopes, " "), sandboxKeyScope) {
		return fmt.Errorf("key_scope does not include %s", sandboxKeyScope)
	}
	return nil
}

// hasMatchingDetail reports whether one authorization detail of the configured type names this Workload.
func hasMatchingDetail(details []map[string]any, cfg commonconfig.SandboxAdmissionConfig, workload *v1.Workload, gpus float64) bool {
	for _, d := range details {
		got, ok := d["gpus"].(float64)
		if d["type"] == cfg.DetailType && d["workspace"] == workload.Spec.Workspace &&
			d["kind"] == workload.SpecKind() && (cfg.Kind == "" || d["kind"] == cfg.Kind) &&
			d["name"] == workload.Name && ok && got == gpus {
			return true
		}
	}
	return false
}

// jwksHTTPClient returns the shared client, or one that also trusts caFile.
func jwksHTTPClient(caFile string) (*http.Client, error) {
	if strings.TrimSpace(caFile) == "" {
		return jwksClient, nil
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("identity jwks ca: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("identity jwks ca is not readable")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("identity jwks transport is not available")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	return &http.Client{Timeout: jwksClient.Timeout, Transport: transport, CheckRedirect: jwksClient.CheckRedirect}, nil
}

// workloadGpuCount sums the gpu count times the replica over the Workload resources; an unset replica counts as one.
func workloadGpuCount(workload *v1.Workload) (float64, error) {
	total := 0.0
	for _, r := range workload.Spec.Resources {
		if r.GPU == "" {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(r.GPU), 64)
		if err != nil {
			return 0, fmt.Errorf("workload gpu %q is not a number", r.GPU)
		}
		replica := r.Replica
		if replica == 0 {
			replica = 1
		}
		total += n * float64(replica)
	}
	return total, nil
}

// checkWorkspaceAccess asks the API server whether the asserted user, with the asserted groups and teams, may
// use the workspace. A team is the group named v1.TeamGroupPrefix plus its id; an asserted group that carries
// that prefix is left out. A denial is a forbidden error; a failed review is an internal error the caller may retry.
func (v *WorkloadValidator) checkWorkspaceAccess(ctx context.Context, claims *identityClaims, workspace string) error {
	allowed, err := v.reviewWorkspaceVerb(ctx, claims, workspace, workspaceUseVerb)
	if err != nil {
		return commonerrors.NewInternalError(fmt.Sprintf(
			"workspace membership of user %q could not be checked, retry later: %v", claims.Subject, err))
	}
	if !allowed {
		return commonerrors.NewForbidden(fmt.Sprintf("user %q is not a member of workspace %q", claims.Subject, workspace))
	}
	return nil
}

// checkWorkspacePrivileged asks the API server whether the asserted user may create privileged workloads in
// the workspace, which its important users, managers and system administrators may. A denial is a forbidden
// error; a failed review is an internal error the caller may retry.
func (v *WorkloadValidator) checkWorkspacePrivileged(ctx context.Context, claims *identityClaims, workspace string) error {
	allowed, err := v.reviewWorkspaceVerb(ctx, claims, workspace, workspacePrivilegedVerb)
	if err != nil {
		return commonerrors.NewInternalError(fmt.Sprintf(
			"privileged grant of user %q could not be checked, retry later: %v", claims.Subject, err))
	}
	if !allowed {
		return commonerrors.NewForbidden(fmt.Sprintf(
			"user %q may not create privileged workloads in workspace %q", claims.Subject, workspace))
	}
	return nil
}

// reviewWorkspaceVerb runs a SubjectAccessReview of verb on the workspace for the asserted user, groups and
// teams, and reports whether it is allowed.
func (v *WorkloadValidator) reviewWorkspaceVerb(ctx context.Context, claims *identityClaims, workspace, verb string) (bool, error) {
	prefix := commonconfig.GetRBACSubjectPrefix()
	groups := make([]string, 0, len(claims.Groups)+len(claims.Teams))
	for _, g := range claims.Groups {
		if !strings.HasPrefix(g, v1.TeamGroupPrefix) {
			groups = append(groups, prefix+g)
		}
	}
	for _, t := range claims.Teams {
		if t != "" {
			groups = append(groups, prefix+v1.TeamGroupPrefix+t)
		}
	}
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   prefix + claims.Subject,
			Groups: groups,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:    v1.SchemeGroupVersion.Group,
				Resource: workspaceResource,
				Name:     workspace,
				Verb:     verb,
			},
		},
	}
	if err := v.Client.Create(ctx, review); err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}
