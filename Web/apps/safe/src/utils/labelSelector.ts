import type { LabelSelector } from '@/services/addon/type'

export const formatLabelSelector = (selector?: LabelSelector): string => {
  if (!selector) return '-'
  const parts = Object.entries(selector.matchLabels ?? {}).map(([k, v]) => `${k}=${v}`)
  for (const e of selector.matchExpressions ?? []) {
    const values = e.values?.length ? ` (${e.values.join(', ')})` : ''
    parts.push(`${e.key} ${e.operator}${values}`)
  }
  return parts.length ? parts.join(', ') : '-'
}
