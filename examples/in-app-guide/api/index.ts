// Vercel Function entry point. vercel.json rewrites /api/<path> to /api?path=<path>,
// and this puts the original path back before the app routes the request.
import type { Hono } from 'hono'

import { createDemoApp } from '../server/app.js'

let app: Hono | undefined

function handle(request: Request) {
  app ??= createDemoApp(process.env)
  const url = new URL(request.url)
  const path = url.searchParams.get('path')
  if (path !== null) {
    url.searchParams.delete('path')
    url.pathname = `/api/${path.replace(/^\/+/, '')}`
  }
  const hasBody = request.method !== 'GET' && request.method !== 'HEAD'
  return app.fetch(
    new Request(url, {
      method: request.method,
      headers: request.headers,
      body: hasBody ? request.body : undefined,
      signal: request.signal,
      ...(hasBody ? { duplex: 'half' } : {}),
    } as RequestInit),
  )
}

export { handle as GET, handle as POST }
