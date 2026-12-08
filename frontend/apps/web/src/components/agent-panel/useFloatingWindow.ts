import {
  type KeyboardEvent,
  type PointerEvent,
  type RefObject,
  useLayoutEffect,
  useRef,
  useState,
} from 'react'
import { z } from 'zod'

import { readSession, writeSession } from '@/lib/storage'

const inset = 12
const arrowSteps = new Map<string, [number, number]>([
  ['ArrowLeft', [-24, 0]],
  ['ArrowRight', [24, 0]],
  ['ArrowUp', [0, -24]],
  ['ArrowDown', [0, 24]],
])

const windowSize = z.object({ width: z.number().positive(), height: z.number().positive() })
const windowFrame = windowSize.extend({ left: z.number(), top: z.number() })
const savedWindow = z.object({
  open: z.boolean(),
  position: windowFrame.nullable(),
  size: windowSize.nullable(),
})
type SavedWindow = z.infer<typeof savedWindow>
type Layout = Omit<SavedWindow, 'open'>
type Frame = z.infer<typeof windowFrame>
interface Anchor {
  right: number
  bottom: number
}
type Corner = 'nw' | 'ne' | 'sw' | 'se'
const initial: Layout = { position: null, size: null }

function px(value: number) {
  return `${String(value)}px`
}

function load(key: string): SavedWindow {
  try {
    return savedWindow.parse(JSON.parse(readSession(key) ?? ''))
  } catch {
    return { open: false, position: null, size: null }
  }
}

function anchorOf(launcher: HTMLElement): Anchor {
  const { right, top } = launcher.getBoundingClientRect()
  const gap = parseFloat(getComputedStyle(launcher.parentElement ?? launcher).rowGap)
  return { right, bottom: top - gap }
}

function clamp(value: number, min: number, max: number) {
  return Math.min(Math.max(value, min), max)
}

function near(a: number, b: number) {
  return Math.abs(a - b) < 1
}

function dragged(start: DOMRect, dx: number, dy: number, corner: Corner | null): Frame {
  const view = document.documentElement
  if (corner == null) {
    return {
      left: clamp(start.left + dx, inset, view.clientWidth - inset - start.width),
      top: clamp(start.top + dy, inset, view.clientHeight - inset - start.height),
      width: start.width,
      height: start.height,
    }
  }
  const west = corner.endsWith('w')
  const north = corner.startsWith('n')
  const width = clamp(
    start.width + (west ? -dx : dx),
    288,
    west ? start.right - inset : view.clientWidth - inset - start.left,
  )
  const height = clamp(
    start.height + (north ? -dy : dy),
    240,
    north ? start.bottom - inset : view.clientHeight - inset - start.top,
  )
  return {
    left: west ? start.right - width : start.left,
    top: north ? start.bottom - height : start.top,
    width,
    height,
  }
}

function arrange(
  layout: Layout,
  start: DOMRect,
  anchor: Anchor,
  [dx, dy]: [number, number],
  corner: Corner | null,
): Layout {
  const frame = dragged(start, dx, dy, corner)
  const { left, top, width, height } = frame
  const home = near(left + width, anchor.right) && near(top + height, anchor.bottom)
  const resized = width !== start.width || height !== start.height
  if (!resized && layout.position != null) {
    frame.width = layout.position.width
    frame.height = layout.position.height
  }
  return { position: home ? null : frame, size: resized ? { width, height } : layout.size }
}

function show(element: HTMLElement, { position, size }: Layout) {
  element.style.cssText = ''
  if (position != null) {
    const dimensions = size ?? position
    const width = `min(${px(dimensions.width)}, 100% - ${px(inset * 2)})`
    const height = `min(${px(dimensions.height)}, 100% - ${px(inset * 2)})`
    Object.assign(element.style, {
      position: 'fixed',
      left: `clamp(${px(inset)}, ${px(position.left)}, 100% - ${px(inset)} - ${width})`,
      top: `clamp(${px(inset)}, ${px(position.top)}, 100% - ${px(inset)} - ${height})`,
      width,
      height,
      maxWidth: 'none',
      maxHeight: 'none',
    })
  } else if (size != null) {
    Object.assign(element.style, {
      width: `min(${px(size.width)}, 100%)`,
      height: px(size.height),
      flex: '0 1 auto',
      maxWidth: 'none',
      maxHeight: 'none',
    })
  }
}

export function useFloatingWindow(
  target: RefObject<HTMLElement | null>,
  launcher: RefObject<HTMLElement | null>,
  storageKey: string,
) {
  const [saved, setSaved] = useState(() => load(storageKey))
  const latest = useRef(saved)
  const gesture = useRef<{
    pointer: number
    x: number
    y: number
    start: DOMRect
    anchor: Anchor
    next: Layout | null
  } | null>(null)
  const flight = useRef<Animation | null>(null)

  useLayoutEffect(() => {
    if (target.current != null) show(target.current, latest.current)
  }, [target])

  function update(next: SavedWindow) {
    latest.current = next
    setSaved(next)
    writeSession(storageKey, JSON.stringify(next))
  }

  function land() {
    const flying = flight.current?.playState === 'running'
    flight.current?.cancel()
    flight.current = null
    return flying
  }

  function commit({ position, size }: Layout) {
    const element = target.current
    if (element == null) return
    show(element, initial)
    const natural = element.getBoundingClientRect()
    const chosen =
      size != null && !(near(size.width, natural.width) && near(size.height, natural.height))
    const next = { position, size: chosen ? size : null }
    show(element, next)
    update({ ...latest.current, ...next })
  }

  function handle(corner: Corner | null) {
    return {
      onPointerDown(event: PointerEvent<HTMLElement>) {
        if (!event.isPrimary || event.button !== 0) return
        if (target.current == null || launcher.current == null) return
        event.preventDefault()
        const start = target.current.getBoundingClientRect()
        const anchor = anchorOf(launcher.current)
        const next = land() ? arrange(latest.current, start, anchor, [0, 0], corner) : null
        if (next != null) show(target.current, next)
        gesture.current = {
          pointer: event.pointerId,
          x: event.clientX,
          y: event.clientY,
          start,
          anchor,
          next,
        }
        event.currentTarget.setPointerCapture(event.pointerId)
      },
      onPointerMove(event: PointerEvent<HTMLElement>) {
        const drag = gesture.current
        if (drag?.pointer !== event.pointerId || target.current == null) return
        const delta: [number, number] = [event.clientX - drag.x, event.clientY - drag.y]
        drag.next = arrange(latest.current, drag.start, drag.anchor, delta, corner)
        show(target.current, drag.next)
      },
      onLostPointerCapture() {
        const next = gesture.current?.next
        gesture.current = null
        if (next != null) commit(next)
      },
      onKeyDown(event: KeyboardEvent<HTMLElement>) {
        const step = arrowSteps.get(event.key)
        if (step == null || target.current == null || launcher.current == null) return
        event.preventDefault()
        const start = target.current.getBoundingClientRect()
        land()
        commit(arrange(latest.current, start, anchorOf(launcher.current), step, corner))
      },
    }
  }

  return {
    open: saved.open,
    custom: saved.position != null || saved.size != null,
    setOpen: (open: boolean) => {
      update({ ...latest.current, open })
    },
    reset: () => {
      const element = target.current
      if (element == null) return
      const before = element.getBoundingClientRect()
      commit(initial)
      if (matchMedia('(prefers-reduced-motion: reduce)').matches) return
      const after = element.getBoundingClientRect()
      const offset = `translate(${px(before.left - after.left)}, ${px(before.top - after.top)})`
      const scale = `scale(${String(before.width / after.width)}, ${String(before.height / after.height)})`
      flight.current = element.animate(
        { transform: [`${offset} ${scale}`, 'none'], transformOrigin: ['0 0', '0 0'] },
        { duration: 180, easing: 'ease-out' },
      )
    },
    move: handle(null),
    resize: handle,
  }
}
