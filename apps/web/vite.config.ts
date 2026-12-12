import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import type { Plugin } from 'vite'

// 只发布这一份离线报告。站内脚本单独提供，以遵守网关的同源脚本策略。
function frontendReport(): Plugin {
  const path = fileURLToPath(new URL('../../docs/ontology-frontend.html', import.meta.url))
  function assets() {
    const source = readFileSync(path, 'utf8')
    const script = source.match(/<script>([\s\S]*?)<\/script>/)
    if (!script) throw new Error('前端选型报告缺少交互脚本')
    return new Map([
      ['help/ontology-frontend.html', source.replace(script[0], '<script defer src="ontology-frontend.js"></script>')],
      ['help/ontology-frontend.js', script[1]],
    ])
  }
  return {
    name: 'ontology-frontend-report',
    configureServer(server) {
      server.middlewares.use('/help', (req, res, next) => {
        const name = 'help' + req.url?.split('?')[0]
        const body = assets().get(name)
        if (!body) return next()
        res.setHeader('Content-Type', (name.endsWith('.js') ? 'text/javascript' : 'text/html') + '; charset=utf-8')
        res.end(body)
      })
    },
    generateBundle() {
      this.addWatchFile(path)
      for (const [fileName, source] of assets()) this.emitFile({ type: 'asset', fileName, source })
    },
  }
}

// Only the public service prefixes are proxied. The browser never receives a
// service token, signing key, database credential or an internal API route.
const proxy = {
  // OntoApp 与工作台共用公开来源，保留真实 Host、Origin 和 Cookie。
  '/ontoapp/': { target: 'http://127.0.0.1:5180', ws: true },
  '/api/ontoapp-ontology': {
    target: 'http://127.0.0.1:4173',
    rewrite: (path: string) => path.replace(/^\/api\/ontoapp-ontology/, '/api'),
  },
  '/api/ontoapp': { target: 'http://127.0.0.1:18083' },
  // OAuth authorization/discovery endpoints are public metadata endpoints;
  // they must not inherit a browser API token or be rewritten through MCP.
  '/oauth': { target: 'http://127.0.0.1:18080' },
  '/.well-known': { target: 'http://127.0.0.1:18080' },
  '/api/metadata': { target: 'http://127.0.0.1:18080', rewrite: (path: string) => path.replace(/^\/api/, '') },
  '/api/data': { target: 'http://127.0.0.1:18081', rewrite: (path: string) => path.replace(/^\/api/, '') },
  '/api/execution': { target: 'http://127.0.0.1:18082', rewrite: (path: string) => path.replace(/^\/api/, '') },
}

export default defineConfig({
  plugins: [react(), frontendReport()],
  server: { host: '127.0.0.1', port: 5173, strictPort: true, proxy },
  preview: { host: '127.0.0.1', port: 4173, strictPort: true, proxy },
  test: { environment: 'jsdom', include: ['src/**/*.test.{ts,tsx}'], setupFiles: ['./src/test/setup.ts'], restoreMocks: true },
})
