import axios from 'axios'

/** The HTTP status of a failed request, or undefined when the failure is not an axios error with a response. */
export const statusOf = (e: unknown): number | undefined =>
  axios.isAxiosError(e) ? e.response?.status : undefined

/**
 * The error code the apiserver puts in the body of the 403 that means "this user has no access
 * yet" (a user who holds only the first-login role). Other 403s carry other codes, or none.
 */
export const NO_ACCESS_ERROR_CODE = 'Primus.00051'

/**
 * Whether a failed request was refused with "no access yet": an axios error whose response is a
 * 403 carrying NO_ACCESS_ERROR_CODE in `errorCode`. A request sent quietly (skipErrorHandler)
 * reaches the caller as this raw axios error. Any other failure, including a 403 without the
 * code or with a body of another shape, is false.
 */
export const isNoAccess = (e: unknown): boolean => {
  if (!axios.isAxiosError(e) || e.response?.status !== 403) return false
  const body: unknown = e.response.data
  return (
    typeof body === 'object' &&
    body !== null &&
    (body as { errorCode?: unknown }).errorCode === NO_ACCESS_ERROR_CODE
  )
}

/**
 * The statuses a read of a cluster's data plane answers when its data cannot be had right now:
 * 503 when a store behind it is down (`Primus.00052`, with `store` naming it) and 429 when the
 * cluster's read interface is at its limit (`Primus.00053`, with `retryAfter` in seconds). Pages
 * show these in place, so their requests pass these as silentStatuses.
 */
export const DATA_PLANE_SILENT_STATUSES = [429, 503]

/** The error code of the 429; lists that read several clusters report it per cluster too. */
export const DATA_PLANE_BUSY_ERROR_CODE = 'Primus.00053'

export type DataPlaneFailure =
  | { kind: 'unavailable'; store?: string }
  | { kind: 'busy'; retryAfter?: number }

/**
 * Why a data-plane read failed, when the failure is one of DATA_PLANE_SILENT_STATUSES: a 503 is
 * `unavailable` and a 429 is `busy`, carrying `store` or `retryAfter` when the body has them. A
 * gateway's 503 has no such body and is still `unavailable`. Any other failure is undefined.
 */
export const dataPlaneFailureOf = (e: unknown): DataPlaneFailure | undefined => {
  if (!axios.isAxiosError(e)) return undefined
  const data: unknown = e.response?.data
  const body = typeof data === 'object' && data !== null ? (data as Record<string, unknown>) : {}
  switch (e.response?.status) {
    case 503:
      return { kind: 'unavailable', store: typeof body.store === 'string' ? body.store : undefined }
    case 429:
      return {
        kind: 'busy',
        retryAfter: typeof body.retryAfter === 'number' ? body.retryAfter : undefined,
      }
    default:
      return undefined
  }
}

const STORE_NAMES: Record<string, string> = {
  opensearch: 'log store (OpenSearch)',
  victoriametrics: 'metrics store (VictoriaMetrics)',
  postgres: 'database (PostgreSQL)',
  'dataplane-api': 'data plane',
}

/** The title and sentence a page shows in place of data the data plane could not give. */
export const describeDataPlaneFailure = (f: DataPlaneFailure) => {
  if (f.kind === 'busy') {
    const wait = f.retryAfter ? `in ${f.retryAfter} seconds` : 'shortly'
    return {
      title: 'Data plane busy',
      detail: `The cluster's data plane is handling too many requests. Try again ${wait}.`,
    }
  }
  const store = f.store ? (STORE_NAMES[f.store] ?? f.store) : 'data plane'
  return {
    title: 'Data unavailable',
    detail: `The cluster's ${store} cannot be reached right now.`,
  }
}

/**
 * What still references an object whose DELETE was refused with 409 (`Primus.00012`): the
 * `references` of the body. A 409 without them is an empty list; any other failure is undefined.
 */
export const referencesOf = (e: unknown): string[] | undefined => {
  if (!axios.isAxiosError(e) || e.response?.status !== 409) return undefined
  const refs: unknown = (e.response.data as { references?: unknown } | null)?.references
  return Array.isArray(refs) ? refs.map(String) : []
}
