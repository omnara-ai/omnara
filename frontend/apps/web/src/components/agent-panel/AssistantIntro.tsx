import type { ReactNode } from 'react'

import { BrandMark } from '@/components/brand/OmnaraMark'
import { Spinner } from '@/components/ui/spinner'

export function AssistantIntro({ children }: { children: ReactNode }) {
  return (
    <div className="flex min-h-0 flex-col gap-5 overflow-y-auto p-4 sm:p-5">
      <div className="flex items-center gap-3">
        <BrandMark className="size-9 shrink-0" />
        <div className="flex flex-col gap-1">
          <h2 className="type-card-title">Set up your assistant</h2>
          <p className="text-muted-foreground text-sm text-balance">
            Get help building your agents.
          </p>
        </div>
      </div>
      <div className="flex flex-col gap-4">{children}</div>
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
