/** @vitest-environment happy-dom */

import type { CustomToolHandlerResult } from '@omnara/sdk'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Link,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, type ReactNode, useState } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { expect, it, onTestFinished, vi } from 'vitest'

import { MessageLink } from '@/components/agents/MessageLink'
import { PreferredAgentLink } from '@/components/agents/PreferredAgentLink'
import { Dialog, DialogContent, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { Spinner } from '@/components/ui/spinner'
import { redirectToPreferredAgentView, writeAgentViewMode } from '@/lib/agent-view-mode'
import { type PageRouter, registerViewOnlyControl } from '@/lib/dashboard-page'
import { setupTestRoot } from '@/test/react-act'

import { cursorID } from './assistant-cursor'
import { clickTool, createPageTools, pointAtTool } from './page-actions'
import { ActionRefused, capturePage } from './page-view'
import { giveElementsALayout } from './test-layout'
import { pageActionHost, type Surroundings } from './usePageActions'

const dom = setupTestRoot()

function targetLine(outline: string, label: string) {
  const line = outline
    .split('\n')
    .find((line) => line.includes(`"${label}"`) && /\[e\d+\]$/.test(line))
  if (!line) throw new Error(`Missing outlined target: ${label}`)
  return line
}

function resultText(result: CustomToolHandlerResult | undefined) {
  const block = result && 'content_blocks' in result ? result.content_blocks[0] : undefined
  if (block?.type !== 'text') throw new Error('Expected a text result')
  return block.text
}

function pageActions(location: () => string, router?: PageRouter, approaching?: () => void) {
  const page = capturePage(location)
  const scope = new AbortController()
  const point = vi.fn()
  const findOwner = vi.fn()
  const read = vi.fn<Surroundings['read']>(() =>
    Promise.resolve().then(() => {
      approaching?.()
      return { ready: true, leftMs: 5000 }
    }),
  )
  const tools = createPageTools(
    pageActionHost({
      router,
      whose: () => {
        findOwner()
        return { kind: 'ours', page }
      },
      loadEarlierConversation: vi.fn(),
      read,
      point,
    }),
  )
  let callID = 0
  return {
    point,
    read,
    findOwner,
    outline: page.outline,
    call: (name: typeof clickTool | typeof pointAtTool, target: string, answerBy?: Date) => {
      const toolCallID = String(++callID)
      return tools.inLine(toolCallID, scope.signal, () =>
        tools.tools[name]({
          agentID: 'assistant',
          turnID: 'turn',
          name,
          input: { target },
          toolCallID,
          signal: scope.signal,
          answerBy,
        }),
      )
    },
  }
}

async function renderDashboard(Page: () => ReactNode) {
  giveElementsALayout()
  const root = createRootRoute({ component: Page })
  const models = createRoute({ getParentRoute: () => root, path: '/models' })
  const router = createRouter({
    routeTree: root.addChildren([models]),
    history: createMemoryHistory(),
  })
  await act(async () => {
    dom.root.render(<RouterProvider router={router} />)
    await router.load()
  })
  const location = () => router.history.location.href
  return {
    router,
    capture: (approaching?: () => void) => pageActions(location, router, approaching),
  }
}

it('routes dashboard links from chat locally and opens outside links separately', async () => {
  const { router } = await renderDashboard(() => (
    <>
      <MessageLink href="/models?range=30d">Models</MessageLink>
      <MessageLink href="https://docs.omnara.com">Docs</MessageLink>
    </>
  ))
  const [local, external] = dom.container.querySelectorAll('a')
  expect(external?.target).toBe('_blank')
  act(() => local?.click())
  expect(router.history.location.href).toBe('/models?range=30d')
})

it('selects the right duplicate link even as the log grows', async () => {
  const { router, capture } = await renderDashboard(() => (
    <>
      <Link ref={registerViewOnlyControl} to="/">
        Review
      </Link>
      <Link ref={registerViewOnlyControl} to="/models">
        Review
      </Link>
    </>
  ))
  const { call, point, outline } = capture()
  const target = outline.split('\n').filter((line) => line.startsWith('link "Review"'))[1]
  if (!target) throw new Error('Missing second link')
  dom.container.insertAdjacentHTML('beforeend', '<p>New event</p>')
  await expect(call(pointAtTool, target)).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(point).toHaveBeenCalledWith(
    expect.objectContaining({ element: dom.container.querySelector('a:last-of-type') }),
  )
  await act(async () => {
    await expect(call(clickTool, target)).resolves.toMatchObject({ outcome: 'succeeded' })
  })
  expect(router.history.location.href).toBe('/models')
})

it('rejects a stale navigation target even when the label stays the same', async () => {
  await renderDashboard(() => (
    <Link ref={registerViewOnlyControl} to="/models">
      Models
    </Link>
  ))
  const page = capturePage(() => '/')
  const target = targetLine(page.outline, 'Models')
  dom.container.querySelector('a')?.setAttribute('href', '/members')
  expect(() => page.resolve(target, 'click')).toThrow(ActionRefused)
})

it.each(['ready', 'changed', 'covered', 'unconfirmed', 'expired', 'navigated'] as const)(
  'presses only a still valid target after cursor travel (%s)',
  async (reason) => {
    const pressed = vi.fn()
    const { capture, router } = await renderDashboard(() => (
      <button onPointerDown={pressed}>Pause</button>
    ))
    const answerBy = new Date(Date.now() + 5000)
    const { call, findOwner, outline } = capture(() => {
      if (reason === 'navigated') router.history.push('/models')
      if (reason === 'changed')
        dom.container.querySelector('button')?.setAttribute('aria-label', 'Resume')
      if (reason === 'covered')
        vi.spyOn(document, 'elementFromPoint').mockReturnValue(document.body)
      if (reason === 'unconfirmed') throw new Error('offline')
      if (reason === 'expired') {
        vi.spyOn(document, 'elementFromPoint').mockImplementation(() => {
          findOwner.mockImplementationOnce(() => {
            vi.spyOn(Date, 'now').mockReturnValue(answerBy.getTime())
          })
          return dom.container.querySelector('button')
        })
      }
    })
    const result = await call(clickTool, targetLine(outline, 'Pause'), answerBy)
    if (reason === 'ready') {
      expect(result?.outcome).toBe('succeeded')
      expect(pressed).toHaveBeenCalledOnce()
      return
    }
    expect(result?.outcome).toBe(reason === 'expired' ? 'deferred' : 'failed')
    expect(pressed).not.toHaveBeenCalled()
  },
)

it.each([
  { href: 'https://other.example/models' },
  { href: '/outside-dashboard' },
  { href: '/models', target: '_blank' },
  { href: '/models', download: 'models' },
])('leaves a link to another browsing context untouched, %o', async ({ href, ...attributes }) => {
  const pressed = vi.fn()
  const { router, capture } = await renderDashboard(() => (
    <a href={href} {...attributes} onClick={pressed}>
      Manage models
    </a>
  ))
  const { call, outline } = capture()
  await expect(call(clickTool, targetLine(outline, 'Manage models'))).resolves.toMatchObject({
    outcome: 'failed',
  })
  expect(pressed).not.toHaveBeenCalled()
  expect(router.history.location.pathname).toBe('/')
})

it.each([
  { kind: 'blocked', destination: '/' },
  { kind: 'async approval', destination: '/models' },
  { kind: 'async redirect', destination: '/members' },
])('respects $kind navigation', async ({ kind, destination }) => {
  const hasBlocker = kind === 'blocked' || kind === 'async approval'
  function redirect() {
    router.history.push('/members')
    dom.container.insertAdjacentHTML('beforeend', '<p>Private destination</p>')
  }
  const handler = vi.fn((event: React.MouseEvent) => {
    if (kind === 'async redirect') {
      event.preventDefault()
      queueMicrotask(redirect)
    }
  })
  const { router, capture } = await renderDashboard(() =>
    hasBlocker ? (
      <Link to="/models" onClick={handler}>
        Manage models
      </Link>
    ) : (
      <a href="/models" onClick={handler}>
        Manage models
      </a>
    ),
  )
  if (hasBlocker) router.history.block({ blockerFn: () => Promise.resolve(kind === 'blocked') })
  const { call, outline } = capture()
  const report = await call(clickTool, targetLine(outline, 'Manage models'))
  expect(handler).toHaveBeenCalledOnce()
  expect(report?.outcome).toBe('succeeded')
  expect(router.history.location.pathname).toBe(destination)
  if (destination === '/members' || kind === 'async approval') {
    expect(resultText(report)).toContain('The outcome is unverified.')
    expect(resultText(report)).not.toContain('Private destination')
  }
})

it('withholds the outline while a clicked destination is still loading', async () => {
  const { router, capture } = await renderDashboard(() => (
    <Link
      to="/models"
      onClick={() => {
        dom.container.insertAdjacentHTML(
          'afterbegin',
          renderToStaticMarkup(
            <main>
              <Spinner />
              Private pending text
            </main>,
          ),
        )
      }}
    >
      Manage models
    </Link>
  ))
  const { call, outline } = capture()
  const report = await call(
    clickTool,
    targetLine(outline, 'Manage models'),
    new Date(Date.now() + 2300),
  )
  expect(router.history.location.pathname).toBe('/models')
  expect(report?.outcome).toBe('succeeded')
  expect(resultText(report)).toContain('The outcome is unverified.')
  expect(resultText(report)).not.toContain('Private pending text')
})

it('waits for a newly opened dialog and ignores loading behind it', async () => {
  let finishLoading!: () => void
  const { capture } = await renderDashboard(function Page() {
    const [loaded, setLoaded] = useState(false)
    finishLoading = () => {
      setLoaded(true)
    }
    return (
      <Dialog>
        <main>
          <Spinner />
          <DialogTrigger>Inspect</DialogTrigger>
        </main>
        <DialogContent aria-describedby={undefined}>
          <DialogTitle>Details</DialogTitle>
          {loaded ? <button>Download</button> : <Spinner />}
        </DialogContent>
      </Dialog>
    )
  })
  vi.useFakeTimers()
  onTestFinished(() => {
    vi.useRealTimers()
  })
  const { call, outline } = capture()
  const result = call(clickTool, targetLine(outline, 'Inspect'))
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0)
  })
  await vi.advanceTimersByTimeAsync(1000)
  act(finishLoading)
  await vi.runAllTimersAsync()
  expect(resultText(await result)).toContain('button "Download"')
})

it('highlights only after the cursor arrives and the request is still active', async () => {
  vi.useFakeTimers()
  onTestFinished(() => {
    vi.useRealTimers()
  })
  giveElementsALayout()
  dom.container.innerHTML = `<button>Invite</button><div id="${cursorID}" data-assistant-surface></div>`
  const { call, outline, point, read } = pageActions(() => '/')
  const target = targetLine(outline, 'Invite')
  const result = call(pointAtTool, target)
  await vi.advanceTimersByTimeAsync(300)
  expect(document.getElementById(cursorID)?.dataset.state).toBe('moving')
  expect(point).not.toHaveBeenCalled()
  await vi.advanceTimersByTimeAsync(500)
  await expect(result).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(point).toHaveBeenCalledOnce()

  const cancelled = call(pointAtTool, target)
  await vi.advanceTimersByTimeAsync(300)
  read.mockResolvedValue({ ready: false, leftMs: undefined })
  await vi.advanceTimersByTimeAsync(500)
  await expect(cancelled).resolves.toMatchObject({ outcome: 'failed' })
  expect(point).toHaveBeenCalledOnce()
})

it.each(['events', 'chat', 'traces'] as const)(
  'verifies dashboard clicks on preferred agent links directly at the saved %s leaf tab',
  async (mode) => {
    window.localStorage.clear()
    onTestFinished(() => {
      window.localStorage.clear()
    })
    writeAgentViewMode(mode)
    giveElementsALayout()

    const root = createRootRoute({ component: Outlet })
    const home = createRoute({
      getParentRoute: () => root,
      path: '/',
      component: () => (
        <main>
          <PreferredAgentLink projectId="proj_1" agentId="agt_1">
            Coordinator
          </PreferredAgentLink>
        </main>
      ),
    })
    const agentRoute = createRoute({
      getParentRoute: () => root,
      path: '/projects/$projectId/agents/$agentId',
      component: () => (
        <main>
          <h1>Coordinator</h1>
          <Outlet />
        </main>
      ),
    })
    const agentIndexRoute = createRoute({
      getParentRoute: () => agentRoute,
      path: '/',
      beforeLoad: redirectToPreferredAgentView,
    })
    const agentEventsRoute = createRoute({
      getParentRoute: () => agentRoute,
      path: '/events',
      component: () => <button type="button">Event log tab</button>,
    })
    const agentChatRoute = createRoute({
      getParentRoute: () => agentRoute,
      path: '/chat',
      component: () => <button type="button">Chat tab</button>,
    })
    const agentTracesRoute = createRoute({
      getParentRoute: () => agentRoute,
      path: '/traces',
      component: () => <button type="button">Traces tab</button>,
    })
    const router = createRouter({
      routeTree: root.addChildren([
        home,
        agentRoute.addChildren([
          agentIndexRoute,
          agentEventsRoute,
          agentChatRoute,
          agentTracesRoute,
        ]),
      ]),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    })

    await act(async () => {
      dom.root.render(<RouterProvider router={router} />)
      await router.load()
    })

    const { call, outline } = pageActions(() => router.history.location.href, router)
    const report = await call(clickTool, targetLine(outline, 'Coordinator'))
    expect(report?.outcome).toBe('succeeded')
    expect(router.history.location.pathname).toBe(`/projects/proj_1/agents/agt_1/${mode}`)
    expect(resultText(report)).toContain('What the user sees now:')
    expect(resultText(report)).not.toContain('The outcome is unverified.')
  },
)
