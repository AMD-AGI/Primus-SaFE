import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

// nginx refuses a response whose headers do not fit into proxy_buffer_size, also with proxy_buffering off. The default
// is one memory page (4k). The headers of a model call that LiteLLM answered with a fallback model are larger.
const conf = readFileSync(
  fileURLToPath(new URL('../../../../nginx.conf', import.meta.url)),
  'utf-8',
)

describe('nginx.conf takes large response headers from the apiserver', () => {
  it.each(['^~ /api/v1/llm-proxy/', '/api/v1/', '/api/'])('location %s', (path) => {
    const start = conf.indexOf(`location ${path} {`)
    expect(start).toBeGreaterThan(-1)
    const location = conf.slice(start, conf.indexOf('}', start))
    expect(location).toContain('proxy_buffer_size 128k;')
    expect(location).toContain('proxy_buffers 4 256k;')
    expect(location).toContain('proxy_busy_buffers_size 256k;')
  })
})
