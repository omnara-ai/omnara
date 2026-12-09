const duration = 180
const crossfade = 0.75

function px(value: number) {
  return `${String(value)}px`
}

function placed(box: DOMRect, layout: DOMRect) {
  const offset = `translate(${String(box.left - layout.left)}px, ${String(box.top - layout.top)}px)`
  return `${offset} scale(${String(box.width / layout.width)}, ${String(box.height / layout.height)})`
}

function fitInside(box: DOMRect, container: DOMRect) {
  const scale = Math.min(container.width / box.width, container.height / box.height)
  const width = box.width * scale
  const height = box.height * scale
  return new DOMRect(
    container.left + (container.width - width) / 2,
    container.top + (container.height - height) / 2,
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
  const frame = expanded.getBoundingClientRect()
  const collapsedFrame = collapsed.getBoundingClientRect()
  const timing = {
    duration,
    easing: 'ease-in-out',
    direction: expanding ? 'reverse' : 'normal',
    fill: 'both',
  } as const
  function surface(element: HTMLElement, from: Keyframe, to: Keyframe, fromOpacity: 0 | 1) {
    const common = { transformOrigin: '0 0', visibility: 'visible' }
    return element.animate(
      [
        { ...common, ...from, opacity: fromOpacity },
        { opacity: fromOpacity, offset: crossfade },
        { ...common, ...to, opacity: 1 - fromOpacity },
      ],
      timing,
    )
  }
  const effects = [
    surface(
      expanded,
      { transform: placed(start, frame), borderRadius: cornerRadius(expanded, start) },
      { transform: placed(home, frame), borderRadius: cornerRadius(collapsed, home) },
      1,
    ),
    surface(
      collapsed,
      { transform: placed(fitInside(collapsedFrame, start), collapsedFrame) },
      { transform: placed(home, collapsedFrame) },
      0,
    ),
  ]
  const content = expanded.querySelector('[data-floating-content]')
  if (content) effects.push(content.animate({ opacity: [1, 0, 0] }, timing))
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
