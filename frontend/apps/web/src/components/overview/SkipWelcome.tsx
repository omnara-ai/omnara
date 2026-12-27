import type { AssistantLaunch } from '@/components/agent-panel/assistant-launch-context'
import { Button } from '@/components/ui/button'

export function SkipWelcome({ welcome }: { welcome: AssistantLaunch['welcome'] }) {
  return (
    <div className="flex flex-col items-center gap-2">
      {welcome.failed && (
        <p role="alert" className="text-destructive text-sm">
          Couldn’t save your progress. Try again.
        </p>
      )}
      <Button
        variant="ghost"
        size="sm"
        className="text-muted-foreground"
        disabled={welcome.saving}
        onClick={welcome.dismiss}
      >
        Skip to dashboard
      </Button>
    </div>
  )
}
