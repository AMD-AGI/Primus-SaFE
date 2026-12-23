---
sidebar_position: 11
title: Use the LLM Gateway
---

# Use the LLM Gateway

The **LLM Gateway** lets you call large language models through one OpenAI-compatible endpoint on
the Primus-SaFE console host, with your **SaFE API key** as the credential. It is a reverse proxy
to a LiteLLM service that sits behind the API server. It also tracks usage and a spending budget
per user. This page covers how to call it, how to bind the upstream key some models need, and where to
see your usage.

<!-- @test
scope: page
mode: verify
priority: P2
targets: [console]
-->

:::note It is a deployment setting
The gateway is available only when the platform administrator has enabled it and pointed it at a
LiteLLM service (the `llm_gateway` settings, which need the database and a LiteLLM endpoint and team
ID). The **Agent Infra → LLM Gateway** menu entry is shown to every user, but if the gateway is not
configured, its endpoints are not served.
:::

## Call the gateway

You need a SaFE API key (see [Manage access & quota → API keys](/administration/manage-access-and-quota)).
The gateway identifies you by that key, swaps it for the LiteLLM virtual key that belongs to you,
and forwards the request. Your usage is recorded under your name.

- **Base URL:** `https://<your-console>/api/v1/llm-proxy/v1`
- **Credential:** `Authorization: Bearer <your SaFE API key>`. This is the SaFE key, not an upstream
  LLM key and not a LiteLLM key.
- **Protocol:** OpenAI-compatible, for example `/chat/completions` and `/models`. The key can also be
  sent in an `x-api-key` header, which Anthropic-style clients (`/v1/messages`) use.

```python
from openai import OpenAI

client = OpenAI(
    api_key="<your SaFE API key>",
    base_url="https://<your-console>/api/v1/llm-proxy/v1",
)

for model in client.models.list().data:      # the models your key can use
    print(model.id)

reply = client.chat.completions.create(
    model="<a model id from the list>",
    messages=[{"role": "user", "content": "Hello!"}],
    extra_body={"tags": ["my-project"]},     # optional label; see Tag Usage below
)
print(reply.choices[0].message.content)
```

Which models you can use is decided by the LiteLLM service for your key. Ask `/models` rather than
copying names from an example: the console's sample code uses example model names that may not
exist in your deployment.

### Trust the gateway's certificate

If the console host uses a certificate your machine does not trust (typical in an Authoring dev box or
over Remote SSH), the call fails with a certificate error. The **Certificates Setup** tab under
**Quick Start** on the LLM Gateway page gives a one-line script for Linux (as `root`) and one for
Windows (PowerShell as Administrator). The scripts live in the repository under
`Scripts/setup-certs/`.

## Bind your upstream LLM key

Some models are served through an upstream service that needs a key of its own, which the console
calls the **AMD LLM API Key**. You do not need to bind it to use models that do not require it: a
request from a user with no key bound is forwarded without one, and the upstream service decides
whether to accept it.

If a model rejects your request, bind a key:

1. Open **Agent Infra → LLM Gateway**. While nothing is bound it shows **AMD LLM API Key is not
   bound**.
2. Follow the steps listed on the page to generate the key, paste it into the field, and click
   **Bind**.
3. After binding, any SaFE API key of yours can call the gateway. In deployments that use the
   built-in login, the page also creates a SaFE API key named `llm` (365 days) and shows it **once**:
   copy it then.

<!-- @test
mode: verify
priority: P2
personas: [member]
preconditions: [running-cluster, llm-gateway-enabled]
do: open Agent Infra > LLM Gateway
expect:
  - the page shows either AMD LLM API Key is not bound or AMD LLM API Key is bound
  - while nothing is bound, the page has a field for the AMD LLM API Key and a Bind button
-->

Rules for the key:

- A key that starts with `ak-` or `sk-` is refused (`keys starting with 'ak-' or 'sk-' are not
  accepted`): those are SaFE and LiteLLM keys, not the upstream key.
- Binding when a key is already bound returns `409`. Once a key is bound, the page shows an
  **Update AMD LLM API Key** field to replace it. To remove the binding, call
  `DELETE /api/v1/llm-gateway/binding`. A system administrator removes the binding of any user with
  `DELETE /api/v1/llm-gateway/binding/<email>`, where `<email>` is the name the binding is stored under.
- The key is stored encrypted. The eye icon in the **Update AMD LLM API Key** field reveals the stored
  key, and the API server logs each reveal.

Treat the upstream key like a password: do not paste it into chat, tickets or shell history.

## See your usage and budget

After an upstream key is bound, the LLM Gateway page also shows:

- **All-time User Spend**.
- **Budget**: your **Spend**, **Budget** and **Remaining**, with a warning when the budget is
  exceeded. **Adjust Budget** sets a spending limit on your own key, and you can remove the limit.
- **Usage View**: **User Usage** (split by model), over 7, 14 or 30 days or a range you pick. The
  view also offers **Tag Usage**, but the API server currently answers it with an empty result
  (zero totals and no tags), so the `tags` you send in `extra_body` are not reported there.

The same data is available through the API, authenticated with your login session or a SaFE API key:

| Endpoint | Returns |
|----------|---------|
| `GET /api/v1/llm-gateway/binding` | Your binding status |
| `GET /api/v1/llm-gateway/summary` | All-time spend |
| `GET /api/v1/llm-gateway/usage?start_date=<YYYY-MM-DD>&end_date=<YYYY-MM-DD>` | Usage by model |
| `GET /api/v1/llm-gateway/tags/usage?start_date=<YYYY-MM-DD>&end_date=<YYYY-MM-DD>` | Usage by tag (currently an empty result) |
| `GET`, `PUT`, `DELETE /api/v1/llm-gateway/budget` | Read, set (`{"max_budget": <number greater than 0>}`) or remove your budget |

Primus-SaFE creates your key **without a spending limit**, including the key it creates for you on
your first call. To cap your spend, set a budget with **Adjust Budget** or the `PUT` call above.
Budget limits are enforced by LiteLLM on your key. Whether your team or the upstream service also
applies a quota is not visible from Primus-SaFE.

## Troubleshooting

| What you see | What it means |
|--------------|---------------|
| `401` with `unable to identify user` | The key did not resolve to a user. Use a valid, unexpired SaFE API key. |
| A model call is rejected by the upstream service | The model needs an upstream key. Bind one (above). |
| `no APIM Key bound yet` (HTTP 404) on the budget calls | No binding exists for you yet. Make one call through the gateway, or bind a key. |
| `409` when binding | A key is already bound. Use **Update AMD LLM API Key**. |
| `502` on budget or usage | The LiteLLM service did not answer. Retry later. |
| `Budget exceeded` on the page | Your spend reached your budget. Raise or remove it. |
