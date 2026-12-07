import { describe, expect, it } from 'vitest'
import { draftToScope, scopeToDraft } from './type'

describe('draftToScope', () => {
  it('sends the loaded maxRuntime unchanged when the timeouts are read-only', () => {
    const draft = scopeToDraft({
      maxResources: { gpu: '8' },
      maxRuntime: { Train: 43200, Unknown: 600 },
    })
    draft.cpu = '64'
    draft.runtimeHours.Train = 1
    expect(draftToScope(draft, true)).toEqual({
      maxResources: { cpu: '64', gpu: '8' },
      maxRuntime: { Train: 43200, Unknown: 600 },
    })
  })

  it('sends the edited timeouts otherwise', () => {
    const draft = scopeToDraft({ maxRuntime: { Train: 43200, Unknown: 600 } })
    draft.runtimeHours.Train = 1
    expect(draftToScope(draft)).toEqual({ maxRuntime: { Train: 3600 } })
  })

  it('keeps a scope without any timeout empty when read-only', () => {
    expect(draftToScope(scopeToDraft({ maxResources: { gpu: '8' } }), true)).toEqual({
      maxResources: { gpu: '8' },
    })
  })
})
