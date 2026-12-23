# SaFE MCP tools: what they cover and what is left to the console

Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/external-authentication.md
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.

## Answer notes

- MCP calls to SaFE run as the user's own key, so permissions and 403 responses are the same as the user's own, never more.
- The SaFE MCP toolset covers cluster (with addons), flavor, node, fault, workload, workspace (with members, teams and policies), opsjob, apikey, secret, user and the logs of the platform services; it has no tools for workspace access requests, the LLM Gateway (binding, usage, budget), creating or deleting accounts, node templates, storage clusters, the policies themselves or the alert center. These can only be pointed to the console, not done by the tools; do not collect or relay the user's key.
- `secret_get` and `secret_list` never return a value. `secret_create` and `secret_update` take the values, which then enter the conversation record: prefer the console for a new secret.
- For API key questions: point to Artifacts → API Keys; do not have an MCP client create keys (the one-time plaintext key would enter the conversation record).

## Entries

### [g3-13] Can the SaFE MCP tools list, create or delete API keys for me?
Mark: code | docs-site: not covered | contains [unconfirmed] sentences (see body)
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/mcp/tools/tools_apikey.go:17-122; SaFE/apiserver/pkg/mcp/tools/register.go:53-70,308-317

Status [code]: the MCP toolset contains the read tools `apikey_list`, `apikey_current` and `secret_list`; `apikey_create` and `apikey_delete` are write tools. There are two risks with creating a key through MCP: the one-time plaintext key returned at creation enters the model context and the conversation record, so do not have an MCP client create keys; and when auth.mode is external, key creation is issued by the identity provider (the apiserver's own `POST /api/v1/apikeys` returns 403, see entry g3-10 in 12-api-keys.md), and what an MCP `apikey_create` call actually does in that mode was not tested [unconfirmed]. Recommended answer: point the user to Artifacts → API Keys (in external mode this opens the identity console keys page, auth.keys_console_url, default `/identity/#keys`) to create the key themselves, and never paste the key value into chat.

### [g3-20] Can an MCP client apply for a workspace, bind an LLM key, check LLM usage or my personal quota for me?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/mcp/tools/register.go:285-317; SaFE/apiserver/pkg/mcp/tools/tools_user.go:21-36; SaFE/apiserver/pkg/extauth/guard.go:89-109

The personal quota yes, the rest not directly: the user has to be pointed to the console. `workspace_effective_policy` reads the limits that apply to the user in a workspace. There are no tools for workspace access requests or the LLM Gateway (binding, usage, budget). Related data that can be read: `workspace_catalog` (the workspaces that accept access requests), `user_self` (roles and workspaces), `workspace_list` / `workspace_get` (including availQuota, see entry g3-07 in 11a-quota.md) and `node_list`. Where to point: apply for a workspace → Access → Requests; bind a key, view usage and budget → Agent Infra → LLM Gateway; personal limits → Settings → My policies; API keys → Artifacts → API Keys. Do not use `flavor_avail` to answer "how much is left" (see entry g3-08 in 11a-quota.md). Access requests and the LLM Gateway have no MCP tool, so they are done by the user in the console (the REST API serves the same operations with the user's own credentials); an MCP client should not collect or relay keys on the user's behalf.
