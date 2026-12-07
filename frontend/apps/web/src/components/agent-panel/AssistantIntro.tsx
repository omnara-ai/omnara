import type { ReactNode } from 'react'

import { BrandMark } from '@/components/brand/OmnaraMark'
import { Spinner } from '@/components/ui/spinner'

export function AssistantIntro({ docked, children }: { docked: boolean; children: ReactNode }) {
  const Heading = docked ? 'h1' : 'h2'
  return (
    <div className="flex min-h-0 flex-col items-center gap-8 overflow-y-auto px-6 py-10 sm:px-10">
      <div className="flex flex-col items-center gap-5 text-center">
        <BrandMark className="size-11" />
        <div className="flex flex-col gap-2">
          <Heading className="type-title">Set up your assistant</Heading>
          <p className="text-muted-foreground text-sm text-balance">
            Get help building your first agent.
          </p>
        </div>
      </div>
      <div className="flex w-full flex-col gap-4 text-center">{children}</div>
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
