import type { Router } from 'vue-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'

type Guard = (to: object, from: object, next: (to?: unknown) => void) => Promise<void>

const prompt = vi.fn()
const showError = vi.fn()
const getEnvs = vi.fn()
const fetchMock = vi.fn()

vi.mock('element-plus', () => ({
  ElMessage: { info: vi.fn(), error: (...a: unknown[]) => showError(...a) },
  ElMessageBox: { prompt: (...a: unknown[]) => prompt(...a) },
}))
vi.mock('@/stores/user', () => ({ useUserStore: () => ({ session: 'anonymous' }) }))
vi.mock('@/services/login', () => ({ getEnvs: () => getEnvs(), ssoLoginRaw: vi.fn() }))
vi.mock('@/utils', () => ({ getSafeRedirect: (v?: string) => v || '/' }))

import setupAuthGuard from './auth'

// Where identity sends someone the identity provider refused because they are not in the group yet.
async function join(identifier: string) {
  let guard!: Guard
  setupAuthGuard({ beforeEach: (fn: Guard) => (guard = fn) } as unknown as Router)
  prompt.mockResolvedValue({ value: identifier })
  const next = vi.fn()
  const query = {
    error: 'access_denied',
    error_description: 'User is not assigned to the client application.',
  }
  await guard({ query, path: '/sso/callback', fullPath: '/sso/callback' }, {}, next)
  return next
}

const refused = expect.objectContaining({
  path: '/sso-error',
  query: expect.objectContaining({ error: 'access_denied' }),
})

describe('Join on an access_denied callback', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.stubGlobal('sessionStorage', { getItem: () => null, setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('localStorage', { getItem: () => null, setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('history', { replaceState: vi.fn() })
    vi.stubGlobal('fetch', fetchMock)
    vi.spyOn(console, 'error').mockImplementation(() => {})
    getEnvs.mockResolvedValue({ authMode: 'external', identityConsoleUrl: '/identity' })
    fetchMock.mockResolvedValue(new Response('{"status":"requested"}', { status: 202 }))
  })

  it('asks the identity service, and shows the person as joined', async () => {
    const next = await join(' ada@example.com ')
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/identity/api/v1/access-requests')
    expect(init).toMatchObject({ method: 'POST', body: '{"identifier":"ada@example.com"}' })
    expect(next).toHaveBeenCalledWith({
      path: '/sso-error',
      query: { error: 'joined', error_description: 'ada@example.com' },
    })
  })

  it.each([
    [
      404,
      '{"errorMessage":"User not found in Active Directory."}',
      'User not found in Active Directory.',
    ],
    [404, '404 page not found', 'Access cannot be requested here'],
  ])('shows why a request was refused with %i %s', async (status, body, reason) => {
    fetchMock.mockResolvedValue(new Response(body, { status }))
    const next = await join('ada')
    expect(showError).toHaveBeenCalledWith(expect.stringContaining(reason))
    expect(next).toHaveBeenCalledWith(refused)
  })

  it.each([undefined, 'https://identity.example.com'])(
    'does not offer to join with the identity console at %s',
    async (identityConsoleUrl) => {
      getEnvs.mockResolvedValue({ authMode: 'external', identityConsoleUrl })
      const next = await join('ada')
      expect(prompt).not.toHaveBeenCalled()
      expect(fetchMock).not.toHaveBeenCalled()
      expect(next).toHaveBeenCalledWith(refused)
    },
  )
})
