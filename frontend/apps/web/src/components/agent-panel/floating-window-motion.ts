const duration = 180
const handoff = 0.5

export function px(value: number) {
  return `${String(value)}px`
}

function placed(box: DOMRect, layout: DOMRect) {
  const offset = `translate(${String(box.left - layout.left)}px, ${String(box.top - layout.top)}px)`
  return `${offset} scale(${String(box.width / layout.width)}, ${String(box.height / layout.height)})`
}

export function clamp(value: number, min: number, max: number) {
  return Math.min(Math.max(value, min), max)
}

function between(from: DOMRect, to: DOMRect, progress: number) {
  return new DOMRect(
    from.x + (to.x - from.x) * progress,
    from.y + (to.y - from.y) * progress,
    from.width + (to.width - from.width) * progress,
    from.height + (to.height - from.height) * progress,
  )
}

function fitInside(box: DOMRect, container: DOMRect) {
  const scale = Math.min(container.width / box.width, container.height / box.height)
  const width = box.width * scale
  const height = box.height * scale
  return new DOMRect(
    clamp(box.x + (box.width - width) / 2, container.left, container.right - width),
    clamp(box.y + (box.height - height) / 2, container.top, container.bottom - height),
    width,
    height,
  )
}

function cornerRadius(element: HTMLElement, box: DOMRect) {
  const radius = getComputedStyle(element).borderTopLeftRadius
  if (radius.endsWith('%')) return radius
  const pixels = Math.min(parseFloat(radius), box.width / 2, box.height / 2)
  return `${String((100 * pixels) / box.width)}% / ${String((100 * pixels) / box.height)}%`
}

function morphAnimations(
  expanded: HTMLElement,
  collapsed: HTMLElement,
  expanding: boolean,
  start: DOMRect,
  home: DOMRect,
) {
  const timing = {
    duration,
    easing: 'ease-in-out',
    direction: expanding ? 'reverse' : 'normal',
    fill: 'both',
  } as const
  const meet = between(fitInside(home, start), home, handoff)
  const common = { transformOrigin: '0 0', visibility: 'visible' }
  const from = { ...common, borderRadius: cornerRadius(expanded, start) }
  const to = { ...common, borderRadius: cornerRadius(collapsed, home) }
  function surface(element: HTMLElement, fromOpacity: 0 | 1) {
    const frame = element.getBoundingClientRect()
    return element.animate(
      [
        { ...from, transform: placed(start, frame), opacity: fromOpacity },
        { transform: placed(meet, frame), offset: handoff },
        { opacity: fromOpacity, offset: handoff, easing: 'ease-in' },
        { ...to, transform: placed(home, frame), opacity: 1 - fromOpacity },
      ],
      timing,
    )
  }
  const effects = [surface(expanded, 1), surface(collapsed, 0)]
  const content = expanded.querySelector('[data-floating-content]')
  if (content) {
    effects.push(content.animate({ opacity: [1, 0, 0], offset: [0, handoff, 1] }, timing))
  }
  return effects
}

export class FloatingWindowMotion {
  #effects: Animation[] = []
  #surfaces?: { expanded: HTMLElement; collapsed: HTMLElement }

  get morphing() {
    return this.#surfaces != null && this.#effects[0]?.playState === 'running'
  }

  cancel() {
    const running = this.#effects[0]?.playState === 'running'
    for (const effect of this.#effects) {
      effect.onfinish = null
      void effect.finished.catch(() => undefined)
      effect.cancel()
    }
    this.#effects = []
    this.#surfaces = undefined
    return running
  }

  morph(
    expanded: HTMLElement,
    collapsed: HTMLElement,
    expanding: boolean,
    { origin, done }: { origin?: DOMRect | null; done?: () => void } = {},
  ) {
    if (
      this.morphing &&
      this.#surfaces?.expanded === expanded &&
      this.#surfaces.collapsed === collapsed
    ) {
      for (const effect of this.#effects) effect.reverse()
    } else {
      const start = (expanding ? null : origin) ?? expanded.getBoundingClientRect()
      const home = (expanding ? origin : null) ?? collapsed.getBoundingClientRect()
      this.cancel()
      this.#surfaces = { expanded, collapsed }
      this.#effects = morphAnimations(expanded, collapsed, expanding, start, home)
    }
    const effects = this.#effects
    const [effect] = effects
    if (effect == null) return
    effect.onfinish = () => {
      done?.()
      if (this.#effects === effects) this.cancel()
    }
  }

  moveFrom(panel: HTMLElement, before: DOMRect) {
    const frames = [before, panel.getBoundingClientRect()].map((box) => ({
      position: 'fixed',
      left: px(box.left),
      top: px(box.top),
      width: px(box.width),
      height: px(box.height),
      maxWidth: 'none',
      maxHeight: 'none',
    }))
    this.#effects = [panel.animate(frames, { duration, easing: 'ease-out' })]
  }
}
