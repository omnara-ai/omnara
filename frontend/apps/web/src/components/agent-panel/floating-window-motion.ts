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
  panel: HTMLElement,
  launcher: HTMLElement,
  opening: boolean,
  start: DOMRect,
) {
  const frame = panel.getBoundingClientRect()
  const home = launcher.getBoundingClientRect()
  const timing = {
    duration,
    easing: 'ease-in-out',
    direction: opening ? 'reverse' : 'normal',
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
      panel,
      { transform: placed(start, frame), borderRadius: cornerRadius(panel, start) },
      { transform: placed(home, frame), borderRadius: cornerRadius(launcher, home) },
      1,
    ),
    surface(
      launcher,
      { transform: placed(fitInside(home, start), home) },
      { transform: 'none' },
      0,
    ),
  ]
  const content = panel.querySelector('[data-floating-content]')
  if (content) effects.push(content.animate({ opacity: [1, 0, 0] }, timing))
  return effects
}

export class FloatingWindowMotion {
  #effects: Animation[] = []

  get morphing() {
    return this.#effects.length > 1 && this.#effects[0]?.playState === 'running'
  }

  cancel() {
    const running = this.#effects[0]?.playState === 'running'
    for (const effect of this.#effects) {
      effect.onfinish = null
      void effect.finished.catch(() => undefined)
      effect.cancel()
    }
    this.#effects = []
    return running
  }

  morph(panel: HTMLElement, launcher: HTMLElement, opening: boolean, done?: () => void) {
    if (this.morphing) {
      for (const effect of this.#effects) effect.reverse()
    } else {
      const start = panel.getBoundingClientRect()
      this.cancel()
      this.#effects = morphAnimations(panel, launcher, opening, start)
    }
    const effects = this.#effects
    const [panelEffect] = effects
    if (panelEffect == null) return
    panelEffect.onfinish = () => {
      done?.()
      if (this.#effects === effects) this.cancel()
    }
  }

  reset(panel: HTMLElement, before: DOMRect) {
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
