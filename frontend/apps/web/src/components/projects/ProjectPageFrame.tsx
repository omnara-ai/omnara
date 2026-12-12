import type { ReactNode } from 'react'

import { type Crumb, PageBreadcrumb } from '@/components/layout/PageBreadcrumb'
import { ProjectNotFound } from '@/components/projects/ProjectNotFound'
import { FullPageSpinner } from '@/components/ui/spinner'
import { useProjectPage } from '@/lib/use-project-page'

export function ProjectPageFrame({
  crumbs,
  children,
}: {
  /** Breadcrumb trail, shown only on nested pages. */
  crumbs?: Crumb[]
  children: (context: ReturnType<typeof useProjectPage>) => ReactNode
}) {
  const context = useProjectPage()

  if (context.isPending) return <FullPageSpinner />

  if (!context.project) return <ProjectNotFound />

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-8">
      {crumbs && <PageBreadcrumb items={crumbs} />}
      {children(context)}
    </div>
  )
}
