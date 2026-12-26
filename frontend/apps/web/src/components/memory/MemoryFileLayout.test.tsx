/** @vitest-environment happy-dom */

import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { MemoryFileLayout } from '@/components/memory/MemoryFileLayout'
import { setupTestRoot } from '@/test/react-act'

const dom = setupTestRoot()

function renderLayout() {
  act(() => {
    dom.root.render(
      <MemoryFileLayout files={<button>Long filename.md</button>} preview={<p>File preview</p>} />,
    )
  })
  const handle = dom.container.querySelector<HTMLDivElement>('[role="separator"]')
  if (!handle?.parentElement) throw new Error('Missing file list separator')
  return { handle, grid: handle.parentElement }
}

it('supports keyboard resizing, bounds and resetting the separator', () => {
  const { handle, grid } = renderLayout()
  function expectWidth(width: number) {
    expect(handle.getAttribute('aria-valuenow')).toBe(String(width))
    expect(grid.style.getPropertyValue('--file-list-width')).toBe(`${width}%`)
  }
  function press(key: string) {
    act(() => {
      handle.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }))
    })
  }
  expectWidth(40)
  expect(handle.tabIndex).toBe(0)
  expect(document.getElementById(handle.getAttribute('aria-controls') ?? '')).not.toBeNull()
  press('ArrowRight')
  expectWidth(45)
  press('End')
  press('ArrowRight')
  expectWidth(65)
  press('Home')
  press('ArrowLeft')
  expectWidth(30)
  act(() => {
    handle.dispatchEvent(new MouseEvent('dblclick', { bubbles: true }))
  })
  expectWidth(40)
})

it('resizes with a captured pointer and stops reacting after cancellation', () => {
  const { handle, grid } = renderLayout()
  vi.spyOn(grid, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 1000, 512))
  const capture = vi.fn()
  Object.defineProperty(handle, 'setPointerCapture', { value: capture })
  function pointer(type: string, clientX: number, pointerId = 1) {
    act(() => {
      handle.dispatchEvent(
        new PointerEvent(type, {
          clientX,
          pointerId,
          isPrimary: true,
          button: 0,
          bubbles: true,
          cancelable: true,
        }),
      )
    })
  }
  pointer('pointerdown', 400)
  expect(capture).toHaveBeenCalledWith(1)
  pointer('pointermove', 500, 2)
  expect(handle.getAttribute('aria-valuenow')).toBe('40')
  pointer('pointermove', 550)
  expect(handle.getAttribute('aria-valuenow')).toBe('55')
  pointer('pointermove', 900)
  expect(handle.getAttribute('aria-valuenow')).toBe('65')
  pointer('pointercancel', 900)
  pointer('pointermove', 300)
  expect(handle.getAttribute('aria-valuenow')).toBe('65')
  pointer('pointerdown', 650)
  pointer('pointermove', 500)
  expect(handle.getAttribute('aria-valuenow')).toBe('50')
  pointer('lostpointercapture', 500)
  pointer('pointermove', 700)
  expect(handle.getAttribute('aria-valuenow')).toBe('50')
})
