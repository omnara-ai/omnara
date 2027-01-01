/** @vitest-environment happy-dom */

import { createControlledPromise } from '@tanstack/react-router'
import { expect, it, vi } from 'vitest'

import { clickTool, createPageTools, type PageActionHost, type PageClick } from './page-actions'
import { capturePage } from './page-view'

const idle = () => new Promise((resolve) => setTimeout(resolve, 0))

function setup() {
  const captured = capturePage(() => '/models')
  const attention = new AbortController()
  const host = {
    ours: vi.fn<PageActionHost['ours']>(() => Promise.resolve(true)),
    read: vi.fn<PageActionHost['read']>(() => Promise.resolve({ ready: true, leftMs: 4000 })),
    click: vi.fn<PageActionHost['click']>(() =>
      Promise.resolve({ what: 'link "Models" [e1]', opened: '/models' }),
    ),
    point: vi.fn<PageActionHost['point']>(() => Promise.resolve('button "New provider"')),
    scroll: vi.fn<PageActionHost['scroll']>(() => Promise.resolve()),
    page: () => captured,
    restoreChat: vi.fn(),
  } satisfies PageActionHost
  const page = createPageTools(host)
  function click(target: string, id = 'tcl_1', read: Promise<void> = Promise.resolve()) {
    const cancel = new AbortController()
    const result = page.inLine(id, attention.signal, async () => {
      await read
      return page.tools[clickTool]({
        agentID: 'agt_1',
        toolCallID: id,
        turnID: 'trn_1',
        name: clickTool,
        input: { target },
        answerBy: new Date(Date.now() + 5000),
        signal: cancel.signal,
      })
    })
    return { cancel, result }
  }
  return { host, click, attention }
}

it('counts a slow answer from when it was asked for, so a stale one cannot stretch the time', async () => {
  vi.useFakeTimers()
  try {
    const { host, click } = setup()
    await click('e1').result
    host.read.mockImplementation(async () => {
      await vi.advanceTimersByTimeAsync(5000)
      return { ready: true, leftMs: 4000 }
    })
    await expect(host.click.mock.calls[0]?.[1].stillWaiting()).resolves.toBe(false)
  } finally {
    vi.useRealTimers()
  }
})

it('reports a press to the server even if the browser resumes after its deadline', async () => {
  vi.useFakeTimers()
  try {
    const { host, click } = setup()
    host.click.mockImplementation((_target, limits) => {
      limits.pressed('Create')
      vi.setSystemTime(Date.now() + 6000)
      return Promise.resolve({ what: 'Create', opened: null })
    })
    const result = await click('e4').result
    expect(result?.outcome).toBe('succeeded')
    expect(JSON.stringify(result)).toContain('Clicked Create. The outcome is unverified.')
  } finally {
    vi.useRealTimers()
  }
})

it('leaves a call alone when the user looked away while it waited its turn', async () => {
  const { host, click, attention } = setup()
  const clicking = createControlledPromise<PageClick>()
  host.click.mockReturnValueOnce(clicking)
  const first = click('e1')
  const second = click('e3', 'tcl_2')
  await idle()
  attention.abort()
  clicking.resolve({ what: 'link "Models" [e1]', opened: null })
  await expect(first.result).resolves.toEqual({ outcome: 'deferred' })
  await expect(second.result).resolves.toEqual({ outcome: 'deferred' })
  expect(host.click).toHaveBeenCalledExactlyOnceWith('e1', expect.anything())
})

it('executes calls once in announcement order even if a later call is ready first', async () => {
  const { host, click } = setup()
  const reading = createControlledPromise<undefined>()
  const claiming = createControlledPromise<boolean>()
  host.ours.mockImplementation(({ toolCallID }) =>
    toolCallID === 'tcl_1' ? claiming : Promise.resolve(true),
  )
  const first = click('e1', 'tcl_1', reading)
  const second = click('e2', 'tcl_2')
  const duplicate = click('e2', 'tcl_2')
  await idle()
  reading.resolve(undefined)
  await idle()
  claiming.resolve(true)
  await Promise.all([first.result, second.result])
  await expect(duplicate.result).resolves.toBeUndefined()
  expect(host.click.mock.calls.map(([ref]) => ref)).toEqual(['e1', 'e2'])
})

it('never carries out a call that was called off while it waited for the one before it', async () => {
  const clicking = createControlledPromise<PageClick>()
  const { host, click } = setup()
  host.click.mockReturnValue(clicking)
  const first = click('e1')
  const second = click('e3', 'tcl_2')
  const called = expect(second.result).rejects.toThrow('called off')
  await idle()
  second.cancel.abort(new Error('called off'))
  clicking.resolve({ what: 'link "Models" [e1]', opened: null })
  await expect(first.result).resolves.toMatchObject({ outcome: 'succeeded' })
  await called
  expect(host.click).toHaveBeenCalledExactlyOnceWith('e1', expect.anything())
})
