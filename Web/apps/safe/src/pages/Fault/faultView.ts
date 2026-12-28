import type { RouteLocationRaw } from 'vue-router'
import type { FaultsData, FaultState, NotIsolatedReason } from '@/services'

/** The Faults page with one fault's detail open. */
export const faultRoute = (id: string): RouteLocationRaw => ({
  path: '/fault',
  query: { faultId: id },
})

export const FAULT_STATES: FaultState[] = ['Open', 'Recovering', 'Resolved', 'Closed']
export const STATE_FILTERS = FAULT_STATES.map((value) => ({ text: value, value }))

export const STATE_TAG: Record<FaultState, 'danger' | 'warning' | 'success' | 'info'> = {
  Open: 'danger',
  Recovering: 'warning',
  Resolved: 'success',
  Closed: 'info',
}

export const SOURCE_FILTERS = [
  { text: 'Node check', value: 'condition' },
  { text: 'Alert rule', value: 'alert' },
]

/**
 * Why an alert fault leaves its node schedulable. Past a limit the system does not isolate the
 * node later on its own, so an administrator has to look at it.
 */
export const NOT_ISOLATED: Record<NotIsolatedReason, { text: string; needsAdmin: boolean }> = {
  NoAction: { text: 'The rule only records', needsAdmin: false },
  HourlyLimit: { text: 'Hourly isolation limit reached', needsAdmin: true },
  ClusterLimit: { text: '20% of the cluster isolated', needsAdmin: true },
  VirtualNode: { text: 'Virtual node', needsAdmin: false },
  Stopped: { text: 'Stopped by a person', needsAdmin: false },
}

/** Whether the fault isolates its node, and why not; none from an apiserver older than fault handling. */
export const isolationOf = (
  f: Pick<FaultsData, 'isolated' | 'notIsolatedReason'>,
): { text: string; needsAdmin: boolean } | undefined => {
  if (f.isolated === undefined) return undefined
  if (f.isolated) return { text: 'Yes', needsAdmin: false }
  return f.notIsolatedReason ? NOT_ISOLATED[f.notIsolatedReason] : { text: 'No', needsAdmin: false }
}

export const NEEDS_ADMIN_HINT =
  'The system does not isolate this node later on its own. Check the node, and isolate it by hand if it needs to be.'

/**
 * Stop ends a fault that has not ended. A stopped alert fault gets its deletion time only once its
 * alerts resolve, so the state decides; an apiserver older than fault handling reports none, and
 * there a fault without a deletion time has not been stopped.
 */
export const canStop = (f: Pick<FaultsData, 'state' | 'deletionTime'>): boolean =>
  f.state ? f.state === 'Open' || f.state === 'Recovering' : !f.deletionTime
