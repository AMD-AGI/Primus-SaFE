/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

const (
	opsExecDefaultTimeout = 30
	opsExecMaxTimeout     = 60
	opsExecOutputLimit    = 64 * 1024
	opsExecMaxCommandLen  = 512
	opsExecSSHUserKey     = "username"
	opsExecSSHPassKey     = "password"
	opsExecSSHKeyKey      = "authorize"
	opsExecSSHRoot        = "root"
)

// opsExecKind selects which allowlist a command is checked against.
type opsExecKind int

const (
	opsExecOnMaster opsExecKind = iota
	opsExecOnNode
)

// Shell metacharacters that would let a command escape the allowlist into a shell pipeline.
const opsExecShellMeta = ";|&`$()<>\n\r\\"

// nodeOpsExecExact is the exact host commands allowed on a managed worker (or master as host).
var nodeOpsExecExact = map[string]struct{}{
	"uname -a":                    {},
	"uptime":                      {},
	"hostname":                    {},
	"date -u":                     {},
	"cat /etc/os-release":         {},
	"df -h":                       {},
	"free -h":                     {},
	"ip -br link":                 {},
	"ip -br addr":                 {},
	"dmesg -T":                    {},
	"systemctl is-system-running": {},
	"nvidia-smi -L":               {},
	"rocm-smi":                    {},
	"crictl ps":                   {},
	"crictl ps -a":                {},
}

// nodeOpsExecPrefixes allows parameterized read-only log commands on a managed node.
var nodeOpsExecPrefixes = []string{
	"journalctl ",
	"dmesg ",
	"crictl logs ",
}

// Forbidden fragments inside an otherwise prefix-matched node log command.
var nodeOpsExecDeniedTokens = []string{
	" --vacuum", " --rotate", " --flush", " --sync",
	" -f ", " --follow", // follow streams until timeout; prefer a bounded -n / --since
	" --user-unit=", // keep to host/system journals for ops diagnosis
}

// masterOpsExecExact is the short fixed list for data-plane master diagnosis.
var masterOpsExecExact = map[string]struct{}{
	"kubectl version --client=false":                       {},
	"kubectl get nodes -o wide":                            {},
	"kubectl get nodes":                                    {},
	"kubectl get pods -A -o wide":                          {},
	"kubectl get pods -A":                                  {},
	"kubectl get events -A --sort-by=.lastTimestamp":       {},
	"kubectl get nodeclasses.autopilot.amd.com -A":         {},
	"kubectl get nodeclasses.autopilot.amd.com -A -o wide": {},
	"kubectl get gpupools.autopilot.amd.com -A":            {},
	"kubectl api-resources --api-group=autopilot.amd.com":  {},
	"kubectl -n autopilot get deploy,pods,svc":             {},
	"kubectl -n autopilot get deploy,pods":                 {},
	"kubectl -n autopilot get pods -o wide":                {},
	"autopilot version": {},
	"autopilot status":  {},
}

// masterKubectlVerbs are the only kubectl verbs ops-exec may run on a master.
var masterKubectlVerbs = map[string]struct{}{
	"get": {}, "describe": {}, "logs": {}, "top": {}, "explain": {},
	"api-resources": {}, "api-versions": {}, "version": {}, "cluster-info": {},
}

// Forbidden token fragments inside an otherwise accepted kubectl command.
var masterOpsExecDeniedTokens = []string{
	" apply", " create", " delete", " edit", " patch", " replace", " scale",
	" rollout", " cordon", " uncordon", " drain", " taint", " label ", " annotate ",
	" exec", " attach", " cp ", " run ", " auth can-i",
	"--kubeconfig", "--token", "--as=", "--as-group",
	" -f ", " --follow", // prefer --tail / --since for bounded log reads
}

// kubectlGlobalFlagsTakingValue are kubectl flags that may appear before the verb and consume the next token.
var kubectlGlobalFlagsTakingValue = map[string]struct{}{
	"-n": {}, "--namespace": {}, "-l": {}, "--selector": {},
	"-o": {}, "--output": {}, "--context": {}, "--cluster": {}, "--user": {},
	"--request-timeout": {}, "--v": {},
}

// opsExecRunner runs one command through SSH. Tests replace it.
var opsExecRunner = runOpsExecSSH

// opsAgentCallerAllowed reports whether the request is from a configured operations-agent client.
// Only VerifiedActorClient (Identity.ActorClient) counts: never ActorClientId (may be a subject)
// and never UserId (an ordinary user's id_claim must not unlock root SSH).
func opsAgentCallerAllowed(c *gin.Context) bool {
	allowed := commonconfig.GetOpsAgentClientIds()
	if len(allowed) == 0 {
		return false
	}
	id := strings.TrimSpace(c.GetString(common.VerifiedActorClient))
	if id == "" {
		return false
	}
	for _, allowedID := range allowed {
		if id == allowedID {
			return true
		}
	}
	return false
}

func opsAgentCallerID(c *gin.Context) string {
	return strings.TrimSpace(c.GetString(common.VerifiedActorClient))
}

// opsExecCommandSummary is safe for logs and audit: the binary name and arg count only.
// Full argv can carry --token / passwords and must not be stored. Leading KEY=value
// assignments (shell env form) are skipped so a credential never becomes the "binary".
func opsExecCommandSummary(command string) string {
	fields := strings.Fields(command)
	i := 0
	for i < len(fields) {
		f := fields[i]
		eq := strings.IndexByte(f, '=')
		if eq <= 0 || strings.ContainsAny(f[:eq], "/.-") {
			break
		}
		i++
	}
	fields = fields[i:]
	if len(fields) == 0 {
		return ""
	}
	if len(fields) == 1 {
		return fields[0]
	}
	return fmt.Sprintf("%s (+%d args)", fields[0], len(fields)-1)
}

// parseOpsExecRequest binds and validates timeout; command allowlist is checked by kind.
func parseOpsExecRequest(c *gin.Context, kind opsExecKind) (command string, timeout int, err error) {
	req := &view.OpsExecRequest{}
	if err = c.ShouldBindJSON(req); err != nil {
		return "", 0, commonerrors.NewBadRequest(err.Error())
	}
	command = strings.TrimSpace(req.Command)
	if err = validateOpsExecCommand(command, kind); err != nil {
		return "", 0, err
	}
	timeout = req.TimeoutSeconds
	if timeout <= 0 {
		timeout = opsExecDefaultTimeout
	}
	if timeout > opsExecMaxTimeout {
		timeout = opsExecMaxTimeout
	}
	return command, timeout, nil
}

// validateOpsExecCommand enforces the short allowlist for the target kind.
func validateOpsExecCommand(command string, kind opsExecKind) error {
	if command == "" {
		return commonerrors.NewBadRequest("command is required")
	}
	if len(command) > opsExecMaxCommandLen {
		return commonerrors.NewBadRequest("command is too long")
	}
	if strings.ContainsAny(command, opsExecShellMeta) {
		return commonerrors.NewBadRequest("command must not contain shell metacharacters")
	}
	for _, r := range command {
		if unicode.IsControl(r) {
			return commonerrors.NewBadRequest("command must not contain control characters")
		}
	}
	switch kind {
	case opsExecOnNode:
		if _, ok := nodeOpsExecExact[command]; ok {
			return nil
		}
		for _, p := range nodeOpsExecPrefixes {
			if strings.HasPrefix(command, p) {
				if err := denyOpsExecTokens(command, nodeOpsExecDeniedTokens, "command uses a disallowed journal/log flag"); err != nil {
					return err
				}
				return nil
			}
		}
		return commonerrors.NewBadRequest("command is not on the node read-only allowlist")
	case opsExecOnMaster:
		if _, ok := masterOpsExecExact[command]; ok {
			return nil
		}
		if strings.HasPrefix(command, "kubectl ") {
			if !kubectlReadOnlyVerb(command) {
				return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
			}
			if err := denyOpsExecTokens(command, masterOpsExecDeniedTokens, "command uses a disallowed kubectl verb or flag"); err != nil {
				return err
			}
			return nil
		}
		return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
	default:
		return commonerrors.NewBadRequest("unknown ops-exec target")
	}
}

// kubectlReadOnlyVerb reports whether a kubectl command's first verb is an allowed read-only one.
// Global flags such as -n/--namespace may appear before the verb (kubectl -n autopilot logs ...).
func kubectlReadOnlyVerb(command string) bool {
	fields := strings.Fields(command)
	if len(fields) < 2 || fields[0] != "kubectl" {
		return false
	}
	for i := 1; i < len(fields); i++ {
		f := fields[i]
		if _, ok := masterKubectlVerbs[f]; ok {
			return true
		}
		if strings.HasPrefix(f, "-") {
			name, _, hasEq := strings.Cut(f, "=")
			if hasEq {
				continue
			}
			if _, takes := kubectlGlobalFlagsTakingValue[name]; takes {
				i++ // skip the value token
			}
			continue
		}
		return false
	}
	return false
}

// denyOpsExecTokens refuses a command when a denied fragment appears (padded so edge tokens match).
func denyOpsExecTokens(command string, denied []string, message string) error {
	lower := " " + strings.ToLower(command) + " "
	for _, d := range denied {
		if strings.Contains(lower, d) {
			return commonerrors.NewBadRequest(message)
		}
	}
	return nil
}

// resolveClusterMaster picks the first control-plane node of a cluster that has an SSH address.
func (h *Handler) resolveClusterMaster(ctx context.Context, cluster *v1.Cluster) (*v1.Node, error) {
	if cluster == nil {
		return nil, commonerrors.NewBadRequest("cluster is required")
	}
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		return nil, commonerrors.NewBadRequest("the cluster has no control-plane nodes to jump through")
	}
	var lastErr error
	for _, name := range cluster.Spec.ControlPlane.Nodes {
		node, err := h.getAdminNode(ctx, name)
		if err != nil {
			lastErr = err
			continue
		}
		if node.DeclaresExternalLifecycle() {
			continue
		}
		if node.Spec.PrivateIP == "" || node.Spec.Port == nil {
			lastErr = commonerrors.NewBadRequest(fmt.Sprintf("control-plane node %s has no SSH address", name))
			continue
		}
		if node.Spec.SSHSecret == nil && cluster.Spec.ControlPlane.SSHSecret == nil {
			lastErr = commonerrors.NewBadRequest(fmt.Sprintf("control-plane node %s has no SSH secret", name))
			continue
		}
		return node, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, commonerrors.NewBadRequest("no reachable control-plane node for SSH")
}

// opsExecSecretRef prefers the node secret, then the cluster control-plane secret.
func opsExecSecretRef(node *v1.Node, cluster *v1.Cluster) *corev1.ObjectReference {
	if node != nil && node.Spec.SSHSecret != nil {
		return node.Spec.SSHSecret
	}
	if cluster != nil {
		return cluster.Spec.ControlPlane.SSHSecret
	}
	return nil
}

// opsExecSessionClient is the SSH surface runOpsExecSSH needs (direct or jump-held).
type opsExecSessionClient interface {
	NewSession() (*ssh.Session, error)
	Close() error
}

// runOpsExecSSH dials target, optionally through jump, and runs the allowlisted command.
func runOpsExecSSH(ctx context.Context, cli client.Client, jump, target *v1.Node, cluster *v1.Cluster, command string) (*view.OpsExecResponse, error) {
	client, err := opsExecDial(ctx, cli, jump, target, cluster)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &limitedWriter{buf: &stdout, limit: opsExecOutputLimit}
	session.Stderr = &limitedWriter{buf: &stderr, limit: opsExecOutputLimit}

	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()
	select {
	case <-ctx.Done():
		// Closing the channel alone does not always stop a non-TTY remote process.
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		_ = client.Close()
		return nil, ctx.Err()
	case err := <-done:
		resp := &view.OpsExecResponse{
			Stdout:    stdout.String(),
			Stderr:    stderr.String(),
			Truncated: stdout.Len() >= opsExecOutputLimit || stderr.Len() >= opsExecOutputLimit,
			Target:    target.Name,
		}
		if err == nil {
			return resp, nil
		}
		if ee, ok := err.(*ssh.ExitError); ok {
			resp.ExitCode = ee.ExitStatus()
			return resp, nil
		}
		return nil, err
	}
}

// opsExecDial opens SSH to target. When jump is set and is not the same host, it tunnels through jump.
// Dial and handshake observe ctx so a stuck TCP or SSH handshake cannot outlive the request timeout.
func opsExecDial(ctx context.Context, cli client.Client, jump, target *v1.Node, cluster *v1.Cluster) (opsExecSessionClient, error) {
	if target == nil {
		return nil, fmt.Errorf("target node is required")
	}
	targetCfg, targetAddr, err := opsExecSSHConfig(ctx, cli, opsExecSecretRef(target, cluster), target.Spec.PrivateIP, target.Spec.Port)
	if err != nil {
		return nil, err
	}

	if jump == nil || sameOpsExecHost(jump, target) {
		return opsExecSSHDialContext(ctx, targetAddr, targetCfg)
	}

	jumpCfg, jumpAddr, err := opsExecSSHConfig(ctx, cli, opsExecSecretRef(jump, cluster), jump.Spec.PrivateIP, jump.Spec.Port)
	if err != nil {
		return nil, err
	}
	jumpClient, err := opsExecSSHDialContext(ctx, jumpAddr, jumpCfg)
	if err != nil {
		return nil, fmt.Errorf("dial jump %s: %w", jumpAddr, err)
	}

	type dialResult struct {
		conn net.Conn
		err  error
	}
	ch := make(chan dialResult, 1)
	go func() {
		conn, err := jumpClient.Dial("tcp", targetAddr)
		ch <- dialResult{conn, err}
	}()
	var conn net.Conn
	select {
	case <-ctx.Done():
		_ = jumpClient.Close()
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			_ = jumpClient.Close()
			return nil, fmt.Errorf("dial %s via jump %s: %w", targetAddr, jump.Name, r.err)
		}
		conn = r.conn
	}
	ncc, chans, reqs, err := opsExecNewClientConn(ctx, conn, targetAddr, targetCfg)
	if err != nil {
		_ = conn.Close()
		_ = jumpClient.Close()
		return nil, err
	}
	// Keep the jump client open for the life of the target client by wrapping Close.
	return &jumpHeldClient{Client: ssh.NewClient(ncc, chans, reqs), jump: jumpClient}, nil
}

// opsExecSSHDialContext dials TCP under ctx and completes the SSH handshake under the same deadline.
func opsExecSSHDialContext(ctx context.Context, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	ncc, chans, reqs, err := opsExecNewClientConn(ctx, raw, addr, cfg)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return ssh.NewClient(ncc, chans, reqs), nil
}

// opsExecNewClientConn runs ssh.NewClientConn and aborts when ctx is done.
func opsExecNewClientConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	type result struct {
		ncc   ssh.Conn
		chans <-chan ssh.NewChannel
		reqs  <-chan *ssh.Request
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		ncc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
		ch <- result{ncc, chans, reqs, err}
	}()
	select {
	case <-ctx.Done():
		_ = conn.Close()
		return nil, nil, nil, ctx.Err()
	case r := <-ch:
		return r.ncc, r.chans, r.reqs, r.err
	}
}

type jumpHeldClient struct {
	*ssh.Client
	jump *ssh.Client
}

func (c *jumpHeldClient) Close() error {
	err := c.Client.Close()
	_ = c.jump.Close()
	return err
}

func sameOpsExecHost(a, b *v1.Node) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Name == b.Name {
		return true
	}
	return a.Spec.PrivateIP != "" && a.Spec.PrivateIP == b.Spec.PrivateIP
}

func opsExecSSHConfig(ctx context.Context, cli client.Client, secretRef *corev1.ObjectReference, ip string, port *int32) (*ssh.ClientConfig, string, error) {
	if secretRef == nil {
		return nil, "", fmt.Errorf("ssh secret is missing")
	}
	if ip == "" || port == nil {
		return nil, "", fmt.Errorf("ssh address is incomplete")
	}
	secret := &corev1.Secret{}
	if err := cli.Get(ctx, apitypes.NamespacedName{
		Name: secretRef.Name, Namespace: secretRef.Namespace,
	}, secret); err != nil {
		return nil, "", err
	}
	username := opsExecSSHRoot
	if data, ok := secret.Data[opsExecSSHUserKey]; ok && len(data) > 0 {
		username = string(data)
	}
	// Host keys are not provisioned on Node today; same as resource-manager SSH helpers.
	// A known_hosts / fingerprint field on the node is a follow-up.
	cfg := &ssh.ClientConfig{
		User:            username,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	if key, ok := secret.Data[opsExecSSHKeyKey]; ok && len(key) > 0 {
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, "", err
		}
		cfg.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	} else if password, ok := secret.Data[opsExecSSHPassKey]; ok && len(password) > 0 {
		cfg.Auth = []ssh.AuthMethod{ssh.Password(string(password))}
	} else {
		return nil, "", fmt.Errorf("ssh secret has neither a private key nor a password")
	}
	addr := net.JoinHostPort(ip, fmt.Sprintf("%d", *port))
	return cfg, addr, nil
}

// limitedWriter stops after limit bytes so a command cannot flood the apiserver.
type limitedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	remain := w.limit - w.buf.Len()
	if remain <= 0 {
		return len(p), nil
	}
	if len(p) > remain {
		_, _ = w.buf.Write(p[:remain])
		return len(p), nil
	}
	return w.buf.Write(p)
}
