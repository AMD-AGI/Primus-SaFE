// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

func secretTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		secretList(),
		secretGet(),
		secretCreate(),
		secretUpdate(),
		secretDelete(),
	}
}

func secretList() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "secret_list",
		Description: "List the secrets the caller can see: id, name, type, workspaces and owner. Never returns a secret's value. " +
			"Use it to check that a workspace has the image-pull or SSH secret a workload needs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"type":         prop("string", "Secret type, e.g. ssh, image, general; comma separated for several"),
				"workspace_id": prop("string", "Only secrets of this workspace"),
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			q := url.Values{}
			setQuery(q, p, "type", "type")
			setQuery(q, p, "workspace_id", "workspaceId")
			suffix := ""
			if len(q) > 0 {
				suffix = "?" + q.Encode()
			}
			return APICall(ctx, http.MethodGet, "/secrets"+suffix, nil)
		},
	}
}

func secretGet() *mcpserver.MCPTool {
	return restTool("secret_get",
		"Get one secret: id, name, type, workspaces, owner, labels, and for each entry the names of its parameters (`keys`), "+
			"with the registry server of an image secret. Never returns a secret's value.",
		map[string]any{"secret_id": prop("string", "Secret ID")},
		restCall{method: http.MethodGet, path: "/secrets/%s", pathArgs: []string{"secret_id"}, reply: withoutSecretValues})
}

// secretFields are the fields of a secret that are passed on, besides its parameters.
var secretFields = []string{"secretId", "secretName", "type", "workspaceIds", "creationTime", "userId", "userName"}

// withoutSecretValues describes a secret by the fields known to hold no value: the ones of
// secretFields, the labels, the parameter names of each entry and the registry server of an
// image secret. Anything else in the reply is left out.
func withoutSecretValues(_ map[string]any, out any) any {
	secret, _ := out.(map[string]any)
	r := map[string]any{}
	for _, f := range secretFields {
		if v, ok := secret[f]; ok {
			r[f] = v
		}
	}
	if v, ok := secret["Labels"]; ok && v != nil {
		r["labels"] = v
	}
	params, _ := secret["params"].([]any)
	entries := make([]any, 0, len(params))
	for _, it := range params {
		param, _ := it.(map[string]any)
		keys := make([]string, 0, len(param))
		for k := range param {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		entry := map[string]any{"keys": keys}
		if server := getStr(param, "server"); server != "" && secret["type"] == string(v1.SecretImage) {
			entry["server"] = server
		}
		entries = append(entries, entry)
	}
	r["params"] = entries
	return r
}

// secretParamsProp describes the parameters of a secret.
func secretParamsProp(desc string) map[string]any {
	return propArray(propObject(map[string]any{}, ""), desc+"Entries by type. image: {server, username, password}, one entry for each registry. "+
		"ssh: one entry {username, password} or {username, privateKey, publicKey}. general: one entry of any names. "+
		"password, privateKey, publicKey and every value of a general secret are Base64 encoded, and one that does not decode is refused; server and username are plain text")
}

func secretCreate() *mcpserver.MCPTool {
	return restTool("secret_create",
		"Create a secret and return its ID. The values given here pass through the conversation of the caller: "+
			"use it only when the user asked for it and supplied the values, and never repeat them.",
		map[string]any{
			"name":          prop("string", "Secret name, which is also its ID: lowercase letters, digits, '-' and '.'"),
			"type":          propEnum("string", "Secret type", []string{string(v1.SecretImage), string(v1.SecretSSH), string(v1.SecretGeneral)}),
			"params":        secretParamsProp(""),
			"workspace_ids": propArray(prop("string", ""), "Workspaces the secret belongs to"),
			"labels":        propObject(map[string]any{}, "Labels as key-value pairs. Keys must not start with 'primus-safe.'"),
		},
		restCall{method: http.MethodPost, path: "/secrets", required: []string{"name", "type", "params"},
			body: []bodyField{{"name", "name"}, {"type", "type"}, {"params", "params"}, {"workspace_ids", "workspaceIds"}, {"labels", "labels"}}})
}

func secretUpdate() *mcpserver.MCPTool {
	return restTool("secret_update",
		"Change the workspaces or the values of a secret. An argument left out is not changed. "+
			"The values given here pass through the conversation of the caller: never repeat them.",
		map[string]any{
			"secret_id":     prop("string", "Secret ID"),
			"workspace_ids": propArray(prop("string", ""), "Workspaces the secret belongs to; replaces the whole list"),
			"params":        secretParamsProp("New values, at least one entry; replaces all entries of the secret. "),
		},
		restCall{method: http.MethodPatch, path: "/secrets/%s", pathArgs: []string{"secret_id"},
			body: []bodyField{{"workspace_ids", "workspaceIds"}, {"params", "params"}}})
}

func secretDelete() *mcpserver.MCPTool {
	return restTool("secret_delete",
		"Delete a secret, from the clusters it was copied to as well. Workloads that name it can no longer use it.",
		map[string]any{"secret_id": prop("string", "Secret ID")},
		restCall{method: http.MethodDelete, path: "/secrets/%s", pathArgs: []string{"secret_id"}})
}
