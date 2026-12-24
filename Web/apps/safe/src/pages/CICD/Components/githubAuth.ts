import type { GitHubAppPayload, GitHubAuthPayload } from '@/services/workload/type'

// 'registration_token' selects the GithubRunner kind rather than AutoscalingRunnerSet:
// the runner registers itself with a short-lived token instead of letting ARC mint
// credentials from an App or PAT. It carries the same single token field as 'pat'.
export type GitHubAuthType = 'github_app' | 'pat' | 'registration_token'

export interface GitHubAppForm {
  githubAppId: string
  githubAppInstallationId: string
  githubAppPrivateKey: string
}

export interface GitHubAuthForm extends GitHubAppForm {
  githubAuthType: GitHubAuthType
  // Whether a GithubRunner, which registers with a token, also stores a GitHub App.
  githubAppCleanup?: boolean
  githubToken: string
}

export const GITHUB_APP_CLEANUP_INFO =
  'SaFE uses this GitHub App to remove the runners from GitHub when the workload is deleted. ' +
  'The App needs write access to Administration of the repository, or to Self-hosted runners of the organization.'

const clean = (value: string) => value.trim()

const isTokenAuth = (type: GitHubAuthType): type is 'pat' | 'registration_token' =>
  type === 'pat' || type === 'registration_token'

export const isGithubRunnerAuth = (type: GitHubAuthType) => type === 'registration_token'

// The GitHub App fields that are still empty, by form field.
export const validateGitHubApp = (
  form: GitHubAppForm,
): Partial<Record<keyof GitHubAppForm, string>> => ({
  ...(clean(form.githubAppId) ? {} : { githubAppId: 'Please input GitHub App ID' }),
  ...(clean(form.githubAppInstallationId)
    ? {}
    : { githubAppInstallationId: 'Please input GitHub App installation ID' }),
  ...(clean(form.githubAppPrivateKey)
    ? {}
    : { githubAppPrivateKey: 'Please input GitHub App private key' }),
})

export const buildGitHubAppPayload = (form: GitHubAppForm): GitHubAppPayload => ({
  appId: clean(form.githubAppId),
  installationId: clean(form.githubAppInstallationId),
  privateKey: clean(form.githubAppPrivateKey),
})

// Whether the form shows the GitHub App fields, as the authentication or for the cleanup.
export const usesGitHubApp = (form: GitHubAuthForm) =>
  form.githubAuthType === 'github_app' ||
  (isGithubRunnerAuth(form.githubAuthType) && Boolean(form.githubAppCleanup))

export const validateGitHubAuthForm = (form: GitHubAuthForm): string[] => {
  if (isTokenAuth(form.githubAuthType)) {
    return clean(form.githubToken) ? [] : ['Please input GitHub token']
  }

  return Object.values(validateGitHubApp(form))
}

export const buildGitHubAuthPayload = (form: GitHubAuthForm): GitHubAuthPayload => {
  if (isTokenAuth(form.githubAuthType)) {
    return {
      type: form.githubAuthType,
      token: clean(form.githubToken),
    }
  }

  return { type: 'github_app', ...buildGitHubAppPayload(form) }
}
