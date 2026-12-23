// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
)

// secret_get passes on the names of the parameters of a secret of every type, never a value.
func TestSecretGet_NeverReturnsAValue(t *testing.T) {
	t.Parallel()
	const value = "VkFMVUU="
	tests := []struct {
		secretType v1.SecretType
		params     []map[view.SecretParam]string
		want       string
	}{
		{v1.SecretImage, []map[view.SecretParam]string{{view.ServerParam: "docker.io", view.UserNameParam: value, view.PasswordParam: value}},
			`[{"keys":["password","server","username"],"server":"docker.io"}]`},
		{v1.SecretSSH, []map[view.SecretParam]string{{view.UserNameParam: value, view.PrivateKeyParam: value, view.PublicKeyParam: value}},
			`[{"keys":["privateKey","publicKey","username"]}]`},
		{v1.SecretGeneral, []map[view.SecretParam]string{{"server": value, "token": value}}, `[{"keys":["server","token"]}]`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(string(tc.secretType), func(t *testing.T) {
			t.Parallel()
			reply, err := json.Marshal(view.GetSecretResponse{
				SecretResponseItem: view.SecretResponseItem{SecretId: "s1", SecretName: "reg", Type: string(tc.secretType), WorkspaceIds: []string{"ws1"}},
				Params:             tc.params,
				Labels:             map[string]string{"env": "dev"},
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := newBackend(t, string(reply)).call(t, "secret_get", `{"secret_id":"s1"}`)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(got)
			if strings.Contains(string(raw), value) {
				t.Fatalf("a value is returned: %s", raw)
			}
			m := asMap(t, got)
			if params, _ := json.Marshal(m["params"]); string(params) != tc.want {
				t.Fatalf("params: got %s want %s", params, tc.want)
			}
			if m["secretId"] != "s1" || fmt.Sprint(m["workspaceIds"]) != "[ws1]" || fmt.Sprint(m["labels"]) != "map[env:dev]" {
				t.Fatalf("the description of the secret is not passed on: %s", raw)
			}
		})
	}
}

// opsjob_list filters by every type opsjob_create creates.
func TestOpsjobTypes_ListTakesWhatCreateTakes(t *testing.T) {
	t.Parallel()
	types := func(tool string) string {
		props, _ := findTool(t, tool).InputSchema["properties"].(map[string]any)
		typ, _ := props["type"].(map[string]any)
		return fmt.Sprint(typ["enum"])
	}
	if list, create := types("opsjob_list"), types("opsjob_create"); list != create {
		t.Fatalf("opsjob_list takes %s, opsjob_create %s", list, create)
	}
}

// addon_list leaves the Helm values, notes and status description out; addon_get returns them.
func TestAddonList_LeavesTheValuesOut(t *testing.T) {
	t.Parallel()
	const item = `{"name":"a1","template":"t.1","values":"HELM","status":{"status":"deployed","values":"HELM","notes":"HELM","description":"error calling fail: VALUE"}}`
	got, err := newBackend(t, `{"totalCount":1,"items":[`+item+`]}`).call(t, "addon_list", `{"cluster_id":"c1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(got); string(raw) != `{"items":[{"name":"a1","status":{"status":"deployed"},"template":"t.1"}],"totalCount":1}` {
		t.Fatalf("got %s", raw)
	}
	got, err = newBackend(t, item).call(t, "addon_get", `{"cluster_id":"c1","addon_id":"a1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if asMap(t, got)["values"] != "HELM" {
		t.Fatalf("addon_get must return the values: %v", got)
	}
}

// user_list returns at most limit users within the size budget and says when it left some out.
func TestUserList_IsBounded(t *testing.T) {
	t.Parallel()
	users := func(n, size int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id":"u%d","name":%q}`, i, strings.Repeat("n", size))
		}
		return fmt.Sprintf(`{"totalCount":%d,"items":[%s]}`, n, strings.Join(items, ","))
	}
	tests := []struct {
		name, args string
		reply      string
		returned   int
		truncated  bool
	}{
		{"all fit", `{}`, users(3, 5), 3, false},
		{"default limit", `{}`, users(60, 5), 50, true},
		{"given limit", `{"limit":2}`, users(3, 5), 2, true},
		{"no user", `{}`, `{"totalCount":0}`, -1, false},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := newBackend(t, tc.reply).call(t, "user_list", tc.args)
			if err != nil {
				t.Fatal(err)
			}
			m := asMap(t, got)
			if tc.returned < 0 {
				if len(m) != 1 {
					t.Fatalf("a reply without items must pass as it is: %v", m)
				}
				return
			}
			items, _ := m["items"].([]any)
			if len(items) != tc.returned || asInt(t, m["returned"]) != tc.returned || m["truncated"] != tc.truncated {
				t.Fatalf("got %d items, returned %v, truncated %v", len(items), m["returned"], m["truncated"])
			}
		})
	}
	text := newBackend(t, users(500, 2000)).serve(t, "user_list", `{"limit":500}`)
	if len(text) > wantMaxResponseBytes {
		t.Fatalf("the reply has %d bytes, more than %d", len(text), wantMaxResponseBytes)
	}
}

// A path argument stays one segment of the path: one that a server or proxy would resolve against
// the path is refused.
func TestPathArguments_AreOneSegment(t *testing.T) {
	t.Parallel()
	for _, id := range []string{".", ".."} {
		for tool, args := range map[string]string{
			"addon_delete":        `{"cluster_id":"c1","addon_id":"` + id + `"}`,
			"cluster_delete":      `{"cluster_id":"` + id + `"}`,
			"user_settings_get":   `{"user_id":"` + id + `"}`,
			"cluster_get":         `{"cluster_id":"c1/` + id + `/c2"}`,
			"workspace_delete":    `{"workspace_id":"%2e` + strings.Repeat("%2E", len(id)-1) + `/clusters/c1"}`,
			"workspace_set_tiers": `{"workspace_id":"` + id + `"}`,
		} {
			b := newBackend(t, `{}`)
			if _, err := b.call(t, tool, args); err == nil || len(b.requests()) != 0 {
				t.Fatalf("%s %s: err %v, requests %v", tool, args, err, b.requests())
			}
		}
	}
	// The router matches the decoded path, so an escaped separator would reach another route.
	for tool, args := range map[string]string{
		"user_get":               `{"user_id":"self/settings"}`,
		"cluster_get":            `{"cluster_id":"c1/addons"}`,
		"cluster_update":         `{"cluster_id":"c1/addons/a1"}`,
		"cluster_delete":         `{"cluster_id":"c1/addons/a1"}`,
		"cluster_manage_nodes":   `{"cluster_id":"c1/x","node_ids":["n1"],"action":"add"}`,
		"cluster_logs":           `{"cluster_id":"c1/x"}`,
		"workspace_get":          `{"workspace_id":"ws1/members"}`,
		"workspace_update":       `{"workspace_id":"ws1/x"}`,
		"workspace_scale":        `{"workspace_id":"ws1/x","replica":1}`,
		"workspace_manage_nodes": `{"workspace_id":"ws1/x","node_ids":["n1"],"action":"add"}`,
		"workspace_delete":       `{"workspace_id":"ws1/members/u1/important"}`,
		"flavor_get":             `{"flavor_id":"f1/avail"}`,
		"workload_get":           `{"workload_id":"w1/service"}`,
	} {
		b := newBackend(t, `{}`)
		if _, err := b.call(t, tool, args); err == nil || len(b.requests()) != 0 {
			t.Fatalf("%s %s: err %v, requests %v", tool, args, err, b.requests())
		}
	}
	b := newBackend(t, `{}`)
	if _, err := b.call(t, "addon_get", `{"cluster_id":"c1","addon_id":"c1-ns-a..b.1"}`); err != nil {
		t.Fatal(err)
	}
}

// The personal limits of a member are replaced as a whole, so a name the API does not know is
// refused instead of being dropped.
func TestMemberPolicy_RefusesUnknownLimits(t *testing.T) {
	t.Parallel()
	for personal, name := range map[string]string{
		`{"max_resources":{"gpu":"16"}}`: "max_resources",
		`{"maxResources":{"gpus":"16"}}`: "gpus",
	} {
		b := newBackend(t, `{}`)
		_, err := b.call(t, "workspace_set_member_policy", `{"workspace_id":"ws1","user_id":"u1","personal":`+personal+`}`)
		if err == nil || !strings.Contains(err.Error(), name) || len(b.requests()) != 0 {
			t.Fatalf("%s: err %v, requests %v", personal, err, b.requests())
		}
	}
	b := newBackend(t, `{}`)
	if _, err := b.call(t, "workspace_set_member_policy", `{"workspace_id":"ws1","user_id":"u1","personal":{}}`); err != nil || len(b.requests()) != 1 {
		t.Fatalf("an empty object removes the limits: %v", err)
	}
}

// A number given as a string is sent on for the API to refuse, not left out.
func TestNumberArguments_AreNotDropped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ tool, args, field string }{
		{"opsjob_create", `{"name":"p","type":"preflight","inputs":[{"name":"cluster","value":"c1"}],"replica":"2"}`, "replica"},
		{"cluster_update", `{"cluster_id":"c1","kubelet_max_pods":"200"}`, "kubeletMaxPods"},
	} {
		b := newBackend(t, `{}`)
		if _, err := b.call(t, tc.tool, tc.args); err != nil {
			t.Fatal(err)
		}
		if got := b.requests()[0].Body; asMap(t, got)[tc.field] == nil {
			t.Fatalf("%s: %s is not sent: %v", tc.tool, tc.field, got)
		}
	}
}

// fault_list returns what fits the size budget and says when it left faults out.
func TestFaultList_IsBounded(t *testing.T) {
	t.Parallel()
	items := make([]string, 400)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"f%d","message":%q}`, i, strings.Repeat("m", 500))
	}
	got, err := newBackend(t, `{"totalCount":900,"items":[`+strings.Join(items, ",")+`]}`).call(t, "fault_list", `{"limit":400}`)
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, got)
	if n := asInt(t, m["returned"]); m["truncated"] != true || n == 0 || n >= 400 || asInt(t, m["totalCount"]) != 900 || encodedSize(got) > maxResultBytes {
		t.Fatalf("returned %v truncated %v total %v size %d", m["returned"], m["truncated"], m["totalCount"], encodedSize(got))
	}
}

// fault_list asks the API for at most 500 faults, including when the limit arrives as a string.
func TestFaultList_LimitIsClamped(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		`{"limit":1000000}`:    "500",
		`{"limit":"1000000"}`:  "500",
		`{"limit":20}`:         "20",
		`{}`:                   "",
	} {
		b := newBackend(t, `{"totalCount":0,"items":[]}`)
		if _, err := b.call(t, "fault_list", args); err != nil {
			t.Fatal(err)
		}
		if got := b.requests()[0].Query.Get("limit"); got != want {
			t.Fatalf("%s: limit %q, want %q", args, got, want)
		}
	}
	if _, err := newBackend(t, `{"totalCount":0,"items":[]}`).call(t, "fault_list", `{"limit":"nope"}`); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("string that is no integer must be refused: %v", err)
	}
}
