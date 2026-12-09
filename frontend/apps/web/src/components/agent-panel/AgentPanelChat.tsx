import {
  useAgentChat,
  useAgentConfig,
  useAgentInteractions,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import type { MemberAssistant } from '@omnara/sdk'
import { type RefObject, useEffect, useLayoutEffect, useRef, useState } from 'react'

import { AgentComposer } from '@/components/agents/AgentComposer'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentInputQueue } from '@/components/agents/AgentInputQueue'
import { AgentInteractions } from '@/components/agents/AgentInteractions'
import { cancelAgentChatTurn } from '@/components/agents/cancel-agent-chat-turn'
import { Button } from '@/components/ui/button'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'

import type { PagePointer } from '../dashboard-actions/page-actions'
import { useAssistantPage, usePageActions } from '../dashboard-actions/usePageActions'
import { AssistantWelcome } from './AssistantWelcome'
import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelChat({
  takeMessage,
  open,
  orgID,
  assistant,
  details,
  getContext,
  onPoint,
  cancelLocalTurnRef,
}: {
  takeMessage: (agentID: string) => string | undefined
  open: boolean
  orgID: string
  assistant: MemberAssistant
  details: ReturnType<typeof useAssistantDetails>
  getContext: (snapshot: () => string) => string
  onPoint: (pointer: PagePointer) => void
  cancelLocalTurnRef: RefObject<(() => void) | null>
}) {
  const { project_id: projectID, agent_id: agentID } = assistant
  const scope = { orgID, projectID, agentID }
  const sender = useRef<((text: string) => Promise<void>) | null>(null)
  const [composerBusy, setComposerBusy] = useState(false)
  const page = useAssistantPage(getContext)
  const chat = useAgentChat(scope, { source: 'web', getContext: page.context })
  const config = useAgentConfig(orgID, projectID, details.agent?.agent.current_config_id)
  const interactions = useAgentInteractions(orgID, projectID, agentID)
  const cancel = useCancelAgent(orgID, projectID, agentID)
  const { data: me } = useMe()
  const currentActorId = useCurrentActorId(orgID, projectID, me.user.id)
  const archived = details.agent?.agent.state === 'archived'
  const managed = details.agent?.managed === true
  const hasOperateAccess = details.project?.access.can_operate === true && !archived && managed
  const canOperate = hasOperateAccess && !details.failed
  const canAsk = canOperate && chat.historyStatus === 'success'
  useEffect(() => {
    if (!open || !canAsk || composerBusy || sender.current == null) return
    const message = takeMessage(agentID)
    if (message !== undefined) void sender.current(message)
  }, [open, canAsk, composerBusy, takeMessage, agentID])
  usePageActions(scope, chat, currentActorId, page, open && canOperate, onPoint)
  useLayoutEffect(() => {
    cancelLocalTurnRef.current = () => {
      if (!hasOperateAccess) return
      void chat.localTurnInputKey().then((key) => {
        if (key != null) cancel.mutate({ for_input_idempotency_key: key })
      })
    }
    return () => {
      cancelLocalTurnRef.current = null
    }
  }, [hasOperateAccess, chat, cancel, cancelLocalTurnRef])
  const canSendNow =
    canOperate &&
    interactions.data != null &&
    !interactions.data.data.some((interaction) => interaction.agent_id === agentID)
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <MessageScrollerProvider autoScroll>
        {details.failed && (
          <div className="flex items-center gap-2 p-3">
            <p role="alert" className="text-destructive flex-1 text-sm">
              Could not refresh your assistant.
            </p>
            <Button size="sm" variant="outline" onClick={details.retry}>
              Try again
            </Button>
          </div>
        )}
        <div className="min-h-0 flex-1">
          <AgentConversation
            managedAssistant={managed}
            chat={chat}
            currentActorId={currentActorId}
            {...scope}
            intro={
              <AssistantWelcome
                canAsk={canAsk}
                disabled={composerBusy}
                ask={(text) => {
                  void sender.current?.(text)
                }}
              />
            }
          />
        </div>
        <div className="max-h-[45%] shrink-0 space-y-2 overflow-y-auto p-3">
          {!archived && <AgentInteractions {...scope} canOperate={canOperate} />}
          {archived ? (
            <p className="text-muted-foreground text-sm">
              This agent is archived. Choose another agent to send messages.
            </p>
          ) : (
            <>
              <AgentInputQueue
                backlog={chat.inputBacklog}
                canOperate={canOperate}
                canSendNow={canSendNow}
              />
              <AgentComposer
                chat={chat}
                model={config.data?.model}
                cancelPending={cancel.isPending}
                cancelError={cancel.error}
                onCancel={() => cancelAgentChatTurn(chat, () => cancel.mutateAsync())}
                canOperate={hasOperateAccess}
                disabled={details.failed}
                hidden={false}
                variant="panel"
                askRef={sender}
                onBusyChange={setComposerBusy}
              />
            </>
          )}
        </div>
      </MessageScrollerProvider>
    </div>
  )
}
