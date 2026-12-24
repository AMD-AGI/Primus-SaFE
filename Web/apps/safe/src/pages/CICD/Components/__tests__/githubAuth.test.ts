import { describe, expect, it } from 'vitest'
import {
  buildGitHubAppPayload,
  buildGitHubAuthPayload,
  isGithubRunnerAuth,
  usesGitHubApp,
  validateGitHubApp,
  validateGitHubAuthForm,
  type GitHubAuthForm,
} from '../githubAuth'

const baseForm = (overrides: Partial<GitHubAuthForm>): GitHubAuthForm => ({
  githubAuthType: 'github_app',
  githubAppId: '',
  githubAppInstallationId: '',
  githubAppPrivateKey: '',
  githubToken: '',
  ...overrides,
})

describe('CICD GitHub auth payload', () => {
  it('builds a GitHub App payload', () => {
    expect(
      buildGitHubAuthPayload(
        baseForm({
          githubAppId: ' 12345 ',
          githubAppInstallationId: ' 67890 ',
          githubAppPrivateKey: ' private-key ',
        }),
      ),
    ).toEqual({
      type: 'github_app',
      appId: '12345',
      installationId: '67890',
      privateKey: 'private-key',
    })
  })

  it('builds a legacy PAT payload', () => {
    expect(
      buildGitHubAuthPayload(
        baseForm({
          githubAuthType: 'pat',
          githubToken: ' ghp_test ',
        }),
      ),
    ).toEqual({
      type: 'pat',
      token: 'ghp_test',
    })
  })

  it('builds a registration token payload from the same token field', () => {
    expect(
      buildGitHubAuthPayload(
        baseForm({
          githubAuthType: 'registration_token',
          githubToken: ' CLOJQCKV5GDWX2W7MTRQNVLKT7ERY ',
        }),
      ),
    ).toEqual({
      type: 'registration_token',
      token: 'CLOJQCKV5GDWX2W7MTRQNVLKT7ERY',
    })
  })

  it('validates required GitHub App fields', () => {
    expect(validateGitHubAuthForm(baseForm({ githubAppId: '12345' }))).toEqual([
      'Please input GitHub App installation ID',
      'Please input GitHub App private key',
    ])
  })

  it('validates the token field for both token-based auth types', () => {
    expect(validateGitHubAuthForm(baseForm({ githubAuthType: 'pat' }))).toEqual([
      'Please input GitHub token',
    ])
    expect(validateGitHubAuthForm(baseForm({ githubAuthType: 'registration_token' }))).toEqual([
      'Please input GitHub token',
    ])
  })

  it('only treats registration_token as the GithubRunner kind', () => {
    expect(isGithubRunnerAuth('registration_token')).toBe(true)
    expect(isGithubRunnerAuth('pat')).toBe(false)
    expect(isGithubRunnerAuth('github_app')).toBe(false)
  })

  it('shows the GitHub App of a GithubRunner only when the cleanup is on', () => {
    expect(usesGitHubApp(baseForm({ githubAuthType: 'github_app' }))).toBe(true)
    expect(usesGitHubApp(baseForm({ githubAuthType: 'registration_token' }))).toBe(false)
    expect(
      usesGitHubApp(baseForm({ githubAuthType: 'registration_token', githubAppCleanup: true })),
    ).toBe(true)
    expect(usesGitHubApp(baseForm({ githubAuthType: 'pat', githubAppCleanup: true }))).toBe(false)
  })

  it('names each empty GitHub App field and trims the payload', () => {
    const form = baseForm({ githubAppId: ' 1 ', githubAppPrivateKey: ' key ' })
    expect(validateGitHubApp(form)).toEqual({
      githubAppInstallationId: 'Please input GitHub App installation ID',
    })
    expect(buildGitHubAppPayload({ ...form, githubAppInstallationId: ' 2 ' })).toEqual({
      appId: '1',
      installationId: '2',
      privateKey: 'key',
    })
  })
})
