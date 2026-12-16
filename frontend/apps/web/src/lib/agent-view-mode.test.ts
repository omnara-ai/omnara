/** @vitest-environment happy-dom */

import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import {
  AGENT_VIEW_MODE_STORAGE_KEY,
  agentViewPaths,
  isAgentViewMode,
  preferredAgentViewPath,
  readAgentViewMode,
  redirectToPreferredAgentView,
  writeAgentViewMode,
} from '@/lib/agent-view-mode'
import { fakeId } from '@/test/fixtures'

beforeEach(() => {
  window.localStorage.clear()
})

afterEach(() => {
  window.localStorage.clear()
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
})
