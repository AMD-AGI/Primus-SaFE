/** What decides whether a workload may turn Docker in Pod on. */
export interface DockerInPodContext {
  /** The workspace runs its workloads on external capacity. */
  external: boolean
  /** The workload is a CI/CD kind, which every member of the workspace may create with Docker. */
  cicd: boolean
  /** The user holds the workload/privileged grant in the workspace. */
  privileged: boolean
}

export const DOCKER_IN_POD_HINT =
  'Gives the pods a Docker endpoint (DOCKER_HOST) to build and run containers'

export const DOCKER_IN_POD_NEEDS_GRANT =
  'Only important users, workspace admins and system admins can turn this on in this workspace'

/**
 * Returns why Docker in Pod cannot be turned on, or '' when it can. A workspace on external
 * capacity and a CI/CD kind need no grant; elsewhere the workload/privileged grant is required.
 */
export function dockerInPodRefusal(ctx: DockerInPodContext): string {
  if (ctx.external || ctx.cicd || ctx.privileged) return ''
  return DOCKER_IN_POD_NEEDS_GRANT
}

/** The dockerInPod value a workload detail carries; `fallback` when the response has none. */
export function dockerInPodOf(
  detail: { dockerInPod?: boolean } | null | undefined,
  fallback = false,
): boolean {
  return typeof detail?.dockerInPod === 'boolean' ? detail.dockerInPod : fallback
}
