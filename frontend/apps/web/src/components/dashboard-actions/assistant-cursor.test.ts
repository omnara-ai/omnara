/** @vitest-environment happy-dom */

import { expect, it } from 'vitest'

import { press } from './assistant-cursor'

it('presses an element at a point the way a mouse does, so controls that act on the press respond', () => {
  const button = document.createElement('button')
  document.body.append(button)
  const seen: string[] = []
  const pressedAt = new Set<string>()
  for (const type of ['pointerdown', 'mousedown', 'pointerup', 'mouseup', 'click']) {
    button.addEventListener(type, (event) => {
      if (!(event instanceof MouseEvent)) return
      seen.push(`${event.type}:${String(event.button)}`)
      pressedAt.add(`${String(event.clientX)},${String(event.clientY)}`)
    })
  }
  press(button, { x: 4, y: 6 })
  expect(seen).toEqual(['pointerdown:0', 'mousedown:0', 'pointerup:0', 'mouseup:0', 'click:0'])
  expect([...pressedAt]).toEqual(['4,6'])
  button.remove()
})
