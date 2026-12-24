# API keys: create, rotate, expiry, scoped keys

Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/ (docs-site, as-of 2026-12-18)
Source: Primus-SaFE@a852724ed (origin/main, as-of 2026-12-18) API docs: SaFE/docs/apis/external-authentication.md, SaFE/docs/apis/api-key.md
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.

## Answer notes

- Never paste a plaintext API key into chat, tickets or a code repository; a key is shown only once, at creation. Do not create keys on the user's behalf; point to the console (when auth.mode is external, Artifacts → API Keys opens the identity console keys page).
- Renewal depends on who issues the keys. When auth.mode is external and keys come from the Primus identity service, the owner can renew a key on the identity console keys page (Renew): the key stays the same and only its expiry moves. In builtin mode SaFE has no renew API: create a new key, replace it in the script, then delete the old one.
- An API key cannot renew itself or any other key: renewal takes a signed-in session. Do not offer to renew a key for the user.

## Entries

### [g3-10] How do I create a SaFE API key for a script, CI or an agent?
Mark: code | docs-site: not covered | contains [unconfirmed] sentences (see body)
Source: Primus-SaFE@a852724ed: Web/apps/safe/src/pages/APIKeys/index.vue:70-84; Web/apps/safe/src/utils/authMode.ts:86-104; SaFE/apiserver/pkg/handlers/resources/apikey.go:52-55,77-79; SaFE/apiserver/pkg/handlers/resources/external_guard.go:20-36; SaFE/docs/apis/external-authentication.md:100-125; SaFE/docs/apis/api-key.md:25-82,285-306; docs-site/docs/administration/manage-access-and-quota.md:41-74
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/
Applies to: the flow depends on the deployment config auth.mode (external or builtin).

When auth.mode is external, the console Artifacts → API Keys page opens the identity console keys page automatically (auth.keys_console_url, default `/identity/#keys`; `/envs` reports it as `keysUrl`), and keys are created there. `/envs` also reports `apiKeysUrl`, which indicates that the path `/api/v1/apikeys` on the console host is routed to the identity service instead of the apiserver (the apiserver's own `POST /api/v1/apikeys` returns 403 in external mode, because keys are issued by the identity provider). What the SaFE docs say about a key: prefix `ak-`, used as `Authorization: Bearer ak-...`, inherits all of the creator's permissions, TTL 1 to 366 days, optional IP whitelist (IPv4 / IPv6 / CIDR; the checked address is the connection peer address, and when there is a trusted proxy it is the last non-proxy address in the forwarding chain), name up to 100 characters and duplicates allowed, plaintext shown only once at creation, afterwards the list gives only `keyHint`. In a builtin deployment (local or generic OIDC) you instead click Create on the console API Keys page. The actual TTL limit and fields of a key issued by the identity service are decided by the identity service; they cannot be seen in the SaFE repo and were not verified [unconfirmed]. Never paste a key into chat, tickets or a code repository.

### [g3-11] Can an API key be renewed or rotated? What if it expired? How do I delete it?
Mark: code | docs-site: not covered
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/handlers/resources/routers.go:252-257; SaFE/apiserver/pkg/handlers/resources/apikey.go:154-203,226-230,270-330; SaFE/apiserver/pkg/handlers/authority/apikey_token.go:42-49,151-160,211,238; SaFE/docs/apis/api-key.md:176-250,310-360; Web/apps/safe/src/pages/APIKeys/index.vue:44-54; docs-site/docs/administration/manage-access-and-quota.md:41-74; the README of the Primus identity service (`POST /api/v1/apikeys/{id}/renew`, as-of 2026-12-24)
Doc: https://amd-agi.github.io/Primus-SaFE/administration/manage-access-and-quota/

Whether a key can be renewed depends on who issued it.

**Keys of the identity service (auth.mode external, Primus identity service; as-of 2026-12-24).** Yes. Open Artifacts → API Keys, which leads to the identity console keys page, and click Renew on the key. Choose 1 to 365 days; they count from now, not from the old expiry. The key itself, its scopes and its IP whitelist stay the same, so nothing that uses it has to change. An expired key can be renewed too and works again; a deleted key cannot. Users renew their own keys, a system administrator renews anyone's. It takes a signed-in session: a request made with an API key gets 403, also for renewing that same key. The API is `POST /apikeys/{id}/renew` of the identity service with `{"ttlDays": N}`. The platform key does not expire and is not renewed. To replace the value of a key, for example after a leak, renewal does not help: create a new key and delete the old one.

**Keys that SaFE issued (auth.mode builtin, or before a switch to external).** No: there is no renew, rotate or modify API. SaFE has only four apikeys routes: `POST` (create), `GET` (list), `GET /current` (only when authenticating with the key itself; returns the expiry time etc. of the key in use) and `DELETE /:id`. The API docs' best practice says "rotate regularly"; in practice you create a new key, switch the script to it, then delete the old one. The maximum validity is 366 days; after expiry a request returns 401 `API key expired`; a deleted key returns `Unavailable`; an IP outside the whitelist returns 403 `IP not allowed`. The list is sorted with unexpired keys first, and each item carries `expirationTime` and `keyHint`. Deletion is a soft delete, is irreversible and the key cannot be reused; you can delete only your own keys (someone else's returns 403). In external mode deletion still works, to revoke old keys that SaFE issued before the switch; the console puts them in a separate "Keys issued before the switch" block. The automatically generated platform key (named `platform-key`, injected into workloads) does not appear in the list, never expires and cannot be deleted by users.

### [g3-12] Can I create a read-only or restricted API key? What is a scoped key?
Mark: code | docs-site: not covered | contains [unconfirmed] sentences (see body)
Source: Primus-SaFE@a852724ed: SaFE/apiserver/pkg/extauth/guard.go:19-118,183-200; SaFE/apiserver/pkg/extauth/introspection.go:95,379-380,497; SaFE/apiserver/pkg/handlers/authority/external.go:263-290; SaFE/apiserver/pkg/extauth/chain.go:49-53; SaFE/apiserver/pkg/handlers/authority/external_test.go:683-709; SaFE/docs/apis/external-authentication.md:137-143

SaFE cannot create a scoped key itself: `POST /apikeys` has only the fields name, ttlDays and whitelist. A scoped key is a key issued by the identity provider: when SaFE verifies a key against the introspection endpoint it passes `scoped_keys=true`, and if the response gives the key a `scope`, SaFE restricts the key to that scope. There are three scope values: `safe.llm` allows model calls through the LLM proxy only (completions, messages, responses, embeddings and the model list below `/api/v1/llm-proxy/v1/`); `safe.read` allows reads only (GET / HEAD, and not a session upgraded to shell, exec, attach or port-forward); `safe.api` allows everything the user themselves can do, minus the forbidden zone below. None of them can call: API keys, Secrets, user management (including the workspace member list, team binding, `/workspace-access-requests`), SSH public key writes, `/llm-gateway/binding` (read, replace, delete the APIM key), and the `/auth` verification endpoints; a violation returns 403 `this operation is not available with a scoped API key`; an insufficient scope returns `the API key scope does not allow this operation`. A key without a scope is an ordinary full-permission key. The same forbidden zone also applies to delegated tokens that carry `act`. Where a user creates a scoped key (whether the identity console has a scope option) is not in the SaFE code or docs and was not verified [unconfirmed]; docs-site and SaFE/docs also have no user-facing description of scoped keys.

## Docs vs code differences

(Answer from code and say so; items marked [unconfirmed] need confirmation from the SaFE maintainers.)

- docs-site manage-access-and-quota.md:41-74 and SaFE/docs/apis/api-key.md describe only the builtin-mode flow "console API Keys → Create"; the docs-site manage-users and request-workspace-access pages state that in external mode SaFE refuses to create keys and keys come from the identity provider, but not where in the provider to create one. In external mode keys are created in the identity console (resources/apikey.go:53).
- The docs have no user-facing description of renewal, rotation, expiry, deletion or scoped keys.
