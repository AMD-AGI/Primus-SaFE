import { describe, expect, it } from 'vitest'
import { canStop, isolationOf } from './faultView'

describe('isolationOf', () => {
  // Past a limit the system never isolates the node on its own: an administrator has to look.
  it('marks the two limits as needing an administrator, and no other reason', () => {
    expect(isolationOf({ isolated: false, notIsolatedReason: 'HourlyLimit' })?.needsAdmin).toBe(
      true,
    )
    expect(isolationOf({ isolated: false, notIsolatedReason: 'ClusterLimit' })?.needsAdmin).toBe(
      true,
    )
    expect(isolationOf({ isolated: false, notIsolatedReason: 'NoAction' })?.needsAdmin).toBe(false)
    expect(isolationOf({ isolated: true, notIsolatedReason: '' })).toEqual({
      text: 'Yes',
      needsAdmin: false,
    })
  })

  it('says nothing where the apiserver reports no isolation', () => {
    expect(isolationOf({})).toBeUndefined()
  })
})

describe('canStop', () => {
  it('stops a fault that has not ended, and no other', () => {
    expect(canStop({ state: 'Open', deletionTime: '' })).toBe(true)
    expect(canStop({ state: 'Recovering', deletionTime: '' })).toBe(true)
    expect(canStop({ state: 'Resolved', deletionTime: '2026-12-23T09:00:00' })).toBe(false)
  })

  // A stopped alert fault has no deletion time until its alerts resolve.
  it('does not stop a closed fault that has no deletion time yet', () => {
    expect(canStop({ state: 'Closed', deletionTime: '' })).toBe(false)
  })

  it('goes by the deletion time where the apiserver reports no state', () => {
    expect(canStop({ deletionTime: '' })).toBe(true)
    expect(canStop({ deletionTime: '2026-12-23T09:00:00' })).toBe(false)
  })
})
