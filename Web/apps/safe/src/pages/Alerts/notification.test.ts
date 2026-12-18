import { describe, expect, it } from 'vitest'
import type { NotificationChannel } from '@/services/alert/type'
import { channelFormOf, channelSpecOf, channelSpecOfForm, variableSnippet } from './notification'

const TEAMS: NotificationChannel = {
  name: 'teams-infra',
  type: 'teams',
  urlSet: true,
  defaultTemplate: 'gpu-card',
  disabled: false,
  references: ['gpu-hang'],
  creationTime: '2026-12-20T00:00:00',
  resourceVersion: '41',
}

// The address is write-only, and a PUT without `url` keeps it.
describe('channel address', () => {
  // The version read goes back too: the PUT is refused when the channel changed since.
  it('is left out of an edit that keeps it', () => {
    expect(channelSpecOfForm(channelFormOf(TEAMS))).toEqual({
      name: 'teams-infra',
      type: 'teams',
      defaultTemplate: 'gpu-card',
      disabled: false,
      resourceVersion: '41',
    })
  })

  it('is sent when replaced', () => {
    const form = channelFormOf(TEAMS)
    form.url = ' https://example.test/hook '
    expect(channelSpecOfForm(form).url).toBe('https://example.test/hook')
  })

  it('is not sent for an e-mail channel', () => {
    const form = channelFormOf()
    Object.assign(form, { name: 'oncall', type: 'email', recipients: ['a@example.test'] })
    expect(channelSpecOfForm(form)).toEqual({
      name: 'oncall',
      type: 'email',
      recipients: ['a@example.test'],
      disabled: false,
    })
  })

  it('is left out when a channel is enabled or disabled from the list', () => {
    const spec = channelSpecOf(TEAMS)
    expect(spec).not.toHaveProperty('url')
    expect(spec).not.toHaveProperty('urlSet')
    expect(spec).not.toHaveProperty('references')
  })
})

describe('variableSnippet', () => {
  it('escapes a value as JSON in a JSON template only', () => {
    expect(variableSnippet('.Title', 'json')).toBe('{{ .Title | json }}')
    expect(variableSnippet('.Title', 'text')).toBe('{{ .Title }}')
  })
})
