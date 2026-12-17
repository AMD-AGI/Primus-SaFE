import { AxiosError, type InternalAxiosRequestConfig } from 'axios'
import { describe, expect, it } from 'vitest'
import {
  NO_ACCESS_ERROR_CODE,
  dataPlaneFailureOf,
  isNoAccess,
  referencesOf,
  statusOf,
} from './httpStatus'

// An error as axios raises it for a response with this status and body.
const httpError = (status: number, data?: unknown) =>
  new AxiosError('failed', 'ERR_BAD_REQUEST', undefined, undefined, {
    status,
    statusText: '',
    data,
    headers: {},
    config: {} as InternalAxiosRequestConfig,
  })

describe('NO_ACCESS_ERROR_CODE', () => {
  // The apiserver's contract; the tests elsewhere write the code out on purpose.
  it('is the code the apiserver sends for "no access yet"', () => {
    expect(NO_ACCESS_ERROR_CODE).toBe('Primus.00051')
  })
})

describe('isNoAccess', () => {
  it.each([
    [
      '403 with the no-access code',
      httpError(403, { errorCode: 'Primus.00051', errorMessage: 'The user has no access yet' }),
    ],
    ['403 with the code and no message', httpError(403, { errorCode: 'Primus.00051' })],
  ])('is true for a %s', (_label, error) => {
    expect(isNoAccess(error)).toBe(true)
  })

  it.each([
    [
      '403 with another code',
      httpError(403, { errorCode: 'Primus.00003', errorMessage: 'denied' }),
    ],
    ['403 with an empty object body', httpError(403, {})],
    ['403 with no body', httpError(403)],
    ['403 with a null body', httpError(403, null)],
    ['403 with a string body', httpError(403, 'Primus.00051')],
    ['403 with an HTML body', httpError(403, '<html>Forbidden</html>')],
    ['403 with an array body', httpError(403, [{ errorCode: 'Primus.00051' }])],
    ['403 with a numeric code', httpError(403, { errorCode: 51 })],
    ['403 with the code under another key', httpError(403, { code: 'Primus.00051' })],
    ['403 with the code nested', httpError(403, { error: { errorCode: 'Primus.00051' } })],
    ['401 with the code', httpError(401, { errorCode: 'Primus.00051' })],
    ['500 with the code', httpError(500, { errorCode: 'Primus.00051' })],
    ['a network error (no response)', new AxiosError('Network Error', 'ERR_NETWORK')],
    ['a plain Error', new Error('Primus.00051')],
    ['a string', 'Primus.00051'],
    [
      'a plain object that looks like one',
      { response: { status: 403, data: { errorCode: 'Primus.00051' } } },
    ],
    ['null', null],
    ['undefined', undefined],
  ])('is false for %s', (_label, error) => {
    expect(isNoAccess(error)).toBe(false)
  })
})

describe('dataPlaneFailureOf', () => {
  it.each([
    [
      '503 naming the store',
      httpError(503, { errorCode: 'Primus.00052', errorMessage: 'down', store: 'opensearch' }),
      { kind: 'unavailable', store: 'opensearch' },
    ],
    [
      '503 with the code and no store',
      httpError(503, { errorCode: 'Primus.00052', errorMessage: 'down' }),
      { kind: 'unavailable' },
    ],
    [
      '429 asking to wait',
      httpError(429, { errorCode: 'Primus.00053', errorMessage: 'busy', retryAfter: 2 }),
      { kind: 'busy', retryAfter: 2 },
    ],
    [
      '429 with the code and no wait',
      httpError(429, { errorCode: 'Primus.00053', errorMessage: 'busy' }),
      { kind: 'busy' },
    ],
  ])('classifies a %s', (_label, error, failure) => {
    expect(dataPlaneFailureOf(error)).toEqual(failure)
  })

  it.each([
    [
      'a 503 with another code',
      httpError(503, {
        errorCode: 'ServiceUnavailable',
        errorMessage: 'the authentication service is unavailable',
      }),
    ],
    ['a 503 from a gateway', httpError(503, '<html>Service Unavailable</html>')],
    ['a 429 with no body', httpError(429)],
    ['a 404', httpError(404)],
    ['a network error', new AxiosError('Network Error', 'ERR_NETWORK')],
    ['a string', 'Request failed.'],
  ])('is undefined for %s', (_label, error) => {
    expect(dataPlaneFailureOf(error)).toBeUndefined()
  })
})

describe('statusOf', () => {
  it('reads the status of an axios error with a response', () => {
    expect(statusOf(httpError(403))).toBe(403)
  })

  it.each([
    ['a network error', new AxiosError('Network Error', 'ERR_NETWORK')],
    ['a string', 'Request failed.'],
    ['undefined', undefined],
  ])('is undefined for %s', (_label, error) => {
    expect(statusOf(error)).toBeUndefined()
  })
})

describe('referencesOf', () => {
  it('reads what a refused DELETE is still referenced by', () => {
    const error = httpError(409, { errorCode: 'Primus.00012', references: ['gpu-hang', 'oom'] })
    expect(referencesOf(error)).toEqual(['gpu-hang', 'oom'])
  })

  it('is an empty list for a 409 without references', () => {
    expect(referencesOf(httpError(409))).toEqual([])
  })

  it('is undefined for another failure', () => {
    expect(referencesOf(httpError(404, { references: ['gpu-hang'] }))).toBeUndefined()
  })
})
