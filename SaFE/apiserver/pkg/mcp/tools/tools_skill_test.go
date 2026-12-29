// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

// The bounds below are written out here on purpose: a test that reads them from the
// implementation would move with it.
const (
	wantMaxLogLimit      = 200
	wantDefaultLogLimit  = 100
	wantDefaultEvtLimit  = 50
	wantMaxTailLines     = 1000
	wantDefaultTailLines = 200
	wantMaxResponseBytes = 64 * 1024
	wantMaxFieldChars    = 1000

	wantDefaultContextLines = 20
	wantMaxContextLines     = 100
)

// Every argument of the tools that build a request body out of many arguments, apart from
// the ID that goes into the path.
const (
	fullWorkloadCreateArgs = `{"display_name":"train","workspace_id":"ws1","kind":"DynamoDeployment","images":["img:1"],` +
		`"resources":[{"cpu":"4","memory":"8Gi","replica":1,"ephemeralStorageLimit":"100Gi"}],"entry_points":["c2xlZXA="],"description":"d",` +
		`"priority":1,"timeout":3600,"pending_timeout":600,"max_retry":2,"env":{"A":"b"},"specified_nodes":["n1"],"excluded_nodes":["n2"],` +
		`"nodes_affinity":"preferred","is_supervised":true,"ttl_seconds_after_finished":60,"customer_labels":{"zone":"a"},` +
		`"secrets":[{"id":"s1","type":"general","asEnv":true}],"is_tolerate_all":true,"preheat":true,` +
		`"liveness":{"path":"/healthz","port":8080},"readiness":{"path":"/ready","port":8080},` +
		`"service":{"protocol":"TCP","targetPort":8080,"serviceType":"ClusterIP"},"workload_id":"train-1","owner_id":"parent-1",` +
		`"labels":{"team":"x"},"annotations":{"note":"y"},"privileged":true,"user_entity":{"id":"u2","name":"bob"},` +
		`"use_workspace_storage":false,"workspace_storage_read_only":true,"force_host_network":true,"hostpath":["/data"],` +
		`"dependencies":["w0"],"cron_jobs":[{"schedule":"2026-12-30T16:04:00.000Z","action":"start"}],` +
		`"dynamo_options":{"serviceRoles":["frontend","worker"]},"infera_options":{"idleRoles":["worker"]},` +
		`"low_utilization_exempt":true,"user_dir_mounts":false,"docker_in_pod":true}`
	fullWorkloadUpdateArgs = `{"workload_id":"w1","priority":2,"images":["img:2"],"entry_points":["c2xlZXA="],"description":"","timeout":0,` +
		`"pending_timeout":0,"max_retry":3,"env":{"A":"b"},"service":{"targetPort":80},"resources":[{"cpu":"1","memory":"1Gi","replica":2}],` +
		`"cron_jobs":[{"schedule":"2026-12-30T16:04:00.000Z","action":"start"}],"low_utilization_exempt":false}`
	fullWorkspaceCreateArgs = `{"name":"ws","cluster_id":"c1","flavor_id":"f1","replica":2,"description":"d","queue_policy":"fifo","scopes":["Train"],` +
		`"volumes":[{"type":"pfs"}],"enable_preempt":true,"is_default":true,"image_secret_ids":["s1"],"external":true,"labels":{"env":"dev"},` +
		`"teams":[{"name":"t1","role":"member"}],"access_policy":"approval"}`
	fullWorkspaceUpdateArgs = `{"workspace_id":"ws1","description":"d","flavor_id":"f2","replica":3,"queue_policy":"balance","scopes":["Infer"],` +
		`"volumes":[{"type":"pfs"}],"enable_preempt":false,"managers":["u1"],"is_default":false,"image_secret_ids":["s2"],` +
		`"teams":[],"access_policy":"closed"}`
	fullClusterCreateArgs = `{"name":"c1","nodes":["n1"],"ssh_secret_id":"ssh1","kube_spray_image":"spray:1","kube_pods_subnet":"10.0.0.0/16",` +
		`"kube_service_address":"10.96.0.0/16","kube_version":"1.32.5","node_local_dns_ip":"169.254.25.10","description":"d","kube_network_plugin":"cilium",` +
		`"kube_api_server_args":{"max-requests-inflight":"400"},"labels":{"env":"dev"},"is_protected":true,"is_control_plane":true,"kubelet_max_pods":250,` +
		`"adopt":true,"control_plane_ips":["10.0.0.1"],"apiserver_port":8443,"apiserver_server_name":"lb.local","node_template_id":"nt1"}`
	fullClusterUpdateArgs = `{"cluster_id":"c1","is_protected":true,"is_control_plane":false,"labels":{"env":"dev"},"kube_spray_image":"spray:2",` +
		`"kube_version":"1.35.4","kubelet_max_pods":250}`
	fullOpsjobCreateArgs = `{"name":"check","type":"preflight","inputs":[{"name":"workspace","value":"ws1"}],"timeout_second":60,` +
		`"ttl_seconds_after_finished":60,"excluded_nodes":["n1"],"is_tolerate_all":true,"image":"img:1","entry_point":"c2xlZXA=",` +
		`"resource":{"cpu":"1"},"env":{"A":"b"},"hostpath":["/data"],"workspace_id":"ws1","replica":2,"security_upgrade":true}`
	fullSecretCreateArgs = `{"name":"reg","type":"image","params":[{"server":"docker.io","username":"u","password":"cA=="}],` +
		`"workspace_ids":["ws1"],"labels":{"env":"dev"}}`
	fullSecretUpdateArgs = `{"secret_id":"s1","workspace_ids":["ws1"],"params":[{"server":"docker.io","username":"u","password":"cA=="}]}`
	fullUserUpdateArgs   = `{"user_id":"u1","add_workspaces":["ws1"],"remove_workspaces":["ws2"],"workspaces":["ws3"],"roles":["default"],` +
		`"restricted_type":1,"email":"a@b.c","avatar_url":"http://x/y"}`
	fullAddonCreateArgs = `{"cluster_id":"c1","release_name":"r","template":"t.1","namespace":"ns","values":"a: b","description":"d"}`
	fullAddonUpdateArgs = `{"cluster_id":"c1","addon_id":"a1","template":"t.2","values":"a: c","description":"d"}`
	fullTiersArgs       = `{"workspace_id":"ws1","default":"","teams":{"t1":"gold"},"resource_version":"7"}`
	fullMemberArgs      = `{"workspace_id":"ws1","user_id":"u1","tier":"","personal":{"maxResources":{"cpu":"-1","memory":"1Ti","gpu":"8"},` +
		`"maxRuntime":{"Train":86400},"idleTime":"4h","lowUtilizationExempt":true},"resource_version":"7"}`
)

type recordedRequest struct {
	Method string
	Path   string // escaped path, without the /api/v1 root
	Query  url.Values
	Body   map[string]any
	Auth   string
}

// backend records every request it receives and answers each with reply.
type backend struct {
	mu   sync.Mutex
	reqs []recordedRequest
	srv  *httptest.Server
}

func newBackend(t *testing.T, reply string) *backend {
	t.Helper()
	b := &backend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec := recordedRequest{
			Method: r.Method,
			Path:   strings.TrimPrefix(r.URL.EscapedPath(), "/"+common.PrimusRouterCustomRootPath),
			Query:  r.URL.Query(),
			Auth:   r.Header.Get("Authorization"),
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &rec.Body)
		}
		b.mu.Lock()
		b.reqs = append(b.reqs, rec)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *backend) requests() []recordedRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]recordedRequest(nil), b.reqs...)
}

// call runs one tool as a caller whose API key is "caller-key" and returns the result the
// way a client receives it: after a round trip through JSON.
func (b *backend) call(t *testing.T, name, args string) (any, error) {
	t.Helper()
	req := newFakeReq(t, b.srv.URL)
	req.Header.Set("Authorization", "Bearer caller-key")
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	res, err := findTool(t, name).Handler(ctx, json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	return wire, nil
}

// serve runs one tool through the MCP server as a client does and returns the text the
// client receives, which is what the size bounds are about.
func (b *backend) serve(t *testing.T, name, args string) string {
	t.Helper()
	srv := mcpserver.New()
	srv.RegisterTools(RegisterAllTools())
	req := newFakeReq(t, b.srv.URL)
	req.Header.Set("Authorization", "Bearer caller-key")
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	msg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": json.RawMessage(args)},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := srv.HandleMessage(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != nil || resp.Result.IsError || len(resp.Result.Content) != 1 {
		t.Fatalf("tools/call %s failed: %s", name, raw)
	}
	return resp.Result.Content[0].Text
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("want a JSON object, got %T: %v", v, v)
	}
	return m
}

func asInt(t *testing.T, v any) int {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("want a number, got %T: %v", v, v)
	}
	return int(f)
}

// fullWorkloadCreateBody is the REST body of fullWorkloadCreateArgs, with or without the
// workload ID.
func fullWorkloadCreateBody(withID bool) map[string]any {
	body := map[string]any{
		"displayName": "train", "workspaceId": "ws1", "groupVersionKind": map[string]any{"group": "", "version": "v1", "kind": "DynamoDeployment"},
		"images": []any{"img:1"}, "resources": []any{map[string]any{"cpu": "4", "memory": "8Gi", "replica": float64(1), "ephemeralStorageLimit": "100Gi"}},
		"entryPoints": []any{"c2xlZXA="}, "description": "d", "priority": float64(1), "timeout": float64(3600), "pendingTimeout": float64(600),
		"maxRetry": float64(2), "env": map[string]any{"A": "b"}, "specifiedNodes": []any{"n1"}, "excludedNodes": []any{"n2"},
		"nodesAffinity": "preferred", "isSupervised": true, "ttlSecondsAfterFinished": float64(60), "customerLabels": map[string]any{"zone": "a"},
		"secrets": []any{map[string]any{"id": "s1", "type": "general", "asEnv": true}}, "isTolerateAll": true, "preheat": true,
		"liveness": map[string]any{"path": "/healthz", "port": float64(8080)}, "readiness": map[string]any{"path": "/ready", "port": float64(8080)},
		"service": map[string]any{"protocol": "TCP", "targetPort": float64(8080), "serviceType": "ClusterIP"},
		"ownerId": "parent-1", "labels": map[string]any{"team": "x"}, "annotations": map[string]any{"note": "y"},
		"privileged": true, "userEntity": map[string]any{"id": "u2", "name": "bob"}, "useWorkspaceStorage": false,
		"workspaceStorageReadOnly": true, "forceHostNetwork": true, "hostpath": []any{"/data"}, "dependencies": []any{"w0"},
		"cronJobs":      []any{map[string]any{"schedule": "2026-12-30T16:04:00.000Z", "action": "start"}},
		"dynamoOptions": map[string]any{"serviceRoles": []any{"frontend", "worker"}}, "inferaOptions": map[string]any{"idleRoles": []any{"worker"}},
		"lowUtilizationExempt": true, "userDirMounts": false, "dockerInPod": true,
	}
	if withID {
		body["workloadId"] = "train-1"
	}
	return body
}

func TestSkillTools_RequestShape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		tool      string
		args      string
		method    string
		path      string
		query     map[string]string // exact expected query
		body      map[string]any    // exact expected body; nil means no body
		wantNoReq bool
		wantErr   string
	}{
		{name: "user self", tool: "user_self", args: `{}`, method: "GET", path: "/users/self"},
		{name: "flavor avail", tool: "flavor_avail", args: `{"flavor_id":"f1"}`, method: "GET", path: "/nodeflavors/f1/avail"},
		{name: "flavor avail escapes the id", tool: "flavor_avail", args: `{"flavor_id":"a?b"}`, method: "GET", path: "/nodeflavors/a%3Fb/avail"},
		{name: "flavor avail needs an id", tool: "flavor_avail", args: `{}`, wantNoReq: true, wantErr: "flavor_id"},
		{name: "events default window", tool: "workload_events", args: `{"workload_id":"w1"}`, method: "POST", path: "/workloads/w1/events",
			body: map[string]any{"limit": float64(wantDefaultEvtLimit), "order": "desc"}},
		{name: "events limit is clamped", tool: "workload_events", args: `{"workload_id":"w1","limit":99999}`, method: "POST", path: "/workloads/w1/events",
			body: map[string]any{"limit": float64(wantMaxLogLimit), "order": "desc"}},
		{name: "events non-positive limit falls back", tool: "workload_events", args: `{"workload_id":"w1","limit":-3}`, method: "POST", path: "/workloads/w1/events",
			body: map[string]any{"limit": float64(wantDefaultEvtLimit), "order": "desc"}},
		{name: "events pass the window through", tool: "workload_events", args: `{"workload_id":"w1","since":"2026-11-03T00:00:00.000Z","until":"2026-11-03T01:00:00.000Z","offset":5,"limit":10,"order":"asc"}`,
			method: "POST", path: "/workloads/w1/events",
			body: map[string]any{"since": "2026-11-03T00:00:00.000Z", "until": "2026-11-03T01:00:00.000Z", "offset": float64(5), "limit": float64(10), "order": "asc"}},
		{name: "events need an id", tool: "workload_events", args: `{}`, wantNoReq: true, wantErr: "workload_id"},
		{name: "events reject an unknown order", tool: "workload_events", args: `{"workload_id":"w1","order":"sideways"}`, wantNoReq: true, wantErr: "order"},
		{name: "logs default window", tool: "workload_logs", args: `{"workload_id":"w1"}`, method: "POST", path: "/workloads/w1/logs",
			body: map[string]any{"limit": float64(wantDefaultLogLimit), "order": "desc"}},
		{name: "logs limit is clamped", tool: "workload_logs", args: `{"workload_id":"w1","limit":100000}`, method: "POST", path: "/workloads/w1/logs",
			body: map[string]any{"limit": float64(wantMaxLogLimit), "order": "desc"}},
		{name: "logs map every filter to the REST field", tool: "workload_logs",
			args:   `{"workload_id":"w1","keywords":["error","oom"],"pod_names":"p1,p2","node_names":"n1","dispatch_count":2,"order":"asc"}`,
			method: "POST", path: "/workloads/w1/logs",
			body: map[string]any{"limit": float64(wantDefaultLogLimit), "order": "asc", "keywords": []any{"error", "oom"},
				"podNames": "p1,p2", "nodeNames": "n1", "dispatchCount": float64(2)}},
		{name: "logs need an id", tool: "workload_logs", args: `{}`, wantNoReq: true, wantErr: "workload_id"},
		{name: "resume sends the settings it is given and leaves out the rest", tool: "workload_resume",
			args:   `{"workload_id":"w1","display_name":"train","workspace_id":"ws1","kind":"PyTorchJob","images":["img:1"],"resources":[{"cpu":"1","memory":"1Gi","replica":1}]}`,
			method: "POST", path: "/workloads/w1/resume",
			body: map[string]any{"displayName": "train", "workspaceId": "ws1", "groupVersionKind": map[string]any{"group": "", "version": "v1", "kind": "PyTorchJob"},
				"images": []any{"img:1"}, "resources": []any{map[string]any{"cpu": "1", "memory": "1Gi", "replica": float64(1)}}}},
		{name: "resume escapes the id", tool: "workload_resume",
			args:   `{"workload_id":"w?1","display_name":"train","workspace_id":"ws1","kind":"PyTorchJob","images":["img:1"],"resources":[{"cpu":"1","memory":"1Gi","replica":1}],"docker_in_pod":true}`,
			method: "POST", path: "/workloads/w%3F1/resume",
			body: map[string]any{"displayName": "train", "workspaceId": "ws1", "groupVersionKind": map[string]any{"group": "", "version": "v1", "kind": "PyTorchJob"},
				"images": []any{"img:1"}, "resources": []any{map[string]any{"cpu": "1", "memory": "1Gi", "replica": float64(1)}}, "dockerInPod": true}},
		{name: "resume needs an id", tool: "workload_resume",
			args:      `{"display_name":"train","workspace_id":"ws1","kind":"PyTorchJob","images":["img:1"],"resources":[{"cpu":"1","memory":"1Gi","replica":1}]}`,
			wantNoReq: true, wantErr: "workload_id"},
		{name: "resume needs the settings of the workload", tool: "workload_resume", args: `{"workload_id":"w1"}`, wantNoReq: true, wantErr: "display_name"},
		{name: "pod containers", tool: "workload_pod_containers", args: `{"workload_id":"w1","pod_id":"p1"}`, method: "GET", path: "/workloads/w1/pods/p1/containers"},
		{name: "pod containers need both ids", tool: "workload_pod_containers", args: `{"workload_id":"w1"}`, wantNoReq: true, wantErr: "pod_id"},
		{name: "node pod logs default tail", tool: "node_pod_logs", args: `{"node_id":"n1"}`, method: "GET", path: "/nodes/n1/logs",
			query: map[string]string{"tailLines": fmt.Sprint(wantDefaultTailLines)}},
		{name: "node pod logs tail is clamped", tool: "node_pod_logs", args: `{"node_id":"n1","tail_lines":99999}`, method: "GET", path: "/nodes/n1/logs",
			query: map[string]string{"tailLines": fmt.Sprint(wantMaxTailLines)}},
		{name: "node pod logs container and window", tool: "node_pod_logs", args: `{"node_id":"n1","tail_lines":50,"container":"c","since_seconds":600}`, method: "GET", path: "/nodes/n1/logs",
			query: map[string]string{"tailLines": "50", "container": "c", "sinceSeconds": "600"}},
		{name: "node pod logs need an id", tool: "node_pod_logs", args: `{}`, wantNoReq: true, wantErr: "node_id"},
		{name: "secret list", tool: "secret_list", args: `{}`, method: "GET", path: "/secrets"},
		{name: "secret list filters", tool: "secret_list", args: `{"type":"image","workspace_id":"ws1"}`, method: "GET", path: "/secrets",
			query: map[string]string{"type": "image", "workspaceId": "ws1"}},
		{name: "pending reason", tool: "workload_pending_reason", args: `{"workload_id":"w1"}`, method: "GET", path: "/workloads/w1/pending-reason"},
		{name: "pending reason escapes the id", tool: "workload_pending_reason", args: `{"workload_id":"w?1"}`, method: "GET", path: "/workloads/w%3F1/pending-reason"},
		{name: "pending reason needs an id", tool: "workload_pending_reason", args: `{}`, wantNoReq: true, wantErr: "workload_id"},
		{name: "service", tool: "workload_service", args: `{"workload_id":"w1"}`, method: "GET", path: "/workloads/w1/service"},
		{name: "service needs an id", tool: "workload_service", args: `{}`, wantNoReq: true, wantErr: "workload_id"},
		{name: "log context default size", tool: "workload_log_context", args: `{"workload_id":"w1","doc_id":"d1","since":"2026-11-03T08:00:00.000Z"}`,
			method: "POST", path: "/workloads/w1/logs/d1/context",
			body: map[string]any{"since": "2026-11-03T08:00:00.000Z", "limit": float64(wantDefaultContextLines)}},
		{name: "log context limit is clamped", tool: "workload_log_context", args: `{"workload_id":"w1","doc_id":"d1","since":"2026-11-03T08:00:00.000Z","limit":99999}`,
			method: "POST", path: "/workloads/w1/logs/d1/context",
			body: map[string]any{"since": "2026-11-03T08:00:00.000Z", "limit": float64(wantMaxContextLines)}},
		{name: "log context maps every filter to the REST field", tool: "workload_log_context",
			args:   `{"workload_id":"w1","doc_id":"a?b","since":"2026-11-03T08:00:00.000Z","limit":5,"pod_names":"p1","node_names":"n1","dispatch_count":2}`,
			method: "POST", path: "/workloads/w1/logs/a%3Fb/context",
			body: map[string]any{"since": "2026-11-03T08:00:00.000Z", "limit": float64(5), "podNames": "p1", "nodeNames": "n1", "dispatchCount": float64(2)}},
		{name: "log context needs a document id", tool: "workload_log_context", args: `{"workload_id":"w1","since":"2026-11-03T08:00:00.000Z"}`, wantNoReq: true, wantErr: "doc_id"},
		{name: "log context needs the time of the line", tool: "workload_log_context", args: `{"workload_id":"w1","doc_id":"d1"}`, wantNoReq: true, wantErr: "since"},
		{name: "arc logs default window", tool: "workload_arc_logs", args: `{"workload_id":"w1"}`, method: "POST", path: "/workloads/w1/arclogs",
			body: map[string]any{"limit": float64(wantDefaultLogLimit), "order": "desc"}},
		{name: "arc logs pass the window through", tool: "workload_arc_logs", args: `{"workload_id":"w1","since":"2026-11-03T00:00:00.000Z","until":"2026-11-03T01:00:00.000Z","offset":5,"limit":100000,"order":"asc"}`,
			method: "POST", path: "/workloads/w1/arclogs",
			body: map[string]any{"since": "2026-11-03T00:00:00.000Z", "until": "2026-11-03T01:00:00.000Z", "offset": float64(5), "limit": float64(wantMaxLogLimit), "order": "asc"}},
		{name: "arc logs need an id", tool: "workload_arc_logs", args: `{}`, wantNoReq: true, wantErr: "workload_id"},
		{name: "workload list maps every filter to the REST field", tool: "workload_list",
			args: `{"workspace_id":"ws1","cluster_id":"c1","user_id":"u1","user_name":"ann","phase":"Pending,Running","kind":"PyTorchJob,RayJob","workload_id":"w",` +
				`"description":"nightly","since":"2026-11-03T00:00:00.000Z","until":"2026-11-04T00:00:00.000Z","scale_runner_set":"rs1","scale_runner_id":"r1",` +
				`"env_key":"STAGE","env_value":"prod","offset":10,"limit":20,"sort_by":"creationTime","order":"asc"}`,
			method: "GET", path: "/workloads",
			query: map[string]string{"workspaceId": "ws1", "clusterId": "c1", "userId": "u1", "userName": "ann", "phase": "Pending,Running",
				"kind": "PyTorchJob,RayJob", "workloadId": "w", "description": "nightly", "since": "2026-11-03T00:00:00.000Z",
				"until": "2026-11-04T00:00:00.000Z", "scaleRunnerSet": "rs1", "scaleRunnerId": "r1", "envKey": "STAGE", "envValue": "prod",
				"offset": "10", "limit": "20", "sortBy": "creationTime", "order": "asc"}},
		{name: "workload create maps every argument to the REST field", tool: "workload_create", args: fullWorkloadCreateArgs,
			method: "POST", path: "/workloads", body: fullWorkloadCreateBody(true)},
		{name: "workload resume maps every argument as a create does, the id into the path", tool: "workload_resume", args: fullWorkloadCreateArgs,
			method: "POST", path: "/workloads/train-1/resume", body: fullWorkloadCreateBody(false)},
		{name: "workload update maps every argument to the REST field", tool: "workload_update", args: fullWorkloadUpdateArgs,
			method: "PATCH", path: "/workloads/w1",
			body: map[string]any{"priority": float64(2), "images": []any{"img:2"}, "entryPoints": []any{"c2xlZXA="}, "description": "", "timeout": float64(0),
				"pendingTimeout": float64(0), "maxRetry": float64(3), "env": map[string]any{"A": "b"}, "service": map[string]any{"targetPort": float64(80)},
				"resources": []any{map[string]any{"cpu": "1", "memory": "1Gi", "replica": float64(2)}},
				"cronJobs":  []any{map[string]any{"schedule": "2026-12-30T16:04:00.000Z", "action": "start"}}, "lowUtilizationExempt": false}},
		{name: "workspace create maps every argument to the REST field", tool: "workspace_create", args: fullWorkspaceCreateArgs,
			method: "POST", path: "/workspaces",
			body: map[string]any{"name": "ws", "clusterId": "c1", "flavorId": "f1", "replica": float64(2), "description": "d", "queuePolicy": "fifo",
				"scopes": []any{"Train"}, "volumes": []any{map[string]any{"type": "pfs"}}, "enablePreempt": true, "isDefault": true,
				"imageSecretIds": []any{"s1"}, "external": true, "labels": map[string]any{"env": "dev"},
				"teams": []any{map[string]any{"name": "t1", "role": "member"}}, "accessPolicy": "approval"}},
		{name: "workspace update maps every argument to the REST field", tool: "workspace_update", args: fullWorkspaceUpdateArgs,
			method: "PATCH", path: "/workspaces/ws1",
			body: map[string]any{"description": "d", "flavorId": "f2", "replica": float64(3), "queuePolicy": "balance", "scopes": []any{"Infer"},
				"volumes": []any{map[string]any{"type": "pfs"}}, "enablePreempt": false, "managers": []any{"u1"}, "isDefault": false,
				"imageSecretIds": []any{"s2"}, "teams": []any{}, "accessPolicy": "closed"}},
		{name: "workspace nodes", tool: "workspace_manage_nodes", args: `{"workspace_id":"ws1","node_ids":["n1","n2"],"action":"remove"}`,
			method: "POST", path: "/workspaces/ws1/nodes", body: map[string]any{"nodeIds": []any{"n1", "n2"}, "action": "remove"}},
		{name: "cluster create maps every argument to the REST field", tool: "cluster_create", args: fullClusterCreateArgs,
			method: "POST", path: "/clusters",
			body: map[string]any{"name": "c1", "nodes": []any{"n1"}, "sshSecretId": "ssh1", "kubeSprayImage": "spray:1", "kubePodsSubnet": "10.0.0.0/16",
				"kubeServiceAddress": "10.96.0.0/16", "kubernetesVersion": "1.32.5", "nodeLocalDNSIP": "169.254.25.10", "description": "d", "kubeNetworkPlugin": "cilium",
				"kubeApiServerArgs": map[string]any{"max-requests-inflight": "400"}, "labels": map[string]any{"env": "dev"}, "isProtected": true,
				"isControlPlane": true, "kubeletMaxPods": float64(250), "adopt": true, "controlPlaneIps": []any{"10.0.0.1"},
				"apiserverPort": float64(8443), "apiserverServerName": "lb.local", "nodeTemplateId": "nt1"}},
		{name: "cluster create to adopt needs no install argument", tool: "cluster_create",
			args:   `{"name":"c1","ssh_secret_id":"ssh1","adopt":true,"control_plane_ips":["10.0.0.1"]}`,
			method: "POST", path: "/clusters",
			body: map[string]any{"name": "c1", "sshSecretId": "ssh1", "adopt": true, "controlPlaneIps": []any{"10.0.0.1"}}},
		{name: "cluster create to adopt takes registered nodes", tool: "cluster_create", args: `{"name":"c1","adopt":true,"nodes":["n1"]}`,
			method: "POST", path: "/clusters", body: map[string]any{"name": "c1", "adopt": true, "nodes": []any{"n1"}}},
		{name: "cluster create to adopt needs the control plane", tool: "cluster_create", args: `{"name":"c1","ssh_secret_id":"ssh1","adopt":true,"nodes":[]}`,
			wantNoReq: true, wantErr: "nodes or control_plane_ips"},
		{name: "cluster create to adopt by IP needs the SSH secret", tool: "cluster_create", args: `{"name":"c1","adopt":true,"control_plane_ips":["10.0.0.1"]}`,
			wantNoReq: true, wantErr: "ssh_secret_id"},
		{name: "node batch delete needs a node", tool: "node_batch_delete", args: `{"node_ids":[]}`, wantNoReq: true, wantErr: "node_ids"},
		{name: "node retry needs a node", tool: "node_retry", args: `{"node_ids":[]}`, wantNoReq: true, wantErr: "node_ids"},
		{name: "batch member policies needs a user", tool: "workspace_batch_member_policies", args: `{"workspace_id":"ws1","user_ids":[],"tier":"gold"}`,
			wantNoReq: true, wantErr: "user_ids"},
		{name: "user workspaces refuses an empty user", tool: "user_workspaces", args: `{"user_id":""}`, wantNoReq: true, wantErr: "user_id"},
		{name: "user settings refuses a blank user", tool: "user_settings_get", args: `{"user_id":" "}`, wantNoReq: true, wantErr: "user_id"},
		{name: "user settings update refuses an empty user", tool: "user_settings_update", args: `{"user_id":"","enable_notification":true}`,
			wantNoReq: true, wantErr: "user_id"},
		{name: "cluster create to install needs its arguments", tool: "cluster_create", args: `{"name":"c1","ssh_secret_id":"ssh1"}`,
			wantNoReq: true, wantErr: "nodes, kube_spray_image, kube_pods_subnet, kube_service_address, kube_version, node_local_dns_ip"},
		{name: "cluster update", tool: "cluster_update", args: `{"cluster_id":"c1","kubelet_max_pods":250}`,
			method: "PATCH", path: "/clusters/c1", body: map[string]any{"kubeletMaxPods": float64(250)}},
		{name: "cluster nodes", tool: "cluster_manage_nodes", args: `{"cluster_id":"c1","node_ids":["n1"],"action":"add"}`,
			method: "POST", path: "/clusters/c1/nodes", body: map[string]any{"nodeIds": []any{"n1"}, "action": "add"}},
		{name: "cluster nodes forced", tool: "cluster_manage_nodes", args: `{"cluster_id":"c1","node_ids":["n1"],"action":"remove","force":true}`,
			method: "POST", path: "/clusters/c1/nodes", body: map[string]any{"nodeIds": []any{"n1"}, "action": "remove", "force": true}},
		{name: "workspace nodes migrate", tool: "workspace_manage_nodes",
			args:   `{"workspace_id":"ws1","node_ids":["n1"],"action":"migrate","target_workspace_id":"ws2","force":true}`,
			method: "POST", path: "/workspaces/ws1/nodes",
			body: map[string]any{"nodeIds": []any{"n1"}, "action": "migrate", "targetWorkspaceId": "ws2", "force": true}},
		{name: "cluster gpu stats", tool: "cluster_gpu_stats",
			args: `{"cluster_id":"c1","dimension":"workload","start_time":"2026-11-03T08:00:00Z","end_time":"2026-11-03T09:00:00Z","workspace_id":"ws1",` +
				`"namespace":"ws2","node_id":"n1","workload_id":"w1","page":2,"page_size":50,"order_by":"utilization","order_direction":"asc"}`,
			method: "GET", path: "/clusters/c1/gpu-aggregation/workload/hourly-stats",
			query: map[string]string{"start_time": "2026-11-03T08:00:00Z", "end_time": "2026-11-03T09:00:00Z", "workspace": "ws1", "namespace": "ws2",
				"node": "n1", "workload_name": "w1", "page": "2", "page_size": "50", "order_by": "utilization", "order_direction": "asc"}},
		{name: "cluster gpu stats needs a range", tool: "cluster_gpu_stats", args: `{"cluster_id":"c1","dimension":"cluster"}`,
			wantNoReq: true, wantErr: "start_time"},
		{name: "cluster storage nodes", tool: "cluster_storage_nodes", args: `{"cluster_id":"c1"}`, method: "GET", path: "/clusters/c1/storagenodes"},
		{name: "addon list", tool: "addon_list", args: `{"cluster_id":"c1","suite":"base"}`, method: "GET", path: "/clusters/c1/addons",
			query: map[string]string{"suite": "base"}},
		{name: "addon get", tool: "addon_get", args: `{"cluster_id":"c1","addon_id":"a?1"}`, method: "GET", path: "/clusters/c1/addons/a%3F1"},
		{name: "addon get needs an addon", tool: "addon_get", args: `{"cluster_id":"c1"}`, wantNoReq: true, wantErr: "addon_id"},
		{name: "addon create", tool: "addon_create", args: fullAddonCreateArgs, method: "POST", path: "/clusters/c1/addons",
			body: map[string]any{"releaseName": "r", "template": "t.1", "namespace": "ns", "values": "a: b", "description": "d"}},
		{name: "addon update", tool: "addon_update", args: fullAddonUpdateArgs, method: "PATCH", path: "/clusters/c1/addons/a1",
			body: map[string]any{"template": "t.2", "values": "a: c", "description": "d"}},
		{name: "addon delete", tool: "addon_delete", args: `{"cluster_id":"c1","addon_id":"a1"}`, method: "DELETE", path: "/clusters/c1/addons/a1"},
		{name: "node list", tool: "node_list", args: `{"search":"10.0","is_addons_installed":true,"offset":5,"sort_by":"cpu","order":"asc"}`,
			method: "GET", path: "/nodes",
			query: map[string]string{"search": "10.0", "isAddonsInstalled": "true", "offset": "5", "sortBy": "cpu", "order": "asc"}},
		{name: "node reboot logs", tool: "node_reboot_logs", args: `{"node_id":"n1","offset":5,"sort_by":"creation_time","order":"asc"}`,
			method: "GET", path: "/nodes/n1/reboot/logs", query: map[string]string{"offset": "5", "sortBy": "creation_time", "order": "asc"}},
		{name: "node batch delete", tool: "node_batch_delete", args: `{"node_ids":["n1"],"force":true}`, method: "POST", path: "/nodes/delete",
			body: map[string]any{"nodeIds": []any{"n1"}, "force": true}},
		{name: "node retry", tool: "node_retry", args: `{"node_ids":["n1"]}`, method: "POST", path: "/nodes/retry",
			body: map[string]any{"nodeIds": []any{"n1"}}},
		{name: "node retry needs nodes", tool: "node_retry", args: `{}`, wantNoReq: true, wantErr: "node_ids"},
		{name: "fault list", tool: "fault_list", args: `{"node_id":"n1","cluster_id":"c1","monitor_id":"501,502","only_open":true,"limit":10,"offset":5,"sort_by":"creation_time","order":"asc"}`,
			method: "GET", path: "/faults", query: map[string]string{"nodeId": "n1", "clusterId": "c1", "monitorId": "501,502", "onlyOpen": "true",
				"limit": "10", "offset": "5", "sortBy": "creation_time", "order": "asc"}},
		{name: "fault stop", tool: "fault_stop", args: `{"fault_id":"f1"}`, method: "POST", path: "/faults/f1/stop"},
		{name: "fault delete", tool: "fault_delete", args: `{"fault_id":"f1"}`, method: "DELETE", path: "/faults/f1"},
		{name: "workspace members", tool: "workspace_members", args: `{"workspace_id":"ws1"}`, method: "GET", path: "/workspaces/ws1/members"},
		{name: "workspace member policies", tool: "workspace_member_policies", args: `{"workspace_id":"ws1","users":"u1,u2"}`,
			method: "GET", path: "/workspaces/ws1/member-policies", query: map[string]string{"users": "u1,u2"}},
		{name: "workspace effective policy", tool: "workspace_effective_policy", args: `{"workspace_id":"ws1","workload_kind":"Authoring","user_id":"u1"}`,
			method: "GET", path: "/workspaces/ws1/effective-policy", query: map[string]string{"workloadKind": "Authoring", "user": "u1"}},
		{name: "workspace catalog", tool: "workspace_catalog", args: `{}`, method: "GET", path: "/workspaces/catalog"},
		{name: "workspace teams", tool: "workspace_update_teams", args: `{"workspace_id":"ws1","add":[{"name":"t1","role":"manager"}],"remove":["t2"]}`,
			method: "PUT", path: "/workspaces/ws1/teams",
			body: map[string]any{"add": []any{map[string]any{"name": "t1", "role": "manager"}}, "remove": []any{"t2"}}},
		{name: "workspace tiers keep an empty tier", tool: "workspace_set_tiers", args: fullTiersArgs, method: "PUT", path: "/workspaces/ws1/tiers",
			body: map[string]any{"default": "", "teams": map[string]any{"t1": "gold"}, "resourceVersion": "7"}},
		{name: "workspace member policy", tool: "workspace_set_member_policy", args: fullMemberArgs, method: "PUT", path: "/workspaces/ws1/members/u1/policy",
			body: map[string]any{"tier": "", "resourceVersion": "7", "personal": map[string]any{"maxRuntime": map[string]any{"Train": float64(86400)},
				"maxResources": map[string]any{"cpu": "-1", "memory": "1Ti", "gpu": "8"}, "idleTime": "4h", "lowUtilizationExempt": true}}},
		{name: "workspace batch member policies", tool: "workspace_batch_member_policies", args: `{"workspace_id":"ws1","user_ids":["u1"],"tier":""}`,
			method: "POST", path: "/workspaces/ws1/member-policies/batch",
			body: map[string]any{"users": []any{"u1"}, "change": map[string]any{"tier": ""}}},
		{name: "workspace batch member policies needs a tier", tool: "workspace_batch_member_policies", args: `{"workspace_id":"ws1","user_ids":["u1"]}`,
			wantNoReq: true, wantErr: "tier"},
		{name: "important user set", tool: "workspace_set_important_user", args: `{"workspace_id":"ws1","user_id":"u1","important":true}`,
			method: "PUT", path: "/workspaces/ws1/members/u1/important"},
		{name: "important user cleared", tool: "workspace_set_important_user", args: `{"workspace_id":"ws1","user_id":"u1","important":false}`,
			method: "DELETE", path: "/workspaces/ws1/members/u1/important"},
		{name: "important user needs a value", tool: "workspace_set_important_user", args: `{"workspace_id":"ws1","user_id":"u1"}`,
			wantNoReq: true, wantErr: "important"},
		{name: "secret get", tool: "secret_get", args: `{"secret_id":"s1"}`, method: "GET", path: "/secrets/s1"},
		{name: "secret create", tool: "secret_create", args: fullSecretCreateArgs, method: "POST", path: "/secrets",
			body: map[string]any{"name": "reg", "type": "image", "workspaceIds": []any{"ws1"}, "labels": map[string]any{"env": "dev"},
				"params": []any{map[string]any{"server": "docker.io", "username": "u", "password": "cA=="}}}},
		{name: "secret update keeps an empty list", tool: "secret_update", args: `{"secret_id":"s1","workspace_ids":[]}`,
			method: "PATCH", path: "/secrets/s1", body: map[string]any{"workspaceIds": []any{}}},
		{name: "secret delete", tool: "secret_delete", args: `{"secret_id":"s1"}`, method: "DELETE", path: "/secrets/s1"},
		{name: "service logs", tool: "service_logs", args: `{"service_name":"primus-safe-apiserver","keywords":["error"],"since":"2026-11-03T08:00:00.000Z"}`,
			method: "POST", path: "/service/primus-safe-apiserver/logs",
			body: map[string]any{"limit": float64(wantDefaultLogLimit), "order": "desc", "keywords": []any{"error"}, "since": "2026-11-03T08:00:00.000Z"}},
		{name: "user list escapes what the API unescapes twice", tool: "user_list", args: `{"name":"a b","email":"a+b@c.d","workspace_id":"ws1"}`,
			method: "GET", path: "/users", query: map[string]string{"name": "a+b", "email": "a%2Bb%40c.d", "workspaceId": "ws1"}},
		{name: "user get", tool: "user_get", args: `{"user_id":"u1"}`, method: "GET", path: "/users/u1"},
		{name: "user workspaces of the caller", tool: "user_workspaces", args: `{}`, method: "GET", path: "/users/self/workspaces"},
		{name: "user workspaces of another user", tool: "user_workspaces", args: `{"user_id":"u1"}`, method: "GET", path: "/users/u1/workspaces"},
		{name: "user settings", tool: "user_settings_get", args: `{}`, method: "GET", path: "/users/self/settings"},
		{name: "user settings update", tool: "user_settings_update", args: `{"enable_notification":false}`, method: "PUT", path: "/users/self/settings",
			body: map[string]any{"enableNotification": false}},
		{name: "user settings update needs a value", tool: "user_settings_update", args: `{}`, wantNoReq: true, wantErr: "enable_notification"},
		{name: "user update", tool: "user_update", args: fullUserUpdateArgs, method: "PATCH", path: "/users/u1",
			body: map[string]any{"addWorkspaces": []any{"ws1"}, "removeWorkspaces": []any{"ws2"}, "workspaces": []any{"ws3"}, "roles": []any{"default"},
				"restrictedType": float64(1), "email": "a@b.c", "avatarUrl": "http://x/y"}},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newBackend(t, `{}`)
			_, err := b.call(t, tc.tool, tc.args)
			reqs := b.requests()
			if tc.wantNoReq {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want an error naming %q, got %v", tc.wantErr, err)
				}
				if len(reqs) != 0 {
					t.Fatalf("a rejected call must not reach the API, got %+v", reqs)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(reqs) != 1 {
				t.Fatalf("want exactly one API request, got %+v", reqs)
			}
			r := reqs[0]
			if r.Method != tc.method || r.Path != tc.path {
				t.Fatalf("got %s %s want %s %s", r.Method, r.Path, tc.method, tc.path)
			}
			if r.Auth != "Bearer caller-key" {
				t.Fatalf("the caller's own credential must be forwarded, got %q", r.Auth)
			}
			gotQuery := map[string]string{}
			for k, v := range r.Query {
				gotQuery[k] = v[0]
			}
			if fmt.Sprint(gotQuery) != fmt.Sprint(tc.query) && !(len(gotQuery) == 0 && len(tc.query) == 0) {
				t.Fatalf("query: got %v want %v", gotQuery, tc.query)
			}
			gotBody, _ := json.Marshal(r.Body)
			wantBody, _ := json.Marshal(tc.body)
			if tc.body == nil {
				wantBody = []byte("null")
			}
			if string(gotBody) != string(wantBody) {
				t.Fatalf("body: got %s want %s", gotBody, wantBody)
			}
		})
	}
}

// The arguments the request-shape cases call "every argument" are every argument: a tool
// that gains one has to gain it there too.
func TestFullArgs_NameEveryDeclaredArgument(t *testing.T) {
	t.Parallel()
	for tool, args := range map[string]string{
		"workload_create": fullWorkloadCreateArgs, "workload_update": fullWorkloadUpdateArgs,
		"workload_resume":  fullWorkloadCreateArgs,
		"workspace_create": fullWorkspaceCreateArgs, "workspace_update": fullWorkspaceUpdateArgs,
		"cluster_create": fullClusterCreateArgs, "cluster_update": fullClusterUpdateArgs,
		"secret_create": fullSecretCreateArgs, "secret_update": fullSecretUpdateArgs, "user_update": fullUserUpdateArgs,
		"addon_create": fullAddonCreateArgs, "addon_update": fullAddonUpdateArgs,
		"workspace_set_tiers": fullTiersArgs, "workspace_set_member_policy": fullMemberArgs,
	} {
		var given map[string]any
		if err := json.Unmarshal([]byte(args), &given); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		props, _ := findTool(t, tool).InputSchema["properties"].(map[string]any)
		for name := range props {
			if _, ok := given[name]; !ok {
				t.Errorf("%s declares %q, which the full arguments leave out", tool, name)
			}
		}
		for name := range given {
			if _, ok := props[name]; !ok {
				t.Errorf("the full arguments of %s name %q, which it does not declare", tool, name)
			}
		}
	}
}

// TestWriteTools_BodyDecodesIntoTheRequestType sends every argument of a tool that builds a
// request body and decodes what reaches the API into the type its handler decodes it into,
// refusing any field that type does not have: such a field would be dropped unseen.
// The actions a scheduled job may name are the ones the scheduler carries out.
func TestWorkloadCronJobs_ActionsAreTheOnesTheSchedulerRuns(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"workload_create", "workload_update", "workload_resume"} {
		props, _ := findTool(t, tool).InputSchema["properties"].(map[string]any)
		jobs, _ := props["cron_jobs"].(map[string]any)
		item, _ := jobs["items"].(map[string]any)
		itemProps, _ := item["properties"].(map[string]any)
		action, _ := itemProps["action"].(map[string]any)
		if got := fmt.Sprint(action["enum"]); got != "[start]" {
			t.Errorf("%s: actions of cron_jobs: got %s want [start]", tool, got)
		}
	}
}

// A resume names the kind of the stopped workload, which can be the kind of a job a scale set
// starts; a create names only the kinds a caller creates.
func TestWorkloadResume_KindCoversThePlatformCreatedKinds(t *testing.T) {
	t.Parallel()
	kinds := func(tool string) []string {
		props, _ := findTool(t, tool).InputSchema["properties"].(map[string]any)
		kind, _ := props["kind"].(map[string]any)
		enum, _ := kind["enum"].([]string)
		return enum
	}
	platformKinds := []string{common.UnifiedJobKind, common.CICDEphemeralRunnerKind}
	resume := kinds("workload_resume")
	for _, k := range append(append([]string{}, workloadKinds...), platformKinds...) {
		if !slices.Contains(resume, k) {
			t.Errorf("workload_resume: kind %s is not accepted", k)
		}
	}
	create := kinds("workload_create")
	for _, k := range platformKinds {
		if slices.Contains(create, k) {
			t.Errorf("workload_create: kind %s is accepted", k)
		}
	}
	if len(create) != len(workloadKinds) {
		t.Errorf("workload_create: got %d kinds want %d", len(create), len(workloadKinds))
	}
}

func TestWriteTools_BodyDecodesIntoTheRequestType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		tool string
		args string
		into func() any
	}{
		{"workload_create", fullWorkloadCreateArgs, func() any { return &view.CreateWorkloadRequest{} }},
		{"workload_resume", fullWorkloadCreateArgs, func() any { return &view.CreateWorkloadRequest{} }},
		{"workload_update", fullWorkloadUpdateArgs, func() any { return &view.PatchWorkloadRequest{} }},
		{"workload_batch_stop", `{"workload_ids":["w1"]}`, func() any { return &view.BatchWorkloadsRequest{} }},
		{"workload_batch_delete", `{"workload_ids":["w1"]}`, func() any { return &view.BatchWorkloadsRequest{} }},
		{"workspace_create", fullWorkspaceCreateArgs, func() any { return &view.CreateWorkspaceRequest{} }},
		{"workspace_update", fullWorkspaceUpdateArgs, func() any { return &view.PatchWorkspaceRequest{} }},
		{"workspace_scale", `{"workspace_id":"ws1","replica":3}`, func() any { return &view.PatchWorkspaceRequest{} }},
		{"workspace_manage_nodes", `{"workspace_id":"ws1","node_ids":["n1"],"action":"add"}`, func() any { return &view.ProcessNodesRequest{} }},
		{"cluster_create", fullClusterCreateArgs, func() any { return &view.CreateClusterRequest{} }},
		{"cluster_update", fullClusterUpdateArgs, func() any { return &view.PatchClusterRequest{} }},
		{"cluster_manage_nodes", `{"cluster_id":"c1","node_ids":["n1"],"action":"add"}`, func() any { return &view.ProcessNodesRequest{} }},
		{"node_update", `{"node_id":"n1","labels":{"team":"a"},"taints":[{"key":"k","value":"v","effect":"NoSchedule"}],` +
			`"flavor_id":"f1","template_id":"t1","private_ip":"10.0.0.1","port":22}`, func() any { return &view.PatchNodeRequest{} }},
		{"workspace_manage_nodes", `{"workspace_id":"ws1","node_ids":["n1"],"action":"migrate","target_workspace_id":"ws2","force":true}`,
			func() any { return &view.ProcessNodesRequest{} }},
		{"node_batch_delete", `{"node_ids":["n1"],"force":true}`, func() any { return &view.BatchNodesRequest{} }},
		{"node_retry", `{"node_ids":["n1"]}`, func() any { return &view.RetryNodesRequest{} }},
		{"addon_create", fullAddonCreateArgs, func() any { return &view.CreateAddonRequestBody{} }},
		{"addon_update", fullAddonUpdateArgs, func() any { return &view.PatchAddonRequest{} }},
		{"opsjob_create", fullOpsjobCreateArgs, func() any { return &view.CreatePreflightRequest{} }},
		{"secret_create", fullSecretCreateArgs, func() any { return &view.CreateSecretRequest{} }},
		{"secret_update", fullSecretUpdateArgs, func() any { return &view.PatchSecretRequest{} }},
		{"user_update", fullUserUpdateArgs, func() any { return &view.PatchUserRequest{} }},
		{"user_settings_update", `{"enable_notification":true}`, func() any { return &view.UpdateUserSettingsRequest{} }},
		{"workspace_update_teams", `{"workspace_id":"ws1","add":[{"name":"t1","role":"manager"}],"remove":["t2"]}`,
			func() any { return &view.UpdateWorkspaceTeamsRequest{} }},
		{"workspace_set_tiers", fullTiersArgs, func() any { return &view.PutWorkspaceTiersRequest{} }},
		{"workspace_set_member_policy", fullMemberArgs, func() any { return &view.PutMemberPolicyRequest{} }},
		{"workspace_batch_member_policies", `{"workspace_id":"ws1","user_ids":["u1"],"tier":"gold"}`,
			func() any { return &view.BatchMemberPolicyRequest{} }},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			b := newBackend(t, `{}`)
			if _, err := b.call(t, tc.tool, tc.args); err != nil {
				t.Fatal(err)
			}
			reqs := b.requests()
			if len(reqs) != 1 || len(reqs[0].Body) == 0 {
				t.Fatalf("want one API request with a body, got %+v", reqs)
			}
			raw, err := json.Marshal(reqs[0].Body)
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(tc.into()); err != nil {
				t.Fatalf("the API does not decode %s: %v", raw, err)
			}
		})
	}
}

// openSearchReply builds the shape the logs and events endpoints return. The _source holds
// what cicdlog.BuildOutput asks the search for on a workload: no container name.
func openSearchReply(n int, msg func(i int) string) string {
	var hits []string
	for i := 0; i < n; i++ {
		m, _ := json.Marshal(msg(i))
		hits = append(hits, fmt.Sprintf(
			`{"_id":"d%d","_source":{"@timestamp":"2026-11-03T08:%02d:00.000Z","stream":"stderr","message":%s,`+
				`"kubernetes":{"pod_name":"pod-%d","host":"node-a",`+
				`"labels":{"primus-safe_workload_dispatch_count":"2"}}}}`, i, i%60, m, i))
	}
	return fmt.Sprintf(`{"took":3,"hits":{"total":{"value":%d},"hits":[%s]}}`, n, strings.Join(hits, ","))
}

func TestWorkloadLogs_SmallReplyIsReshapedIntoLines(t *testing.T) {
	t.Parallel()
	b := newBackend(t, openSearchReply(3, func(i int) string { return fmt.Sprintf("line %d", i) }))
	got, err := b.call(t, "workload_logs", `{"workload_id":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if asInt(t, m["total"]) != 3 || asInt(t, m["returned"]) != 3 {
		t.Fatalf("total/returned: %v", m)
	}
	if tr, _ := m["truncated"].(bool); tr {
		t.Fatalf("a small reply must not be marked truncated: %v", m)
	}
	lines, _ := m["lines"].([]any)
	if len(lines) != 3 {
		t.Fatalf("lines: %v", m["lines"])
	}
	first := asMap(t, lines[0])
	want := map[string]any{"time": "2026-11-03T08:00:00.000Z", "message": "line 0", "pod": "pod-0",
		"node": "node-a", "stream": "stderr", "dispatch_count": "2"}
	if fmt.Sprint(first) != fmt.Sprint(want) {
		t.Fatalf("first line: got %v, want %v", first, want)
	}
	for _, banned := range []string{"labels", "kubernetes", "_id"} {
		if _, ok := first[banned]; ok {
			t.Fatalf("per-line metadata %q should not be repeated on every line: %v", banned, first)
		}
	}
}

func TestWorkloadLogs_LongReplyIsBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 5000)
	b := newBackend(t, openSearchReply(wantMaxLogLimit, func(int) string { return long }))
	got, err := b.call(t, "workload_logs", `{"workload_id":"w1","limit":200}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(b.serve(t, "workload_logs", `{"workload_id":"w1","limit":200}`)); n > wantMaxResponseBytes {
		t.Fatalf("the client receives %d bytes, the budget is %d", n, wantMaxResponseBytes)
	}
	m := asMap(t, got)
	if tr, _ := m["truncated"].(bool); !tr {
		t.Fatalf("a cut result must say so: total=%v returned=%v", m["total"], m["returned"])
	}
	if asInt(t, m["total"]) != wantMaxLogLimit {
		t.Fatalf("total must still report what matched: %v", m["total"])
	}
	lines, _ := m["lines"].([]any)
	if len(lines) == 0 || len(lines) >= wantMaxLogLimit || asInt(t, m["returned"]) != len(lines) {
		t.Fatalf("returned %v but holds %d lines", m["returned"], len(lines))
	}
	for _, l := range lines {
		msg, _ := asMap(t, l)["message"].(string)
		if n := len([]rune(msg)); n > wantMaxFieldChars+64 {
			t.Fatalf("a log line of %d chars got through", n)
		}
	}
}

func TestWorkloadLogs_RepliesThatAreNotSearchHits(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{`{}`, `{"hits":{}}`, `{"hits":{"hits":null}}`, `[]`} {
		b := newBackend(t, reply)
		if _, err := b.call(t, "workload_logs", `{"workload_id":"w1"}`); err != nil {
			t.Fatalf("reply %s: %v", reply, err)
		}
	}
}

func TestWorkloadLogs_IncludeIDsAddsTheDocumentIDOfEachLine(t *testing.T) {
	t.Parallel()
	b := newBackend(t, openSearchReply(2, func(i int) string { return fmt.Sprintf("line %d", i) }))
	for _, tc := range []struct {
		args string
		want any
	}{
		{`{"workload_id":"w1"}`, nil},
		{`{"workload_id":"w1","include_ids":false}`, nil},
		{`{"workload_id":"w1","include_ids":true}`, "d1"},
	} {
		got, err := b.call(t, "workload_logs", tc.args)
		if err != nil {
			t.Fatal(err)
		}
		lines, _ := asMap(t, got)["lines"].([]any)
		if len(lines) != 2 {
			t.Fatalf("%s: lines: %v", tc.args, got)
		}
		if id := asMap(t, lines[1])["id"]; id != tc.want {
			t.Fatalf("%s: id of the second line: got %v want %v", tc.args, id, tc.want)
		}
	}
}

// contextReply builds what the log context endpoint returns: the lines after the document
// numbered 1, 2, ..., then the lines before it numbered -1, -2, ...
func contextReply(after, before int, msg string) string {
	m, _ := json.Marshal(msg)
	var hits []string
	add := func(line int) {
		hits = append(hits, fmt.Sprintf(
			`{"_id":"c%d","_source":{"@timestamp":"2026-11-03T08:00:00.000Z","message":%s,"line":%d,"kubernetes":{"pod_name":"pod-0"}}}`, line, m, line))
	}
	for i := 1; i <= after; i++ {
		add(i)
	}
	for i := 1; i <= before; i++ {
		add(-i)
	}
	return fmt.Sprintf(`{"took":3,"hits":{"total":{"value":%d},"hits":[%s]}}`, after+before, strings.Join(hits, ","))
}

// lineNumbers returns the `line` of each line of a log context result.
func lineNumbers(t *testing.T, got any) []int {
	t.Helper()
	lines, _ := asMap(t, got)["lines"].([]any)
	out := make([]int, 0, len(lines))
	for _, l := range lines {
		out = append(out, asInt(t, asMap(t, l)["line"]))
	}
	return out
}

func TestWorkloadLogContext_ReplyReadsInLogOrder(t *testing.T) {
	t.Parallel()
	b := newBackend(t, contextReply(3, 2, "m"))
	got, err := b.call(t, "workload_log_context", `{"workload_id":"w1","doc_id":"d1","since":"2026-11-03T08:00:00.000Z"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if asInt(t, m["total"]) != 5 || asInt(t, m["returned"]) != 5 {
		t.Fatalf("total/returned: %v", m)
	}
	if tr, _ := m["truncated"].(bool); tr {
		t.Fatalf("a small reply must not be marked truncated: %v", m)
	}
	if got := lineNumbers(t, got); fmt.Sprint(got) != "[-2 -1 1 2 3]" {
		t.Fatalf("lines must come out oldest first, got %v", got)
	}
	first := asMap(t, m["lines"].([]any)[0])
	want := map[string]any{"id": "c-2", "line": float64(-2), "time": "2026-11-03T08:00:00.000Z", "message": "m", "pod": "pod-0"}
	if fmt.Sprint(first) != fmt.Sprint(want) {
		t.Fatalf("first line: got %v, want %v", first, want)
	}
}

// noHitsReply is a search reply that matched nothing and carries its list of hits as null.
const noHitsReply = `{"took":1,"hits":{"total":{"value":0},"hits":null}}`

// A search without hits is answered in the shape of one with hits, holding an empty list.
func TestLogTools_ReplyWithNullHitsIsAnEmptyResult(t *testing.T) {
	t.Parallel()
	const empty = `{"lines":[],"returned":0,"total":0,"truncated":false}`
	tests := []struct {
		tool  string
		args  string
		reply string
		want  string
	}{
		{"workload_log_context", `{"workload_id":"w1","doc_id":"d1","since":"2026-11-03T08:00:00.000Z"}`, noHitsReply, empty},
		{"workload_logs", `{"workload_id":"w1"}`, noHitsReply, empty},
		{"workload_arc_logs", `{"workload_id":"w1"}`, "[" + noHitsReply + "," + noHitsReply + "]", "[" + empty + "," + empty + "]"},
		{"workload_events", `{"workload_id":"w1"}`, noHitsReply,
			`{"hits":{"hits":[],"total":{"value":0}},"returned":0,"took":1,"truncated":false}`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			b := newBackend(t, tc.reply)
			got, err := b.call(t, tc.tool, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != tc.want {
				t.Fatalf("got %s want %s", raw, tc.want)
			}
		})
	}
}

// A context cut for size keeps the lines nearest the document on both sides.
func TestWorkloadLogContext_LongReplyKeepsTheNearestLines(t *testing.T) {
	t.Parallel()
	b := newBackend(t, contextReply(wantMaxContextLines, wantMaxContextLines, strings.Repeat("c", 5000)))
	args := `{"workload_id":"w1","doc_id":"d1","since":"2026-11-03T08:00:00.000Z","limit":100}`
	if n := len(b.serve(t, "workload_log_context", args)); n > wantMaxResponseBytes {
		t.Fatalf("the client receives %d bytes, the budget is %d", n, wantMaxResponseBytes)
	}
	got, err := b.call(t, "workload_log_context", args)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if tr, _ := m["truncated"].(bool); !tr {
		t.Fatalf("a cut result must say so: %v returned of %v", m["returned"], m["total"])
	}
	nums := lineNumbers(t, got)
	if len(nums) < 2 || len(nums) >= 2*wantMaxContextLines || asInt(t, m["returned"]) != len(nums) {
		t.Fatalf("returned %v but holds %d lines", m["returned"], len(nums))
	}
	before := 0
	for i, n := range nums {
		if n < 0 {
			before++
		}
		if i > 0 && nums[i-1] >= n {
			t.Fatalf("lines must come out oldest first, got %v", nums)
		}
	}
	// The nearest k lines of an even context are k/2 on each side, give or take one.
	after := len(nums) - before
	if d := after - before; d < -1 || d > 1 || nums[0] != -before || nums[len(nums)-1] != after {
		t.Fatalf("want an unbroken run around the document, got %v", nums)
	}
}

func TestWorkloadArcLogs_EachSearchIsReshapedIntoLines(t *testing.T) {
	t.Parallel()
	msg := func(i int) string { return fmt.Sprintf("line %d", i) }
	b := newBackend(t, "["+openSearchReply(3, msg)+","+openSearchReply(1, msg)+"]")
	got, err := b.call(t, "workload_arc_logs", `{"workload_id":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := got.([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("want one result per search, got %v", got)
	}
	for i, want := range []int{3, 1} {
		m := asMap(t, parts[i])
		lines, _ := m["lines"].([]any)
		if asInt(t, m["total"]) != want || asInt(t, m["returned"]) != want || len(lines) != want {
			t.Fatalf("search %d: %v", i, m)
		}
		if tr, _ := m["truncated"].(bool); tr {
			t.Fatalf("a small reply must not be marked truncated: %v", m)
		}
		if msg, _ := asMap(t, lines[0])["message"].(string); msg != "line 0" {
			t.Fatalf("search %d: first line %v", i, lines[0])
		}
	}
}

func TestWorkloadArcLogs_LongRepliesAreBoundedTogether(t *testing.T) {
	t.Parallel()
	long := func(int) string { return strings.Repeat("a", 5000) }
	b := newBackend(t, "["+openSearchReply(wantMaxLogLimit, long)+","+openSearchReply(wantMaxLogLimit, long)+"]")
	args := `{"workload_id":"w1","limit":200}`
	if n := len(b.serve(t, "workload_arc_logs", args)); n > wantMaxResponseBytes {
		t.Fatalf("the client receives %d bytes, the budget is %d", n, wantMaxResponseBytes)
	}
	got, err := b.call(t, "workload_arc_logs", args)
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := got.([]any)
	if len(parts) != 2 {
		t.Fatalf("want one result per search, got %d", len(parts))
	}
	for i, part := range parts {
		m := asMap(t, part)
		lines, _ := m["lines"].([]any)
		if tr, _ := m["truncated"].(bool); !tr || len(lines) == 0 || len(lines) >= wantMaxLogLimit || asInt(t, m["returned"]) != len(lines) {
			t.Fatalf("search %d: truncated=%v returned=%v holds %d lines", i, m["truncated"], m["returned"], len(lines))
		}
	}
}

func TestWorkloadArcLogs_RepliesThatAreNotSearchHits(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{`{}`, `[]`, `[{}]`, `[{"hits":{}}]`} {
		b := newBackend(t, reply)
		if _, err := b.call(t, "workload_arc_logs", `{"workload_id":"w1"}`); err != nil {
			t.Fatalf("reply %s: %v", reply, err)
		}
	}
}

func TestWorkloadEvents_LongReplyIsBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("e", 5000)
	b := newBackend(t, openSearchReply(wantMaxLogLimit, func(int) string { return long }))
	got, err := b.call(t, "workload_events", `{"workload_id":"w1","limit":200}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(b.serve(t, "workload_events", `{"workload_id":"w1","limit":200}`)); n > wantMaxResponseBytes {
		t.Fatalf("the client receives %d bytes, the budget is %d", n, wantMaxResponseBytes)
	}
	m := asMap(t, got)
	if tr, _ := m["truncated"].(bool); !tr {
		t.Fatalf("a cut result must say so: %v", m["returned"])
	}
	hits := asMap(t, m["hits"])
	list, _ := hits["hits"].([]any)
	if len(list) == 0 || len(list) >= wantMaxLogLimit || asInt(t, m["returned"]) != len(list) {
		t.Fatalf("returned %v but kept %d of %d events", m["returned"], len(list), wantMaxLogLimit)
	}
	src := asMap(t, asMap(t, list[0])["_source"])
	if msg, _ := src["message"].(string); len([]rune(msg)) > wantMaxFieldChars+64 {
		t.Fatalf("an event message of %d chars got through", len([]rune(msg)))
	}
}

func TestWorkloadEvents_SmallReplyIsUntouched(t *testing.T) {
	t.Parallel()
	reply := openSearchReply(2, func(i int) string { return fmt.Sprintf("Back-off pulling image %d", i) })
	b := newBackend(t, reply)
	got, err := b.call(t, "workload_events", `{"workload_id":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if tr, _ := m["truncated"].(bool); tr {
		t.Fatalf("a small complete reply must not be marked truncated")
	}
	list, _ := asMap(t, m["hits"])["hits"].([]any)
	if len(list) != 2 {
		t.Fatalf("kept %d events", len(list))
	}
	if src := asMap(t, asMap(t, list[1])["_source"]); src["message"] != "Back-off pulling image 1" {
		t.Fatalf("event 1: %v", src)
	}
}

// A search that matched more than it returned is not complete, whatever the byte budget
// says. The reply says how many matched (hits.total.value); offset moves the window.
func TestSearchTools_TruncatedMeansMoreMatchedThanReturned(t *testing.T) {
	t.Parallel()
	withTotal := func(n int, total string) string {
		r := openSearchReply(n, func(i int) string { return fmt.Sprintf("m%d", i) })
		return strings.Replace(r, fmt.Sprintf(`"total":{"value":%d}`, n), `"total":{"value":`+total+`}`, 1)
	}
	noTotal := strings.Replace(openSearchReply(2, func(int) string { return "m" }), `"total":{"value":2},`, "", 1)
	tests := []struct {
		name  string
		reply string
		args  string
		want  bool
	}{
		{"all of them came back", withTotal(3, "3"), `{"workload_id":"w1"}`, false},
		{"more matched than came back", withTotal(3, "350"), `{"workload_id":"w1","limit":3}`, true},
		{"the last page is complete", withTotal(100, "200"), `{"workload_id":"w1","offset":100}`, false},
		{"a middle page is not", withTotal(100, "350"), `{"workload_id":"w1","offset":100}`, true},
		{"one short of the end", withTotal(100, "201"), `{"workload_id":"w1","offset":100}`, true},
		{"no total in the reply", noTotal, `{"workload_id":"w1"}`, false},
		{"a lower-bound total is never complete", withTotal(100, `10000,"relation":"gte"`), `{"workload_id":"w1","offset":9900}`, true},
		{"an exact total is", withTotal(100, `200,"relation":"eq"`), `{"workload_id":"w1","offset":100}`, false},
	}
	for _, tool := range []string{"workload_logs", "workload_events"} {
		for _, tc := range tests {
			tool, tc := tool, tc
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				b := newBackend(t, tc.reply)
				got, err := b.call(t, tool, tc.args)
				if err != nil {
					t.Fatal(err)
				}
				if tr, _ := asMap(t, got)["truncated"].(bool); tr != tc.want {
					t.Fatalf("truncated = %v, want %v", tr, tc.want)
				}
			})
		}
	}
}

// The budget is about the text the client receives, so characters that JSON escapes
// (< > & become \u003c, \u003e, \u0026) and the indentation count.
func TestBoundedReplies_BudgetIsMeasuredOnTheEncodedText(t *testing.T) {
	t.Parallel()
	escaped := strings.Repeat("<&>", 330) // 990 characters, 5940 bytes once encoded
	var nodeLines []string
	for i := 0; i < 1000; i++ {
		nodeLines = append(nodeLines, escaped)
	}
	nodeReply, _ := json.Marshal(map[string]any{"nodeId": "n1", "logs": nodeLines})
	tests := []struct {
		tool, args, reply string
	}{
		{"workload_logs", `{"workload_id":"w1","limit":200}`, openSearchReply(wantMaxLogLimit, func(int) string { return escaped })},
		{"workload_events", `{"workload_id":"w1","limit":200}`, openSearchReply(wantMaxLogLimit, func(int) string { return escaped })},
		{"node_pod_logs", `{"node_id":"n1","tail_lines":1000}`, string(nodeReply)},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			b := newBackend(t, tc.reply)
			text := b.serve(t, tc.tool, tc.args)
			if len(text) > wantMaxResponseBytes {
				t.Fatalf("the client receives %d bytes, the budget is %d", len(text), wantMaxResponseBytes)
			}
			if !strings.Contains(text, `"truncated": true`) {
				t.Fatalf("a cut result must say so")
			}
		})
	}
}

func TestNodePodLogs_ReplyKeepsTheNewestLines(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := 0; i < 5000; i++ {
		lines = append(lines, fmt.Sprintf("log line %d %s", i, strings.Repeat("y", 3000)))
	}
	raw, _ := json.Marshal(map[string]any{"clusterId": "c1", "nodeId": "n1", "podId": "p1", "logs": lines})
	b := newBackend(t, string(raw))
	got, err := b.call(t, "node_pod_logs", `{"node_id":"n1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(b.serve(t, "node_pod_logs", `{"node_id":"n1"}`)); n > wantMaxResponseBytes {
		t.Fatalf("the client receives %d bytes, the budget is %d", n, wantMaxResponseBytes)
	}
	m := asMap(t, got)
	if m["nodeId"] != "n1" || m["podId"] != "p1" {
		t.Fatalf("identity fields were lost: %v", m)
	}
	if tr, _ := m["truncated"].(bool); !tr {
		t.Fatalf("a cut result must say so")
	}
	kept, _ := m["logs"].([]any)
	if len(kept) == 0 || len(kept) > wantMaxTailLines {
		t.Fatalf("kept %d lines", len(kept))
	}
	last, _ := kept[len(kept)-1].(string)
	if !strings.HasPrefix(last, "log line 4999 ") {
		t.Fatalf("the newest line must survive and stay last, last kept = %.20q", last)
	}
	prev, _ := kept[len(kept)-2].(string)
	if !strings.HasPrefix(prev, "log line 4998 ") {
		t.Fatalf("lines must keep their order, second to last = %.20q", prev)
	}
	for _, l := range kept {
		if n := len([]rune(l.(string))); n > wantMaxFieldChars+64 {
			t.Fatalf("a line of %d chars got through", n)
		}
	}
}

// The backend splits the log text on newlines and applies tail_lines itself, so a full
// reply to tail_lines=200 holds 200 lines and the empty string after the final newline.
func TestNodePodLogs_TrailingNewlineIsNotALine(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := 0; i < 200; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	raw, _ := json.Marshal(map[string]any{"nodeId": "n1", "logs": append(lines, "")})
	b := newBackend(t, string(raw))
	got, err := b.call(t, "node_pod_logs", `{"node_id":"n1","tail_lines":200}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	kept, _ := m["logs"].([]any)
	if len(kept) != 200 || kept[0] != "line 0" || kept[199] != "line 199" {
		t.Fatalf("want the 200 lines the backend returned, got %d lines from %v to %v", len(kept), kept[0], kept[len(kept)-1])
	}
	if tr, _ := m["truncated"].(bool); tr {
		t.Fatalf("the backend returned exactly what was asked for and the reply says lines were left out")
	}
}

func TestNodePodLogs_ShortReplyIsUntouched(t *testing.T) {
	t.Parallel()
	b := newBackend(t, `{"clusterId":"c1","nodeId":"n1","podId":"p1","logs":["a","b","c"]}`)
	got, err := b.call(t, "node_pod_logs", `{"node_id":"n1"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if tr, _ := m["truncated"].(bool); tr {
		t.Fatalf("a short complete reply must not be marked truncated")
	}
	if fmt.Sprint(m["logs"]) != "[a b c]" {
		t.Fatalf("logs: %v", m["logs"])
	}
}

// ---------------------------------------------------------------------------------------
// Which tools only read. The approval gate in front of the MCP server is meant to hold
// every tool except a named read-only set, so this set has to be exactly right.

var wantReadOnlyTools = []string{
	"addon_get", "addon_list",
	"apikey_current", "apikey_list",
	"cluster_get", "cluster_gpu_stats", "cluster_list", "cluster_logs", "cluster_ops_exec", "cluster_storage_nodes",
	"fault_list",
	"flavor_avail", "flavor_get", "flavor_list",
	"node_export", "node_get", "node_list", "node_ops_exec", "node_pod_logs", "node_reboot_logs", "node_status",
	"opsjob_get", "opsjob_list",
	"secret_get", "secret_list",
	"service_logs",
	"user_get", "user_list", "user_self", "user_settings_get", "user_workspaces",
	"workload_arc_logs", "workload_events", "workload_get", "workload_list", "workload_log_context", "workload_logs",
	"workload_pending_reason", "workload_pod_containers", "workload_pod_logs", "workload_service",
	"workspace_catalog", "workspace_effective_policy", "workspace_get", "workspace_list", "workspace_member_policies", "workspace_members",
}

var wantStateChangingTools = []string{
	"addon_create", "addon_delete", "addon_update",
	"apikey_create", "apikey_delete",
	"cluster_create", "cluster_delete", "cluster_manage_nodes", "cluster_update",
	"fault_delete", "fault_stop",
	"node_batch_delete", "node_create", "node_delete", "node_reboot", "node_retry", "node_update",
	"opsjob_create", "opsjob_delete", "opsjob_stop",
	"secret_create", "secret_delete", "secret_update",
	"user_settings_update", "user_update",
	"workload_batch_delete", "workload_batch_stop", "workload_create", "workload_delete",
	"workload_logs_download", "workload_resume", "workload_stop", "workload_update",
	"workspace_batch_member_policies", "workspace_create", "workspace_delete", "workspace_manage_nodes", "workspace_scale",
	"workspace_set_important_user", "workspace_set_member_policy", "workspace_set_tiers", "workspace_update", "workspace_update_teams",
}

// listedTools returns what a client sees from tools/list: name -> annotations.
func listedTools(t *testing.T) map[string]map[string]any {
	t.Helper()
	srv := mcpserver.New()
	srv.RegisterTools(RegisterAllTools())
	raw, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Annotations map[string]any `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, tl := range resp.Result.Tools {
		out[tl.Name] = tl.Annotations
	}
	return out
}

func TestToolsList_ReadOnlyHintMatchesTheClassification(t *testing.T) {
	t.Parallel()
	listed := listedTools(t)
	readOnly := map[string]bool{}
	for _, n := range wantReadOnlyTools {
		readOnly[n] = true
	}
	for _, n := range wantStateChangingTools {
		if readOnly[n] {
			t.Fatalf("%s is in both lists", n)
		}
	}
	if len(listed) != len(wantReadOnlyTools)+len(wantStateChangingTools) {
		var got []string
		for n := range listed {
			got = append(got, n)
		}
		sort.Strings(got)
		t.Fatalf("every tool must be classified exactly once: %d tools listed, %d classified:\n%v",
			len(listed), len(wantReadOnlyTools)+len(wantStateChangingTools), got)
	}
	for _, n := range wantReadOnlyTools {
		ann, ok := listed[n]
		if !ok {
			t.Errorf("read-only tool %s is not served", n)
			continue
		}
		if v, _ := ann["readOnlyHint"].(bool); !v {
			t.Errorf("%s must carry readOnlyHint=true, annotations=%v", n, ann)
		}
	}
	for _, n := range wantStateChangingTools {
		ann, ok := listed[n]
		if !ok {
			t.Errorf("state-changing tool %s is not served", n)
			continue
		}
		if v, _ := ann["readOnlyHint"].(bool); v {
			t.Errorf("%s changes state and must not claim readOnlyHint, annotations=%v", n, ann)
		}
	}
}

// isReadRequest says whether an API request cannot change state. Several POST routes are
// reads: the searches for events, logs, the context of a log line, the runner
// controller's log and the logs of a platform service take their query as a body; the
// operations-agent ops-exec routes run an allowlisted read-only command over SSH.
func isReadRequest(r recordedRequest) bool {
	if r.Method == http.MethodGet {
		return true
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.Path, "/service/") && strings.HasSuffix(r.Path, "/logs") {
		return true
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/ops-exec") {
		return true
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Path, "/workloads/") {
		return false
	}
	for _, suffix := range []string{"/events", "/logs", "/context", "/arclogs"} {
		if strings.HasSuffix(r.Path, suffix) {
			return true
		}
	}
	return false
}

// TestReadOnlyHint_IsTrueOfWhatTheToolsDo runs every tool against a recording backend.
// A tool that claims readOnlyHint must only issue read requests; a tool that does not
// must issue at least one request that is not a read, or it would be held for nothing.
func TestReadOnlyHint_IsTrueOfWhatTheToolsDo(t *testing.T) {
	t.Parallel()
	listed := listedTools(t)
	for _, tl := range RegisterAllTools() {
		tl := tl
		t.Run(tl.Name, func(t *testing.T) {
			t.Parallel()
			b := newBackend(t, `{}`)
			if _, err := b.call(t, tl.Name, string(minimalArgsForTool(tl.Name))); err != nil {
				t.Fatal(err)
			}
			reqs := b.requests()
			if len(reqs) == 0 {
				t.Fatal("the tool made no API request")
			}
			allReads := true
			for _, r := range reqs {
				if !isReadRequest(r) {
					allReads = false
				}
			}
			claimsReadOnly, _ := listed[tl.Name]["readOnlyHint"].(bool)
			if claimsReadOnly && !allReads {
				t.Fatalf("%s claims readOnlyHint but sent %+v", tl.Name, reqs)
			}
			if !claimsReadOnly && allReads {
				t.Fatalf("%s only reads (%+v) but is not marked read-only", tl.Name, reqs)
			}
		})
	}
}

// A cut result must be an unbroken run from the start of what the API returned (from the
// end for the node log): a short entry further on must not slip in after longer ones were
// dropped, or the reader sees a gap it cannot tell from the real log.
func TestBoundedReplies_KeepAnUnbrokenRun(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("z", 5000)
	mixed := func(i int) string {
		if i == wantMaxLogLimit-1 {
			return "SHORT-LAST-ENTRY"
		}
		return long
	}
	for _, tool := range []string{"workload_logs", "workload_events"} {
		b := newBackend(t, openSearchReply(wantMaxLogLimit, mixed))
		got, err := b.call(t, tool, `{"workload_id":"w1","limit":200}`)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(got)
		if tr, _ := asMap(t, got)["truncated"].(bool); !tr {
			t.Fatalf("%s: the reply was cut and must say so", tool)
		}
		if strings.Contains(string(raw), "SHORT-LAST-ENTRY") {
			t.Fatalf("%s: an entry after the cut slipped in", tool)
		}
	}

	var lines []string
	for i := 0; i < 2000; i++ {
		if i == 0 {
			lines = append(lines, "SHORT-FIRST-LINE")
			continue
		}
		lines = append(lines, strings.Repeat("z", 3000))
	}
	raw, _ := json.Marshal(map[string]any{"nodeId": "n1", "logs": lines})
	b := newBackend(t, string(raw))
	got, err := b.call(t, "node_pod_logs", `{"node_id":"n1","tail_lines":1000}`)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(got)
	if strings.Contains(string(out), "SHORT-FIRST-LINE") {
		t.Fatalf("a line before the cut slipped in")
	}
}

// ---------------------------------------------------------------------------------------
// The skill is the other half of this change: what it names has to exist.

func skillFiles(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "..", "..", "skills", "primus-safe")
	out := map[string]string{}
	for _, f := range []string{"SKILL.md", "references/api-cheatsheet.md", "references/troubleshooting.md"} {
		raw, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		out[f] = string(raw)
	}
	return out
}

// TestSkill_NamesOnlyToolsAndArgumentsThatExist checks every code span in the skill that
// is shaped like a SaFE tool or argument name (workload_..., node_id, ...) against what the
// server registers, so a renamed or invented tool cannot linger in the text.
func TestSkill_NamesOnlyToolsAndArgumentsThatExist(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, tl := range RegisterAllTools() {
		known[tl.Name] = true
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for arg := range props {
			known[arg] = true
		}
	}
	span := regexp.MustCompile("`((?:cluster|workspace|flavor|node|workload|opsjob|apikey|secret|user|pod|tail|since|dispatch|keywords)_?[a-z_]*)`")
	for name, text := range skillFiles(t) {
		matched := 0
		for _, m := range span.FindAllStringSubmatch(text, -1) {
			matched++
			tok := m[1]
			if !strings.Contains(tok, "_") && tok != "keywords" {
				continue // a plain word such as `node`, not a name
			}
			if !known[tok] {
				t.Errorf("%s names %q, which is neither a tool nor a tool argument", name, tok)
			}
		}
		if name == "SKILL.md" && matched < 30 {
			t.Errorf("the check found only %d names in %s; the pattern no longer matches the text", matched, name)
		}
	}
}

// Every tool the server registers that the skill can use should be reachable from the skill
// text, or the model will never learn of it.
func TestSkill_MentionsEveryTool(t *testing.T) {
	t.Parallel()
	all := ""
	for _, text := range skillFiles(t) {
		all += text
	}
	for _, tl := range RegisterAllTools() {
		if !strings.Contains(all, "`"+tl.Name+"`") {
			t.Errorf("tool %s is not mentioned anywhere in the skill", tl.Name)
		}
	}
}

// curl is for one thing only: saving a whole log to a file.
func TestSkill_CurlOnlyForTheLogDownload(t *testing.T) {
	t.Parallel()
	for name, text := range skillFiles(t) {
		for i, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "curl") && !strings.Contains(line, "logs/download") && !strings.Contains(line, "do not fall back to curl") {
				t.Errorf("%s:%d tells the reader to use curl: %q", name, i+1, line)
			}
		}
	}
}

// The assistant that answers a SaFE user from these tools read "my workloads" as every workload of the workspace (no user_id) and
// the per-node figure of flavor_avail as the GPUs a workspace has free. The descriptions of a tool and of its arguments are what steer a model's call, so the two say
// which field answers: user_id from user_self for a user's own workloads, and availQuota of workspace_get for what a workspace has left.
func TestToolDescriptions_NameTheFieldThatAnswers(t *testing.T) {
	t.Parallel()
	found := map[string]*mcpserver.MCPTool{}
	for _, tl := range RegisterAllTools() {
		found[tl.Name] = tl
	}
	list, avail := found["workload_list"], found["flavor_avail"]
	if list == nil || avail == nil {
		t.Fatalf("workload_list or flavor_avail is not served: %v %v", list, avail)
	}
	props, _ := list.InputSchema["properties"].(map[string]any)
	userID, _ := props["user_id"].(map[string]any)
	userIDDesc, _ := userID["description"].(string)
	for _, want := range []string{"Without user_id", "not limited to the caller's own workloads", "the workspace_id given", "other users' included", "one page at a time", `"my workloads"`, "user_self", "as user_id"} {
		if !strings.Contains(list.Description, want) {
			t.Errorf("workload_list description lacks %q: %s", want, list.Description)
		}
	}
	for _, want := range []string{"user_self", "not limited to the caller's own workloads"} {
		if !strings.Contains(userIDDesc, want) {
			t.Errorf("workload_list's user_id argument lacks %q: %s", want, userIDDesc)
		}
	}
	for _, want := range []string{"one node of a flavor", "capacity per node minus the configured reserves", "per-node figure", "not the free resources of a workspace",
		"availQuota of workspace_get"} {
		if !strings.Contains(avail.Description, want) {
			t.Errorf("flavor_avail description lacks %q: %s", want, avail.Description)
		}
	}
	if strings.Contains(avail.Description, "still free") {
		t.Errorf("flavor_avail is not a free-resources figure: %s", avail.Description)
	}
}

// The tool skill said the same wrong thing as the old description: free capacity of a flavor.
func TestSkill_FlavorAvailIsPerNodeAndMyWorkloadsNeedTheUserID(t *testing.T) {
	t.Parallel()
	for name, text := range skillFiles(t) {
		if strings.Contains(text, "resources still free for that flavor") || strings.Contains(text, "free capacity of one") {
			t.Errorf("%s still calls flavor_avail a free-resources figure", name)
		}
	}
	files := skillFiles(t)
	if !strings.Contains(files["SKILL.md"], "`availQuota` of `workspace_get`") || !strings.Contains(files["SKILL.md"], "\"my workloads\" is `user_id` from `user_self`") {
		t.Errorf("SKILL.md does not say where a workspace's remaining quota and a user's own workloads come from")
	}
}

// Cutting text, or applying the tail, is a reason to say truncated even when nothing was
// dropped for size.
func TestBoundedReplies_CutTextAndTailAreReported(t *testing.T) {
	t.Parallel()
	one := openSearchReply(1, func(int) string { return strings.Repeat("q", wantMaxFieldChars+500) })
	for _, tool := range []string{"workload_logs", "workload_events"} {
		b := newBackend(t, one)
		got, err := b.call(t, tool, `{"workload_id":"w1"}`)
		if err != nil {
			t.Fatal(err)
		}
		if tr, _ := asMap(t, got)["truncated"].(bool); !tr {
			t.Fatalf("%s: a message was cut and the reply says it is complete", tool)
		}
	}

	var lines []string
	for i := 0; i < 300; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	raw, _ := json.Marshal(map[string]any{"nodeId": "n1", "logs": lines})
	b := newBackend(t, string(raw))
	got, err := b.call(t, "node_pod_logs", `{"node_id":"n1","tail_lines":200}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	kept, _ := m["logs"].([]any)
	if len(kept) != 200 || kept[0] != "line 100" || kept[199] != "line 299" {
		t.Fatalf("the last 200 lines were not kept in order: %d lines, first %v", len(kept), kept[0])
	}
	if tr, _ := m["truncated"].(bool); !tr {
		t.Fatalf("older lines were left out and the reply says it is complete")
	}

	long, _ := json.Marshal(map[string]any{"nodeId": "n1", "logs": []string{strings.Repeat("q", wantMaxFieldChars+500)}})
	b = newBackend(t, string(long))
	got, err = b.call(t, "node_pod_logs", `{"node_id":"n1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if tr, _ := asMap(t, got)["truncated"].(bool); !tr {
		t.Fatalf("a line was cut and the reply says it is complete")
	}
}

func TestWorkloadLogs_SaysWhenTotalIsOnlyALowerBound(t *testing.T) {
	t.Parallel()
	reply := strings.Replace(openSearchReply(2, func(int) string { return "m" }), `"total":{"value":2}`, `"total":{"value":10000,"relation":"gte"}`, 1)
	b := newBackend(t, reply)
	got, err := b.call(t, "workload_logs", `{"workload_id":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if lb, _ := asMap(t, got)["totalIsLowerBound"].(bool); !lb {
		t.Fatalf("total 10000 with relation gte must be flagged as a lower bound: %v", got)
	}
	b = newBackend(t, openSearchReply(2, func(int) string { return "m" }))
	got, err = b.call(t, "workload_logs", `{"workload_id":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := asMap(t, got)["totalIsLowerBound"]; ok {
		t.Fatalf("an exact total must not be flagged: %v", got)
	}
}

// A table row of the skill says which tool answers a question; the filters named in the
// question cell must be arguments of a tool in the answer cell, and the arguments the
// answer cell names must belong to the tool they follow.
func TestSkill_TableRowsNameArgumentsOfTheirTools(t *testing.T) {
	t.Parallel()
	args := map[string]map[string]bool{} // tool -> its arguments
	anyArg := map[string]bool{}
	for _, tl := range RegisterAllTools() {
		args[tl.Name] = map[string]bool{}
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for a := range props {
			args[tl.Name][a] = true
			anyArg[a] = true
		}
	}
	span := regexp.MustCompile("`([a-z_]+)`")
	rows := 0
	for _, line := range strings.Split(skillFiles(t)["SKILL.md"], "\n") {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if !strings.HasPrefix(line, "|") || len(cells) != 2 {
			continue
		}
		var tools []string
		for _, m := range span.FindAllStringSubmatch(cells[1], -1) {
			if _, ok := args[m[1]]; ok {
				tools = append(tools, m[1])
			}
		}
		if len(tools) == 0 {
			continue
		}
		rows++
		for _, cell := range cells {
			for _, m := range span.FindAllStringSubmatch(cell, -1) {
				tok := m[1]
				if _, isTool := args[tok]; isTool || !anyArg[tok] {
					continue
				}
				accepted := false
				for _, tool := range tools {
					accepted = accepted || args[tool][tok]
				}
				if !accepted {
					t.Errorf("row %q names %q, which none of %v accepts", strings.TrimSpace(line), tok, tools)
				}
			}
		}
	}
	if rows < 10 {
		t.Errorf("the check found only %d table rows; the pattern no longer matches the table", rows)
	}
}
