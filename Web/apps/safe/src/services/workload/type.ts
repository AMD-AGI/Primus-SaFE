export enum WorkloadPhase {
  Succeeded = 'Succeeded',
  Failed = 'Failed',
  Pending = 'Pending',
  Running = 'Running',
  Stopped = 'Stopped',
}
export const phaseFilters = Object.values(WorkloadPhase).map((p) => ({
  text: p,
  value: p,
}))

type WorkloadTagType = 'success' | 'danger' | 'info' | 'primary'

export const WorkloadPhaseButtonType: Record<string, { type: WorkloadTagType }> = {
  Succeeded: {
    type: 'success',
  },
  Failed: {
    type: 'danger',
  },
  Pending: {
    type: 'info',
  },
  Running: {
    type: 'primary',
  },
  Stopped: {
    type: 'info',
  },
}

export enum WorkloadKind {
  Deployment = 'Deployment',
  StatefulSet = 'StatefulSet',

  AutoscalingRunnerSet = 'AutoscalingRunnerSet',
  GithubRunner = 'GithubRunner',
  EphemeralRunner = 'EphemeralRunner',
  UnifiedJob = 'UnifiedJob',

  PyTorchJob = 'PyTorchJob',
  Authoring = 'Authoring',
  TorchFT = 'TorchFT',
  RayJob = 'RayJob',
  Sandbox = 'Sandbox',
  DynamoDeployment = 'DynamoDeployment',
  InferaDeployment = 'InferaDeployment',
  Atom = 'Atom',
  SGLangRouter = 'SGLangRouter',
}
// kind -> base path
export const KindPathMap: Record<WorkloadKind, `/${string}`> = {
  [WorkloadKind.PyTorchJob]: '/training',
  [WorkloadKind.Authoring]: '/authoring',
  [WorkloadKind.Deployment]: '/infer',
  [WorkloadKind.StatefulSet]: '/infer',
  [WorkloadKind.AutoscalingRunnerSet]: '/cicd',
  [WorkloadKind.GithubRunner]: '/cicd',
  [WorkloadKind.EphemeralRunner]: '/cicd',
  [WorkloadKind.UnifiedJob]: '/cicd',
  [WorkloadKind.TorchFT]: '/torchft',
  [WorkloadKind.RayJob]: '/rayjob',
  [WorkloadKind.Sandbox]: '/sandbox-workload',
  [WorkloadKind.DynamoDeployment]: '/dynamo',
  [WorkloadKind.InferaDeployment]: '/infera',
  [WorkloadKind.Atom]: '/atom',
  [WorkloadKind.SGLangRouter]: '/sglang-router',
} as const

export type PriorityValue = 0 | 1 | 2

export const PRIORITY_LABEL_MAP: Record<PriorityValue, 'Low' | 'Medium' | 'High'> = {
  0: 'Low',
  1: 'Medium',
  2: 'High',
}

export interface WorkloadNodesHistoryItem {
  dispatchCount: number
  phase?: string
  startTime?: string
  endTime?: string
  nodes: string[][]
  ranks?: string[][]
}

export interface WorkloadParams {
  workspaceId?: string
  clusterId?: string
  kind?: WorkloadKind | string

  phase?: WorkloadPhase | string | string[]
  userName?: string
  description?: string

  offset?: number
  limit?: number
  sortBy?: string
  order?: 'asc' | 'desc'

  since?: string
  until?: string

  workloadId?: string
  userId?: string
  scaleRunnerSet?: string
  scaleRunnerId?: string
}

export interface GetWorkloadPodLogResponse {
  workloadId: string
  podId: string
  namespace: string
  logs: string[]
}
// Edit + Create
export interface EditWorkloadRequest {
  githubAuth?: GitHubAuthPayload
  githubApp?: GitHubAppPayload
  description?: string
  entryPoint?: string
  entryPoints?: string[]
  image?: string
  images?: string[]
  priority?: number
  env?: Record<string, string>
  resources?: Array<{
    replica?: number
    cpu: string
    gpu?: string
    gpuName?: string
    memory: string
    ephemeralStorage?: string
    sharedMemory?: string
    rdmaResource?: string
  }>
  service?: {
    // K8s Service name. Backend defaults it to the workload id when omitted,
    // and rejects a name already taken by another workload in the workspace.
    name?: string
    protocol: string
    port: number | null
    targetPort: number | null
    serviceType: string
    nodePort?: number | null
  }
  dynamoOptions?: {
    backendFramework?: string
    kvTransferBackend?: string
    serviceRoles?: string[]
    multinodeRoles?: string[]
  }
  inferaOptions?: {
    kvTransferBackend?: string
    serviceRoles?: string[]
    multinodeRoles?: string[]
  }
  maxRetry?: number
  pendingTimeout?: number
  excludedNodes?: string[]
  privileged?: boolean
}

export interface GitHubAppPayload {
  appId: string
  installationId: string
  privateKey: string
}

export type GitHubAuthPayload =
  | ({ type: 'github_app' } & GitHubAppPayload)
  | {
      // 'pat' authenticates AutoscalingRunnerSet, 'registration_token' authenticates
      // GithubRunner. Same wire shape, different runner implementation.
      type: 'pat' | 'registration_token'
      token: string
    }

export interface SubmitWorkloadRequest {
  workspace?: string
  // Extra host directories to mount (spec.hostpath), each at the same path in the container.
  hostpath?: string[]
  workspaceId?: string
  githubAuth?: GitHubAuthPayload
  displayName: string
  groupVersionKind: {
    kind: string
    version: string
  }
  description?: string
  entryPoint?: string
  entryPoints?: string[]
  isSupervised?: boolean
  image?: string
  images?: string[]
  maxRetry?: number
  pendingTimeout?: number
  priority?: number
  resources?: Array<{
    replica?: number
    cpu: string
    gpu?: string
    gpuName?: string
    memory: string
    ephemeralStorage?: string
    sharedMemory?: string
    rdmaResource?: string
  }>
  service?: {
    // K8s Service name. Backend defaults it to the workload id when omitted,
    // and rejects a name already taken by another workload in the workspace.
    name?: string
    protocol: string
    port: number | null
    targetPort: number | null
    serviceType: string
    nodePort?: number | null
  }
  dynamoOptions?: {
    backendFramework?: string
    kvTransferBackend?: string
    serviceRoles?: string[]
    multinodeRoles?: string[]
  }
  inferaOptions?: {
    kvTransferBackend?: string
    serviceRoles?: string[]
    multinodeRoles?: string[]
  }
  specifiedNodes?: string[]
  env?: Record<string, string>
  customerLabels?: Record<string, string>
  isTolerateAll?: boolean
  workloadId?: string
  dependencies?: string[]
  excludedNodes?: string[]
  stickyNodes?: boolean | string[]
  nodesAffinity?: 'required' | 'preferred'
  privileged?: boolean
  // Whether the pods get a Docker endpoint. Fixed at creation.
  dockerInPod?: boolean
  useWorkspaceStorage?: boolean
}

export type ResumeWorkloadRequest = Omit<SubmitWorkloadRequest, 'workloadId'>

// workload-detail-log
export interface GetLogParams {
  since?: string
  until?: string
  offset?: number
  limit?: number
  order?: 'asc' | 'desc'
  keywords?: string[]
  dispatchCount?: number
  nodeNames?: string
}

export interface GetLogResponse {
  took: number
  hits: {
    total: {
      value: number
    }
    hits: LogHit[]
  }
}

export interface LogHit {
  _id: string
  _source: LogSource // Log content
}

export interface LogSource {
  '@timestamp': string
  stream: string
  line?: number // Negative for preceding lines, positive for following lines
  message: string
  kubernetes: {
    pod_name: string
    labels: Record<string, string>
    host: string
    container_name: string
  }
}

export interface LogTableRow {
  id: string
  timestamp: string
  message: string
  pod_name: string
  host: string
}
export interface LogTableResult {
  rows: LogTableRow[]
  total: number
  took: number
}

// download
interface DownloadInputs {
  name: string
  value: string
}
export interface DownloadParams {
  name: string
  inputs: DownloadInputs[]
  type: string
  timeoutSecond: number
}

// Root Cause Analysis
export interface RootCauseStep {
  step_name: string
  status: 'pending' | 'running' | 'completed' | 'failed'
  started_at?: string
  completed_at?: string
  duration?: number
  progress: number
}

export interface RootCauseAnalysisResult {
  job_id: string
  workload_name: string
  problem_description: string
  status: 'pending' | 'running' | 'completed' | 'failed'
  progress: number
  current_step: string
  created_at?: string
  started_at?: string
  completed_at?: string
  steps: RootCauseStep[]
  result?: {
    success: boolean
    workload_name: string
    problem_description: string
    report: string
    total_analysis_time: number
    task_times: Record<string, any>
  }
}

// Explanation returned by GET /workloads/:id/pending-reason: the core cause in one sentence,
// and further lines when there are any.
export interface WorkloadPendingReason {
  reason: string
  detail?: string
}

// One hour of GET /clusters/:cluster/gpu-aggregation/workload/hourly-stats. The utilization is in
// percent, 0 to 100, and null for an hour without a sample.
export interface GpuHourlyStat {
  stat_hour: string
  avg_utilization: number | null
}

// The answer of that route: a page of hours under `data.data`.
export interface GpuHourlyStatsResp {
  data: { data: GpuHourlyStat[] }
}
