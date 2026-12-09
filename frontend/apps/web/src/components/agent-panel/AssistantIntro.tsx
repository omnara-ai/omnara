import type { ReactNode, Ref } from 'react'

import { Spinner } from '@/components/ui/spinner'

export function AssistantIntro({
  title = 'Set up your assistant',
  ref,
  children,
}: {
  title?: string
  ref?: Ref<HTMLHeadingElement>
  children: ReactNode
}) {
  return (
    <div className="flex min-h-0 flex-col gap-5 overflow-y-auto p-4 sm:p-5">
      <div className="flex flex-col items-center gap-1 text-center">
        <h2 ref={ref} tabIndex={-1} className="type-card-title outline-none">
          {title}
        </h2>
        <p className="text-muted-foreground text-sm text-balance">Get help building your agents.</p>
      </div>
      <div className="mx-auto flex min-h-0 w-full max-w-lg flex-col gap-4 [&>button]:self-center [&>p]:text-center">
        {children}
      </div>
    </div>
  )
}

export function AssistantStatus({ children }: { children: string }) {
  return (
    <p role="status" className="text-muted-foreground min-h-10 content-center text-sm">
      <Spinner className="mr-2 size-4 align-text-bottom" />
      {children}
    </p>
  )
}
