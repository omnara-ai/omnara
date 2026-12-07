import {
  Link,
  type LinkComponentProps,
  type RegisteredRouter,
  type ToPathOption,
} from '@tanstack/react-router'
import type { ReactElement } from 'react'

import { registerViewOnlyControl } from '@/lib/dashboard-page'

type NavigationLinkProps<TTo extends string | undefined = '.'> = Pick<
  LinkComponentProps<'a', RegisteredRouter, string, TTo>,
  'params' | 'search' | 'replace' | 'className' | 'children' | 'aria-label'
> & { to: ToPathOption<RegisteredRouter, string, TTo> }

export function NavigationLink<const TTo extends string | undefined>(
  props: NavigationLinkProps<TTo>,
): ReactElement
export function NavigationLink({
  to,
  params,
  search,
  replace,
  className,
  children,
  'aria-label': label,
}: NavigationLinkProps) {
  return (
    <Link
      ref={registerViewOnlyControl}
      to={to}
      params={params}
      search={search}
      replace={replace}
      className={className}
      aria-label={label}
    >
      {children}
    </Link>
  )
}
