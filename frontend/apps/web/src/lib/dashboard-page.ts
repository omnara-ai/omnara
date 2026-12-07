export interface PageRouter {
  getMatchedRoutes: (pathname: string) => readonly [unknown, unknown, unknown]
  history: { location: { href: string; pathname: string }; push: (href: string) => void }
  state: { isLoading: boolean }
}

const navigationLinks = new WeakSet<Element>()

export function isNavigationLink(element: Element) {
  return navigationLinks.has(element)
}

export function registerNavigationLink(element: HTMLAnchorElement) {
  navigationLinks.add(element)
  return () => {
    navigationLinks.delete(element)
  }
}

export function dashboardPath(href: string | undefined): string | undefined {
  if (href == null || !href.startsWith('/') || href.startsWith('//')) return undefined
  return href.split(/[?#]/, 1)[0]
}

export function isDashboardPage(router: PageRouter | undefined, href: string | undefined): boolean {
  const path = dashboardPath(href)
  return router != null && path != null && router.getMatchedRoutes(path)[2] != null
}
