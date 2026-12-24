/** @vitest-environment happy-dom */

import { act } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  AGENT_VIEW_MODE_STORAGE_KEY,
  agentViewPaths,
  isAgentViewMode,
  preferredAgentViewPath,
  readAgentViewMode,
  redirectToPreferredAgentView,
  usePreferredAgentViewPath,
  writeAgentViewMode,
} from '@/lib/agent-view-mode'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

const dom = setupTestRoot()

beforeEach(() => {
  window.localStorage.clear()
})

afterEach(() => {
  window.localStorage.clear()
  vi.restoreAllMocks()
})

function agentIndexRedirect(
  params: { projectId: string; agentId: string },
  search: { config?: boolean },
) {
  try {
    redirectToPreferredAgentView({ params, search })
  } catch (thrown: unknown) {
    return thrown
  }
}

describe('agent-view-mode', () => {
  const params = { projectId: fakeId('proj'), agentId: fakeId('agt') }

  it('defaults to Event log when nothing is stored or storage contains an invalid value', () => {
    expect(readAgentViewMode()).toBe('events')
    expect(preferredAgentViewPath()).toBe(agentViewPaths.events)

    window.localStorage.setItem(AGENT_VIEW_MODE_STORAGE_KEY, 'unknown')
    expect(readAgentViewMode()).toBe('events')
    expect(preferredAgentViewPath()).toBe(agentViewPaths.events)
    expect(isAgentViewMode('unknown')).toBe(false)
    expect(isAgentViewMode(null)).toBe(false)
  })

  it('persists and reads back Chat, Traces, and Event log selections', () => {
    writeAgentViewMode('chat')
    expect(window.localStorage.getItem(AGENT_VIEW_MODE_STORAGE_KEY)).toBe('chat')
    expect(readAgentViewMode()).toBe('chat')
    expect(preferredAgentViewPath()).toBe(agentViewPaths.chat)

    writeAgentViewMode('traces')
    expect(window.localStorage.getItem(AGENT_VIEW_MODE_STORAGE_KEY)).toBe('traces')
    expect(readAgentViewMode()).toBe('traces')
    expect(preferredAgentViewPath()).toBe(agentViewPaths.traces)

    writeAgentViewMode('events')
    expect(window.localStorage.getItem(AGENT_VIEW_MODE_STORAGE_KEY)).toBe('events')
    expect(readAgentViewMode()).toBe('events')
    expect(preferredAgentViewPath()).toBe(agentViewPaths.events)
  })

  it('redirects bare agent index routes to Event log by default when nothing is stored', () => {
    expect(agentIndexRedirect(params, {})).toMatchObject({
      options: {
        to: agentViewPaths.events,
        params,
        search: undefined,
        replace: true,
      },
    })
  })

  it.each(['events', 'chat', 'traces'] as const)(
    'redirects bare agent index routes to the stored %s tab and preserves config search state',
    (mode) => {
      writeAgentViewMode(mode)
      expect(agentIndexRedirect(params, { config: true })).toMatchObject({
        options: {
          to: agentViewPaths[mode],
          params,
          search: { config: true },
          replace: true,
        },
      })
    },
  )

  it('shares a single window storage listener across mounted subscribers and updates reactively', () => {
    const addSpy = vi.spyOn(window, 'addEventListener')
    const removeSpy = vi.spyOn(window, 'removeEventListener')
    const storageCalls = (spy: typeof addSpy) =>
      spy.mock.calls.filter(([type]) => type === 'storage').length

    function PathDisplay({ id }: { id: string }) {
      return <output data-id={id}>{usePreferredAgentViewPath()}</output>
    }

    act(() => {
      dom.root.render(
        <>
          <PathDisplay id="a" />
          <PathDisplay id="b" />
        </>,
      )
    })
    expect(storageCalls(addSpy)).toBe(1)
    expect(storageCalls(removeSpy)).toBe(0)
    expect(dom.container.querySelector('[data-id="a"]')?.textContent).toBe(agentViewPaths.events)
    expect(dom.container.querySelector('[data-id="b"]')?.textContent).toBe(agentViewPaths.events)

    act(() => {
      writeAgentViewMode('chat')
    })
    expect(dom.container.querySelector('[data-id="a"]')?.textContent).toBe(agentViewPaths.chat)
    expect(dom.container.querySelector('[data-id="b"]')?.textContent).toBe(agentViewPaths.chat)

    // Unrelated storage events do not disturb the current value.
    act(() => {
      window.localStorage.setItem('other-key', 'value')
      window.dispatchEvent(new StorageEvent('storage', { key: 'other-key', newValue: 'value' }))
    })
    expect(dom.container.querySelector('[data-id="a"]')?.textContent).toBe(agentViewPaths.chat)

    // Cross-tab updates propagate to all subscribers.
    act(() => {
      window.localStorage.setItem(AGENT_VIEW_MODE_STORAGE_KEY, 'traces')
      window.dispatchEvent(
        new StorageEvent('storage', { key: AGENT_VIEW_MODE_STORAGE_KEY, newValue: 'traces' }),
      )
    })
    expect(dom.container.querySelector('[data-id="a"]')?.textContent).toBe(agentViewPaths.traces)
    expect(dom.container.querySelector('[data-id="b"]')?.textContent).toBe(agentViewPaths.traces)

    // Unmounting one subscriber keeps the shared listener active until the last unmounts.
    act(() => {
      dom.root.render(<PathDisplay id="a" />)
    })
    expect(storageCalls(removeSpy)).toBe(0)

    // Storage clear (key === null) resets back to the default view.
    act(() => {
      window.localStorage.clear()
      window.dispatchEvent(new StorageEvent('storage', { key: null }))
    })
    expect(dom.container.querySelector('[data-id="a"]')?.textContent).toBe(agentViewPaths.events)

    act(() => {
      dom.root.render(null)
    })
    expect(storageCalls(removeSpy)).toBe(1)
  })
})
