# External Authentication

## Overview

By default (`auth.mode: builtin`) the apiserver authenticates users itself: local accounts, built-in sessions, generic OIDC sign-in and API keys. Nothing in this document applies, and nothing changes.

With `auth.mode: external` the apiserver instead asks a configurable chain of authenticators who a request belongs to, the way Kubernetes does with `--oidc-*` flags and token authentication webhooks, using the standards any identity provider implements: OIDC discovery, JWKS and OAuth 2.0 token introspection (RFC 7662). **Authentication** moves out; **authorization** (roles, workspaces, resource ownership) stays in SaFE and is evaluated by the same access controller as before.

## The authenticator chain

`auth.authenticators` is tried in order. The first authenticator that accepts the credential decides the identity; if none does, the answer is `401`. If one could not decide (for example the introspection endpoint is unreachable) and no other accepted, the answer is `503`: an unavailable authenticator is never a pass, and never cached as a rejection.

| Type | What it does |
|---|---|
| `oidc` | Validates a JWT from one issuer: signature (keys from `jwks_url`, or the issuer's discovery document), `iss`, `aud` (required), `exp`, `nbf`, with `clock_skew` leeway. The groups are read from the claim `groups_claim` (default `groups`) and the team ids from the claim `teams_claim` (default `teams`). Keys are cached (`jwks_cache_ttl`), refreshed when an unknown key id appears, and the cached keys keep working if the issuer's key endpoint is down. A JWT from another issuer is not judged by this entry, so several issuers can share a chain. |
| `introspection` | Asks an OAuth 2.0 token introspection endpoint (RFC 7662) at `url` (or the `introspection_endpoint` of `issuer`'s discovery document) who a credential belongs to, for credentials SaFE cannot interpret itself (opaque tokens such as API keys, session cookies). The apiserver authenticates to the endpoint as `client_id` with the secret in the file `client_secret_file` (a mounted Secret, read on every call so rotation needs no restart). Answers are cached: accepted credentials for `cache_ttl` (default 30s), rejected ones for `cache_negative_ttl` (default 5s); concurrent requests with one credential share one call. |
| `builtin` | Hands the request to the built-in mode, which keeps accepting the sessions and API keys it issued before the switch. The identity it authenticates holds no platform role (see [Users and roles](#users-and-roles)). It does not bring back sign-in: see "What the apiserver stops offering". |

### Introspection protocol

Request (`POST`, `application/x-www-form-urlencoded`, HTTP Basic with the client id and secret):

```
token=<bearer token, or the session cookie's value when there is no bearer token>
user_type=<userType, when the request has one>
client_ip=203.0.113.7
scoped_keys=true
key_directories=true
```

`user_type`, `client_ip`, `scoped_keys` and `key_directories` are extensions: the first says what kind of session an opaque token is, the second is the caller's address, for an API key's IP allow list, and the last two say that the apiserver limits an API key to the `scope` and the `directories` of its answer. Response (`200`, JSON):

```json
{"active": true, "iss": "https://iam.example.com", "sub": "user-id", "username": "alice@example.com", "name": "Alice",
 "email": "alice@example.com", "groups": ["platform-admins"], "roles": ["platform-admins", "default"], "teams": ["ml-infra"],
 "aud": "safe-apiserver", "scope": "safe.read", "jti": "j-9", "exp": 1893456000, "act": {"client_id": "svc-bot"}}
```

`active: false` rejects the credential, whatever else the answer says. An answer without `active`, any other HTTP status (including `401` and `403` for the apiserver's own credentials), or a body that is not a JSON object means the introspection did not happen.

* `sub` is the SaFE user id; the endpoint decides it. An active answer without one is refused.
* `name` (else `username`), `email` (else `username` when it looks like an email), `jti`, and `exp` (unix seconds) describe the credential.
* `groups` and `roles` are both group names for `auth.group_mappings`, once each; a name no mapping lists grants nothing.
* `teams` is the ids of the identity service teams the user belongs to (see [Teams](#teams)).
* `act` marks a delegated credential: the actor is `act.client_id`, else `act.sub`. An `act` that names no actor is refused rather than read as a direct login. `scope` is the space-separated scope of a delegated credential.
* `directories` limits an API key (`token_type` `api_key`) to directories: a list of `{"workspace", "path", "read_only"}` (see [API keys limited to directories](#api-keys-limited-to-directories)). An answer with a directory that is not a clean absolute path below `/`, or without a workspace, or with one directory inside another, also of another workspace, is treated like an unreadable answer (`503`).
* `restricted: true` freezes the user for the request.
* `iss`, when present and when `issuer` is configured, must match it, or the credential is rejected.
* `aud` (a string or an array) must contain the configured `audience`, which is required, or the credential is rejected. An introspection endpoint answers `active: true` for any valid token it issued, whichever client the token was minted for, so without this check a token issued to another relying party of the same issuer could be replayed against SaFE. When an answer has no `aud`, its `client_id` stands in for it and must equal `audience`. An answer that names no audience at all (no `aud` and no `client_id`, as the answer for an API key usually is) is rejected unless `allow_missing_audience: true`; an answer that names another audience is rejected either way. An `aud` that is neither a string nor an array of strings is treated like an unreadable answer (`503`).

### API keys limited to directories

An API key whose answer has `directories` works only with workloads that mount nothing but these directories, in the workspace each is listed for. It is a scoped API key, with the capability exclusions and scopes of one.

* **Creating and resuming a workload** needs `useWorkspaceStorage: false`, and each `hostpath` entry must be one of the directories, not a path below one: what is below a directory that a workload writes can be a symlink to another place. A `read_only` directory is mounted read-only; a file system mounted below it on the node is read-only too where the container runtime supports recursive read-only mounts, and on external capacity it is not. The node paths that the template of a kind mounts, such as `/var/log`, are empty volumes in such a workload. A privileged workload, one with Docker in Pod or a secret other than an image pull secret, the kinds that run privileged containers, and the kinds whose Pods read the other Pods of the workspace (MonarchJob, InferaDeployment, DynamoDeployment) are refused.
* **Changing a workload and opening a web shell in it** need a workload that was created with such a key and mounts no more than the directories of this one. A `read_only` directory that the workload mounts read-write is more. A workload into whose environment another credential puts a secret value is closed to such keys from then on.
* **Other routes**: the key reads, with the credentials in the environment of workloads hidden also from their owner, calls models with the scope for it, stops and deletes workloads, and gets `403` for everything else that changes something, such as ops jobs and model deployments.

Directories of different keys are not compared: give no key a directory inside one that another key can write. The apiserver marks the mounts and job-manager applies the marks, so upgrade job-manager no later than the apiserver, and issue such keys once the whole release has rolled out.

### stale_if_error

If the introspection endpoint cannot answer, a credential it **accepted** before keeps working for `stale_if_error` after its `cache_ttl` (default `30m`, set `-1` to turn it off), but never past its own `exp`. A credential it never accepted gets `503`. Revocation during an outage therefore takes effect after at most `cache_ttl + stale_if_error`. Each such request increments `safe_apiserver_auth_stale_served_total`, which is worth alerting on.

## Users and roles

* **Just-in-time users.** The first time an authenticated `uid` is seen, SaFE creates the user object (name is the `uid`, which must be a valid resource name; email and display name become annotations). Later requests only refresh those annotations. No role is written.
* **Groups map to roles at request time.** `auth.group_mappings` maps identity groups to SaFE roles; the result is computed for each request and never stored, so removing a user from a group takes effect on the next request. The `workspace-admin` role in a mapping means managing the listed `workspaces`; any mapping with `workspaces` also grants access to them.
* **A group can isolate its members.** When a mapping grants `isolated-user`, a credential the apiserver accepts on its own (an SSH key, a built-in session or API key) isolates every user whose groups are not known: SCIM is off, or it has not recorded the groups of the user. An `introspection` answer with neither `groups` nor `roles`, and a JWT whose groups claim is absent or no list of names, are such credentials too (an empty list says that the user is in no group); the recorded groups then decide only whether the user is isolated. Isolation only takes access away: such a user keeps what both `isolated-user` and their own roles grant, and one whose roles give no access, such as the base role `self-read`, gets none by it. Turn SCIM on before mapping a group to that role.
* **The platform roles come only from the identity.** `system-admin` and `system-admin-readonly` are held by a request if and only if a group mapping grants them. The roles stored on the user object are ignored for these two, so an administrator whose group is removed at the identity provider stops being one when the credential is next authenticated afresh, even though the object still lists the role, and restoring the group restores the role. For an `introspection` credential that is within `cache_ttl` (30s by default). An `oidc` JWT carries its groups claim fixed until it expires, so a revoked administrator keeps the role until the token's `exp`; keep access tokens short-lived, or use `introspection` where revocation must take effect promptly. Nothing is written to the user object, so `auth.mode: builtin` finds it as it was. Every other role, the workspaces and the restriction are the user object's united with the mapped ones. A user who holds no platform role is an ordinary user and holds the base roles: the `default` role, unless the deployment sets `users.base_roles` (for example to `[self-read]`, a role that lets a user read only their own record, so that a new user holds no access until an administrator grants it). This applies to every request in external mode, including one the chain hands to the `builtin` entry: no identity provider vouched for it, so the platform roles stored on its user object do not count. There is no local-account exception; to sign in with local accounts, use `auth.mode: builtin`.
* **A workspace grant writes the `default` role.** Approving a [workspace access request](workspace-access-request.md), giving a user a workspace it did not hold through `PATCH /users/{id}` (`workspaces` or `addWorkspaces`) without setting `roles` in the same request, and adding a user to a workspace's `managers` write the workspace and the `default` role into the user's stored record, in external and in builtin mode, so a user whose base roles are `[self-read]` can use the granted workspace. The `default` role is not derived from the workspaces a record holds at request time, and joining a default workspace adds no role. A record that stores `system-admin` gets the workspace only. Removing the user from the workspace later leaves the stored `default` role until an administrator removes it. A user who holds the `isolated-user` role, which takes the place of `default`, is given the workspace only.
* **The administrator path is the identity provider.** In external mode an administrator is a user whose identity-provider credential carries a group that a mapping grants `system-admin`, and signs in through the identity provider. A built-in credential (a session or API key that a local account already holds) is an ordinary user, so a local administrator gets `403` on the administrator pages and `POST /auth/verify` returns no platform role for it.
* **`POST /auth/verify` runs the same chain.** The services behind the apiserver that authorize through it send the credential in the request body (a session cookie, an API key or a bearer token), and the endpoint authenticates it with `auth.authenticators`, in order, exactly as the apiserver does for a request: an identity provider's credential is answered with the user's roles as the apiserver computes them (the mapped `system-admin` included), a credential the chain rejects gets `401`, an authenticator that could not decide gets `503`, and a credential the chain hands to the `builtin` entry is answered as above, with no stored platform role. When a key is asked for (`includePlatformKey`, `includeVirtualKey`), the gateway virtual key is looked up by the email on the subject's own user record, for every credential the chain accepts and not by the `email` claim of the credential: for a local account (the record is never rewritten by the provider) a credential whose claim names another address cannot reach another user's gateway key; for an account the provider created, the record follows the provider's claim on every request, so the provider is trusted for the pairing of a subject and its email, as it is for the subject itself. No key is issued for a restricted user (see [`auth.key_actors`](#authkey_actors)). A delegated token (one with an `act` claim) is refused with `403`, as for the other credential routes, unless its actor is named in `auth.key_actors` (see [Delegated tokens](#delegated-tokens)). The endpoint is legacy: services should move to `GET /users/self` with the user's own credential, which returns the same roles and needs no internal token.

```yaml
auth:
  mode: external
  authenticators:
    - {type: oidc, issuer: "https://idp.example.com", audience: safe-apiserver}
    - {type: introspection, issuer: "https://idp.example.com", audience: safe-apiserver, client_id: safe-apiserver, client_secret_file: /etc/secrets/auth/client-secret}
  group_mappings:
    - {group: platform-admins, roles: [system-admin]}
    - {group: team-a-leads, roles: [workspace-admin], workspaces: [team-a]}
  login_url: "https://console.example.com/sign-in"
```

* **A user whose roles grant nothing but reading the user's own record is served nothing else.** Every route that serves a user starts with one check, before its handler runs: if the user's roles grant no more than `get` on the user's own `user` record (the built-in `self-read` role is exactly that), only `GET /users/{id}`, `GET /users/self/workspaces`, `POST /logout`, `GET /workspaces/catalog`, `POST /workspace-access-requests`, `GET /workspace-access-requests`, `GET /workspace-access-requests/{id}` and `POST /workspace-access-requests/{id}/cancel` are served (the routes that let such a user find a workspace and request access to it, see [Workspace Access Request API](workspace-access-request.md)), and every other route answers `403` with the error code `Primus.00051` and the message "The user has no access yet. Ask an administrator to grant it" (a different code from the `403` of a role that merely does not grant one thing, so a client can tell the two apart). It reads the rules of the roles, not their names, and a user whose roles cannot be found holds nothing (a system administrator is the exception: that user holds access whatever the Role objects say, so a missing platform Role does not lock the administrators out). The handlers' own checks are unchanged and still apply to everyone else.
* **`POST /auth/verify` returns the roles.** The response's `roles` field lists the roles the user holds as the apiserver sees them (the base roles and the mapped roles included, always a list), so a service that wants to serve only users who hold a certain role can require one. The `noAccess` field is `true` when the user holds no access (the rule of the previous item: nothing but reading the user's own record, or a user whose record or roles cannot be read), so a service that serves only users who hold access refuses that user, as the apiserver does everywhere else. A system administrator, read-only or not, always holds access.

Mapped roles and workspaces are part of the user every handler resolves for the request (`AccessController.GetRequestUser`), so the access controller (`Authorize`, `AuthorizeSystemAdmin`, role lookup), the checks handlers make on the user directly (model visibility, workspace access, the sandbox environment Secret, reserved workspace labels), `GET /users/self` and `GET /users/self/workspaces` all agree. That user is a copy for the request; it is never written back to the user object. For the same reason a `PATCH /users/{id}` that edits the caller's own workspaces stores only the workspaces the caller's groups do not grant (the console's row lists the granted ones too, and sends them back with an edit): a granted workspace is left out of the stored list unless the record already holds it, so it ends with the group. The web shell is an HTTP request and keeps the roles and workspaces of its identity like any other. An SSH session is not an HTTP request: it is authenticated by public key, not by an identity provider, so the platform roles stored on the user object do not count. What the identity grants an SSH session is the groups it pushed to the user by SCIM, which the apiserver records on the user object (annotation `primus-safe.scim.groups`) and maps through `auth.group_mappings` as for any request. A user whose groups were never pushed, or whose groups no mapping grants a platform role, holds the `default` role and the workspaces and other roles of the record. A group removed at the identity service takes effect on the next SSH authorization after the push reaches the apiserver. A deactivation forgets the recorded groups, so a later local unfreeze does not bring them back; after the identity reactivates the user, it pushes the groups again at its next hourly reconciliation. The record is used only while `auth.scim.enabled` is true; with SCIM disabled an SSH session is treated as a user whose groups were never pushed.

### Teams

The identity service owns teams and reports the team ids of a user in the introspection answer's `teams` field or in the JWT claim `teams_claim` (default `teams`). A workspace binds teams in its `teams` field (see [Workspace API](workspace.md#team-bindings) and [Team API](team.md)).

* On every request, each team of the identity grants the workspaces that bind it: a `member` binding grants access, a `manager` binding grants access and management. The sources are reported as `team:<id>` by `GET /users/self/workspaces`.
* When a team grants at least one workspace, the request also holds the `default` role, so a user whose base roles are `[self-read]` can use the workspace. A team never grants a platform role.
* Like group mappings, team grants are computed per request and never written to the user record; leaving a team takes effect when the credential is next authenticated afresh (within `cache_ttl` for an `introspection` credential, at `exp` for a JWT). A workspace that binds or unbinds a team takes effect at once.
* An SSH session uses the teams the identity service pushed to the user by SCIM (annotation `primus-safe.scim.teams`), as it uses the recorded groups.
* resource-manager adds the Group `<rbac.subject_prefix>team:<id>` to the member binding of each workspace for every bound team, and to the manager binding for every `manager` binding.
* Builtin mode has no teams: bindings can be stored but grant nothing.

## Upgrading from a release that kept local administrators

**Breaking change for deployments that relied on a local administrator.** Earlier releases told operators to put `builtin` last in `auth.authenticators` to keep a local administrator able to sign in, including while the introspection endpoint is down. That exception is gone: in external mode the platform roles (`system-admin`, `system-admin-readonly`) held by a request come only from `auth.group_mappings`, and the roles stored on user objects, such as that of a local break-glass administrator, are not counted. After the upgrade such an account still authenticates through the `builtin` entry (its sessions and API keys keep working) but is an ordinary user, and `POST /auth/verify` and SSH sessions agree. A local administrator therefore cannot administer the platform through the console either: every administrator signs in through the identity provider. The services that authorize through `POST /auth/verify` now see the identity provider's administrators there (the endpoint runs the same chain as the apiserver) and no local one.

Before upgrading a deployment in external mode:

* Make sure every administrator is granted `system-admin` (or `system-admin-readonly`) by a group mapping at the identity provider. There is no local fallback while the identity provider is down.
* If a local administrator is needed as a break-glass path, that is `auth.mode: builtin`: set it back (a configuration change and an apiserver roll) to sign in with local accounts. User records created while external mode was on remain. Roles that SCIM wrote from `group_mappings`, including `system-admin`, are stored on those records and count again under builtin. A user SCIM deleted stays as a frozen record with the deactivated annotation. Review the User list before rolling back.

The apiserver logs a warning at start-up in external mode, and names the `builtin` entry when the chain has one, so the change is visible before an outage and not during it.

## What the apiserver stops offering

With `auth.mode: external` the identity provider owns sign-in, accounts, API keys and platform roles, so the apiserver refuses the ways of creating them itself, for every caller and every account type (there is no local-account exception). Sign-in and registration are not served at all in this mode, so a request to them gets `404`; the other requests below get `403`:

| Request | Why |
|---|---|
| `POST /api/v1/login` (password and SSO code) | not served here (`404`): sign-in belongs to the provider; no token is issued and no cookie is set |
| `POST /api/v1/users` (registration) | not served here (`404`): accounts are created by the provider's first sign-in |
| `POST /api/v1/apikeys` | keys are issued by the provider |
| `PATCH /api/v1/users/{id}` that carries a `password` | there are no passwords in this mode, and one set here would be unknown to its owner after a rollback to `builtin` |
| `PATCH /api/v1/users/{id}` that grants `system-admin` or `system-admin-readonly` the stored user does not have | platform roles come from the provider through `group_mappings`; a patch that leaves them as they are (other fields, other roles) is accepted, and so is one that only removes a stored platform role, which cleans up a record that external mode ignores anyway |

`GET /api/v1/envs` reports `authMode`, and the console hides the password form, registration, password change and role editing accordingly. In this mode `/envs` does not advertise the built-in sign-in either: `ssoAuthUrl`, `ssoLoginUrl` and `ssoPkce` are absent. It reports `loginUrl` (`auth.login_url`), where the console signs in, and `connection`: `auth.connection` when `ssoEnable` (the `sso.enable` setting) is true, and `local` when it is false.

**The console's sign-in and sign-out.** The apiserver does not serve `POST /api/v1/login` in this mode, so the console signs in at the identity provider: `/envs` reports where as `loginUrl` (`auth.login_url`), with `connection` naming the identity source. The browser then holds the provider's own session cookies (`Token`, `userId`, `userType`, path `/`, on the console host). The apiserver authenticates each request that carries the session cookie, or a bearer token, through `auth.authenticators` (the introspection entry for the session), so the provider and every service that asks it (or this apiserver) accept the same cookie for the session's lifetime. The console's ID token is never a credential, so the apiserver refuses to start with an `oidc` entry whose `audience` is `sso.login.client_id` while `sso.login.enable` is set.

Sign-out ends the provider's session: the console first posts to `logoutUrl` from `/envs` (`auth.logout_url`, a path on the console's own origin, default `/identity/api/v1/logout`), with the session cookie still in the browser, where the provider revokes the session and clears its cookies, and then to the apiserver's `POST /logout`. The apiserver's logout is authenticated with that session, so after a revocation it answers 401, which the console ignores. The apiserver's `POST /logout` clears the same cookies (same names, path and host), so when the provider's logout fails the browser is still signed out, although the session itself stays valid until it expires. When both fail the console reports that the sign-out failed instead of signing out. The apiserver may keep accepting a revoked session until its introspection cache entry expires (`cache_ttl`, default 30s).

**API keys.** The apiserver refuses to issue a key in this mode, so a user creates one at the identity provider, and the console needs a route to it. Nothing in the apiserver or the console guesses one: the deployment names it, and `/envs` reports it as `apiKeysUrl` (from `auth.api_keys_url`), a path on the console's own origin, such as `/api/v1/apikeys`. With `apiKeysUrl` the console creates keys there, and lists and deletes the provider's keys there; without it the console offers no key creation and says so. Two ways to provide the route:

* the chart's console does it: set `auth.api_keys_upstream` to the provider's service as `host[:port]` (the full in-cluster name, `service.namespace.svc.cluster.local:port`, because the console's resolver does not apply search domains). With `auth.mode: external` the console's nginx then proxies `/api/v1/apikeys` and what is below it, query string included, to that service, ahead of its route to the apiserver, and `apiKeysUrl` is `/api/v1/apikeys`. The chart's ingress sends the console's host to the console, so no other rule is needed;
* or a gateway in front of the console routes the path itself, and `auth.api_keys_url` is set to it. Do not set `auth.api_keys_url` without one of the two: the path then reaches the apiserver like the rest of `/api/v1/`, which refuses to issue the key, and the console would show a button that always fails.

Neither takes effect unless `auth.mode` is `external`. The console's usual `/api/apikeys` (its alias to the apiserver) is never routed to the provider. It is how the console lists and revokes the keys **this apiserver issued before the switch**: such a key is still accepted through the `builtin` entry, so it must stay possible to revoke it, and it is not in the provider's list. With `apiKeysUrl` set the console shows those keys in their own section, "Keys issued before the switch" (only while there are any), and deletes each key on the side it is listed from: the provider's at the provider, the apiserver's at the apiserver. Without `apiKeysUrl` the one list is the apiserver's, as before. The route and its shape (the provider's list and create answers use the apiserver's fields) were read from the provider's code and are not enforced here.

**Platform keys.** The apiserver and the job-manager do not create a platform key in this mode. `POST /auth/verify` with `includePlatformKey` returns an existing platform key and creates none. A user's existing platform key is still used for model optimization's calls to PrimusClaw and injected into the user's workloads. A named user without one gets none: model optimization does not use the shared PrimusClaw bearer from the `claw_api_key` file under `model_optimization.secret_path` for that user (that file remains only for calls with no user id), and workloads get no `USER_APIKEY`. `tools/platform-key --create` treats an unset mode as builtin and refuses an explicit `--auth-mode=external` unless `--force-create` is set.

Before switching, operators need to know what breaks for whom:

* A caller of `POST /auth/verify` with `includePlatformKey` (a client in `auth.key_actors`, or any other consumer) gets `200` without `platformKey` for every user this apiserver holds no key for: anyone who never had one before the switch, and every user created after it. Those consumers must obtain the key from the identity provider instead, before the switch.
* CI/CD and unified-job workloads of those users run without `USER_APIKEY`, and model optimization answers `401` for a named user without a platform key. There is no replacement in this apiserver for minting a new key in external mode.
* An existing key is only useful while the authenticator chain still accepts it. With a `builtin` entry it is checked here. Without one, it must be known to the identity provider, so a key this apiserver created after the provider last copied the keys is handed out and then refused. Copy the keys once more after the switch (the apiserver creates none from then on, so that copy is complete), or keep `builtin` in the chain until it is done.

Because a local sign-in is not available, backing out of an outage of the provider is a configuration change, not a login: set `auth.mode: builtin` (see below).

## Delegated tokens

A token that carries an `act` claim (RFC 8693) means a party is acting on behalf of the user; SaFE records the actor, and restricts it, whoever issued it:

* **Audit.** `audit_logs` has `actor_client_id` and `token_jti`. Reads made with a delegated token are recorded too (without bodies), not only writes.
* **Capability exclusions.** A delegated token can never call API-key, Secret, user-management, SSH-key-writing, gateway-credential or token-verification routes, whatever its scope, with one exception for the last (see `auth.key_actors` below). The list is pinned by tests against the real route table; a new route whose path mentions a credential fails the test until it is classified. User management includes the routes that decide who holds a workspace role or list the members of workspaces and teams: `PUT /workspaces/{id}/teams`, `GET /workspaces/{id}/members`, `GET /workspaces/catalog`, every `/workspace-access-requests` route, `GET /teams`, `GET /teams/{id}/members` and `PUT /teams/{id}/workspaces`, and a workspace create or update that sets `teams` or `accessPolicy`.
* **Scope.** A delegated token needs `safe.api` (everything the user may do, minus the exclusions), `safe.read` (reads only) or `safe.llm` (model calls only) in its `scope` claim; without one it is refused. A read is judged by what the request can do, not by its HTTP method: the web shell is a `GET` that upgrades into an interactive exec session, so a request that asks the server to switch protocols (an `Upgrade` header or a `Connection: upgrade` token, whichever route it goes to), and the routes that open a shell, exec, attach or port-forward session, need `safe.api`. `safe.llm` allows model calls through the LLM proxy and nothing else: below `/api/v1/llm-proxy/v1/`, a `POST` to `chat/completions`, `completions`, `embeddings`, `messages`, `messages/count_tokens`, `responses` or `responses/compact`, and a `GET` of `models` or `models/{id}`. Other routes of the gateway behind the proxy, such as `v1/files`, `v1/agents` or `key/list`, are refused, and so is a request with an `Upgrade` header. A test reads the handlers that upgrade the connection and checks that their routes are classified.

A malformed `act` claim is rejected rather than read as a direct login.

### `auth.key_actors`

A service that acts for a user and needs the user's platform key or gateway virtual key can get them from `POST /auth/verify` without ever holding the user's own credential (in external mode an existing platform key only, see "Platform keys"), if it is named in `auth.key_actors`: a list of client ids, exact matches, empty by default (then a delegated token is refused there with `403`, as before).

```
auth:
  key_actors: [client-a]
```

The service sends a delegated token in the request body (`authorization: "Bearer <token>"`, with `includePlatformKey` and/or `includeVirtualKey`) and the internal token header, as any caller of the endpoint. The token is accepted only when all of this holds, and refused with `403` otherwise:

* an authenticator of the chain accepts it, which includes its issuer, expiry and **audience** (the `audience` the authenticator requires, for example one that names this apiserver); a token for another audience is `401`, as for any request;
* it carries an `act` claim whose actor is a **client id** named in `auth.key_actors`: `act.client_id`, or `act.sub` when the token's own `client_id` claim (RFC 9068; for an introspected answer, its `client_id`, RFC 7662) is the same id, which is how an identity provider that states the client only in `act.sub` identifies it. An `act.sub` alone, or one that differs from the token's `client_id`, is a subject in the issuer's namespace, which can be a user: it is never compared with the list (it still names the actor in the audit log, as `act.client_id`, else `act.sub`; a token whose two members differ is the `client_id`'s). The JWT and the introspection authenticators read it the same way, and the match is exact;
* its `scope` contains `safe.api`; `safe.read` alone is not enough.

The answer is about the token's subject, and about nobody else: the keys are those of the user the chain authenticated, the request has no field that names another user, and a field that does is ignored. The `type` of the answer is `delegated`; the roles are the subject's, as a request of the subject sees them. The fields of the answer are those of any `POST /auth/verify` answer (`id`, `name`, `email`, `preferredName`, `exp`, `type`, `roles`, and the keys asked for); a key is returned only when its flag is sent.

**What the listed client receives is the user's credentials, not a session of limited reach.** The `platformKey` is the user's ordinary, stable API key of this apiserver, minted on the first request if the user has none in builtin mode; in external mode only an existing key is returned (see "Platform keys"). It is not a delegated credential: whoever holds it can call every route a delegated token is excluded from (API keys, Secrets, user management, SSH keys, gateway credentials, token verification) and everything else the user may do, with no `safe.api`/`safe.read` limit (the scope of the delegated token only limits the exchange for the key, not what the key does), and for as long as the key is valid, not as long as the delegated token. Calls made with it are audited as the user's own, without `actor_client_id` or `token_jti`. The `virtualKey` is the user's gateway virtual key, with the user's gateway budget. So naming a client in `auth.key_actors` is **equivalent to full impersonation** of any user it can get a delegated token for, for the life of those keys: only the capability exclusions that apply to the delegated token itself stay in force, and the route this opens is the endpoint, not the reach of what it returns. Keys are not issued per actor, so a later call with a key cannot be traced to the actor by the key; what ties the issue to the actor is the log line written for every answer that carries a key (`keys issued to a delegated credential: actor, user, jti`), next to the one written when the token is accepted.

**No keys for a restricted user.** When the identity is restricted (the provider's `restricted` claim, or a restricted/frozen user record) and a key is asked for, the endpoint answers `403` (`the user is restricted`) and issues nothing, and counts it as `restricted` in `safe_apiserver_auth_failures_total`. Every request the apiserver authenticates through the chain is refused for such a user, but the keys this endpoint returns are authenticated through the `builtin` entry, which has no such claim to apply, so a key issued to a restricted user would keep working while the provider has frozen the user. This holds for every credential the chain accepts (a user's own token as much as a delegated one), not only for key actors; a credential the chain hands to the `builtin` entry is judged there, as before. A key issued before the user was restricted is not revoked by the claim: restrict the user record too, or delete the key, if that must take effect at once.

Naming a client opens this one endpoint and nothing else: every other route a delegated token cannot call (above) stays refused, `POST /auth/verify` included when it is sent through the request path of the apiserver rather than to the endpoint itself. Each accepted call is logged with the actor, the user and the token id, and refusals are counted in `safe_apiserver_auth_failures_total` as `delegated_forbidden` (actor not listed, or not a client id), `delegated_scope`, or `restricted`.

The list is for operators to reason about: a listed client can obtain the platform key of any user it can get a delegated token for, so list only clients whose token issuance the identity provider limits to users that have authorized them. The endpoint is legacy (see above); `key_actors` goes with it.

#### In builtin mode

`auth.key_actors` also works with `auth.mode: builtin`, for this one endpoint, when `auth.authenticators` holds at least one `oidc` authenticator (its issuer, JWKS and required `audience`). Nothing else of the external mode is turned on: requests are still authenticated by the built-in mode only, logins, sessions and API keys are unchanged, and no group mapping applies. `POST /auth/verify` then answers a bearer JWT that one of those `oidc` authenticators accepts (issuer signature, expiry, audience), whose actor is a listed client id read as above, and whose `scope` contains `safe.api`, with the keys of its subject, which must be an existing user: builtin mode creates no user, and a subject that is not one is `401`. The `name`, `email` and roles of the answer are the user record's, never the token's claims, so the gateway virtual key is looked up by the record's email. A restricted user gets no key (`403`). Every other credential, including a token of the issuer that is not delegated or that no authenticator accepts, goes to the built-in path exactly as before. Only `oidc` entries that take the user id from `sub` (the default `id_claim`) are used; `introspection` and `builtin` entries, and an `oidc` entry with another `id_claim`, are ignored in this mode, so the endpoint never asks an introspection server about the apiserver's own sessions. Either list empty: the endpoint is as it always was.

```yaml
auth:
  mode: builtin
  authenticators:
    - {type: oidc, issuer: "https://idp.example.com", audience: primus-safe, jwks_url: "http://idp.idp.svc/.well-known/jwks.json"}
  key_actors: [client-a]
```

## SCIM

When `auth.mode` is `external` and `auth.scim.enabled` is `true`, the apiserver serves SCIM 2.0 under `/scim/v2/Users` for the identity service. The routes are not behind user authentication. The caller sends `Authorization: Bearer <token>`, compared in constant time with the token in Secret `auth.scim.token_secret` (default `primus-safe-scim-token`, namespace `primus-safe`). The apiserver creates that Secret, holding 32 random bytes, when it is absent. The apiserver's service account already may create Secrets. If `auth.scim.enabled` is set and `auth.mode` is not `external`, the endpoint is not served.

Responses use `Content-Type: application/scim+json`. Errors use the SCIM error schema (`schemas`, `status`, `detail`).

| Request | Behaviour |
|---|---|
| `GET /scim/v2/Users?startIndex=&count=` | ListResponse. `startIndex` is 1-based (below 1 counts as 1). `count` defaults to 100, a negative value counts as 0, and values above 1000 are capped at 1000. `active` is false when `restrictedType` is frozen. `id` and `externalId` are the user id. |
| `GET /scim/v2/Users/{id}` | That user, with `groups`: the groups recorded from the last push, as a list of names, and `teams`: the recorded team ids; each an empty list when none is recorded or the user is deactivated. An unknown id is 404. |
| `PATCH /scim/v2/Users/{id}` | Replaces `active`. `false` sets `restrictedType` to frozen and annotation `primus-safe.scim.deactivated` to `true`. `true` clears the freeze only when that annotation is present, then removes it; the recorded groups are not restored, and the identity pushes them again at its next reconciliation. A deactivation forgets the recorded groups. The body is a PatchOp (`Operations` of `{"op":"replace","path":"active","value":false}`) or `{"op":"replace","value":{"active":false}}`. |
| `DELETE /scim/v2/Users/{id}` | Freezes the user, sets the deactivated annotation and forgets the recorded groups, as a patch of `active=false` does. The record and its workspace manager entries are kept, and a patch of `active=true` restores the user. An unknown id is 204. |
| `DELETE /scim/v2/Teams/{id}` | Extension resource. Removes the bindings of the team the identity service deleted from `spec.teams` of every workspace. A team bound to no workspace is 204; an id that is not a DNS-1123 label is 400. |

The apiserver registers the endpoint in the background, retrying with backoff, with `PUT {identity}/oauth/scim-target` and HTTP Basic. The client id and secret are the introspection authenticator's `client_id` and `client_secret_file`. The body is `{"url":"<auth.scim.public_url>","bearerToken":"<token>"}`. `auth.scim.public_url` is the base the identity service calls; it appends `/Users/{id}`. The identity root is `auth.scim.identity_url` when set. Otherwise it is taken from the introspection URL or issuer by dropping a `/oauth/...` suffix. A URL that is neither a host root nor under `/oauth/` is not derived; set `auth.scim.identity_url`. While SCIM is enabled in external mode, the apiserver at start-up, the chart and `bootstrap/upgrade.sh` require both the identity root and an introspection authenticator that has `client_id` (or `client_id_file`) and `client_secret_file`; `auth.scim.enabled=false` turns SCIM, and so the registration, off.

`POST /api/v1/users` and `DELETE /api/v1/users/{id}` are registered only when `auth.mode` is `builtin`. In external mode, whether or not SCIM is enabled, a patch that changes `restrictedType` is refused with `403`: the identity provider decides whether a user is frozen, and SCIM applies it. A patch that sends the value the user already has is accepted, and the value is ignored. The apiserver does not call the identity service to freeze or unfreeze a user.

`bootstrap/upgrade.sh` carries `auth_scim_enabled` (`true` or `false`), `auth_scim_identity_url`, `auth_scim_public_url` and `auth_scim_token_secret` with the other `auth_*` keys.

## Database

`audit_logs` gains two nullable columns (`actor_client_id`, `token_jti`). The chart adds them with `ADD COLUMN IF NOT EXISTS`; apply the database job before rolling the apiserver.

## Keeping the settings across upgrades

`bootstrap/upgrade.sh`, which the CD job runs too, renders the chart from the chart defaults plus what `.env` says, so an `auth.*` setting that is not in `.env` goes back to its default on the next upgrade. `.env` therefore carries them (all optional; a JSON value is single-quoted):

```
auth_mode=external
auth_login_url=https://console.example.com/sign-in
auth_client_secret=primus-safe-auth
auth_authenticators='[{"type":"oidc","issuer":"https://idp.example.com","audience":"safe-apiserver"},{"type":"introspection","url":"https://idp.example.com/oauth/introspect","client_id":"safe-apiserver","allow_missing_audience":true}]'
auth_group_mappings='[{"group":"platform-admins","roles":["system-admin"]}]'
auth_key_actors='["client-a"]'
auth_scim_enabled=true
auth_scim_identity_url=https://idp.example.com
auth_scim_public_url=https://console.example.com/scim/v2
auth_scim_token_secret=primus-safe-scim-token
```

They set `auth.mode`, `auth.login_url`, `auth.logout_url`, `auth.client_secret` (the name of the Secret in the release namespace that holds the introspection client secret, not the secret itself), `auth.authenticators`, `auth.group_mappings`, `auth.key_actors`, `auth.allow_oidc_only`, and the SCIM settings `auth.scim.enabled`, `auth.scim.identity_url`, `auth.scim.public_url` and `auth.scim.token_secret` (`auth_allow_oidc_only` and `auth_scim_enabled` are `true` or `false`). Values that are not usable (a JSON key that is not an array, a boolean key that is neither `true` nor `false`, a mode that is neither `builtin` nor `external`, `external` without authenticators, without `login_url`, without a group granted `system-admin`, without an introspection or builtin authenticator unless `auth.allow_oidc_only` is true, with SCIM enabled and no resolvable identity URL or no introspection authenticator that has `client_id` (or `client_id_file`) and `client_secret_file`, or with `sso.login.enable` and an `oidc` entry whose `audience` is `sso.login.client_id`) stop the upgrade before it changes anything; the script needs `jq` when `.env` sets any of them (`auth_mode=builtin` on its own excepted) and to upgrade a release that is already external when `.env` sets `auth_mode=external`; a release that is not external upgrades without it.

An introspection authenticator sets `allow_missing_audience: true`. An API key's introspection answer names no audience.

`auth.login_url` is required when `auth.mode` is `external`. The chart does not derive it. The apiserver does not forward a status change to the identity service: a freeze made in SaFE stays in SaFE. In external mode the apiserver serves SCIM and registers its SCIM target with the identity service at start-up; registration needs the identity service client to hold the `identity.scim.register` scope. `auth.provider_client` was removed, and setting it is an error. `auth.connection`, `auth.accounts_url`, `auth.keys_console_url` and `auth.logout_url` are what `GET /envs` returns for the console; `auth.logout_url` defaults to `/identity/api/v1/logout`, the identity service's logout on the console host, and a value that is not a path on that host is not reported. `auth.accounts_url` defaults to `/identity/#accounts` and `auth.keys_console_url` to `/identity/#keys`, the identity console's pages on the console host. `auth.connection` is the connection the console names on the authorize request when `sso.enable` is on and defaults to `okta-amd`; with `sso.enable` off the console names `local`.

`identity.console_url` (chart value, default empty) is the address of the identity console, a path such as `/identity` or an http(s) URL; the console links to team pages as `<console_url>/teams/<teamId>`, and `GET /envs` reports it as `identityConsoleUrl`. Empty means `/identity` in external mode. A person whose sign-in the identity provider refuses (`access_denied`) is offered to join when the address is a path: the console posts the identifier to `<console_url>/api/v1/access-requests`. The team display data of the [Team API](team.md) is read from the identity root with the introspection authenticator's client, which needs the `identity.teams.read` scope. `workspace_access.pending_ttl` (chart value, a Go duration, default `336h`) is how long a workspace access request stays pending before resource-manager closes it.

`rbac.subject_prefix` is the same value a consumer sets as `RBAC_SUBJECT_PREFIX`. resource-manager projects each workspace as ClusterRole `primus-safe:workspace:<name>:member`, which grants `use` on that workspace to its members and mapped groups, and ClusterRole `primus-safe:workspace:<name>:manager`, which grants `use` and `manage` to its managers. A frozen user is in neither binding. The platform system-admin role grants `use` and `manage` on every workspace. Builtin mode projects platform administrators as Users and writes no Groups. External mode binds platform roles only to the Groups `<prefix>system-admin` and `<prefix>system-admin-readonly`, so the mapped group names are those names. Sandbox admission and a SubjectAccessReview of a sandbox user need external mode and those mappings. `auth.group_mappings` is read when resource-manager starts. The SCIM server accepts a replace of `groups`; RFC 7643 defines that attribute as read-only, and this replace is an extension. It also accepts a replace of `teams` (an extension attribute, an array of team ids), recorded sorted and without duplicates in annotation `primus-safe.scim.teams`; a deactivation forgets the recorded teams.

Omitting `auth_mode` on a release that is not external renders the chart default `builtin`. Omitting it on a release that is already `external` is refused. Setting `auth_mode=external` refuses an upgrade that would drop another key the release has: the script exits non-zero before it applies anything and names the missing keys; copy them from `helm -n primus-safe get values primus-safe -o json | jq .auth`. With `auth_mode=external` it also refuses when it cannot read the running release.

The client Secret is created in the release namespace. The chart mounts that Secret and does not read another namespace.

## Turning external authentication on

1. The identity provider is serving discovery, token, introspection and, when SCIM is enabled, the SCIM client.
2. The client Secret exists in the SaFE namespace.
3. The apiserver registers the SCIM target with the identity service at start-up.
4. The database job has finished.
5. `auth.authenticators` is `oidc`, then `introspection`, then `builtin`. No `oidc` entry's `audience` is `sso.login.client_id`: the console's sign-in cookie is the identity provider's session, which the introspection entry accepts, and the console's ID token is not a credential.
6. Sign-in, `GET /users/self`, API keys and the LLM proxy succeed.
7. For sandbox admission, deploy this release with `sandbox.admission.actor` set (the other assertion fields are the chart defaults; `sandbox_admission_actor` or the control plane identity Secret sets it) and check that a non-member is denied. Then move the gatekeeper-constraints addon to 0.1.5. That addon no longer checks membership.

## Rolling back

Set `auth.mode: builtin` and roll the apiserver. The endpoints listed under "What the apiserver stops offering" work again. User records that external mode created stay. `spec.roles` that a SCIM PATCH wrote from `group_mappings` stay on the record and are effective again, including platform roles. A user that SCIM deleted stays frozen. Review those records after the rollback.

With `bootstrap/upgrade.sh` or the CD job, `auth_mode=builtin` in `.env` renders builtin. Leaving `auth_mode` unset on an external release is refused. To run external again, set `auth_mode=external` and the other `auth_*` keys.
