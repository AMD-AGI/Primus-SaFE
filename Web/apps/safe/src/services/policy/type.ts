import type { ResourceCap } from '../qos/type'
import type { LowUtilizationPolicy } from '../workspace/type'

// The low utilization rule of a Policy; {disabled: true} always passes
export interface PolicyLowUtilization extends Partial<LowUtilizationPolicy> {
  disabled?: boolean
}

// The rules of a Policy; a rule that is not set takes no part in evaluating it
export interface PolicyRules {
  lowUtilization?: PolicyLowUtilization
  // A duration such as 2h, or "-1" for no idle timeout
  idleTime?: string
  // Seconds keyed by runtime scope, -1 for no ceiling; a scope left out is not set
  maxRuntime?: Record<string, number>
  workloadMaxNodes?: number
  maxResources?: ResourceCap
  teamMaxResources?: ResourceCap
}

export interface PolicyTier {
  name: string
  personal?: boolean
}

export interface PolicyPrivilege {
  name: string
}

// GET /policies, GET /policies/:name
export interface PolicyItem {
  name: string
  resourceVersion: string
  generation: number
  creationTime: string
  // Empty means every workload kind
  workloadKinds?: string[]
  rules: PolicyRules
  tier?: PolicyTier
  privilege?: PolicyPrivilege
  labels?: Record<string, string>
  annotations?: Record<string, string>
  // The number of places configs bind the policy at; only set in lists
  references?: number
}

export interface ListPolicyResp {
  items: PolicyItem[]
}

export type PolicyListType = 'tier' | 'privilege' | 'personal'

export interface ListPolicyParams {
  type?: PolicyListType
  cluster?: string
  grantable?: boolean
}

// PUT /policies/:name
export interface PutPolicyReq {
  resourceVersion?: string
  workloadKinds?: string[]
  rules: PolicyRules
  tier?: PolicyTier
  privilege?: PolicyPrivilege
  labels?: Record<string, string>
  annotations?: Record<string, string>
  // The reference count the caller saw; required to update a bound tier or privilege
  expectReferences?: number
}

// One place a config binds a policy at
export interface PolicyReference {
  config: string
  targetKind: string
  targetName: string
  set: string
  level: string
  key?: string
}

export interface PolicyReferencesResp {
  policy: string
  count: number
  references: PolicyReference[]
}

// What one member gets instead of the tier, value by value
export interface MemberPersonal {
  maxResources?: ResourceCap
  // Seconds keyed by workspace scope; -1 for no ceiling
  maxRuntime?: Record<string, number>
  // A duration keyed by workspace scope; "-1" for no idle timeout
  idleTime?: Record<string, string>
}

// The resource ceiling that applies and the policy each dimension comes from
export interface EffectiveResources {
  cpu?: string
  memory?: string
  gpu?: string
  cpuPolicy?: string
  memoryPolicy?: string
  gpuPolicy?: string
  // qos while the ceilings are still read from the Qos
  source?: string
}

export interface EffectiveTeamTotal {
  team: string
  cpu?: string
  memory?: string
  gpu?: string
}

// What the workspace config binds for one member at oneOf.users
export interface MemberPolicy {
  user: string
  userName?: string
  teams: string[]
  // The tier chosen for the member; empty when the member gets a team's tier or the default
  tier?: string
  inheritedTier?: string
  personal?: MemberPersonal
  // Names of the privilege policies
  privileges: string[]
  others?: string[]
  maxResources: EffectiveResources
  teamTotals?: EffectiveTeamTotal[]
}

// What the workspace config binds for one team at allOf.teams
export interface WorkspaceTeamPolicy {
  team: string
  tier?: string
  total?: ResourceCap
  others?: string[]
}

// GET /workspaces/:id/member-policies, PUT /workspaces/:id/tiers
export interface MemberPoliciesResp {
  workspace: string
  cluster: string
  config?: string
  resourceVersion?: string
  defaultTier?: string
  teams: WorkspaceTeamPolicy[]
  // Whether ceilings come from the policies; otherwise the Qos still decides them
  quotaFromPolicies: boolean
  migratedAt?: string
  items: MemberPolicy[]
}

// A nil field is left as it is
export interface MemberPolicyChange {
  // "" gives back the tier of a team or the default
  tier?: string
  // Replaces the personal values; {} removes them
  personal?: MemberPersonal
  // Replaces the privileges
  privileges?: string[]
}

export interface PutMemberPolicyReq extends MemberPolicyChange {
  resourceVersion?: string
}

export interface BatchMemberPolicyReq {
  users: string[]
  change: MemberPolicyChange
}

export interface BatchMemberPolicyResp {
  results: { user: string; error?: string }[]
}

export interface PutWorkspaceTiersReq {
  // "" unbinds the default tier
  default?: string
  // "" unbinds the tier of a team
  teams?: Record<string, string>
  resourceVersion?: string
}

// GET /policy-audits
export interface PolicyAuditItem {
  id: number
  createTime: string
  actorId: string
  actorName?: string
  actorRole: string
  source: string
  action: string
  resourceKind: string
  resourceName: string
  cluster?: string
  workspace?: string
  team?: string
  subjectUsers: string[]
  summary?: string
  traceId?: string
  // Only filled when one audit is read
  before?: unknown
  after?: unknown
}

export interface ListPolicyAuditResp {
  totalCount: number
  items: PolicyAuditItem[]
}

export interface ListPolicyAuditParams {
  workspace?: string
  team?: string
  subject?: string
  actor?: string
  // Comma separated
  action?: string
  source?: string
  since?: string
  until?: string
  offset?: number
  limit?: number
}

// GET /workspaces/:id/effective-policy
export interface EffectivePolicyResp {
  workspace: string
  cluster: string
  workloadKind: string
  user: string
  teams: string[]
  config: { name: string; source: string }
  matched: { policy: string; set: string; level: string }[]
  missing?: string[]
  lowUtilization: {
    allOf: { policy: string; level: string; value: PolicyLowUtilization }[]
    oneOf: { policy: string; level: string; value: PolicyLowUtilization }[]
    exempt?: { user: boolean; reason: string }
  }
  idleTime: { value: string; policy: string }
  maxRuntime: { seconds: number; source: string; policy: string }
  workloadMaxNodes?: { nodes: number; policy: string }
  maxResources: EffectiveResources
  teamTotals?: EffectiveTeamTotal[]
}
