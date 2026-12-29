// What waits on a page, shown beside its entry so that it shows before the page is opened: the
// Admin console's open faults and firing alerts, and the access requests an approver may decide.
import { ref, watch, type Ref } from 'vue'
import { useDocumentVisibility, useIntervalFn } from '@vueuse/core'
import { getFaultsList } from '@/services/faults'
import { getAlertSummary } from '@/services/alert'
import { listWorkspaceAccessRequests } from '@/services/workspaceAccess'

const SILENT = { silentErrors: true }
const REFRESH_MS = 120_000

// How each counted page's number is read: the open faults, the alerts firing in the Alerts page's
// default window, and the pending requests the caller may decide.
const COUNTERS: Record<string, () => Promise<number>> = {
  '/fault': async () => (await getFaultsList({ onlyOpen: true, limit: 1 }, SILENT)).totalCount,
  '/alerts': async () =>
    Object.values((await getAlertSummary({}, SILENT)).firing).reduce((sum, n) => sum + n, 0),
  '/workspace-access/approvals': async () =>
    (await listWorkspaceAccessRequests('approver', SILENT)).totalCount,
}

// Counts for the shown pages that have a counter. A count that cannot be read is left out rather
// than shown as zero; no pages means no counts and no reads.
export function usePageCounts(pages: () => string[]): Ref<Record<string, number>> {
  const counts = ref<Record<string, number>>({})
  const counted = () => pages().filter((page) => page in COUNTERS)

  // Reads can overlap, as when the Admin console opens while a read is under way; an older read that
  // answers last is dropped.
  let seq = 0
  const refresh = async () => {
    const mine = ++seq
    const wanted = counted()
    const read = await Promise.allSettled(wanted.map((page) => COUNTERS[page]()))
    if (mine !== seq) return
    counts.value = Object.fromEntries(
      wanted.flatMap((page, i) => {
        const result = read[i]
        return result.status === 'fulfilled' ? [[page, result.value]] : []
      }),
    )
  }

  // Each read counts as a use of the session, which identity extends on use: a hidden tab reads
  // nothing, so a console left open still reaches the idle timeout. It reads again when shown.
  const visibility = useDocumentVisibility()
  const refreshShown = () => visibility.value === 'visible' && counted().length && refresh()

  watch(() => counted().join(), refresh, { immediate: true })
  watch(visibility, refreshShown)
  useIntervalFn(refreshShown, REFRESH_MS)
  return counts
}
