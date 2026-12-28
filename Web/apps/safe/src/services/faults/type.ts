export type FaultSource = 'condition' | 'alert'

/** `Open` and `Recovering` have not ended; `Resolved` and `Closed` (stopped by a person) have. */
export type FaultState = 'Open' | 'Recovering' | 'Resolved' | 'Closed'

export type NotIsolatedReason =
  | 'NoAction'
  | 'HourlyLimit'
  | 'ClusterLimit'
  | 'VirtualNode'
  | 'Stopped'

export interface FaultParams {
  offset?: number
  limit?: number
  sortBy?: string
  order?: 'asc' | 'desc'

  nodeId?: string
  monitorId?: string

  onlyOpen?: boolean
  source?: FaultSource
  /** Several separated by commas, as `severity`. */
  state?: string
  severity?: string
  rule?: string
}

export interface FaultsItemResp {
  totalCount: number
  items: FaultsData[]
}

/** The fields from `source` on come with fault handling; an older apiserver leaves them out. */
export interface FaultsData {
  id: string
  nodeId: string
  monitorId: string
  message: string
  action: string
  phase: string
  clusterId: string
  creationTime: string
  deletionTime: string
  source?: FaultSource
  /** The alert rule that made the fault; empty for a node check, as `severity`. */
  rule?: string
  severity?: string
  state?: FaultState
  /** Whether the fault isolates its node now. */
  isolated?: boolean
  /** Why an alert fault does not isolate its node; empty when it does. */
  notIsolatedReason?: NotIsolatedReason | ''
  /** 0 for a node check. */
  alertCount?: number
}

export interface FaultAlert {
  /** The alert's id in the alert center. */
  alertId: string
  startsAt: string
  endsAt: string | null
}

export interface FaultDetail extends FaultsData {
  /** At most 50, `alertCount` has the total; empty for a node check. */
  alerts: FaultAlert[]
  /** `false` keeps the isolation after the alerts resolve, until a person stops the fault. */
  autoRepair: boolean
  /** When all the alerts resolved; empty while one still fires. */
  recoveringSince: string
  stoppedBy: string
  stoppedTime: string
}
