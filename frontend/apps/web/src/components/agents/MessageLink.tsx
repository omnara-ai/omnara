import { useRouter } from '@tanstack/react-router'
import type { MouseEvent, ReactNode } from 'react'

import { isDashboardPage, type PageRouter } from '@/lib/dashboard-page'

export function MessageLink({
  href,
  title,
  children,
}: {
  href?: string
  title?: string
  children: ReactNode
}) {
  // SAFETY: without a RouterProvider (tests, embeds) the hook returns undefined at runtime,
  // which its declared type omits.
  const router = useRouter({ warn: false }) as PageRouter | undefined
  const page = isDashboardPage(router, href)

  if (href === 'streamdown:incomplete-link') return children
  function open(event: MouseEvent<HTMLAnchorElement>) {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) {
      return
    }
    event.preventDefault()
    if (href != null) router?.history.push(href)
  }
  return (
    <a
      href={href}
      title={title}
      className="text-link hover:text-link-hover underline underline-offset-2"
      target={page ? undefined : '_blank'}
      rel={page ? undefined : 'noreferrer'}
      onClick={page ? open : undefined}
    >
      {children}
    </a>
  )
}
