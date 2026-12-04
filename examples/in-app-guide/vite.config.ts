import { getRequestListener } from '@hono/node-server'
import react from '@vitejs/plugin-react'
import { defineConfig, loadEnv, type Plugin } from 'vite'

function api(env: Record<string, string>): Plugin {
  return {
    name: 'demo-api',
    configureServer(server) {
      let loaded: { module: unknown; listener: ReturnType<typeof getRequestListener> } | undefined
      server.middlewares.use(async (req, res, next) => {
        if (!req.url?.startsWith('/api/')) return next()
        try {
          const module = await server.ssrLoadModule('/server/app.ts')
          if (loaded?.module !== module) {
            const app = (module as typeof import('./server/app')).createDemoApp(env)
            loaded = { module, listener: getRequestListener(app.fetch) }
          }
          await loaded.listener(req, res)
        } catch (error) {
          next(error)
        }
      })
    },
  }
}

export default defineConfig(({ mode }) => ({
  plugins: [react(), api(loadEnv(mode, process.cwd(), ''))],
  server: {
    fs: {
      deny: ['.env', '.env.*', '*.{crt,pem}', '**/.git/**', '.dev.vars', '.dev.vars.*'],
    },
  },
  build: { outDir: 'dist' },
}))
