import type { UserQos } from '../qos/type'

export interface RegisterReq {
  name: string
  type: string
  workspaces?: string[]
  password: string
}

export interface LoginReq {
  type: string
  name?: string
  password?: string
  code?: string | number
  state?: string | number
}

export interface BaseUserResp {
  id: string
  name: string
  email: string
  type: string
  roles: string[]
}

export interface UserLowUtilizationScope {
  exempt?: boolean
}

// Per-user low utilization settings keyed by workspace id. They take precedence over the workspace policy.
export interface UserLowUtilization {
  workspaces?: Record<string, UserLowUtilizationScope>
}

export interface EditUserResp {
  password?: string
  email?: string
  roles?: string[]
  workspaces?: string[]
  addWorkspaces?: string[]
  removeWorkspaces?: string[]
  managedWorkspaces?: string[]
  restrictedType?: number
  qos?: UserQos
  lowUtilization?: UserLowUtilization
}

export interface LoginResp extends BaseUserResp {
  expire?: number
  token?: string
}

export interface Workspace {
  id: string
  name: string
  // How the user reaches the workspace: direct, team:<id>, group:<name> or default
  sources?: string[]
}
export interface UserSelfData extends BaseUserResp {
  workspaces: Workspace[]
  managedWorkspaces?: Workspace[]
  // IDs of the workspaces where the user is an important user (high priority)
  importantWorkspaces?: string[]
  creationTime: string
  restrictedType: number
  // Only set when the list is filtered by workspace: direct and team:<id>
  sources?: string[]
  qos?: UserQos
  lowUtilization?: UserLowUtilization
}

// GET /users/self/workspaces: the workspaces the user can access and the ones the user manages
export interface SelfWorkspacesResp {
  workspaces: Workspace[]
  managedWorkspaces: Workspace[]
  // IDs of the workspaces where the user is an important user (high priority)
  importantWorkspaces?: string[]
}

// GET /users/:name/workspaces: the workspaces a user reaches by any source, and the ones the user manages
export type UserEffectiveWorkspacesResp = SelfWorkspacesResp

export interface UsersItemResp {
  totalCount: number
  items: UserSelfData[]
}

export interface EnvsResp {
  // Robust GPU aggregation. Absent or false means the homepage must not call it.
  enableRobust?: boolean
  enableLogDownload: boolean
  enableLog: boolean
  enableSsh: boolean
  sshPort?: number
  sshIP?: string
  authoringImage?: string
  // How requests are authenticated. With 'external' an identity provider owns sign-in,
  // accounts, API keys and platform roles; the console hides what the server refuses.
  authMode?: 'builtin' | 'external'
  // With 'external': the path on this console's own origin where the deployment routes API key
  // creation, listing and revocation to the identity provider. Absent when nothing is routed there.
  apiKeysUrl?: string
  // Present only when authMode is external: where the browser signs in (auth.login_url). Not an SSO URL.
  loginUrl?: string
  // Present only when authMode is external: the path on this console's own origin where sign-out ends the
  // identity provider's session (auth.logout_url). The browser's session is the provider's, not the apiserver's.
  logoutUrl?: string
  // Present only when authMode is external: the connection named on the authorize request.
  // Empty omits the parameter.
  connection?: string
  // Page to open for accounts when authMode is external. Absent when the deployment sets none.
  accountsUrl?: string
  // Page to open for API keys when authMode is external. Absent when the deployment sets none.
  keysUrl?: string
  // sso.enable. When set, the console signs in with SSO, including when it opens the identity
  // console. When unset, that console asks for a username and password.
  ssoEnable?: boolean
  // The console's sign-in when authMode is not external and the server has one with PKCE (sso.login).
  ssoLoginUrl?: string
  // The console signs in only with PKCE (sso.login is on), even while ssoLoginUrl is empty because
  // the provider cannot be reached.
  ssoPkce?: boolean
  // origins (optionally with a path prefix) other than this console allowed to receive the SSO code
  ssoBridgeAllowlist?: string[]
  // Path prefixes on this host the console returns to after sign-in (console.return_prefixes);
  // absent on older servers, which leaves the console's default list (utils/returnPath.ts)
  consoleReturnPrefixes?: string[]
  // cd
  cdRequireApproval?: boolean
  // Address of the identity console (path or http(s) URL), from which links to team pages are built.
  // Absent when the deployment sets none.
  identityConsoleUrl?: string
  // Whom a signed-in user without access should ask for it (plain text, may be empty or absent
  // on older servers). Never render it as HTML.
  accessContact?: string
  // KubeSpray image tags mapped to the Kubernetes version each one installs. The pair is
  // not free-form: picking an image determines the version, so the form derives it.
  kubeSprayK8sVersions?: Record<string, string>
}

export interface UserSettings {
  enableNotification: boolean
}
