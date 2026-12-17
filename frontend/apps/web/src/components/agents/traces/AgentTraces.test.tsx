/** @vitest-environment happy-dom */

import type { ListAgentTurnsResponse, OtelTrace } from '@omnara/sdk'
import { act } from 'react'
import { expect, it } from 'vitest'

import { fakeApi } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

import { AgentTraces } from './AgentTraces'

const view = setupTestRoot()
const scope = { orgID: fakeId('org'), projectID: fakeId('proj'), agentID: fakeId('agt') }
const path = `/api/v1/orgs/${scope.orgID}/projects/${scope.projectID}/agents/${scope.agentID}/turns`

it('keeps the inspected turn on refresh and loads the newest turn when reopened', async () => {
  const first = {
    id: fakeId('trn'),
    agent_id: scope.agentID,
    turn_sequence: 1,
    event_count: 1,
    opening_events: [],
    started_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }
  const second = { ...first, id: `trn_${'b'.repeat(26)}`, turn_sequence: 2 }
  const third = { ...first, id: `trn_${'c'.repeat(26)}`, turn_sequence: 3 }
  const turns: (typeof first)[] = []
  const span = {
    traceId: 'a'.repeat(32),
    spanId: 'b'.repeat(16),
    name: 'invoke_agent researcher',
    startTimeUnixNano: '1000000000',
    endTimeUnixNano: '2000000000',
  }
  let snapshot: OtelTrace = { resourceSpans: [] }
  let unavailable = false
  function respond(data: ListAgentTurnsResponse | OtelTrace) {
    return unavailable ? new Response(null, { status: 503 }) : Response.json(data)
  }
  const api = fakeApi([
    {
      method: 'GET',
      path,
      respond: () => respond({ data: turns, next_before_turn_sequence: null }),
    },
    ...[first, second, third].map((turn) => ({
      method: 'GET',
      path: `${path}/${turn.id}/trace`,
      respond: () => respond(snapshot),
    })),
  ])
  function refresh() {
    act(() => {
      button('Refresh').click()
    })
  }
  const inspector = <AgentTraces {...scope} />
  const { rerender } = renderIntegration(view.root, api, inspector)
  await waitForUI(() => {
    expect(view.container.textContent).toContain('no turns yet')
  })
  turns.push(first)
  refresh()
  await waitForUI(() => {
    expect(view.container.textContent).toContain('Nothing in this turn')
  })
  snapshot = { resourceSpans: [{ scopeSpans: [{ spans: [span] }] }] }
  turns.unshift(second)
  refresh()
  await waitForUI(() => {
    expect(view.container.textContent).toContain(span.name)
    expect(api.requestsTo('GET', `${path}/${first.id}/trace`)).toHaveLength(2)
    expect(button('Refresh').disabled).toBe(false)
  })
  expect(button('Turn').textContent).toBe('Turn 1')
  expect(api.requestsTo('GET', `${path}/${second.id}/trace`)).toHaveLength(0)

  unavailable = true
  refresh()
  await waitForUI(() => {
    expect(view.container.textContent).toContain('Could not refresh turns')
    expect(view.container.textContent).toContain('Showing the previous snapshot')
    expect(view.container.textContent).toContain(span.name)
    expect(button('Turn').textContent).toBe('Turn 1')
    expect(button('Refresh').disabled).toBe(false)
  })
  unavailable = false

  snapshot = { resourceSpans: [{ scopeSpans: 'invalid' }] }
  rerender(null)
  turns.unshift(third)
  rerender(inspector)
  await waitForUI(() => {
    expect(button('Turn').textContent).toBe('Turn 3')
    expect(view.container.textContent).toContain('Could not load')
    expect(button('Refresh').disabled).toBe(false)
  })
  snapshot = { resourceSpans: [] }
  refresh()
  await waitForUI(() => {
    expect(view.container.textContent).toContain('Nothing in this turn')
  })
  rerender(<AgentTraces {...scope} initialTurnId={first.id} />)
  await waitForUI(() => {
    expect(button('Turn').textContent).toBe('Turn 1')
    expect(api.requestsTo('GET', `${path}/${first.id}/trace`)).toHaveLength(4)
  })
  expect(api.requestsTo('GET', `${path}/${third.id}/trace`)).toHaveLength(2)
})
