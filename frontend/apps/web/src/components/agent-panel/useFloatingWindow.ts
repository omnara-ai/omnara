import { type KeyboardEvent, type PointerEvent, type RefObject, useRef } from 'react'

const inset = 12
const arrowSteps = new Map<string, [number, number]>([
  ['ArrowLeft', [-24, 0]],
  ['ArrowRight', [24, 0]],
  ['ArrowUp', [0, -24]],
  ['ArrowDown', [0, 24]],
])

function px(value: number) {
  return `${String(value)}px`
}

function place(element: HTMLElement, start: DOMRect, dx: number, dy: number, resize: boolean) {
  const width = resize
    ? Math.min(Math.max(start.width - dx, 288), start.right - inset)
    : start.width
  const height = resize
    ? Math.min(Math.max(start.height - dy, 240), start.bottom - inset)
    : start.height
  const left = resize ? start.right - width : start.left + dx
  const top = resize ? start.bottom - height : start.top + dy
  const fitWidth = `min(${px(width)}, 100% - ${px(inset * 2)})`
  const fitHeight = `min(${px(height)}, 100% - ${px(inset * 2)})`
  Object.assign(element.style, {
    position: 'fixed',
    left: `clamp(${px(inset)}, ${px(left)}, 100% - ${px(inset)} - ${fitWidth})`,
    top: `clamp(${px(inset)}, ${px(top)}, 100% - ${px(inset)} - ${fitHeight})`,
    width: fitWidth,
    height: fitHeight,
    maxWidth: 'none',
    maxHeight: 'none',
  })
}

export function useFloatingWindow(target: RefObject<HTMLElement | null>) {
  const gesture = useRef<{ pointer: number; x: number; y: number; start: DOMRect } | null>(null)

  function handle(resize: boolean) {
    return {
      onPointerDown(event: PointerEvent<HTMLElement>) {
        if (!event.isPrimary || event.button !== 0 || target.current == null) return
        gesture.current = {
          pointer: event.pointerId,
          x: event.clientX,
          y: event.clientY,
          start: target.current.getBoundingClientRect(),
        }
        event.currentTarget.setPointerCapture(event.pointerId)
      },
      onPointerMove(event: PointerEvent<HTMLElement>) {
        const drag = gesture.current
        if (drag?.pointer === event.pointerId && target.current != null) {
          place(target.current, drag.start, event.clientX - drag.x, event.clientY - drag.y, resize)
        }
      },
      onLostPointerCapture() {
        gesture.current = null
      },
      onKeyDown(event: KeyboardEvent<HTMLElement>) {
        const step = arrowSteps.get(event.key)
        if (step == null || target.current == null) return
        event.preventDefault()
        place(target.current, target.current.getBoundingClientRect(), step[0], step[1], resize)
      },
    }
  }

  return { move: handle(false), resize: handle(true) }
}
