/** @vitest-environment happy-dom */

import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act } from 'react'
import { afterEach, expect, it, vi } from 'vitest'

import { setupTestRoot } from '@/test/react-act'

import { useFloatingWindow } from './useFloatingWindow'

const dom = setupTestRoot()

afterEach(() => {
  sessionStorage.clear()
  vi.unstubAllGlobals()
})

async function openWindow() {
  vi.stubGlobal('matchMedia', () => ({ matches: true }))
  let chat: ReturnType<typeof useFloatingWindow> | undefined
  function Chat() {
    const floating = useFloatingWindow('window', 'orb', false)
    chat = floating
    return (
      <>
        <dialog ref={floating.dialog} open={floating.shown}>
          <textarea />
          <input />
        </dialog>
        <button ref={floating.launcher}>Assistant</button>
        <button id="page">Create</button>
      </>
    )
  }
  const router = createRouter({
    routeTree: createRootRoute({ component: Chat }),
    history: createMemoryHistory(),
  })
  await act(async () => {
    dom.root.render(<RouterProvider router={router} />)
    await router.load()
  })
  function current() {
    if (chat == null) throw new Error('Missing chat window')
    return chat
  }
  const composer = dom.container.querySelector('textarea')
  const pageButton = dom.container.querySelector<HTMLButtonElement>('#page')
  if (!composer || !pageButton) throw new Error('Missing composer or page button')
  act(() => {
    current().openFrom(pageButton)
  })
  composer.focus()
  return { composer, current, pageButton }
}

it('leaves the page unfocused while minimized and returns focus to the composer', async () => {
  const { composer, current, pageButton } = await openWindow()
  const focusPage = vi.spyOn(pageButton, 'focus')
  act(() => {
    expect(current().minimize()).toBe(true)
  })
  expect(current().open).toBe(false)
  expect(focusPage).not.toHaveBeenCalled()
  expect(current().minimize()).toBe(false)
  composer.blur()
  act(() => {
    current().expand()
  })
  expect(current().open).toBe(true)
  expect(document.activeElement).toBe(composer)
})

it('keeps focus where it moved while minimized', async () => {
  const { current, pageButton } = await openWindow()
  act(() => {
    expect(current().minimize()).toBe(true)
  })
  pageButton.focus()
  act(() => {
    current().expand()
  })
  expect(document.activeElement).toBe(pageButton)
})

it('stays closed when someone reopened and closed it after it was minimized', async () => {
  const { current, pageButton } = await openWindow()
  act(() => {
    expect(current().minimize()).toBe(true)
  })
  act(() => {
    current().openFrom(pageButton)
  })
  act(() => {
    current().close()
  })
  act(() => {
    current().expand()
  })
  expect(current().open).toBe(false)
})

it.each(['textarea', 'input'] as const)('stays open while someone types in its %s', async (tag) => {
  const { current } = await openWindow()
  const field = dom.container.querySelector(tag)
  if (!field) throw new Error('Missing field')
  field.focus()
  field.value = 'One more thing'
  act(() => {
    expect(current().minimize()).toBe(false)
  })
  expect(current().open).toBe(true)
  field.blur()
  act(() => {
    expect(current().minimize()).toBe(true)
  })
  expect(current().open).toBe(false)
})
