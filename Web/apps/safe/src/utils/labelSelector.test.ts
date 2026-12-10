import { describe, expect, it } from 'vitest'
import { formatLabelSelector } from './labelSelector'

describe('formatLabelSelector', () => {
  it('formats a label selector', () => {
    expect(formatLabelSelector(undefined)).toBe('-')
    expect(
      formatLabelSelector({
        matchLabels: { tier: 'prod' },
        matchExpressions: [{ key: 'region', operator: 'In', values: ['us', 'eu'] }],
      }),
    ).toBe('tier=prod, region In (us, eu)')
  })
})
