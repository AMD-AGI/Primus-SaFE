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

// addon_list leaves the Helm values and notes out; addon_get returns them.
func TestAddonList_LeavesTheValuesOut(t *testing.T) {
	t.Parallel()
	const item = `{"name":"a1","template":"t.1","values":"HELM","status":{"status":"deployed","values":"HELM","notes":"HELM"}}`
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
