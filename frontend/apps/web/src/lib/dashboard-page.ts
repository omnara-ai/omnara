import type { AnyRoute, Router } from '@tanstack/react-router'

export type PageRouter = Pick<Router<AnyRoute>, 'getMatchedRoutes' | 'history' | 'state'>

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
