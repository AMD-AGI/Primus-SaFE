import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

// The apiserver takes a request that asks to switch protocols as an interactive session, which a read-only credential
// may not open. The console's nginx passes that ask on only when the client made it.
const conf = readFileSync(
  fileURLToPath(new URL('../../../../nginx.conf', import.meta.url)),
  'utf-8',
)

describe('nginx.conf passes a protocol switch to the apiserver only when the client asks for one', () => {
  it.each(['/api/v1/', '/api/'])('location %s takes the Connection header from the map', (path) => {
    const location = conf.match(new RegExp(`location ${path} \\{[^}]*\\}`))?.[0]
    expect(location).toContain('proxy_set_header Upgrade $http_upgrade;')
    expect(location?.match(/proxy_set_header Connection [^;]*;/g)).toEqual([
      'proxy_set_header Connection $api_connection;',
    ])
  })

  it('the map gives upgrade for an Upgrade header, and no Connection header otherwise, so the upstream connection is kept', () => {
    const map = conf.match(/map \$http_upgrade \$api_connection \{[^}]*\}/)?.[0]
    expect(map).toMatch(/default\s+upgrade;/)
    expect(map).toMatch(/''\s+'';/)
  })
})
