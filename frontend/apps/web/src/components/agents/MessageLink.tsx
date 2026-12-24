import { useRouter } from '@tanstack/react-router'
import type { MouseEvent, ReactNode } from 'react'

import { isDashboardPage } from '@/lib/dashboard-page'

export function MessageLink({
  href,
  title,
  children,
}: {
  href?: string
  title?: string
  children?: ReactNode
}) {
  const router = useRouter({ warn: false })
  const page = isDashboardPage(router, href)

  if (href === 'streamdown:incomplete-link') return children
  function open(event: MouseEvent<HTMLAnchorElement>) {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) {
      return
    }
    event.preventDefault()
    if (href != null) router.history.push(href)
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
