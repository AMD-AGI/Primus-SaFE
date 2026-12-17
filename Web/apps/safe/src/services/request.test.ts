import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { AxiosError, type AxiosAdapter, type InternalAxiosRequestConfig } from 'axios'

const message = vi.fn()
vi.mock('element-plus', () => ({ ElMessage: (opts: unknown) => message(opts) }))
vi.mock('@/stores/cluster', () => ({ useClusterStore: () => ({ $reset: vi.fn() }) }))
vi.mock('@/stores/workspace', () => ({ useWorkspaceStore: () => ({ $reset: vi.fn() }) }))
vi.mock('@/stores/user', () => ({ useUserStore: () => ({ $patch: vi.fn() }) }))

import { request } from './request'

/**
 * An adapter that fails every request with status and the body data, or without an answer when
 * status is undefined.
 */
function failWith(status?: number, data: unknown = { errorMessage: 'nope' }): AxiosAdapter {
  return (config: InternalAxiosRequestConfig) => {
    if (status === undefined) {
      return Promise.reject(new AxiosError('timeout', 'ECONNABORTED', config))
    }
    const response = { status, statusText: '', headers: {}, config, data }
    return Promise.reject(new AxiosError('failed', 'ERR_BAD_RESPONSE', config, null, response))
  }
}

const location = { pathname: '/post-training/pt-1', search: '', href: '' }

beforeEach(() => {
  message.mockClear()
  location.href = ''
  vi.stubGlobal('location', location)
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('request silentErrors', () => {
  it.each([403, 404, 500, 503, undefined])(
    'rejects a failure with status %s with the raw error and shows nothing',
    async (status) => {
      const err = await request
        .get('/post-training/runs/pt-1', { adapter: failWith(status), silentErrors: true })
        .catch((e) => e)
      expect(err).toBeInstanceOf(AxiosError)
      expect((err as AxiosError).response?.status).toBe(status)
      expect(message).not.toHaveBeenCalled()
    },
  )

  it('still ends the session on a 401', async () => {
    const err = await request
      .get('/post-training/runs/pt-1', { adapter: failWith(401), silentErrors: true })
      .catch((e) => e)
    expect((err as AxiosError).response?.status).toBe(401)
    expect(location.href).toBe('/login?redirect=%2Fpost-training%2Fpt-1')
  })

  it('shows the error of a request without it', async () => {
    await request.get('/post-training/runs/pt-1', { adapter: failWith(500) }).catch(() => undefined)
    expect(message).toHaveBeenCalledTimes(1)
  })
})

describe('request dataPlaneRead', () => {
  it('rejects an answer that says the data plane is unavailable with the raw error and shows nothing', async () => {
    const down = { errorCode: 'Primus.00052', errorMessage: 'down', store: 'opensearch' }
    const err = await request
      .get('/usage/clusters', { adapter: failWith(503, down), dataPlaneRead: true })
      .catch((e) => e)
    expect((err as AxiosError).response?.data).toEqual(down)
    expect(message).not.toHaveBeenCalled()
  })

  it('shows a 503 that is not about the data plane with the message the server gave', async () => {
    const authDown = {
      errorCode: 'ServiceUnavailable',
      errorMessage: 'the authentication service is unavailable',
    }
    await request
      .get('/usage/clusters', { adapter: failWith(503, authDown), dataPlaneRead: true })
      .catch(() => undefined)
    expect(message).toHaveBeenCalledWith({
      type: 'error',
      message: 'ServiceUnavailable: the authentication service is unavailable',
    })
  })
})
