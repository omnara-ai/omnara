import { ApiError } from '@omnara/sdk'
import { useQueryErrorResetBoundary } from '@tanstack/react-query'
import type { ErrorComponentProps } from '@tanstack/react-router'
import { use } from 'react'

import { ProjectInOtherOrg } from '@/components/projects/ProjectNotFound'
import { Button } from '@/components/ui/button'
import { ActiveOrgContext } from '@/lib/active-org-context'

export function RootError({ error, reset }: ErrorComponentProps) {
  const activeOrgContext = use(ActiveOrgContext)
  const { reset: resetQueryErrors } = useQueryErrorResetBoundary()
  const message =
    error instanceof ApiError
      ? `${error.status}: ${error.message}`
      : error instanceof Error
        ? error.message
        : 'Something went wrong.'

  const page = (
    <div className="flex h-full flex-col items-center justify-center gap-4 p-6 text-center">
      <div>
        <h1 className="type-card-title">Something went wrong</h1>
        <p className="text-muted-foreground mt-1 max-w-md text-sm">{message}</p>
      </div>
      <Button
        variant="outline"
        onClick={() => {
          window.location.reload()
        }}
      >
        Reload
      </Button>
    </div>
  )

  if (!activeOrgContext || !(error instanceof ApiError) || error.status !== 404) return page

  return (
    <ProjectInOtherOrg
      onSwitch={() => {
        resetQueryErrors()
        reset()
      }}
    >
      {page}
    </ProjectInOtherOrg>
  )
}
