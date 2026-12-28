import { fileURLToPath, URL } from 'node:url'

import { defineConfig, loadEnv, type HttpProxy } from 'vite'
import vue from '@vitejs/plugin-vue'
import vueDevTools from 'vite-plugin-vue-devtools'
import UnoCSS from 'unocss/vite'

// https://vite.dev/config/
export default defineConfig(({ command, mode }) => {
  // Load all env vars (including non-VITE_ prefixed) for proxy config
  const env = loadEnv(mode, './', '')

  const API_TARGET = env.PROXY_API_TARGET || 'http://localhost:8088'
  const BACKEND_TARGET = env.PROXY_BACKEND_TARGET || API_TARGET
  // Allow pointing /claw-api at a different backend than /api. Useful when
  // the main API target still hosts an older PrimusClaw build while a newer
  // one lives on a separate environment (e.g. core42 vs. oci-slc).
  const CLAW_TARGET = env.PROXY_CLAW_TARGET || API_TARGET
  const IDENTITY_TARGET = env.PROXY_IDENTITY_TARGET || API_TARGET
  const WS_TARGET = env.PROXY_WS_TARGET || API_TARGET.replace(/^http/, 'ws')
  const DEV_DOMAIN = env.PROXY_DEV_DOMAIN || 'localhost'
  const ALLOWED_DEV_HOSTS = Array.from(new Set([DEV_DOMAIN, 'app.safe-primus.ai']))

  // A sign-in does not complete on this dev server: the identity provider sends its code back to
  // the deployment's own address only. With PROXY_SAFE_API_KEY=ak-... in .env.local, the proxy
  // signs the console's requests in with that key instead, so /users/self answers as its owner.
  // The server listens on 0.0.0.0, so only same-origin requests from this machine are signed:
  // neither another machine nor a page of another site open in the browser can borrow the key.
  const SAFE_API_KEY = command === 'serve' ? env.PROXY_SAFE_API_KEY || '' : ''
  const LOOPBACK = new Set(['127.0.0.1', '::1', '::ffff:127.0.0.1'])
  const signInWithApiKey = (proxy: HttpProxy.Server) => {
    if (!SAFE_API_KEY) return
    proxy.on('proxyReq', (outgoing, request) => {
      const { host, origin, authorization } = request.headers
      if (authorization || !LOOPBACK.has(request.socket.remoteAddress ?? '')) return
      if (request.headers['sec-fetch-site'] !== 'same-origin') return
      if (origin && origin !== `http://${host}`) return
      outgoing.setHeader('Authorization', `Bearer ${SAFE_API_KEY}`)
    })
  }
  if (SAFE_API_KEY)
    console.log('[proxy] requests from this machine are signed in with PROXY_SAFE_API_KEY')

  return {
    // Set envDir to current directory so Vite reads .env files from apps/safe/
    envDir: './',
    plugins: [vue(), vueDevTools(), UnoCSS()],
    resolve: {
      alias: {
        '@': fileURLToPath(new URL('./src', import.meta.url)),
      },
    },
    server: {
      host: '0.0.0.0',
      port: 5173,
      allowedHosts: ALLOWED_DEV_HOSTS,
      proxy: {
        '/api': {
          target: API_TARGET,
          changeOrigin: true,
          secure: false,
          timeout: 1800000, // 30 minutes, for large file uploads
          // The console's own calls are `/api/<route>` and reach `/api/v1/<route>`. A path already under
          // `/api/v1/` is a public path used as it is (apiKeysUrl, where the deployment routes API keys to
          // the identity provider) and is not given a second `/v1`.
          rewrite: (p) => (p.startsWith('/api/v1/') ? p : p.replace(/^\/api/, '/api/v1')),
          cookieDomainRewrite: { '*': DEV_DOMAIN },
          configure(proxy) {
            signInWithApiKey(proxy)
            proxy.on('proxyRes', (proxyRes, req, res) => {
              const setCookie = proxyRes.headers['set-cookie']
              if (setCookie) {
                // Rewrite cookie Domain; strip Secure flag for local http dev
                proxyRes.headers['set-cookie'] = setCookie.map((c) =>
                  c
                    .replace(/;\s*Domain=[^;]+/i, `; Domain=${DEV_DOMAIN}`)
                    // If upstream sends SameSite=None; Secure, it gets dropped in http dev:
                    // Strip Secure (dev only) and change SameSite to Lax so the cookie is accepted
                    .replace(/;\s*Secure/gi, '')
                    .replace(/;\s*SameSite=None/gi, '; SameSite=Lax'),
                )
              }
            })
          },
        },
        '/lens': {
          target: BACKEND_TARGET,
          changeOrigin: true,
          secure: false,
          rewrite: (p) => (p.startsWith('/lens/v1') ? p : p.replace(/^\/lens(\/)?/, '/lens/v1$1')),
          configure: signInWithApiKey,
        },
        '/root-cause': {
          target: BACKEND_TARGET,
          changeOrigin: true,
          secure: false,
          configure: signInWithApiKey,
        },
        '/identity': {
          target: IDENTITY_TARGET,
          changeOrigin: true,
          secure: false,
          configure: signInWithApiKey,
        },
        '/ws': {
          target: WS_TARGET,
          ws: true,
          changeOrigin: true,
        },
        '/claw-api': {
          target: CLAW_TARGET,
          changeOrigin: true,
          secure: false,
          timeout: 300000,
          cookieDomainRewrite: { '*': DEV_DOMAIN },
          configure(proxy) {
            signInWithApiKey(proxy)
            proxy.on('proxyRes', (proxyRes) => {
              const setCookie = proxyRes.headers['set-cookie']
              if (setCookie) {
                proxyRes.headers['set-cookie'] = setCookie.map((c) =>
                  c
                    .replace(/;\s*Domain=[^;]+/i, `; Domain=${DEV_DOMAIN}`)
                    .replace(/;\s*Secure/gi, '')
                    .replace(/;\s*SameSite=None/gi, '; SameSite=Lax'),
                )
              }
            })
          },
        },
      },
    },
  }
})
