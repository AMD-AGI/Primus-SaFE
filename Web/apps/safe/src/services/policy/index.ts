import request from '@/services/request'
import type {
  BatchMemberPolicyReq,
  BatchMemberPolicyResp,
  EffectivePolicyResp,
  ListPolicyAuditParams,
  ListPolicyAuditResp,
  ListPolicyParams,
  ListPolicyResp,
  MemberPoliciesResp,
  MemberPolicy,
  PolicyAuditItem,
  PolicyItem,
  PolicyReferencesResp,
  PutMemberPolicyReq,
  PutPolicyReq,
  PutWorkspaceTiersReq,
} from './type'

const ws = (id: string) => `/workspaces/${encodeURIComponent(id)}`

/** listPolicies lists policies; a workspace manager may list the tiers. */
export const listPolicies = (params?: ListPolicyParams): Promise<ListPolicyResp> =>
  request.get('/policies', { params })

/**
 * putPolicy creates or updates a policy. System administrators only. A 409 (the policy or the
 * number of places it is bound at changed since it was read) is left to the caller and shows no
 * error message.
 */
export const putPolicy = (name: string, data: PutPolicyReq): Promise<PolicyItem> =>
  request.put(`/policies/${encodeURIComponent(name)}`, data, { silentStatuses: [409] })

/** deletePolicy deletes a policy; a bound one is refused with 409. */
export const deletePolicy = (name: string): Promise<unknown> =>
  request.delete(`/policies/${encodeURIComponent(name)}`)

/** getPolicyReferences lists every place configs bind a policy at. */
export const getPolicyReferences = (name: string): Promise<PolicyReferencesResp> =>
  request.get(`/policies/${encodeURIComponent(name)}/references`)

/**
 * getMemberPolicies returns the default and team tiers of a workspace and what is bound for
 * every member bound something, plus the named users.
 */
export const getMemberPolicies = (id: string, users?: string[]): Promise<MemberPoliciesResp> =>
  request.get(`${ws(id)}/member-policies`, {
    params: users?.length ? { users: users.join(',') } : undefined,
  })

/**
 * putMemberPolicy changes the tier or personal values of one member. A 409 (the
 * config changed since it was read) is left to the caller and shows no error message.
 */
export const putMemberPolicy = (
  id: string,
  member: string,
  data: PutMemberPolicyReq,
): Promise<MemberPolicy> =>
  request.put(`${ws(id)}/members/${encodeURIComponent(member)}/policy`, data, {
    silentStatuses: [409],
  })

/** batchMemberPolicies applies one change to many members, each on its own. */
export const batchMemberPolicies = (
  id: string,
  data: BatchMemberPolicyReq,
): Promise<BatchMemberPolicyResp> => request.post(`${ws(id)}/member-policies/batch`, data)

/** putWorkspaceTiers sets the default and team tiers of a workspace. System administrators only. */
export const putWorkspaceTiers = (
  id: string,
  data: PutWorkspaceTiersReq,
): Promise<MemberPoliciesResp> => request.put(`${ws(id)}/tiers`, data)

/** getEffectivePolicy returns what applies to a user's workloads of one kind in a workspace. */
export const getEffectivePolicy = (
  id: string,
  workloadKind: string,
  user?: string,
  silentErrors?: boolean,
): Promise<EffectivePolicyResp> =>
  request.get(`${ws(id)}/effective-policy`, { params: { workloadKind, user }, silentErrors })

/** listPolicyAudits lists policy changes; a workspace manager must name a workspace they manage. */
export const listPolicyAudits = (params: ListPolicyAuditParams): Promise<ListPolicyAuditResp> =>
  request.get('/policy-audits', { params })

/** getPolicyAudit returns one policy change with its values before and after. */
export const getPolicyAudit = (id: number): Promise<PolicyAuditItem> =>
  request.get(`/policy-audits/${id}`)
