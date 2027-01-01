import { useRouter } from '@tanstack/react-router'
import { type KeyboardEvent, type PointerEvent, useLayoutEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { z } from 'zod'

import { readSession, writeSession } from '@/lib/storage'

import { clamp, FloatingWindowMotion, px } from './floating-window-motion'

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
export interface SetupOrigin {
  bounds?: DOMRect
}
interface Anchor {
  right: number
  bottom: number
}
type Edges = 'n' | 'e' | 's' | 'w' | 'nw' | 'ne' | 'sw' | 'se'
const initial: Layout = { position: null, size: null }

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

function still() {
  return matchMedia('(prefers-reduced-motion: reduce)').matches
}

function near(a: number, b: number) {
  return Math.abs(a - b) < 1
}

function dragged(start: DOMRect, dx: number, dy: number, edges: Edges | null): Frame {
  const view = document.documentElement
  if (edges == null) {
    return {
      left: clamp(start.left + dx, inset, view.clientWidth - inset - start.width),
      top: clamp(start.top + dy, inset, view.clientHeight - inset - start.height),
      width: start.width,
      height: start.height,
    }
  }
  const west = edges.includes('w')
  const north = edges.includes('n')
  const width =
    west || edges.includes('e')
      ? clamp(
          start.width + (west ? -dx : dx),
          288,
          west ? start.right - inset : view.clientWidth - inset - start.left,
        )
      : start.width
  const height =
    north || edges.includes('s')
      ? clamp(
          start.height + (north ? -dy : dy),
          240,
          north ? start.bottom - inset : view.clientHeight - inset - start.top,
        )
      : start.height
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
  edges: Edges | null,
): Layout {
  const frame = dragged(start, dx, dy, edges)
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
  storageKey: string,
  home: 'orb' | 'bar' | 'unknown' | 'none',
  created: boolean,
) {
  const router = useRouter()
  const target = useRef<HTMLDialogElement>(null)
  const launcher = useRef<HTMLButtonElement>(null)
  const invoker = useRef<HTMLElement>(null)
  const returnFocus = useRef<HTMLElement>(null)
  const minimized = useRef(false)
  const activeSetupRef = useRef<SetupOrigin>(null)
  const openingFromSetup = useRef<SetupOrigin>(null)
  const overviewLauncher = useRef<HTMLFormElement>(null)
  const [saved, setSaved] = useState(() => load(storageKey))
  const [landing, setLanding] = useState(false)
  const latest = useRef(saved)
  const gesture = useRef<{
    pointer: number
    x: number
    y: number
    start: DOMRect
    anchor: Anchor
    next: Layout | null
  } | null>(null)
  const [motion] = useState(() => new FloatingWindowMotion())
  const previousHome = useRef(home)
  const hidden = home === 'unknown' || home === 'none'
  if (hidden && landing) setLanding(false)
  if (home === 'none' && saved.open) setSaved({ ...saved, open: false })
  const shown = (saved.open || landing) && !hidden

  useLayoutEffect(() => {
    if (latest.current === saved) return
    latest.current = saved
    writeSession(storageKey, JSON.stringify(saved))
  }, [saved, storageKey])

  const departure = useRef<DOMRect | null>(null)
  useLayoutEffect(
    () =>
      router.subscribe('onBeforeNavigate', ({ hrefChanged }) => {
        if (!hrefChanged) return
        activeSetupRef.current = null
        const origin = previousHome.current === 'bar' ? overviewLauncher.current : launcher.current
        departure.current =
          latest.current.open || motion.morphing ? null : (origin?.getBoundingClientRect() ?? null)
      }),
    [router, motion],
  )

  useLayoutEffect(() => {
    if (target.current != null) show(target.current, latest.current)
    return () => {
      motion.cancel()
    }
  }, [motion])

  useLayoutEffect(() => {
    const previous = previousHome.current
    if (previous === home) return
    previousHome.current = home
    if (hidden) {
      motion.cancel()
      return
    }
    if (previous !== 'orb' && previous !== 'bar') {
      const setup = activeSetupRef.current
      activeSetupRef.current = null
      if (setup && created && home === 'bar' && router.state.status === 'idle') {
        openingFromSetup.current = setup
        setSaved({ ...latest.current, open: true })
      }
      return
    }
    if (
      !saved.open &&
      !landing &&
      overviewLauncher.current != null &&
      launcher.current != null &&
      !still()
    ) {
      motion.morph(overviewLauncher.current, launcher.current, home === 'bar', {
        origin: departure.current,
      })
    }
  }, [home, hidden, landing, motion, saved.open, created, router])

  useLayoutEffect(() => {
    const setup = openingFromSetup.current
    const element = target.current
    openingFromSetup.current = null
    if (!shown || !setup || element == null) return
    element.focus()
    if (setup.bounds && !still()) motion.moveFrom(element, setup.bounds)
  }, [shown, motion])

  function gestureBounds(element: HTMLElement) {
    if (motion.morphing) motion.cancel()
    return element.getBoundingClientRect()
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
    setSaved({ ...latest.current, ...next })
  }

  function handle(edges: Edges | null) {
    return {
      onPointerDown(event: PointerEvent<HTMLElement>) {
        if (!event.isPrimary || event.button !== 0) return
        if (target.current == null || launcher.current == null) return
        event.preventDefault()
        const start = gestureBounds(target.current)
        const anchor = anchorOf(launcher.current)
        const next = motion.cancel() ? arrange(latest.current, start, anchor, [0, 0], edges) : null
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
        drag.next = arrange(latest.current, drag.start, drag.anchor, delta, edges)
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
        const start = gestureBounds(target.current)
        motion.cancel()
        commit(arrange(latest.current, start, anchorOf(launcher.current), step, edges))
      },
    }
  }

  function setOpen(open: boolean, done?: () => void) {
    if (open === latest.current.open) return
    minimized.current = false
    const element = target.current
    const anchor = home === 'bar' ? overviewLauncher.current : launcher.current
    const animate = element != null && anchor != null && !still()
    flushSync(() => {
      setLanding(!open && animate)
      setSaved({ ...latest.current, open })
    })
    if (!animate) {
      motion.cancel()
      done?.()
      return
    }
    motion.morph(element, anchor, open, {
      done: open
        ? undefined
        : () => {
            flushSync(() => {
              setLanding(false)
            })
            done?.()
          },
    })
  }

  function restoreFocus() {
    const focused = document.activeElement
    if (focused !== document.body && !target.current?.contains(focused)) return
    const returnTo = [
      invoker.current,
      overviewLauncher.current?.querySelector('textarea'),
      overviewLauncher.current?.querySelector<HTMLButtonElement>('button[type="button"]'),
      launcher.current,
    ].find((element) => element?.isConnected && element.closest('[inert], :disabled') == null)
    returnTo?.focus()
  }

  return {
    dialog: target,
    launcher,
    overviewLauncher,
    activeSetupRef,
    inline: hidden,
    promptVisible: home === 'bar' && !shown,
    orbVisible: home === 'orb' && !shown,
    open: saved.open && !hidden,
    shown,
    custom: saved.position != null || saved.size != null,
    openFrom: (from: HTMLElement | null) => {
      invoker.current = from
      setOpen(true)
      target.current?.focus()
    },
    close: () => {
      setOpen(false, restoreFocus)
    },
    minimize: () => {
      const active = document.activeElement
      const focused =
        active instanceof HTMLElement && target.current?.contains(active) ? active : null
      const typing =
        (focused instanceof HTMLTextAreaElement || focused instanceof HTMLInputElement) &&
        focused.value !== ''
      if (!latest.current.open || typing) return false
      returnFocus.current = focused
      setOpen(false)
      minimized.current = true
      return true
    },
    expand: () => {
      if (!minimized.current) return
      setOpen(true)
      if (document.activeElement === document.body) returnFocus.current?.focus()
    },
    reset: () => {
      const element = target.current
      if (element == null || (latest.current.position == null && latest.current.size == null))
        return
      const before = element.getBoundingClientRect()
      motion.cancel()
      commit(initial)
      if (!still()) motion.moveFrom(element, before)
    },
    move: handle(null),
    resize: handle,
  }
}
