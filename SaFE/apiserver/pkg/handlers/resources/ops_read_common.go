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
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

const (
	opsReadDefaultTimeout = 30
	opsReadMaxTimeout     = 60
	opsReadOutputLimit    = 64 * 1024
	opsReadMaxCommandLen  = 512
	opsReadSSHUserKey     = "username"
	opsReadSSHPassKey     = "password"
	opsReadSSHKeyKey      = "authorize"
	opsReadSSHRoot        = "root"
)

// opsReadKind selects which allowlist a command is checked against.
type opsReadKind int

const (
	opsReadOnMaster opsReadKind = iota
	opsReadOnNode
)

// nodeOpsReadExact is the exact host commands allowed on a managed worker (or master as host).
var nodeOpsReadExact = map[string]struct{}{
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

// masterOpsReadExact is the short fixed list for data-plane master diagnosis.
var masterOpsReadExact = map[string]struct{}{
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
	"autopilot version":                                    {},
	"autopilot status":                                     {},
}

// masterKubectlVerbs are the only kubectl verbs ops-read may run on a master.
var masterKubectlVerbs = map[string]struct{}{
	"get": {}, "describe": {}, "logs": {}, "top": {}, "explain": {},
	"api-resources": {}, "api-versions": {}, "version": {},
}

// kubectlGlobalFlagsTakingValue are the only global flags allowed before the verb; each consumes a value.
var kubectlGlobalFlagsTakingValue = map[string]struct{}{
	"-n": {}, "--namespace": {}, "-l": {}, "--selector": {},
	"-o": {}, "--output": {}, "--request-timeout": {},
}

// kubectlGlobalFlagsBare are boolean global flags allowed before the verb.
var kubectlGlobalFlagsBare = map[string]struct{}{
	"-A": {}, "--all-namespaces": {},
}

// kubectlOutputFormats are the only -o/--output values ops-read may request. yaml and json, like
// the request log of -v, print whole objects with the values of their environment variables.
var kubectlOutputFormats = map[string]struct{}{
	"wide": {}, "name": {},
}

// kubectlResourcesAllowed are the only resource types get/describe may name, spelled as here. The
// admin kubeconfig reads every type, and several of them hold credentials.
var kubectlResourcesAllowed = map[string]struct{}{
	"nodes": {}, "node": {}, "no": {},
	"pods": {}, "pod": {}, "po": {},
	"events": {}, "event": {}, "ev": {},
	"services": {}, "service": {}, "svc": {},
	"deployments": {}, "deployment": {}, "deploy": {},
	"daemonsets": {}, "daemonset": {}, "ds": {},
	"nodeclasses.autopilot.amd.com": {}, "gpupools.autopilot.amd.com": {},
}

// journalctlFlagsTakingValue / journalctlFlagsBare are the only flags allowed after journalctl.
var journalctlFlagsTakingValue = map[string]struct{}{
	"-n": {}, "--lines": {}, "-u": {}, "--unit": {}, "--since": {}, "--until": {},
	"-b": {}, "--boot": {}, "-p": {}, "--priority": {}, "-t": {}, "--identifier": {},
	"-o": {}, "--output": {}, "--grep": {},
}
var journalctlFlagsBare = map[string]struct{}{
	"--no-pager": {}, "-k": {}, "--dmesg": {}, "-r": {}, "--reverse": {},
}

// dmesgFlagsTakingValue / dmesgFlagsBare are the only flags allowed after dmesg.
var dmesgFlagsTakingValue = map[string]struct{}{
	"--level": {}, "-l": {}, "--facility": {}, "--color": {},
}
var dmesgFlagsBare = map[string]struct{}{
	"-T": {}, "--ctime": {}, "-H": {}, "--human": {}, "-x": {}, "--decode": {}, "-k": {},
}

// crictlLogsFlagsTakingValue are the only flags allowed after crictl logs <id>.
var crictlLogsFlagsTakingValue = map[string]struct{}{
	"--tail": {}, "--since": {},
}
var crictlLogsFlagsBare = map[string]struct{}{
	"--timestamps": {},
}

// opsReadRunner runs one command through SSH. Tests replace it.
var opsReadRunner = runOpsReadSSH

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

// authorizeOpsRead admits the operations agent only while it acts for a system administrator: the
// commands run with the administrator's rights of the host, whoever asked the agent.
func (h *Handler) authorizeOpsRead(c *gin.Context) error {
	if !opsAgentCallerAllowed(c) {
		return commonerrors.NewForbidden("only a trusted operations agent client may run ops-read commands")
	}
	userId := c.GetString(common.UserId)
	if userId == "" {
		return commonerrors.NewForbidden("ops-read needs a user the operations agent acts for")
	}
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  userId,
	}, false)
}

func opsAgentCallerID(c *gin.Context) string {
	return strings.TrimSpace(c.GetString(common.VerifiedActorClient))
}

// opsReadCommandSummary is safe for logs and audit: the binary name and arg count only.
// Full argv can carry --token / passwords and must not be stored. Leading KEY=value
// assignments (shell env form) are skipped so a credential never becomes the "binary".
func opsReadCommandSummary(command string) string {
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

// parseOpsReadRequest binds and validates timeout; command allowlist is checked by kind.
func parseOpsReadRequest(c *gin.Context, kind opsReadKind) (command string, timeout int, err error) {
	req := &view.OpsReadRequest{}
	if err = c.ShouldBindJSON(req); err != nil {
		return "", 0, commonerrors.NewBadRequest(err.Error())
	}
	command = strings.TrimSpace(req.Command)
	if err = validateOpsReadCommand(command, kind); err != nil {
		return "", 0, err
	}
	timeout = req.TimeoutSeconds
	if timeout <= 0 {
		timeout = opsReadDefaultTimeout
	}
	if timeout > opsReadMaxTimeout {
		timeout = opsReadMaxTimeout
	}
	return command, timeout, nil
}

// validateOpsReadCommand enforces the short allowlist for the target kind.
func validateOpsReadCommand(command string, kind opsReadKind) error {
	if command == "" {
		return commonerrors.NewBadRequest("command is required")
	}
	if len(command) > opsReadMaxCommandLen {
		return commonerrors.NewBadRequest("command is too long")
	}
	if err := opsReadCharsetOK(command); err != nil {
		return err
	}
	switch kind {
	case opsReadOnNode:
		if _, ok := nodeOpsReadExact[command]; ok {
			return nil
		}
		fields := strings.Fields(command)
		if len(fields) == 0 {
			return commonerrors.NewBadRequest("command is not on the node read-only allowlist")
		}
		switch fields[0] {
		case "journalctl":
			return validateFlagAllowlist(fields[1:], journalctlFlagsTakingValue, journalctlFlagsBare, false)
		case "dmesg":
			return validateFlagAllowlist(fields[1:], dmesgFlagsTakingValue, dmesgFlagsBare, false)
		case "crictl":
			return validateCrictlLogs(fields)
		default:
			return commonerrors.NewBadRequest("command is not on the node read-only allowlist")
		}
	case opsReadOnMaster:
		if _, ok := masterOpsReadExact[command]; ok {
			return nil
		}
		if strings.HasPrefix(command, "kubectl ") {
			return validateKubectlOpsRead(command)
		}
		return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
	default:
		return commonerrors.NewBadRequest("unknown ops-read target")
	}
}

// opsReadCharsetOK refuses shell metacharacters, quotes, globs, and anything outside a
// conservative token set so the remote login shell cannot rewrite the allowlisted argv.
func opsReadCharsetOK(command string) error {
	for _, r := range command {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			continue
		}
		switch r {
		case ' ', '-', '_', '.', '/', ':', '=', ',', '+', '@', '%':
			continue
		default:
			if unicode.IsControl(r) {
				return commonerrors.NewBadRequest("command must not contain control characters")
			}
			return commonerrors.NewBadRequest("command must not contain shell metacharacters")
		}
	}
	return nil
}

// validateFlagAllowlist accepts only known flags (and optional values). When allowPositional
// is false, every non-flag token is refused.
func validateFlagAllowlist(args []string, takingValue, bare map[string]struct{}, allowPositional bool) error {
	for i := 0; i < len(args); i++ {
		f := args[i]
		if !strings.HasPrefix(f, "-") {
			if allowPositional {
				continue
			}
			return commonerrors.NewBadRequest("command uses a disallowed argument")
		}
		name, val, hasEq := strings.Cut(f, "=")
		if _, ok := bare[name]; ok {
			if hasEq {
				return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
			}
			continue
		}
		if _, ok := takingValue[name]; !ok {
			return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
		}
		if hasEq {
			if strings.TrimSpace(val) == "" {
				return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
			}
			continue
		}
		i++
		if i >= len(args) || strings.HasPrefix(args[i], "-") {
			return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
		}
	}
	return nil
}

// validateCrictlLogs allows only: crictl logs <id> [allowed flags].
func validateCrictlLogs(fields []string) error {
	if len(fields) < 3 || fields[1] != "logs" {
		return commonerrors.NewBadRequest("command is not on the node read-only allowlist")
	}
	if strings.HasPrefix(fields[2], "-") {
		return commonerrors.NewBadRequest("command is not on the node read-only allowlist")
	}
	return validateFlagAllowlist(fields[3:], crictlLogsFlagsTakingValue, crictlLogsFlagsBare, false)
}

// validateKubectlOpsRead accepts read-only kubectl with an explicit flag allowlist.
// Unknown flags before the verb are refused (they must not swallow the verb as a value).
func validateKubectlOpsRead(command string) error {
	fields := strings.Fields(command)
	if len(fields) < 2 || fields[0] != "kubectl" {
		return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
	}
	i := 1
	for i < len(fields) {
		f := fields[i]
		if _, ok := masterKubectlVerbs[f]; ok {
			break
		}
		if !strings.HasPrefix(f, "-") {
			return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
		}
		name, val, hasEq := strings.Cut(f, "=")
		if _, ok := kubectlGlobalFlagsBare[name]; ok {
			if hasEq {
				return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
			}
			i++
			continue
		}
		if _, ok := kubectlGlobalFlagsTakingValue[name]; !ok {
			return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
		}
		var out string
		if hasEq {
			out = val
		} else {
			i++
			if i >= len(fields) || strings.HasPrefix(fields[i], "-") {
				return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
			}
			out = fields[i]
		}
		if name == "-o" || name == "--output" {
			if err := kubectlOutputOK(out); err != nil {
				return err
			}
		}
		i++
	}
	if i >= len(fields) {
		return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
	}
	verb := fields[i]
	rest := fields[i+1:]
	switch verb {
	case "get", "describe":
		return validateKubectlGetDescribe(rest)
	case "logs":
		return validateKubectlLogs(rest)
	case "top", "explain", "api-resources", "api-versions", "version":
		return validateKubectlSimpleRead(rest)
	default:
		return commonerrors.NewBadRequest("command is not on the master read-only allowlist")
	}
}

func kubectlOutputOK(v string) error {
	if _, ok := kubectlOutputFormats[v]; ok {
		return nil
	}
	return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
}

func validateKubectlGetDescribe(args []string) error {
	var words []string
	for i := 0; i < len(args); i++ {
		f := args[i]
		if strings.HasPrefix(f, "-") {
			name, val, hasEq := strings.Cut(f, "=")
			switch name {
			case "-n", "--namespace", "-l", "--selector", "--sort-by", "--field-selector",
				"--request-timeout", "--api-group":
				if !hasEq {
					i++
					if i >= len(args) || strings.HasPrefix(args[i], "-") {
						return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
					}
				}
			case "-o", "--output":
				out := val
				if !hasEq {
					i++
					if i >= len(args) || strings.HasPrefix(args[i], "-") {
						return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
					}
					out = args[i]
				}
				if err := kubectlOutputOK(out); err != nil {
					return err
				}
			case "-A", "--all-namespaces", "-w", "--watch", "--show-labels", "--ignore-not-found":
				if hasEq {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
				if name == "-w" || name == "--watch" {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
			default:
				return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
			}
			continue
		}
		words = append(words, f)
	}
	return kubectlResourcesOK(words)
}

// kubectlResourcesOK checks every resource type that the arguments of get/describe name. They are
// either TYPE[,TYPE...] [NAME...], or TYPE/NAME in every word.
func kubectlResourcesOK(words []string) error {
	refused := commonerrors.NewBadRequest("command names a resource that is not on the kubectl read-only allowlist")
	if len(words) == 0 {
		return refused
	}
	types := strings.Split(words[0], ",")
	names := words[1:]
	if strings.Contains(words[0], "/") {
		types, names = nil, nil
		for _, word := range words {
			resource, name, _ := strings.Cut(word, "/")
			if name == "" || strings.ContainsAny(name, "/,") {
				return refused
			}
			types = append(types, resource)
		}
	}
	for _, resource := range types {
		if _, ok := kubectlResourcesAllowed[resource]; !ok {
			return refused
		}
	}
	for _, name := range names {
		if strings.ContainsAny(name, "/,") {
			return refused
		}
	}
	return nil
}

// hideDescribedEnvironment leaves the environment variables of containers out of what kubectl
// describe printed: the lines below an "Environment:" header, which are indented deeper than it.
func hideDescribedEnvironment(command, output string) string {
	if !slices.Contains(strings.Fields(command), "describe") {
		return output
	}
	var kept []string
	header := -1
	for _, line := range strings.Split(output, "\n") {
		text := strings.TrimLeft(line, " \t")
		indent := len(line) - len(text)
		if header >= 0 && (text == "" || indent > header) {
			continue
		}
		header = -1
		if value, ok := strings.CutPrefix(text, "Environment:"); ok && strings.TrimSpace(value) != "<none>" {
			header = indent
			line = line[:indent] + "Environment:  <not shown>"
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func validateKubectlLogs(args []string) error {
	for i := 0; i < len(args); i++ {
		f := args[i]
		if !strings.HasPrefix(f, "-") {
			continue
		}
		name, _, hasEq := strings.Cut(f, "=")
		switch name {
		case "-n", "--namespace", "-c", "--container", "--tail", "--since", "--since-time",
			"--limit-bytes", "-l", "--selector", "--request-timeout":
			if !hasEq {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
			}
		case "--timestamps", "--prefix", "--all-containers", "-p", "--previous":
			if hasEq {
				return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
			}
		case "-f", "--follow":
			return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
		default:
			return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
		}
	}
	return nil
}

func validateKubectlSimpleRead(args []string) error {
	for i := 0; i < len(args); i++ {
		f := args[i]
		if !strings.HasPrefix(f, "-") {
			continue
		}
		name, val, hasEq := strings.Cut(f, "=")
		switch name {
		case "-n", "--namespace", "--api-group", "--request-timeout", "--client":
			if !hasEq {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
			}
		case "-o", "--output":
			out := val
			if !hasEq {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
				out = args[i]
			}
			if err := kubectlOutputOK(out); err != nil {
				return err
			}
		case "-A", "--all-namespaces", "--client=false", "--client=true":
			// --client=false is a single token when Fields keeps it; also allow bare forms above.
			if name == "-A" || name == "--all-namespaces" {
				if hasEq {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
			}
		default:
			// kubectl version --client=false arrives as one token "--client=false"
			if strings.HasPrefix(name, "--client") {
				continue
			}
			return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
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

// opsReadSecretRef prefers the node secret, then the cluster control-plane secret.
func opsReadSecretRef(node *v1.Node, cluster *v1.Cluster) *corev1.ObjectReference {
	if node != nil && node.Spec.SSHSecret != nil {
		return node.Spec.SSHSecret
	}
	if cluster != nil {
		return cluster.Spec.ControlPlane.SSHSecret
	}
	return nil
}

// opsReadSessionClient is the SSH surface runOpsReadSSH needs (direct or jump-held).
type opsReadSessionClient interface {
	NewSession() (*ssh.Session, error)
	Close() error
}

// runOpsReadSSH dials target, optionally through jump, and runs the allowlisted command.
func runOpsReadSSH(ctx context.Context, cli client.Client, jump, target *v1.Node, cluster *v1.Cluster, command string) (*view.OpsReadResponse, error) {
	client, err := opsReadDial(ctx, cli, jump, target, cluster)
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
	session.Stdout = &limitedWriter{buf: &stdout, limit: opsReadOutputLimit}
	session.Stderr = &limitedWriter{buf: &stderr, limit: opsReadOutputLimit}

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
		resp := &view.OpsReadResponse{
			Stdout:    stdout.String(),
			Stderr:    stderr.String(),
			Truncated: stdout.Len() >= opsReadOutputLimit || stderr.Len() >= opsReadOutputLimit,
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

// opsReadDial opens SSH to target. When jump is set and is not the same host, it tunnels through jump.
// Dial and handshake observe ctx so a stuck TCP or SSH handshake cannot outlive the request timeout.
func opsReadDial(ctx context.Context, cli client.Client, jump, target *v1.Node, cluster *v1.Cluster) (opsReadSessionClient, error) {
	if target == nil {
		return nil, fmt.Errorf("target node is required")
	}
	targetCfg, targetAddr, err := opsReadSSHConfig(ctx, cli, opsReadSecretRef(target, cluster), target.Spec.PrivateIP, target.Spec.Port)
	if err != nil {
		return nil, err
	}

	if jump == nil || sameOpsReadHost(jump, target) {
		return opsReadSSHDialContext(ctx, targetAddr, targetCfg)
	}

	jumpCfg, jumpAddr, err := opsReadSSHConfig(ctx, cli, opsReadSecretRef(jump, cluster), jump.Spec.PrivateIP, jump.Spec.Port)
	if err != nil {
		return nil, err
	}
	jumpClient, err := opsReadSSHDialContext(ctx, jumpAddr, jumpCfg)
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
	ncc, chans, reqs, err := opsReadNewClientConn(ctx, conn, targetAddr, targetCfg)
	if err != nil {
		_ = conn.Close()
		_ = jumpClient.Close()
		return nil, err
	}
	// Keep the jump client open for the life of the target client by wrapping Close.
	return &jumpHeldClient{Client: ssh.NewClient(ncc, chans, reqs), jump: jumpClient}, nil
}

// opsReadSSHDialContext dials TCP under ctx and completes the SSH handshake under the same deadline.
func opsReadSSHDialContext(ctx context.Context, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	ncc, chans, reqs, err := opsReadNewClientConn(ctx, raw, addr, cfg)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return ssh.NewClient(ncc, chans, reqs), nil
}

// opsReadNewClientConn runs ssh.NewClientConn and aborts when ctx is done.
func opsReadNewClientConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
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

func sameOpsReadHost(a, b *v1.Node) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Name == b.Name {
		return true
	}
	return a.Spec.PrivateIP != "" && a.Spec.PrivateIP == b.Spec.PrivateIP
}

func opsReadSSHConfig(ctx context.Context, cli client.Client, secretRef *corev1.ObjectReference, ip string, port *int32) (*ssh.ClientConfig, string, error) {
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
	username := opsReadSSHRoot
	if data, ok := secret.Data[opsReadSSHUserKey]; ok && len(data) > 0 {
		username = string(data)
	}
	// Host keys are not provisioned on Node today; same as resource-manager SSH helpers.
	// A known_hosts / fingerprint field on the node is a follow-up.
	cfg := &ssh.ClientConfig{
		User:            username,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	if key, ok := secret.Data[opsReadSSHKeyKey]; ok && len(key) > 0 {
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, "", err
		}
		cfg.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	} else if password, ok := secret.Data[opsReadSSHPassKey]; ok && len(password) > 0 {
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
