## 📦 Installation Script Explanation

The [install.sh](../../bootstrap/install.sh) script provides a one-click installation for the Primus-SaFE system and all its dependent components. During the installation process, users need to provide a series of configuration parameters.

**Prerequisites:** `helm` and `kubectl` must be installed.

### 🛠️ Configuration Parameters Explanation

#### Network Configuration Parameters

- **ethernet_nic (Ethernet Interface)**
    - Ethernet interface name used for TCP communication
    - Default value: `eno0`
    - Examples: `eno0`, `eth0`, `enp3s0f0`, etc.

- **rdma_nic (RDMA Network Interface)**
    - List of network interfaces used for RDMA high-performance network communication
    - Default value: `rdma0,rdma1,rdma2,rdma3,rdma4,rdma5,rdma6,rdma7`
    - Supports multiple interfaces separated by commas

#### Cluster Resource Configuration

- **cluster_scale (Cluster Scale)**
    - Automatically adjusts resource allocation for management plane components based on cluster scale
    - Options: `small` (default), `medium`, `large`
    - Affects replica count, CPU, and memory resources for management components:
        - small: 1 replica, 2000m CPU, 4Gi memory (apiserver 8Gi)
        - medium: 2 replicas, 8000m CPU, 8Gi memory
        - large: 2 replicas, 32000m CPU, 16Gi memory

- **storage_class (Storage Class)**
    - Kubernetes StorageClass name for persistent storage
    - Default value: `local-path`
    - Requires the StorageClass to be pre-created by the administrator

#### Optional Feature Components

- **Primus-lens (Monitoring and Log Collection)**
    - Another open-source component from our team for system monitoring and log collection
    - Optional feature that can be enabled based on requirements (y/n, default: n)

- **S3 Storage Support**
    - Used for log downloading and other S3 storage functions
    - Optional feature that can be enabled during installation (y/n, default: n)
    - When enabled, users need to provide:
      - S3 endpoint: The S3 service endpoint URL
      - S3 bucket: The bucket name for storage
      - S3 access-key: The access key for authentication
      - S3 secret-key: The secret key for authentication
    - If any of these values are left empty, S3 support will be disabled automatically

- **Single Sign-On (SSO) with OIDC**
    - Enables logging in with an external Identity Provider (IdP) over OpenID Connect
    - Optional feature that can be enabled during installation (y/n, default: n)
    - When enabled, users need to provide:
      - SSO endpoint: The OIDC issuer URL of your IdP (e.g., `https://accounts.example.com`)
      - SSO client id: The client/application ID registered in your IdP
      - SSO client secret: The client/application secret issued by your IdP
      - SSO redirect uri: The redirect URL registered for your client in the IdP
        - This should point to your Primus‑SaFE Web Console base URL
        - Examples based on ingress choice:
          - nginx (NodePort): `http://<node-ip>:30183`
          - higress (domain): `https://<cluster>.primus-safe.amd.com`
    - What the installer does:
      - Creates a Kubernetes secret `primus-safe-sso` in namespace `primus-safe` with keys: `id`, `secret`, `endpoint`, `redirect_uri`
      - Enables the `sso.enable` flag and wires the secret into the Primus‑SaFE Helm values
    - Signing the console in at another OpenID Connect provider (`sso.login`, off by default):
      - The console can sign in at an OIDC provider where it is registered as a **public client**: no client secret,
        the authorization code flow with PKCE (S256), and a callback of the console's own, for example
        `https://<console host>/sso/callback`, registered exactly at the provider. The console sends the browser to the
        provider's authorization endpoint, the provider redirects back to that callback, and the apiserver exchanges the
        code with the PKCE verifier at the provider's token endpoint. `/envs` reports this sign-in as `ssoLoginUrl`;
        `ssoAuthUrl` stays the URL of the provider of the secret while it is configured. Sessions and users are kept as before: the session
        holds the provider's ID token (its `exp` is the session's end), and the user id comes from the `email` claim
        (else `sub`) by the same rule as for the other provider, so a person keeps one account whichever provider signed
        them in. Ask the provider for ID tokens that live as long as a session should. That is builtin mode; with
        `auth.mode: external` the browser keeps the identity provider's own session instead and the ID token is
        discarded (see [external authentication](../apis/external-authentication.md)).
      - Helm values (or `.env` for `bootstrap/upgrade.sh`): `sso.login.enable` (`oidc_login_enable`). `sso.login.issuer`
        (`oidc_login_issuer`), `sso.login.client_id` (`oidc_login_client_id`), and `sso.login.redirect_uri`
        (`oidc_login_redirect_uri`) can be left unset. Unset, they are `https://<sub_domain>.<domain>`, `safe-console`,
        and `https://<sub_domain>.<domain>/sso/callback`. A set value replaces that default. `sso.enable` may be
        `false`: the console then names the `local` connection on the identity authorize request, and sign-in is by
        local password. `upgrade.sh` refuses a value with a space, a quote, a backslash, `|` or `&`.
      - Other web apps that sign in through the console (SSO bridge) are listed in `sso.bridge_allowlist`
        (`.env`: `sso_bridge_allowlist`, a JSON array in single quotes). For example, a site whose identity provider
        serves the console's own host:

        ```bash
        sso_enable=true
        oidc_login_enable=true
        oidc_login_issuer=https://console.example.com
        oidc_login_client_id=safe-console
        oidc_login_redirect_uri=https://console.example.com/sso/callback
        sso_bridge_allowlist='["http://localhost:5173","http://127.0.0.1:5173"]'
        ```

        Helm renders `sso.login` and `sso.bridge_allowlist` from the chart defaults on a fresh install.
        An omitted `oidc_login_enable` is `false`. An omitted `sso_bridge_allowlist` is `[]`. An omitted
        `sso_enable` is `true`. An upgrade keeps a running release's `sso.login` and a non-empty allowlist
        when `.env` sets neither. Without `jq` that upgrade stops instead of writing the chart defaults.
      - The provider of the `primus-safe-sso` secret keeps working while the secret is there: codes other web apps bring
        through the SSO bridge (no PKCE verifier) are exchanged there, and sessions it made stay valid until they expire.
        Once nothing uses it, remove it with `sso.secret: ""` (`.env`: `sso_secret=`): the secret is then not mounted.
        `upgrade.sh` accepts `sso_secret=` only together with `oidc_login_enable=true`, since the apiserver needs one of the two.
      - Off again: `sso.login.enable: false` (with the secret still configured) and roll the apiserver.
    - Other web apps on the console's host that send a signed-out browser to the console's
      `/login?redirect=<path>` get it back after sign-in only when the path is under one of
      `console.return_prefixes` (`.env`: `console_return_prefixes`, a JSON array in single quotes). Each entry is a
      plain path prefix (`/dispatron`, `/apps/x`: no trailing slash, no `.` or `..` segment); others are ignored.
      Unset, the list is `/dispatron`, `/autopilot`, `/binding`, `/blog-drafts` and `/identity`; `'[]'` allows none. The console
      reads it from `/api/v1/envs` (`consoleReturnPrefixes`) and uses the default list while that cannot be read.
      For example, to also return to the Claw API's download links:

      ```bash
      console_return_prefixes='["/dispatron","/autopilot","/binding","/blog-drafts","/claw-api"]'
      ```

      Left out of `.env`, `upgrade.sh` keeps the list of the running release.
    - Every proxy between a client and the apiserver is listed in `apiserver.trusted_proxies`
      (`.env`: `apiserver_trusted_proxies`, a JSON array of IP addresses or CIDRs in single quotes). The client
      address of a request (API key IP whitelist, audit log) is the peer of the connection, or the address the
      listed proxies forwarded in `X-Forwarded-For` or `X-Real-IP`. Unset, the list is empty and no proxy is trusted.
      The entries are the addresses from which each proxy connects to the next hop: the ingress gateway for the
      apiserver's host and, for the console's host, the ingress gateway and the console's web Pods. With a hop left
      out, the client address is the address of that hop. A listed address names the client address of the requests
      it sends, so the entries cover the proxies only, not a range that also holds other Pods or nodes. For example:

      ```bash
      apiserver_trusted_proxies='["10.244.1.10","10.244.2.0/28"]'
      ```

      Left out of `.env`, `upgrade.sh` keeps the list of the running release.

#### Image and Network Configuration

- **Image Pull Secret**
    - Authentication information for component image downloads (y/n, default: n)
    - If enabled, requires image registry address, username, and password
    - If you choose not to provide registry credentials, the installer creates an empty image pull secret with the correct type so all components reference a consistent secret name

- **Ingress Gateway**
    - External service gateway
    - Supports `nginx` (default) and `higress` types
    - If `higress` is selected:
      - You must enter a cluster name (lowercase with hyphen, used as the subdomain)
      - After installation, you can access the web service at: `https://<cluster>.primus-safe.amd.com`
    - If `nginx` is selected, after installation you can access the web service via any Kubernetes node HostIP on port `30183` (NodePort), e.g., `http://10.0.0.31:30183`
    - You must configure external access for the chosen address (e.g., a public DNS/domain)

#### Storage and Data Plane

- **csi_volume_handle**
    - CSI volume handle for persistent filesystem (PFS) storage in workspaces
    - Leave empty to disable PFS for workspace creation
    - When set, the installer creates a PV template ConfigMap for workspace provisioning

- **install_node_agent**
    - Whether to install the Primus‑SaFE data plane (node-agent) component (y/n, default: n)
    - When enabled, deploys the node-agent DaemonSet on the cluster

#### Optional Settings From the Environment

These have no prompt. Set them in the environment of `install.sh` (for example
`sandbox_env_secret=sandbox-env ./install.sh`); they are written to `.env`, so later upgrades keep
them. See [upgrade.md](upgrade.md) for what each does.

- **sandbox_extra_ca_secret**: Secret of extra CA certificates that sandboxes trust (`sandbox.extra_ca_secret`)
- **sandbox_env_secret**: `sandbox-env` or empty (`sandbox.env_secret`); any other value stops the install before anything is installed
- **web_root_redirect**: where a browser opening the bare `/` of the console's host is sent, a path on that host such as `/portal/`; empty keeps the console there (`web.root_redirect`)
- **sandbox_admission_actor**: client id of the sandbox control plane; omitted, the value of the identity client Secret key that the Deployment `agent-sandbox-system/agent-sandbox-controlplane` names in `IDENTITY_CLIENT_ID` (`agent-sandbox-identity-client` and `client_id` without that Deployment) is used and written to `.env`; one that exists but cannot be read stops the install. When `agent-sandbox-system` exists, install.sh also applies `bootstrap/cd-installer-rbac-sandbox.yaml`, so a console deployment can read them. With an actor, sandbox admission is on for Workloads created by the sandbox control plane, with the chart's assertion fields (`charts/primus-safe/examples/agentsandbox-admission.yaml`); without one it stays off. The key set URL is derived from the cluster host and is not set here
- **sandbox_admission_enabled**: `false` keeps sandbox admission off even with an actor

### 🚀 Installation Process

The script performs the following steps after configuration:

1. **Step 1:** Collects user input configuration parameters
2. **Step 2:** Creates required Kubernetes secrets:
   - Image pull secret (real or empty placeholder, same name used by all components)
   - Optional S3 secret (when S3 enabled)
   - Optional SSO secret (when SSO enabled)
3. **Step 3:** Installs grafana-operator monitoring component
4. **Step 4:** Deploys Primus‑SaFE admin plane components:
   - Installs `primus-pgo` (Postgres Operator)
   - Waits for Postgres Operator to be running
   - Installs/Upgrades `primus-safe` (apiserver, webhooks, controllers)
5. **Step 5:** Upgrades `primus-safe-cr` (custom resources)
6. **Step 6:** Optionally deploys Primus‑SaFE data plane components (`node-agent`) when `install_node_agent` is enabled
7. **Step 7:** Saves configuration parameters to `.env` file for future upgrades

### 📄 Artifacts Created

- Kubernetes Secrets (namespace `primus-safe`):
  - `primus-safe-image`: image pull secret (type `kubernetes.io/dockerconfigjson`)
  - `primus-safe-s3`: only when S3 is enabled, keys: `endpoint`, `bucket`, `access_key`, `secret_key`. Two
    optional keys say how an HTTPS endpoint's certificate is verified; add them to the secret when needed:
    - `ca_bundle`: PEM certificates of the authorities that sign the endpoint's certificate, trusted in addition
      to the system's. Use it for an endpoint behind a private authority, such as a MinIO behind an ingress
      with a company CA.
    - `insecure_skip_verify`: `true` turns the verification off. Use it only for an endpoint whose certificate
      cannot be verified at all.
  - `primus-safe-sso`: only when SSO is enabled, keys: `id`, `secret`, `endpoint`, `redirect_uri`
  - `primus-safe-email-relay-submit`: created by the chart when the database is enabled, once, and kept across
    upgrades; key `token`. It authorizes only `POST /api/v1/email-relay/submit`, sent in the
    `X-Email-Relay-Token` header, and is the credential to give a service that submits e-mail through the relay
    (such as the identity service). The apiserver reads it from the file named by `email_relay.submit_token_file`
    (`/etc/secrets/email-relay-submit/token`, the mounted Secret) on every request, and does not accept it on any
    other route. Delete it and run an upgrade to rotate it; the apiserver reads the new token
    once the kubelet has updated the mount. With `notification.email_relay.identity_namespace` set (for example
    `primus-identity`), every install and upgrade also writes the current token to a Secret of the same name in
    that namespace, which must exist; the identity service mounts that copy.
    The relay routes (`/stream`, `/:id/ack`, `/:id/fail`, and `/submit` without that token) accept the internal
    token (`X-Internal-Token`) or a writable system administrator; a read-only administrator, an ordinary user
    and a delegated token get `403`. Each user's submissions are limited to 60 per minute on each apiserver replica.
- `.env` file (in `bootstrap/`) with the following keys for future upgrades:
  - `ethernet_nic`, `rdma_nic`, `cluster_scale`, `storage_class`
  - `lens_enable`, `s3_enable`, `sso_enable`
  - `ingress`, `sub_domain`
  - `install_node_agent`, `csi_volume_handle`
  - `sandbox_extra_ca_secret`, `sandbox_env_secret`
  - `web_root_redirect`, `sandbox_admission_actor`, `sandbox_admission_enabled`

### 🔄 Install Command

To execute the install:

```bash
cd bootstrap
./install.sh
```
