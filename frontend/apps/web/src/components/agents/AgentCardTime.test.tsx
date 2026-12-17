/** @vitest-environment happy-dom */

import { act } from 'react'
import { expect, it } from 'vitest'

import { setupTestRoot } from '@/test/react-act'

import { AgentCardTime } from './AgentCardList'

const dom = setupTestRoot()

it('shows an ongoing state in place of the time, and the time otherwise', () => {
  const value = new Date(Date.now() - 5 * 60_000).toISOString()
  act(() => {
    dom.root.render(
      <>
        <AgentCardTime label="Last active" value={value} status="Working" />
        <AgentCardTime label="Last active" value={value} />
      </>,
    )
  })
  const times = [...dom.container.querySelectorAll('time')]
  expect(times.map((time) => time.textContent)).toEqual(['Working', '5m ago'])
  expect(times[0]?.getAttribute('title')).toMatch(/^Last active /)
})
