export interface ResourceCap {
  cpu?: string
  memory?: string
  gpu?: string
}

export interface QosScope {
  maxResources?: ResourceCap
  maxRuntime?: Record<string, number>
}

export interface UserQos extends QosScope {
  workspaces?: Record<string, QosScope>
}

/** TeamScope is the total resource ceiling of one team: the sum of the usage of all its members, not a per-member limit. */
export interface TeamScope {
  maxResources?: ResourceCap
}

/** QosBody is the per-user ceiling of a workspace and the total resource ceiling of each team in it. */
export interface QosBody extends QosScope {
  teams?: Record<string, TeamScope>
}

export interface QosItem extends QosBody {
  name: string
  /** maxRuntimeFromPolicies is set when the workspace's timeouts come from Policies: maxRuntime no longer applies and can only be sent back unchanged. */
  maxRuntimeFromPolicies?: boolean
}

export interface ListQosResp {
  items: QosItem[]
  /** policyMaxRuntime is set when timeouts are set through Policies: a new QoS or a user's own QoS cannot set one. */
  policyMaxRuntime?: boolean
}

export interface ScopeDraft {
  cpu: string
  memory: string
  gpu: string
  runtimeHours: Record<string, number | undefined>
  /** storedRuntime is the maxRuntime as loaded, sent back unchanged when the timeouts are read-only. */
  storedRuntime?: Record<string, number>
}

/** TeamDraft is one team row of the form. Its fields are the total of all team members, not a per-member limit. */
export interface TeamDraft {
  team: string
  draft: ScopeDraft
}

export const QOS_SCOPES = ['Train', 'Infer', 'Authoring', 'CICD', 'Ray', 'Sandbox']

/** isQosScope reports whether name is a workspace scope that can carry a timeout. */
function isQosScope(name: string): boolean {
  return (QOS_SCOPES as readonly string[]).includes(name)
}

/** emptyDraft returns a ceiling with every field unset. */
export function emptyDraft(): ScopeDraft {
  return { cpu: '', memory: '', gpu: '', runtimeHours: {} }
}

/** memoryAmount strips a Gi suffix so the form can show the number next to the unit. */
export function memoryAmount(value?: string): string {
  const trimmed = value?.trim() ?? ''
  const match = /^(\d+(?:\.\d+)?)Gi$/i.exec(trimmed)
  return match ? match[1] : trimmed
}

/** memoryQuantity stores a bare number of Gi. A value that already has a unit is unchanged. */
export function memoryQuantity(amount: string): string {
  const trimmed = amount.trim()
  if (!trimmed) return ''
  if (/[a-zA-Z]/.test(trimmed)) return trimmed
  return `${trimmed}Gi`
}

/** formatRuntime renders stored seconds as hours per workspace scope. */
export function formatRuntime(runtime?: Record<string, number>): string {
  return Object.entries(runtime ?? {})
    .filter(([, seconds]) => seconds > 0)
    .map(([name, seconds]) => {
      const hours = seconds / 3600
      const text = Number.isInteger(hours) ? String(hours) : String(Number(hours.toFixed(2)))
      return `${name} ${text}h`
    })
    .join(', ')
}

/** scopeToDraft converts stored seconds into hours for the form. */
export function scopeToDraft(scope?: QosScope): ScopeDraft {
  const runtimeHours: Record<string, number | undefined> = {}
  for (const [name, seconds] of Object.entries(scope?.maxRuntime ?? {})) {
    if (isQosScope(name) && seconds > 0) runtimeHours[name] = seconds / 3600
  }
  return {
    cpu: scope?.maxResources?.cpu ?? '',
    memory: memoryAmount(scope?.maxResources?.memory),
    gpu: scope?.maxResources?.gpu ?? '',
    runtimeHours,
    storedRuntime: scope?.maxRuntime ? { ...scope.maxRuntime } : undefined,
  }
}

/** draftToScope drops empty fields. Hours are stored as seconds. With keepStoredRuntime the loaded maxRuntime is sent unchanged instead of the edited one. */
export function draftToScope(draft: ScopeDraft, keepStoredRuntime = false): QosScope | undefined {
  const maxResources: ResourceCap = {}
  if (draft.cpu.trim()) maxResources.cpu = draft.cpu.trim()
  if (draft.memory.trim()) maxResources.memory = memoryQuantity(draft.memory)
  if (draft.gpu.trim()) maxResources.gpu = draft.gpu.trim()
  const maxRuntime: Record<string, number> = keepStoredRuntime ? { ...(draft.storedRuntime ?? {}) } : {}
  for (const [name, hours] of keepStoredRuntime ? [] : Object.entries(draft.runtimeHours)) {
    if (isQosScope(name) && typeof hours === 'number' && Number.isFinite(hours) && hours > 0) {
      maxRuntime[name] = Math.round(hours * 3600)
    }
  }
  if (!Object.keys(maxResources).length && !Object.keys(maxRuntime).length) return undefined
  const scope: QosScope = {}
  if (Object.keys(maxResources).length) scope.maxResources = maxResources
  if (Object.keys(maxRuntime).length) scope.maxRuntime = maxRuntime
  return scope
}

/** teamsToDrafts converts the stored team ceilings into form rows sorted by team id. */
export function teamsToDrafts(teams?: Record<string, TeamScope>): TeamDraft[] {
  return Object.keys(teams ?? {})
    .sort()
    .map((team) => ({ team, draft: scopeToDraft(teams?.[team]) }))
}

/** draftsToTeams keeps only the resource totals. It drops rows with no team id or no total. Later rows win on a repeated id. */
export function draftsToTeams(rows: TeamDraft[]): Record<string, TeamScope> | undefined {
  const teams: Record<string, TeamScope> = {}
  for (const row of rows) {
    const team = row.team.trim()
    const maxResources = draftToScope(row.draft)?.maxResources
    if (team && maxResources) teams[team] = { maxResources }
  }
  return Object.keys(teams).length ? teams : undefined
}

/** formatTeams lists the team ids that carry a ceiling. */
export function formatTeams(teams?: Record<string, TeamScope>): string {
  return Object.keys(teams ?? {}).sort().join(', ')
}
