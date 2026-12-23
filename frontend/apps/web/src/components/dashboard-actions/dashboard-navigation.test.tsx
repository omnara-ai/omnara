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
import { act, type ReactNode } from 'react'
import { expect, it, type Mock, onTestFinished, vi } from 'vitest'

import { MessageLink } from '@/components/agents/MessageLink'
import { PreferredAgentLink } from '@/components/agents/PreferredAgentLink'
import { redirectToPreferredAgentView, writeAgentViewMode } from '@/lib/agent-view-mode'
import { type PageRouter, registerViewOnlyControl } from '@/lib/dashboard-page'
import { setupTestRoot } from '@/test/react-act'

import { cursorID } from './assistant-cursor'
import { clickTool, createPageTools, pointAtTool, scrollTool } from './page-actions'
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
  const chatWindow = { minimize: vi.fn(() => false), expand: vi.fn() }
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
      chatWindow,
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
    chatWindow,
    outline: page.outline,
    call: (
      name: typeof clickTool | typeof pointAtTool | typeof scrollTool,
      target: string,
      answerBy?: Date,
      direction?: 'up' | 'down',
    ) => {
      const toolCallID = String(++callID)
      return tools.inLine(toolCallID, scope.signal, () =>
        tools.tools[name]({
          agentID: 'assistant',
          turnID: 'turn',
          name,
          input: { target, direction },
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
          '<main><div class="state-loading">Private pending text</div></main>',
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

function coverWithChat({ minimize }: { minimize: Mock<() => boolean> }, rightEdge = Infinity) {
  const chat = document.createElement('div')
  chat.dataset.assistantSurface = ''
  let open = true
  vi.spyOn(document, 'elementFromPoint').mockImplementation((x) =>
    open && x < rightEdge ? chat : dom.container.querySelector('button'),
  )
  minimize.mockImplementation(() => {
    open = false
    return true
  })
}

it('clicks the part of a control that the chat leaves uncovered', async () => {
  const { capture } = await renderDashboard(() => <button>Pause</button>)
  const { call, outline, chatWindow } = capture()
  coverWithChat(chatWindow, 8)
  const report = await call(clickTool, targetLine(outline, 'Pause'))
  expect(report?.outcome).toBe('succeeded')
  expect(chatWindow.minimize).not.toHaveBeenCalled()
})

it('minimizes a chat that covers the target and brings it back once a click is done', async () => {
  const pressed = vi.fn()
  const { capture } = await renderDashboard(() => <button onPointerDown={pressed}>Pause</button>)
  const { call, outline, chatWindow } = capture()
  coverWithChat(chatWindow)
  pressed.mockImplementation(() => {
    expect(chatWindow.expand).not.toHaveBeenCalled()
  })
  const report = await call(clickTool, targetLine(outline, 'Pause'))
  expect(report?.outcome).toBe('succeeded')
  expect(pressed).toHaveBeenCalledOnce()
  expect(chatWindow.minimize).toHaveBeenCalledOnce()
  expect(chatWindow.expand).toHaveBeenCalledOnce()
})

it.each([
  { highlighted: true, restored: 0 },
  { highlighted: false, restored: 1 },
])(
  'keeps the chat minimized only while something is highlighted, %o',
  async ({ highlighted, restored }) => {
    const { capture } = await renderDashboard(() => <button>Pause</button>)
    const { call, outline, chatWindow, point, read } = capture()
    coverWithChat(chatWindow)
    read.mockResolvedValue({ ready: highlighted, leftMs: undefined })
    const report = await call(pointAtTool, targetLine(outline, 'Pause'))
    expect(report?.outcome).toBe(highlighted ? 'succeeded' : 'failed')
    expect(point).toHaveBeenCalledTimes(highlighted ? 1 : 0)
    expect(chatWindow.expand).toHaveBeenCalledTimes(restored)
  },
)

it('asks the user to move a chat that stays open', async () => {
  const { capture } = await renderDashboard(() => <button>Pause</button>)
  const { call, outline, chatWindow, point } = capture()
  coverWithChat(chatWindow)
  chatWindow.minimize.mockImplementation(() => false)
  const report = await call(pointAtTool, targetLine(outline, 'Pause'))
  expect(resultText(report)).toContain('Ask the user to move the window')
  expect(point).not.toHaveBeenCalled()
})

it.each([
  { next: 'click', label: 'Pause', outcome: 'succeeded' },
  { next: 'refused click', label: 'Resume', outcome: 'failed' },
])('brings back a chat that a highlight minimized after a $next', async ({ label, outcome }) => {
  const { capture } = await renderDashboard(() => <button>Pause</button>)
  const { call, outline, chatWindow } = capture()
  coverWithChat(chatWindow)
  const target = targetLine(outline, 'Pause')
  await expect(call(pointAtTool, target)).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(chatWindow.minimize).toHaveBeenCalledOnce()
  expect(chatWindow.expand).not.toHaveBeenCalled()
  dom.container.querySelector('button')?.replaceChildren(label)
  await expect(call(clickTool, target)).resolves.toMatchObject({ outcome })
  expect(chatWindow.expand).toHaveBeenCalledOnce()
})

it('scrolls the nearest area that can still move and says when none can', async () => {
  const { capture } = await renderDashboard(() => (
    <div style={{ overflowY: 'auto' }}>
      <div style={{ overflowY: 'auto' }}>
        <div style={{ overflowY: 'hidden' }}>
          <button>Pause</button>
        </div>
      </div>
    </div>
  ))
  const areas = [...dom.container.querySelectorAll<HTMLElement>('div[style]')]
  for (const area of areas) {
    Object.defineProperties(area, {
      clientHeight: { value: 100 },
      scrollHeight: { value: 180 },
      scrollBy: {
        value: ({ top }: { top: number }) => {
          area.scrollTop += top
        },
      },
    })
  }
  const { call, outline } = capture()
  let page = outline
  async function scroll(direction: 'up' | 'down') {
    const report = await call(scrollTool, targetLine(page, 'Pause'), undefined, direction)
    page = resultText(report)
    return report?.outcome
  }
  await expect(scroll('up')).resolves.toBe('failed')
  await expect(scroll('down')).resolves.toBe('succeeded')
  expect(areas.map((area) => area.scrollTop)).toEqual([0, 80, 0])
  await expect(scroll('down')).resolves.toBe('succeeded')
  expect(areas.map((area) => area.scrollTop)).toEqual([80, 80, 0])
  await expect(scroll('down')).resolves.toBe('failed')
  expect(page).toContain('can’t scroll down')
  await expect(scroll('up')).resolves.toBe('succeeded')
  expect(areas.map((area) => area.scrollTop)).toEqual([80, 0, 0])
})

it.each([
  {
    target: '"Messages"',
    scrolled: 'area',
    area: (
      <div role="region" aria-label="Messages" style={{ overflowY: 'auto' }}>
        <button>Pause</button>
      </div>
    ),
  },
  {
    target: '"Instructions"',
    scrolled: 'page',
    area: <textarea aria-label="Instructions" style={{ overflowY: 'auto' }} />,
  },
  {
    target: 'notice: Unknown model',
    scrolled: 'page',
    area: (
      <ul role="alert" style={{ overflowY: 'auto' }}>
        <li>Unknown model</li>
      </ul>
    ),
  },
])('scrolls the $scrolled when the target is $target', async ({ target, scrolled, area }) => {
  const { capture } = await renderDashboard(() => <div style={{ overflowY: 'auto' }}>{area}</div>)
  const moved: string[] = []
  dom.container.querySelectorAll('[style]').forEach((element, index) => {
    Object.defineProperties(element, {
      clientHeight: { value: 100 },
      scrollHeight: { value: 180 },
      scrollBy: { value: () => moved.push(index === 0 ? 'page' : 'area') },
    })
  })
  const { call, outline } = capture()
  const line = outline.split('\n').find((line) => line.includes(target)) ?? ''
  const report = await call(scrollTool, line, undefined, 'down')
  expect(report?.outcome).toBe('succeeded')
  expect(moved).toEqual([scrolled])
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
