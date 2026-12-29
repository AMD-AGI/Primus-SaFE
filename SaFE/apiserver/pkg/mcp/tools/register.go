// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

// apiCallTimeout caps how long a single MCP-driven REST call may take.
// Without this, a slow downstream handler would let goroutines pile up
// behind LLM clients that have already given up, eventually exhausting
// the apiserver's resources. Overridable in tests via APICallClient.
const apiCallTimeout = 30 * time.Second

// APICallClient is the http.Client used by APICall. Exposed so that tests
// or callers needing to tune transport behaviour (e.g. shorter timeout in
// test) can swap it out. Never use http.DefaultClient here: that one has
// no timeout at all.
var APICallClient = &http.Client{Timeout: apiCallTimeout}

// errorMessageMax is the most characters of the apiserver's reason that APICall
// passes on to MCP callers, the ellipsis that marks a cut included.
const errorMessageMax = 300

// errorProbeMax is the most bytes of an error body APICall reads a code and a
// reason from. A refusal that echoes a caller's request back can be as large as
// the request (megabytes); decoding all of it to keep 300 characters would cost
// memory for nothing, so a body over this has neither and the error is the
// status alone.
const errorProbeMax = 64 * 1024

// extractError pulls out the SaFE-style errorCode and errorMessage fields from
// a REST error body: "" for both if the body isn't a JSON object or is longer
// than errorProbeMax, and "" for a field that is absent or is not a string,
// whatever the other one is. Used by APICall to surface a stable error
// identifier and the apiserver's own one-line reason without echoing the rest
// of the body to LLMs.
func extractError(body []byte) (code, message string) {
	if len(body) == 0 || len(body) > errorProbeMax {
		return "", ""
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return "", ""
	}
	text := func(key string) string {
		var s string
		if err := json.Unmarshal(probe[key], &s); err != nil {
			return ""
		}
		return s
	}
	return text("errorCode"), text("errorMessage")
}

// oneLine makes the apiserver's reason fit one line of an error: each run of
// white space or control characters inside it becomes one space, a run at
// either end is dropped, and what is left is cut to errorMessageMax characters,
// the last of them an ellipsis when something was cut. One pass that stops at
// the cut or at the end of the message, which extractError has bounded.
func oneLine(message string) string {
	out := make([]rune, 0, errorMessageMax+2)
	gap := false
	for _, r := range message {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			gap = len(out) > 0
			continue
		}
		if gap {
			out = append(out, ' ')
			gap = false
		}
		out = append(out, r)
		if len(out) > errorMessageMax {
			return string(out[:errorMessageMax-1]) + "…"
		}
	}
	return string(out)
}

// APICall makes an internal HTTP request to the SaFE REST API, forwarding auth headers from the MCP context.
func APICall(ctx context.Context, method, relPath string, body any) (any, error) {
	return APICallWithClient(ctx, APICallClient, method, relPath, body)
}

// APICallWithClient is APICall with an explicit http.Client (for calls whose server budget exceeds
// the shared APICallClient timeout).
func APICallWithClient(ctx context.Context, client *http.Client, method, relPath string, body any) (any, error) {
	if client == nil {
		client = APICallClient
	}
	inReq, ok := mcpserver.HTTPRequestFromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("tools: incoming HTTP request missing from context; use ContextWithIncomingHTTP")
	}
	scheme := "http"
	if inReq.TLS != nil || strings.EqualFold(inReq.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	base := scheme + "://" + inReq.Host
	apiRoot := strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(common.PrimusRouterCustomRootPath, "/")
	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	// The router matches the decoded path, and a proxy may resolve dot segments: each of these would
	// reach a resource no argument names.
	pathOnly, _, _ := strings.Cut(relPath, "?")
	for _, segment := range strings.Split(pathOnly, "/") {
		if s, _ := url.PathUnescape(segment); s == "." || s == ".." || strings.Contains(s, "/") {
			return nil, fmt.Errorf("%q is not a valid ID", segment)
		}
	}
	fullURL := apiRoot + relPath

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", common.JsonContentType)
	}
	// Only forward credential-bearing headers. Identity headers like
	// common.UserId / common.UserName are NEVER copied from the inbound
	// request: they are reserved for the apiserver's own auth middleware
	// to inject server-side, and accepting them from external callers
	// would let an MCP client impersonate any user when the deployment
	// runs with user.token_required=false.
	for _, key := range []string{"Authorization", "Cookie"} {
		if v := inReq.Header.Get(key); v != "" {
			req.Header.Set(key, v)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// Don't echo the raw REST body to MCP clients (and therefore to LLM
		// transcripts/logs): only pass through status + the apiserver's
		// stable errorCode field, and for a client error (4xx) its errorMessage,
		// the reason the request was refused ("forbidden", "not found", what
		// is wrong with it), as one line of at most errorMessageMax characters.
		// That is the string the REST call itself answers the same caller, with
		// the same credentials. The message of any other status stays out: a
		// server error's can be the raw Go error of an internal failure (an
		// error the handlers do not know becomes a 500 that carries its text: a
		// database or network error, with the addresses in it), which is not
		// told apart from a fixed message here, so none is passed on; and a 3xx
		// that gets here (Go's client follows a 301, 302, 303, 307 or 308 that
		// has a Location) is no refusal, so it has no reason to pass on. Full
		// body still goes to klog for ops.
		klog.Warningf("MCP APICall %s %s -> %s body=%s", method, relPath, resp.Status, strings.TrimSpace(string(respBody)))
		errorCode, errorMessage := extractError(respBody)
		if resp.StatusCode < http.StatusBadRequest || resp.StatusCode >= http.StatusInternalServerError {
			errorMessage = ""
		}
		errorMessage = oneLine(errorMessage)
		out := fmt.Sprintf("api %s %s: %s", method, relPath, resp.Status)
		if errorCode != "" {
			out += " (" + errorCode + ")"
		}
		if errorMessage != "" {
			out += ": " + errorMessage
		}
		return nil, errors.New(out)
	}
	if len(respBody) == 0 {
		return map[string]any{}, nil
	}
	var out any
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

func parseParams(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func getStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func getInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(t))
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func getBool(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false, false
	}
	switch t := v.(type) {
	case bool:
		return t, true
	default:
		return false, false
	}
}

func getFloat(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// buildQuery builds ?k=v using the same names as keys in p (for params whose query name matches the MCP argument name).
func buildQuery(p map[string]any, keys ...string) string {
	q := url.Values{}
	for _, k := range keys {
		if v, ok := p[k]; ok && v != nil {
			if s, ok := scalarToQuery(v); ok {
				q.Set(k, s)
			}
		}
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

func scalarToQuery(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, true
	case bool:
		return strconv.FormatBool(t), true
	case float64:
		return strconv.FormatInt(int64(t), 10), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case json.Number:
		return t.String(), true
	default:
		return fmt.Sprint(t), true
	}
}

func setQuery(q url.Values, p map[string]any, paramKey, apiKey string) {
	if v, ok := p[paramKey]; ok && v != nil {
		if s, ok := scalarToQuery(v); ok {
			q.Set(apiKey, s)
		}
	}
}

// bodyField names a tool argument and the REST body field that carries it.
type bodyField struct {
	arg   string
	field string
}

// restBody builds a REST request body from the arguments that are given, each under its
// REST field name. An argument that is absent or null is left out.
func restBody(p map[string]any, fields []bodyField) map[string]any {
	body := make(map[string]any, len(fields))
	for _, f := range fields {
		if v, ok := p[f.arg]; ok && v != nil {
			body[f.field] = v
		}
	}
	return body
}

// RegisterAllTools returns all MCP tools for the SaFE API server.
func RegisterAllTools() []*mcpserver.MCPTool {
	var tools []*mcpserver.MCPTool
	tools = append(tools, clusterTools()...)
	tools = append(tools, addonTools()...)
	tools = append(tools, workspaceTools()...)
	tools = append(tools, workspaceMemberTools()...)
	tools = append(tools, flavorTools()...)
	tools = append(tools, nodeTools()...)
	tools = append(tools, faultTools()...)
	tools = append(tools, workloadTools()...)
	tools = append(tools, opsjobTools()...)
	tools = append(tools, apikeyTools()...)
	tools = append(tools, secretTools()...)
	tools = append(tools, serviceTools()...)
	tools = append(tools, userTools()...)
	markReadOnly(tools)
	return tools
}

// readOnlyTools names the tools that never change state. They are served with the MCP
// annotation readOnlyHint=true, and a client that holds every other tool for approval
// (the gateway in front of this server does) lets exactly these through without asking.
// A new tool is therefore held until it is added here; add it only when everything it
// sends to the REST API is a read. Several POST routes are reads (the searches for workload
// logs, the context of a log line, the runner controller's log, events and the logs of a
// platform service, which take their query as a body, and the operations-agent ops-read
// routes) and tools_skill_test.go checks every tool against this list by what it actually sends.
var readOnlyTools = []string{
	"addon_get", "addon_list",
	"apikey_current", "apikey_list",
	"cluster_get", "cluster_gpu_stats", "cluster_list", "cluster_logs", "cluster_ops_read", "cluster_storage_nodes",
	"fault_list",
	"flavor_avail", "flavor_get", "flavor_list",
	"node_export", "node_get", "node_list", "node_ops_read", "node_pod_logs", "node_reboot_logs", "node_status",
	"opsjob_get", "opsjob_list",
	"secret_get", "secret_list",
	"service_logs",
	"user_get", "user_list", "user_self", "user_settings_get", "user_workspaces",
	"workload_arc_logs", "workload_events", "workload_get", "workload_list", "workload_log_context", "workload_logs",
	"workload_pending_reason", "workload_pod_containers", "workload_pod_logs", "workload_service",
	"workspace_catalog", "workspace_effective_policy", "workspace_get", "workspace_list", "workspace_member_policies", "workspace_members",
}

func markReadOnly(tools []*mcpserver.MCPTool) {
	readOnly := make(map[string]struct{}, len(readOnlyTools))
	for _, name := range readOnlyTools {
		readOnly[name] = struct{}{}
	}
	for _, tl := range tools {
		if _, ok := readOnly[tl.Name]; ok {
			tl.Annotations = &mcpserver.ToolAnnotations{ReadOnlyHint: true}
		}
	}
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

func propEnum(typ, desc string, enum []string) map[string]any {
	m := prop(typ, desc)
	m["enum"] = enum
	return m
}

// propArray builds an array schema. Call either propArray(items, desc) or propArray(desc, items) for legacy tools.
func propArray(first any, second any) map[string]any {
	switch f := first.(type) {
	case string:
		items, _ := second.(map[string]any)
		if items == nil {
			items = map[string]any{}
		}
		return map[string]any{"type": "array", "items": items, "description": f}
	case map[string]any:
		desc, _ := second.(string)
		return map[string]any{"type": "array", "items": f, "description": desc}
	default:
		desc, _ := second.(string)
		return map[string]any{"type": "array", "items": map[string]any{}, "description": desc}
	}
}

// propObject builds an object schema. Use propObject(props, desc), or propObject(desc) with a single string for empty properties (legacy).
func propObject(args ...any) map[string]any {
	if len(args) == 1 {
		if desc, ok := args[0].(string); ok {
			return map[string]any{"type": "object", "properties": map[string]any{}, "description": desc}
		}
	}
	props, _ := args[0].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	desc := ""
	if len(args) >= 2 {
		desc, _ = args[1].(string)
	}
	return map[string]any{"type": "object", "properties": props, "description": desc}
}
