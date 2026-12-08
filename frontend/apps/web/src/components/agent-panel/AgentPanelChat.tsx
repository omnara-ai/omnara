import {
  useAgentChat,
  useAgentConfig,
  useAgentInteractions,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import type { MemberAssistant } from '@omnara/sdk'
import { type RefObject, useContext, useLayoutEffect, useRef, useState } from 'react'

import { AgentComposer } from '@/components/agents/AgentComposer'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentInputQueue } from '@/components/agents/AgentInputQueue'
import { AgentInteractions } from '@/components/agents/AgentInteractions'
import { cancelAgentChatTurn } from '@/components/agents/cancel-agent-chat-turn'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'

import { useAssistantPage, usePageActions } from '../dashboard-actions/usePageActions'
import { AssistantContext } from './assistant-context'
import { AssistantWelcome } from './AssistantWelcome'
import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelChat({
  orgID,
  assistant,
  details,
  getContext,
  cancelLocalTurnRef,
}: {
  orgID: string
  assistant: MemberAssistant
  details: ReturnType<typeof useAssistantDetails>
  getContext: (snapshot: () => string) => string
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
  const canCancelLocalTurn = details.project?.access.can_operate === true && !archived && managed
  const canOperate = canCancelLocalTurn && details.error == null
  const surface = useContext(AssistantContext)
  usePageActions(scope, chat, currentActorId, page, canOperate, surface)
  useLayoutEffect(() => {
    cancelLocalTurnRef.current = () => {
      if (!canCancelLocalTurn) return
      void chat.localTurnInputKey().then((key) => {
        if (key != null) cancel.mutate({ for_input_idempotency_key: key })
      })
    }
    return () => {
      cancelLocalTurnRef.current = null
    }
  }, [canCancelLocalTurn, chat, cancel, cancelLocalTurnRef])
  const canSendNow =
    canOperate &&
    interactions.data != null &&
    !interactions.data.data.some((interaction) => interaction.agent_id === agentID)
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <MessageScrollerProvider autoScroll>
        {details.error != null && (
          <p role="alert" className="text-destructive p-3 text-sm">
            This agent could not be loaded. Check your access or choose another agent.
          </p>
        )}
        <div className="min-h-0 flex-1">
          <AgentConversation
            managedAssistant={managed}
            chat={chat}
            currentActorId={currentActorId}
            {...scope}
            intro={
              <AssistantWelcome
                canAsk={canOperate && chat.historyStatus === 'success'}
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
                canOperate={canOperate}
                hidden={false}
                fileDropScope="composer"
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
