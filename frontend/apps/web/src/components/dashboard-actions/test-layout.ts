import { onTestFinished, vi } from 'vitest'

export function giveElementsALayout() {
  let measured: Element | null = null
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  vi.spyOn(document, 'elementFromPoint').mockImplementation(() => measured)
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      constructor(private readonly notify: (entries: { intersectionRect: DOMRect }[]) => void) {}
      observe(element: Element) {
        measured = element
        this.notify([{ intersectionRect: element.getBoundingClientRect() }])
      }
      disconnect = vi.fn()
    },
  )
  onTestFinished(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })
}
