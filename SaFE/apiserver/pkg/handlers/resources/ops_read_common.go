/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	opsReadDefaultPort    = 22
	// How long one host may take to answer, and a stalled one to take the kill signal.
	opsReadConnectTimeout = 10 * time.Second
	opsReadKillGrace      = time.Second
	// The lines a log command returns when it names no number, and the most it may ask for.
	opsReadDefaultLines = 200
	opsReadMaxLines     = 500
	// The administrator's kubeconfig of a control-plane node, as the resource manager reads it.
	opsReadKubeConfig = "/etc/kubernetes/admin.conf"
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
	// The health of the Ceph storage, which a reboot of a node with storage daemons touches.
	"cephclusters": {}, "cephcluster": {}, "cephclusters.ceph.rook.io": {},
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

// opsAgentCallerAllowed reports whether the request is from a configured operations-agent client: the client calls
// itself, or a client in ops_agent.via_client_ids calls with a token exchanged from the one of that client.
// Only VerifiedActorClient (Identity.ActorClient) is trusted: never ActorClientId (may be a subject)
// and never UserId (an ordinary user's id_claim must not unlock root SSH). PriorActor only narrows a trusted
// via client to the requests of the operations agent.
func opsAgentCallerAllowed(c *gin.Context) bool {
	agents := commonconfig.GetOpsAgentClientIds()
	current := c.GetString(common.VerifiedActorClient)
	if current == "" {
		return false
	}
	if slices.Contains(agents, current) {
		return true
	}
	prior := c.GetString(common.PriorActor)
	return prior != "" && slices.Contains(commonconfig.GetOpsAgentViaClientIds(), current) && slices.Contains(agents, prior)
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

// opsAgentCallerID names the caller in the logs: the client, and the one it passes the request on for. The audit
// record of the request has the same user and token id.
func opsAgentCallerID(c *gin.Context) string {
	current := c.GetString(common.VerifiedActorClient)
	if prior := c.GetString(common.PriorActor); prior != "" {
		return prior + " via " + current
	}
	return current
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

// opsReadRemoteCommand is the command as the host runs it: with the rights it needs, whatever account
// the SSH secret names, with the kubeconfig of the platform, and with a limit for a log without one.
func opsReadRemoteCommand(command string) string {
	fields := strings.Fields(command)
	switch {
	case len(fields) == 0:
		return command
	case fields[0] == "kubectl":
		args := strings.Join(fields[1:], " ")
		if kubectlVerb(fields) == "logs" && !limitsLines(fields[1:], "--tail") {
			args += fmt.Sprintf(" --tail=%d", opsReadDefaultLines)
		}
		return fmt.Sprintf("sudo -n kubectl --kubeconfig=%s %s", opsReadKubeConfig, args)
	case fields[0] == "crictl" && len(fields) > 2 && fields[1] == "logs":
		// crictl takes its flags before the container only.
		id, flags := fields[2], fields[3:]
		if !limitsLines(flags, "--tail") {
			flags = append(flags, fmt.Sprintf("--tail=%d", opsReadDefaultLines))
		}
		return fmt.Sprintf("sudo -n crictl logs %s %s", strings.Join(flags, " "), id)
	case fields[0] == "journalctl" && !limitsLines(fields[1:], "-n", "--lines"):
		return fmt.Sprintf("sudo -n %s --lines=%d", command, opsReadDefaultLines)
	case fields[0] == "journalctl", fields[0] == "crictl", fields[0] == "dmesg":
		return "sudo -n " + command
	}
	return command
}

// limitsLines reports whether one of the flags is among the arguments.
func limitsLines(args []string, flags ...string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		name, _, _ := strings.Cut(arg, "=")
		return slices.Contains(flags, name)
	})
}

// opsReadLineFlags are the flags of the host log commands that limit the lines.
var opsReadLineFlags = map[string]struct{}{"--tail": {}, "--lines": {}, "-n": {}}

// opsReadLinesOK accepts a number of lines from 1 to the most a log command may ask for.
func opsReadLinesOK(value string) error {
	if n, err := strconv.Atoi(value); err != nil || n < 1 || n > opsReadMaxLines || value[0] == '+' {
		return commonerrors.NewBadRequest(fmt.Sprintf("a log command takes 1 to %d lines", opsReadMaxLines))
	}
	return nil
}

// kubectlVerb is the first verb of a kubectl command that passed the allowlist.
func kubectlVerb(fields []string) string {
	for i := 1; i < len(fields); i++ {
		name, _, hasEq := strings.Cut(fields[i], "=")
		if _, ok := kubectlGlobalFlagsTakingValue[name]; ok && !hasEq {
			i++
			continue
		}
		if !strings.HasPrefix(name, "-") {
			return name
		}
	}
	return ""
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
		if !hasEq {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") {
				return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
			}
			val = args[i]
		}
		if val == "" {
			return commonerrors.NewBadRequest("command uses a disallowed journal/log flag")
		}
		if _, ok := opsReadLineFlags[name]; ok {
			if err := opsReadLinesOK(val); err != nil {
				return err
			}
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

// hideCephClusterSpec leaves the Spec of a CephCluster out of what kubectl describe printed. It lists every disk of
// every storage node, and the Status with the health and its reasons comes after it.
func hideCephClusterSpec(command, output string) string {
	if !slices.Contains(strings.Fields(command), "describe") {
		return output
	}
	var kept []string
	ceph, hidden := false, false
	for _, line := range strings.Split(output, "\n") {
		if hidden && (line == "" || line[0] == ' ') {
			continue
		}
		hidden = false
		if kind, ok := strings.CutPrefix(line, "Kind:"); ok {
			ceph = strings.TrimSpace(kind) == "CephCluster"
		}
		if ceph && strings.HasPrefix(line, "Spec:") {
			hidden = true
			line = "Spec:  <not shown>"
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
		name, val, hasEq := strings.Cut(f, "=")
		switch name {
		case "-n", "--namespace", "-c", "--container", "--tail", "--since", "--since-time",
			"--limit-bytes", "-l", "--selector", "--request-timeout":
			if !hasEq {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
				}
				val = args[i]
			}
			if name == "--tail" {
				if err := opsReadLinesOK(val); err != nil {
					return err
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
		if f == "--client" || f == "--client=true" || f == "--client=false" {
			continue
		}
		name, val, hasEq := strings.Cut(f, "=")
		switch name {
		case "-n", "--namespace", "--api-group", "--request-timeout":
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
		case "-A", "--all-namespaces":
			if hasEq {
				return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
			}
		default:
			return commonerrors.NewBadRequest("command uses a disallowed kubectl verb or flag")
		}
	}
	return nil
}

// clusterMasters lists the control-plane nodes of a cluster that have an SSH address and secret, in
// the order of the spec. An adopted cluster that has no recorded nodes yet has those of its declared
// control-plane IPs instead.
func (h *Handler) clusterMasters(ctx context.Context, cluster *v1.Cluster) ([]*v1.Node, error) {
	if cluster == nil {
		return nil, commonerrors.NewBadRequest("cluster is required")
	}
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		if masters := declaredMasters(cluster); len(masters) > 0 {
			return masters, nil
		}
		return nil, commonerrors.NewBadRequest("the cluster has no control-plane nodes to jump through")
	}
	var masters []*v1.Node
	var lastErr error
	for _, name := range cluster.Spec.ControlPlane.Nodes {
		node, err := h.getAdminNode(ctx, name)
		switch {
		case err != nil:
			lastErr = err
		case node.DeclaresExternalLifecycle():
		case node.Spec.PrivateIP == "" || node.Spec.Port == nil:
			lastErr = commonerrors.NewBadRequest(fmt.Sprintf("control-plane node %s has no SSH address", name))
		case opsReadSecretRef(node, cluster) == nil:
			lastErr = commonerrors.NewBadRequest(fmt.Sprintf("control-plane node %s has no SSH secret", name))
		default:
			masters = append(masters, node)
		}
	}
	if len(masters) > 0 {
		return masters, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, commonerrors.NewBadRequest("no reachable control-plane node for SSH")
}

// declaredMasters builds in-memory nodes from the control-plane IPs that an adopted cluster declares.
func declaredMasters(cluster *v1.Cluster) []*v1.Node {
	secret := cluster.Spec.ControlPlane.SSHSecret
	if !v1.IsAdoptedCluster(cluster) || !cluster.GetDeletionTimestamp().IsZero() || secret == nil {
		return nil
	}
	port := int32(opsReadDefaultPort)
	var masters []*v1.Node
	for _, ip := range v1.GetAdoptControlPlaneIPs(cluster) {
		masters = append(masters, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: ip},
			Spec:       v1.NodeSpec{PrivateIP: ip, Port: &port, SSHSecret: secret},
		})
	}
	return masters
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

// runOpsReadSSH runs the allowlisted command on target through one of the masters, or on one of the
// masters when target is nil. At the end of ctx the transport is closed, which ends every wait here.
func runOpsReadSSH(ctx context.Context, cli client.Client, masters []*v1.Node, target *v1.Node, cluster *v1.Cluster, command string) (*view.OpsReadResponse, error) {
	client, host, err := opsReadConnect(ctx, cli, masters, target, cluster)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	var running atomic.Pointer[ssh.Session]
	stop := context.AfterFunc(ctx, func() {
		killOpsReadSession(running.Load())
		_ = client.Close()
	})
	defer stop()

	session, err := client.NewSession()
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	running.Store(session)
	var stdout, stderr bytes.Buffer
	session.Stdout = &limitedWriter{buf: &stdout, limit: opsReadOutputLimit}
	session.Stderr = &limitedWriter{buf: &stderr, limit: opsReadOutputLimit}
	err = session.Run(opsReadRemoteCommand(command))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	resp := &view.OpsReadResponse{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Truncated: stdout.Len() >= opsReadOutputLimit || stderr.Len() >= opsReadOutputLimit,
		Target:    host.Name,
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		resp.ExitCode = exit.ExitStatus()
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// killOpsReadSession asks the host to kill the command, since closing the connection does not always
// stop it. A stalled connection gets a moment only.
func killOpsReadSession(session *ssh.Session) {
	if session == nil {
		return
	}
	sent := make(chan struct{})
	go func() {
		_ = session.Signal(ssh.SIGKILL)
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(opsReadKillGrace):
	}
}

// opsReadConnect opens SSH to target through the first master that answers, or to that master itself
// when target is nil, and returns the host it reached. Only a master that does not answer makes it
// try the next one.
func opsReadConnect(ctx context.Context, cli client.Client, masters []*v1.Node, target *v1.Node, cluster *v1.Cluster) (opsReadSessionClient, *v1.Node, error) {
	lastErr := fmt.Errorf("no control-plane node to connect to")
	for _, master := range masters {
		if ctx.Err() != nil {
			break
		}
		if target != nil && sameOpsReadHost(master, target) {
			master = target
		}
		client, err := opsReadDialNode(ctx, cli, master, cluster)
		if err != nil {
			lastErr = fmt.Errorf("dial control-plane node %s: %w", master.Name, err)
			continue
		}
		if target == nil || master == target {
			return client, master, nil
		}
		held, err := opsReadDialThrough(ctx, cli, client, target, cluster)
		if err != nil {
			_ = client.Close()
			return nil, nil, fmt.Errorf("dial %s via %s: %w", target.Name, master.Name, err)
		}
		return held, target, nil
	}
	return nil, nil, cmp.Or(ctx.Err(), lastErr)
}

// opsReadDialNode opens SSH to a node directly.
func opsReadDialNode(ctx context.Context, cli client.Client, node *v1.Node, cluster *v1.Cluster) (*ssh.Client, error) {
	cfg, addr, err := opsReadSSHConfig(ctx, cli, opsReadSecretRef(node, cluster), node.Spec.PrivateIP, node.Spec.Port)
	if err != nil {
		return nil, err
	}
	return opsReadSSHDialContext(ctx, addr, cfg)
}

// opsReadDialThrough opens SSH to target through the connection to a master.
func opsReadDialThrough(ctx context.Context, cli client.Client, jump *ssh.Client, target *v1.Node, cluster *v1.Cluster) (opsReadSessionClient, error) {
	cfg, addr, err := opsReadSSHConfig(ctx, cli, opsReadSecretRef(target, cluster), target.Spec.PrivateIP, target.Spec.Port)
	if err != nil {
		return nil, err
	}
	conn, err := jump.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	ncc, chans, reqs, err := opsReadNewClientConn(ctx, conn, addr, cfg)
	if err != nil {
		return nil, err
	}
	return &jumpHeldClient{Client: ssh.NewClient(ncc, chans, reqs), jump: jump}, nil
}

// opsReadSSHDialContext dials TCP and completes the SSH handshake, both within ctx and the time one
// host has to answer.
func opsReadSSHDialContext(ctx context.Context, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, opsReadConnectTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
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

// Close ends the connection to the jump host first: closing the one inside it writes to that
// connection, and waits when it is stalled.
func (c *jumpHeldClient) Close() error {
	err := c.jump.Close()
	_ = c.Client.Close()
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
