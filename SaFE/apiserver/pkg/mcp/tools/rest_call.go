// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

// restCall describes a tool that is one request to the REST API.
type restCall struct {
	method string
	// path holds one %s for each of pathArgs.
	path string
	// pathArgs are the arguments that go into the path, escaped. Each is required.
	pathArgs []string
	// required are the other arguments the call cannot do without. An empty string counts as
	// given, an empty list does not. Do not repeat pathArgs here: restTool already prepends them.
	required []string
	// check validates the arguments beyond that, and may adjust them; nil takes them as they are.
	check func(p map[string]any) error
	// query and body are the arguments sent as query parameters and as fields of the JSON body.
	// A call without body fields sends no body.
	query []bodyField
	body  []bodyField
	// reply reshapes what the API answered; nil returns it as it is.
	reply func(p map[string]any, out any) any
	// timeout, when set, is the HTTP client deadline for this call (must cover the server-side
	// handler budget). Zero uses APICallClient.
	timeout time.Duration
}

// handle checks the arguments, sends the request and returns the answer.
func (r restCall) handle(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := parseParams(raw)
	if err != nil {
		return nil, err
	}
	segments := make([]any, 0, len(r.pathArgs))
	for _, arg := range r.pathArgs {
		v, err := requiredStr(p, arg)
		if err != nil {
			return nil, err
		}
		segments = append(segments, url.PathEscape(v))
	}
	for _, arg := range r.required {
		if !given(p, arg) {
			return nil, fmt.Errorf("%s is required", arg)
		}
	}
	if r.check != nil {
		if err := r.check(p); err != nil {
			return nil, err
		}
	}
	path := r.path
	if len(segments) > 0 {
		path = fmt.Sprintf(r.path, segments...)
	}
	q := url.Values{}
	for _, f := range r.query {
		setQuery(q, p, f.arg, f.field)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var body any
	if len(r.body) > 0 {
		body = restBody(p, r.body)
	}
	client := APICallClient
	if r.timeout > 0 {
		client = &http.Client{Timeout: r.timeout, Transport: APICallClient.Transport}
	}
	out, err := APICallWithClient(ctx, client, r.method, path, body)
	if err != nil || r.reply == nil {
		return out, err
	}
	return r.reply(p, out), nil
}

// restTool builds a tool out of its arguments and the request it sends. The arguments of the
// path and the required ones are the required arguments of the schema.
func restTool(name, description string, props map[string]any, call restCall) *mcpserver.MCPTool {
	schema := map[string]any{"type": "object", "properties": props}
	if required := append(append([]string{}, call.pathArgs...), call.required...); len(required) > 0 {
		schema["required"] = required
	}
	return &mcpserver.MCPTool{Name: name, Description: description, InputSchema: schema, Handler: call.handle}
}

// given says whether an argument is present and is not an empty list.
func given(p map[string]any, key string) bool {
	list, isList := p[key].([]any)
	return p[key] != nil && (!isList || len(list) > 0)
}

// propNonEmptyArray builds an array schema that takes at least one item.
func propNonEmptyArray(items map[string]any, desc string) map[string]any {
	schema := propArray(items, desc)
	schema["minItems"] = 1
	return schema
}

// requiredStr returns an argument without the space around it, or an error that names it when
// it is absent or empty.
func requiredStr(p map[string]any, key string) (string, error) {
	v := strings.TrimSpace(getStr(p, key))
	if v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return v, nil
}

// boundItems keeps the first items of a list reply: at most limit of them, as many as fit the
// size budget. It adds returned and truncated, which is true when items were left out. Any
// other reply is returned as it is.
func boundItems(out any, limit int) any {
	reply, ok := out.(map[string]any)
	if !ok {
		return out
	}
	items, ok := reply["items"].([]any)
	if !ok {
		return out
	}
	build := func(k int) any {
		r := make(map[string]any, len(reply)+2)
		for key, v := range reply {
			r[key] = v
		}
		r["items"] = items[:k]
		r["returned"] = k
		r["truncated"] = k < len(items)
		return r
	}
	return build(fitCount(min(limit, len(items)), build))
}
