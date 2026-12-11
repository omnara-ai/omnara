import { CreateAgentForm } from '@/components/agents/CreateAgentForm'
import { ProjectNotFound } from '@/components/projects/ProjectNotFound'
import { FullPageSpinner } from '@/components/ui/spinner'
import { useProjectPage } from '@/lib/use-project-page'

export function CreateAgentPage() {
  const { project, isPending } = useProjectPage()

  if (isPending) return <FullPageSpinner />

  if (!project) return <ProjectNotFound />

  if (!project.access.can_manage) {
    return (
      <div className="mx-auto flex w-full max-w-5xl flex-col gap-2">
        <h1 className="type-title">Not allowed</h1>
        <p className="text-muted-foreground text-sm">
          You don’t have permission to create agents in this project.
        </p>
      </div>
    )
  }

  return <CreateAgentForm />
}
