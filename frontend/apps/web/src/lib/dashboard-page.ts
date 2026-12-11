export interface PageRouter {
  getMatchedRoutes: (pathname: string) => readonly [unknown, unknown, unknown]
  history: { location: { href: string; pathname: string }; push: (href: string) => void }
  state: { isLoading: boolean }
}

const viewOnlyControls = new WeakSet<Element>()

export function isViewOnlyControl(element: Element) {
  return viewOnlyControls.has(element)
}

export function registerViewOnlyControl(element: HTMLElement | null) {
  if (element == null) return
  viewOnlyControls.add(element)
  return () => {
    viewOnlyControls.delete(element)
  }
}

export function isDashboardPage(router: PageRouter | undefined, href: string | undefined): boolean {
  if (router == null || !href?.startsWith('/') || href.startsWith('//')) return false
  const path = href.split(/[?#]/, 1)[0]
  return path != null && router.getMatchedRoutes(path)[2] != null
}
