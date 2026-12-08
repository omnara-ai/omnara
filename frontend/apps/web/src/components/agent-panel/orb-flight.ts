interface Box {
  left: number
  top: number
  width: number
  height: number
}

const duration = 180

function px(value: number) {
  return `${String(value)}px`
}

function placed(box: Box, layout: Box) {
  const offset = `translate(${String(box.left - layout.left)}px, ${String(box.top - layout.top)}px)`
  return `${offset} scale(${String(box.width / layout.width)}, ${String(box.height / layout.height)})`
}

function middle(box: Box) {
  return [box.left + box.width / 2, box.top + box.height / 2] as const
}

function orbAnimations(panel: HTMLElement, orb: HTMLElement, opening: boolean, start: DOMRect) {
  const frame = panel.getBoundingClientRect()
  const home = orb.getBoundingClientRect()
  const [fromX, fromY] = middle(start)
  const [toX, toY] = middle(home)
  const { borderRadius, backgroundColor } = getComputedStyle(panel)
  const timing = {
    duration,
    easing: 'ease-in-out',
    direction: opening ? 'reverse' : 'normal',
  } as const
  const panelEffect = panel.animate(
    [
      { transform: placed(start, frame), transformOrigin: '0 0', borderRadius, backgroundColor },
      { backgroundColor, offset: 0.78 },
      {
        transform: placed(home, frame),
        transformOrigin: '0 0',
        borderRadius: '50%',
        backgroundColor: getComputedStyle(orb).backgroundColor,
      },
    ],
    timing,
  )
  const orbEffect = orb.animate(
    {
      transform: [`translate(${String(fromX - toX)}px, ${String(fromY - toY)}px)`, 'none'],
      opacity: [0, 0, 1],
      visibility: ['visible', 'visible'],
      backgroundColor: ['transparent', 'transparent'],
      boxShadow: ['none', 'none'],
    },
    timing,
  )
  const content = panel.querySelector('[data-floating-content]')
  const fade = content?.animate({ opacity: [1, 0, 0] }, timing)
  return fade == null ? [panelEffect, orbEffect] : [panelEffect, orbEffect, fade]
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
      if (effect.playState === 'running') {
        void effect.finished.catch(() => undefined)
        effect.cancel()
      }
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
      this.#effects = orbAnimations(panel, launcher, opening, start)
    }
    const [panelEffect] = this.#effects
    if (panelEffect != null) panelEffect.onfinish = done ?? null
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
