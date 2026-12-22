# LLM Gateway: how to call it, binding an AMD LLM (APIM) key, usage and budget

Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.

## Answer notes

- The LLM Gateway is a LiteLLM reverse proxy inside the SaFE apiserver, not a separate service; the credential is a SaFE API key, not an APIM key. docs-site has a Use the LLM Gateway page (https://amd-agi.github.io/Primus-SaFE/tasks/use-llm-gateway/); SaFE/docs has no LLM Gateway description.
- Binding the APIM key, viewing usage and adjusting the budget are all done on the console page Agent Infra → LLM Gateway; the SaFE MCP tools have no corresponding tools, so point the user to the page. Never paste the APIM key into chat.
- There is no fixed model list: as the docs page says, have the user call /models with their own SaFE key; the model names in the page example are only examples.

## Entries

### [g3-14] What is the SaFE LLM Gateway? How do I call it, and what is the base_url?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/llm-gateway/handler.go:77-119,121-180; SaFE/apiserver/pkg/handlers/llm-gateway/proxy.go:29-127,147-195; Web/apps/safe/src/pages/LLMGateway/index.vue:4,325-345,570-608; Web/apps/safe/src/components/layout/BaseMenu.vue:134-141,496-501; SaFE/apiserver/pkg/handlers/llm-gateway/litellm_client.go:98-106
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-llm-gateway/
Applies to: whether the LLM Gateway is enabled is deployment-dependent (`llm_gateway.enabled`).

The LLM Gateway is a LiteLLM reverse proxy inside the SaFE apiserver [doc + code], not a separate service. Entry: console sidebar Agent Infra → LLM Gateway (visible to everyone, `/litellm-gateway`); whether it is enabled depends on the deployment config `llm_gateway.enabled`. Call address: the console's own host (https) plus the path `/api/v1/llm-proxy/v1` (OpenAI-compatible, e.g. `/chat/completions`, `/models`; `.../v1/messages` is Anthropic-compatible and authentication may use `x-api-key`). The credential is your SaFE API key (`ak-...`, as Bearer), not the APIM key and not a LiteLLM key: the gateway identifies you by the key, swaps in the LiteLLM virtual key under your name and forwards the request; if an APIM key is bound it writes it into the upstream request header, and usage is recorded under your name. Python example: `OpenAI(api_key='ak-YOUR_SAFE_KEY', base_url=CONSOLE_ORIGIN + '/api/v1/llm-proxy/v1')` (CONSOLE_ORIGIN is the console's own https origin); you can send `extra_body={'tags': ['PROJECT_NAME']}` as a label (the page has a Tag Usage view, but the API server answers `/tags/usage` with an empty result at this commit: SaFE/apiserver/pkg/handlers/llm-gateway/tag_usage.go:71). When the certificate is not trusted inside SaFE Authoring or Remote SSH, the page's "Certificates Setup" tab provides `Scripts/setup-certs/setup.sh` (Linux, needs root) and a Windows setup.bat; the page example uses `httpx verify=False`. The docs-site page Use the LLM Gateway describes it; SaFE/docs does not.

### [g3-15] How do I bind my AMD LLM (APIM) key? What happens if I do not?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/LLMGateway/index.vue:370-400,621-633; Web/apps/safe/src/utils/llmGatewayKey.ts:1-4; SaFE/apiserver/pkg/handlers/llm-gateway/handler.go:184-260,421-470,540-585,726-734; SaFE/apiserver/pkg/handlers/llm-gateway/auto_binding.go:24-39; SaFE/apiserver/pkg/handlers/llm-gateway/proxy.go:173-183
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-llm-gateway/

Console page Agent Infra → LLM Gateway (when not bound it shows "AMD LLM API Key is not bound"). The steps the page gives: 1) the page lists the steps for generating the upstream key; 2) paste the generated key into the binding box on the page and click Bind; 3) after binding, a regular SaFE API key can access LiteLLM (a read-only scoped key, `safe.read`, is limited to GET and HEAD requests and cannot send completions), and you can see usage and set a budget on the page. Constraints: an APIM key must not start with `ak-` or `sk-` (both frontend and backend reject it, since those are a SaFE key or a LiteLLM key); `POST /binding` on an already bound account returns 409, use `PUT /binding` to update (the page's Update) and `DELETE /binding` to unbind; the page's "show key" goes through `GET /binding/apim-key`, which returns the decrypted key and writes an audit log. In builtin mode, after a successful bind the page also automatically creates a 365-day SaFE key named `llm` and shows it only once; external mode skips this step. What happens if you do not bind: on the first call through the gateway, SaFE automatically creates a binding for you that has only a LiteLLM virtual key and no APIM key, and requests are forwarded without an APIM key; models that need APIM are rejected upstream, and the upstream decides. None of these operations has an MCP tool; point the user to the page.

### [g3-16] Where do I see my LLM usage and budget? Can I adjust the budget myself?
Mark: doc + code | docs-site: covered | contains [unconfirmed] sentences (see body)
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/llm-gateway/budget.go:19-131; SaFE/apiserver/pkg/handlers/llm-gateway/handler.go:93-107; SaFE/apiserver/pkg/handlers/llm-gateway/types.go:27-40,111-140; Web/apps/safe/src/pages/LLMGateway/index.vue:48-160,664-676; SaFE/apiserver/pkg/extauth/guard.go:104-109; SaFE/apiserver/pkg/handlers/llm-gateway/litellm_client.go:364-372
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-llm-gateway/

On the LLM Gateway page (after binding): All-time User Spend; the Budget block shows Spend, Budget, Remaining, a percentage and an over-limit alert; Usage View switches between User Usage (split by model) and Tag Usage (an empty result at this commit), with a time range of 7 / 14 / 30 days or a custom one. API: `GET /api/v1/llm-gateway/usage`, `/summary`, `/budget`, `/tags/usage`, authenticated with a SaFE login session or a SaFE API key. You can adjust the budget yourself: `PUT /api/v1/llm-gateway/budget` with body `{"max_budget": AMOUNT}` (AMOUNT is a number greater than 0), and `DELETE .../budget` removes the limit (the page's Adjust Budget has a minimum of 1 USD); the code checks only login authentication and has no administrator check, and what changes is the `max_budget` of your own LiteLLM virtual key. SaFE sets no default budget when it creates a key; whether a team or the APIM subscription has a separate quota on its side is not visible in the SaFE repo and was not verified [unconfirmed]. That requests over budget are rejected by LiteLLM is generic LiteLLM behavior and the page shows Budget exceeded; the exact error was not run. A delegated token carrying `act` has no restriction on usage and budget, but cannot touch `/llm-gateway/binding`.

### [g3-17] Which models can the LLM Gateway call?
Mark: doc + code | docs-site: covered
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/LLMGateway/index.vue:577-606; SaFE/apiserver/pkg/handlers/llm-gateway/auto_binding.go:28-31; SaFE/apiserver/pkg/handlers/llm-gateway/proxy.go:173-183; docs-site/docs/tasks/use-llm-gateway.md (section "Call the gateway", @9de57936)
Doc: https://amd-agi.github.io/Primus-SaFE/tasks/use-llm-gateway/

There is no fixed documented list; the docs page says which models you can use is decided by LiteLLM for your key, so ask `/models` instead of copying example names [doc + code]. To do that, call `GET /api/v1/llm-proxy/v1/models` on the console host with your SaFE key (the page example is `client.models.list()`); the result is decided by LiteLLM according to your virtual key. The gateway itself does not know which models need an APIM key: a request without an APIM key is forwarded as usual, and the upstream decides whether to reject it. The model names hard-coded in the console page example are only examples and may be outdated. Do not treat a model list read from any client's own configuration as the gateway's model list.

## Docs vs code differences

(Answer from code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.)

- Proxy path spelling: the handler comment (SaFE/apiserver/pkg/handlers/llm-gateway/handler.go:109-113) says users call /api/llm-proxy/... and the web proxy rewrites it to /api/v1/llm-proxy/...; the console page example (Web/apps/safe/src/pages/LLMGateway/index.vue:570-571) is {origin}/api/v1/llm-proxy/v1. Whether both spellings work was not run; answers use the page example [unconfirmed].
- Who sets the budget: the code budget.go:49-131 and the console Adjust Budget (index.vue:664-676) let a logged-in user set and remove max_budget on their own virtual key, with no administrator check; whether an administrator check should be added is a product decision for the SaFE maintainers.
- The model names in the console page example are only examples; whether they match the models actually served was not verified and they may be outdated [unconfirmed].
