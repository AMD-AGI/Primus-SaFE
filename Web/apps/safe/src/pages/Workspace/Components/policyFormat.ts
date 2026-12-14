import type {
  MemberPersonal,
  PolicyItem,
  PolicyLowUtilization,
  PolicyRules,
  ResourceCap,
} from '@/services'

// The workspace scopes a personal timeout may be keyed by, and the workload kinds of each.
export const SCOPE_KINDS: Record<string, string[]> = {
  Train: ['Job', 'MonarchJob', 'PyTorchJob', 'TorchFT', 'UnifiedJob'],
  Infer: [
    'Atom',
    'Deployment',
    'DynamoDeployment',
    'InferaDeployment',
    'SGLangRouter',
    'StatefulSet',
  ],
  Authoring: ['Authoring'],
  CICD: ['AutoscalingRunnerSet', 'EphemeralRunner', 'GithubRunner'],
  Ray: ['RayJob'],
  Sandbox: ['Sandbox'],
}
export const SCOPES = Object.keys(SCOPE_KINDS)
export const WORKLOAD_KINDS = Object.values(SCOPE_KINDS).flat().sort()

export const RESOURCE_DIMS = ['gpu', 'cpu', 'memory'] as const
export type ResourceDim = (typeof RESOURCE_DIMS)[number]
export const DIM_LABELS: Record<ResourceDim, string> = { gpu: 'GPU', cpu: 'CPU', memory: 'Memory' }

// "true" makes a policy a tier; only system administrators write tiers.
export const LABEL_TIER = 'primus-safe.amd.com/tier'
export const LABEL_TIER_ORDER = 'primus-safe.amd.com/tier-order'
export const LABEL_TIER_CLUSTER = 'primus-safe.amd.com/tier-cluster'
export const ANNOTATION_DISPLAY_NAME = 'primus-safe.amd.com/display-name'

/** isTier reports whether a policy is a tier. */
export const isTier = (p?: PolicyItem) => p?.labels?.[LABEL_TIER] === 'true'

/** formatCap formats one dimension of a ceiling. */
export const formatCap = (v?: string) => (!v ? '—' : v === '-1' ? 'no limit' : v)

/** formatSeconds formats a timeout in seconds. */
export const formatSeconds = (s?: number) => {
  if (s === undefined || s === null || s === 0) return '—'
  if (s < 0) return 'no limit'
  if (s % 86400 === 0) return `${s / 86400}d`
  if (s % 3600 === 0) return `${s / 3600}h`
  if (s % 60 === 0) return `${s / 60}m`
  return `${s}s`
}

/** kindsLabel names the workload kinds a policy applies to. */
export const kindsLabel = (kinds?: string[]) => {
  if (!kinds?.length) return 'all kinds'
  const scope = SCOPES.find(
    (s) => SCOPE_KINDS[s].length === kinds.length && SCOPE_KINDS[s].every((k) => kinds.includes(k)),
  )
  return scope ?? kinds.join(', ')
}

// A tier: one policy, labelled as a tier, holding the quota of one person for every workload kind.
export interface TierOption {
  // The policy name, which is the tier name
  name: string
  label: string
  order: number
  cluster?: string
  policy: PolicyItem
  // The places the tier's policy is bound at
  references: number
}

/**
 * listTiers lists the tiers, sorted by tier order, then name. Given a workspace, it keeps the tiers
 * offered there, as the server's TierOfferedIn does: those of its cluster or of none.
 */
export const listTiers = (items: PolicyItem[], workspace?: { cluster: string }): TierOption[] => {
  const out: TierOption[] = []
  for (const p of items) {
    if (!isTier(p)) continue
    const own = p.labels?.[LABEL_TIER_CLUSTER] || undefined
    if (workspace && own && own !== workspace.cluster) continue
    const order = Number(p.labels?.[LABEL_TIER_ORDER])
    out.push({
      name: p.name,
      label: p.annotations?.[ANNOTATION_DISPLAY_NAME] || p.name,
      order:
        p.labels?.[LABEL_TIER_ORDER] && Number.isFinite(order) ? order : Number.MAX_SAFE_INTEGER,
      cluster: own,
      policy: p,
      references: p.references ?? 0,
    })
  }
  return out.sort((a, b) => a.order - b.order || a.name.localeCompare(b.name))
}

/** runtimeSummary describes runtime ceilings keyed by scope, e.g. "Train 2h, CICD 12h". */
export const runtimeSummary = (m?: Record<string, number>) =>
  SCOPES.filter((s) => m?.[s] !== undefined)
    .map((s) => `${s} ${formatSeconds(m![s])}`)
    .join(', ')

/** rulesSummary describes the rules of a policy in one line. */
export const rulesSummary = (r: PolicyRules) => {
  const parts: string[] = []
  for (const d of RESOURCE_DIMS) {
    const v = r.maxResources?.[d]
    if (v) parts.push(`${DIM_LABELS[d]} ${formatCap(v)}`)
  }
  const runtime = runtimeSummary(r.maxRuntime)
  if (runtime) parts.push(`runtime ${runtime}`)
  if (r.idleTime) parts.push(`sandbox idle ${r.idleTime === '-1' ? 'none' : r.idleTime}`)
  if (r.lowUtilization) parts.push(lowUtilSummary(r.lowUtilization))
  return parts.join(' · ') || 'no rules'
}

/** tierSummary describes the rules of a tier in one line. */
export const tierSummary = (t: TierOption) => rulesSummary(t.policy.rules)

/** lowUtilSummary describes a low utilization rule, e.g. "low-util <6% 30m or <10% 1h". */
export const lowUtilSummary = (lu: PolicyLowUtilization) => {
  if (lu.disabled) return 'low-util exempt'
  const rules = lu.rules?.length
    ? lu.rules
    : lu.threshold !== undefined && lu.window
      ? [{ threshold: lu.threshold, window: lu.window }]
      : []
  const parts = [
    `low-util ${rules.map((x) => `<${x.threshold}% ${x.window}`).join(' or ') || 'set'}`,
  ]
  if (lu.mode === 'Min') parts.push('least busy node')
  if (lu.notifyBefore) parts.push(`notice ${lu.notifyBefore}`)
  if (lu.dryRun) parts.push('dry run')
  return parts.join(', ')
}

// The form of runtime ceilings keyed by scope: a scope is set only when custom is.
export type RuntimeForm = Record<string, { custom: boolean; hours?: number; unlimited: boolean }>

/** toRuntimeForm fills a runtime form from ceilings keyed by scope. */
export const toRuntimeForm = (m?: Record<string, number>): RuntimeForm => {
  const form: RuntimeForm = {}
  for (const s of SCOPES) {
    const v = m?.[s]
    form[s] =
      v === undefined
        ? { custom: false, hours: undefined, unlimited: false }
        : { custom: true, hours: v > 0 ? v / 3600 : undefined, unlimited: v < 0 }
  }
  return form
}

/**
 * fromRuntimeForm returns the ceilings a runtime form holds, undefined when no scope is set.
 * Throws an Error naming the first scope that is incomplete.
 */
export const fromRuntimeForm = (form: RuntimeForm): Record<string, number> | undefined => {
  let out: Record<string, number> | undefined
  for (const s of SCOPES) {
    const r = form[s]
    if (!r?.custom) continue
    if (r.unlimited) {
      ;(out ??= {})[s] = -1
      continue
    }
    if (!r.hours || r.hours <= 0)
      throw new Error(`Max runtime ${s}: enter hours or choose no limit`)
    ;(out ??= {})[s] = Math.round(r.hours * 3600)
  }
  return out
}

// The form of a member's personal values: each value follows the tier unless custom is set, and
// only lets more through than the tier.
export interface PersonalForm {
  resources: Record<ResourceDim, { custom: boolean; value: string }>
  runtime: RuntimeForm
  idle: { custom: boolean; value: string }
  lowUtilizationExempt: boolean
}

/** toPersonalForm fills the form from a member's personal values. */
export const toPersonalForm = (p?: MemberPersonal): PersonalForm => {
  const form: PersonalForm = {
    resources: {
      gpu: { custom: false, value: '' },
      cpu: { custom: false, value: '' },
      memory: { custom: false, value: '' },
    },
    runtime: toRuntimeForm(p?.maxRuntime),
    idle: { custom: !!p?.idleTime, value: p?.idleTime ?? '' },
    lowUtilizationExempt: !!p?.lowUtilizationExempt,
  }
  for (const d of RESOURCE_DIMS) {
    const v = p?.maxResources?.[d]
    if (v) form.resources[d] = { custom: true, value: v }
  }
  return form
}

/**
 * fromPersonalForm returns the personal values a form holds, {} when every value follows the tier.
 * Throws an Error naming the first value that is incomplete.
 */
export const fromPersonalForm = (form: PersonalForm): MemberPersonal => {
  const out: MemberPersonal = {}
  const caps: ResourceCap = {}
  for (const d of RESOURCE_DIMS) {
    const r = form.resources[d]
    if (!r.custom) continue
    const v = r.value.trim()
    if (!v) throw new Error(`${DIM_LABELS[d]}: enter a value or -1 for no limit`)
    caps[d] = v
  }
  if (Object.keys(caps).length) out.maxResources = caps
  const runtime = fromRuntimeForm(form.runtime)
  if (runtime) out.maxRuntime = runtime
  if (form.idle.custom) {
    const v = form.idle.value.trim()
    if (!v) throw new Error('Sandbox idle time: enter a duration such as 2h, or -1 for none')
    out.idleTime = v
  }
  if (form.lowUtilizationExempt) out.lowUtilizationExempt = true
  return out
}

/** isOwnDimension reports whether a member's ceiling of a dimension is a personal value. */
export const isOwnDimension = (p: MemberPersonal | undefined, d: ResourceDim) =>
  !!p?.maxResources?.[d]

// The actions policy audits record.
export const AUDIT_ACTIONS = [
  'set-member-policy',
  'set-workspace-tiers',
  'create-tier',
  'update-tier',
  'delete-tier',
  'create-policy',
  'update-policy',
  'delete-policy',
  'create-policyconfig',
  'update-policyconfig',
  'delete-policyconfig',
  'bind-policy',
  'unbind-policy',
  'create-qos',
  'update-qos',
  'delete-qos',
  'set-user-qos',
  'set-important-user',
  'unset-important-user',
  'update-workspace-policy',
]
