import { type AgentChatScope, useAgentInteractions, type useCancelAgent } from '@omnara/react'
import type { ComponentProps } from 'react'

import { cn } from '@/lib/utils'

import { AgentComposer } from './AgentComposer'
import { AgentInputQueue } from './AgentInputQueue'
import { AgentInteractions } from './AgentInteractions'
import { cancelAgentChatTurn } from './cancel-agent-chat-turn'

type DockProps = Omit<
  ComponentProps<typeof AgentComposer>,
  'onCancel' | 'cancelPending' | 'cancelError'
> & {
  scope: AgentChatScope
  cancel: ReturnType<typeof useCancelAgent>
  showRequests?: boolean
}

export function AgentDock({ archived, ...props }: DockProps & { archived: boolean }) {
  if (!archived) return <AgentControls {...props} />
  if (props.hidden) return null
  return props.variant === 'panel' ? (
    <p className="text-muted-foreground text-sm">
      This agent is archived. Choose another agent to send messages.
    </p>
  ) : (
    <div className="bg-muted/30 rounded-xl border px-4 py-3 text-center">
      <p className="text-sm font-medium">This agent is archived</p>
      <p className="text-muted-foreground mt-1 text-xs">
        You can view its conversation, but it can no longer receive messages.
      </p>
    </div>
  )
}

function AgentControls({ scope, cancel, showRequests = true, ...composer }: DockProps) {
  const { orgID, projectID, agentID } = scope
  const requests = useAgentInteractions(orgID, projectID, agentID)
  const canOperate = composer.canOperate && !composer.disabled
  const canSendNow =
    canOperate &&
    requests.data != null &&
    !requests.data.data.some((interaction) => interaction.agent_id === agentID)
  return (
    <>
      {showRequests && <AgentInteractions scope={scope} query={requests} canOperate={canOperate} />}
      <div
        className={cn(
          'min-w-0',
          composer.hidden && 'hidden',
          composer.variant === 'panel' && 'space-y-2',
        )}
      >
        <AgentInputQueue
          backlog={composer.chat.inputBacklog}
          canOperate={canOperate}
          canSendNow={canSendNow}
        />
        <AgentComposer
          {...composer}
          cancelPending={cancel.isPending}
          cancelError={cancel.error}
          onCancel={() => cancelAgentChatTurn(composer.chat, () => cancel.mutateAsync(undefined))}
        />
      </div>
    </>
  )
}
