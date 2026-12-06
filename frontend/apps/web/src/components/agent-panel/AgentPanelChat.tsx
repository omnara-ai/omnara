import {
  useAgentChat,
  useAgentConfig,
  useAgentInteractions,
  useAgentQuery,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import type { AgentPanelSelection } from '@omnara/sdk'
import { type RefObject, useContext, useLayoutEffect, useRef } from 'react'

import { AgentComposer } from '@/components/agents/AgentComposer'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentInputQueue } from '@/components/agents/AgentInputQueue'
import { AgentInteractions } from '@/components/agents/AgentInteractions'
import { cancelAgentChatTurn } from '@/components/agents/cancel-agent-chat-turn'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'

import { localTurnInput } from '../dashboard-actions/page-actions'
import { useAssistantPage, usePageActions } from '../dashboard-actions/usePageActions'
import { AssistantContext } from './assistant-context'
import { AssistantWelcome } from './AssistantWelcome'

export function AgentPanelChat({
  selection,
  getContext,
  archived: panelArchived,
  cancelLocalTurnRef,
}: {
  selection: AgentPanelSelection
  getContext: (snapshot: () => string) => string
  cancelLocalTurnRef: RefObject<(() => void) | null>
  archived: boolean
}) {
  const { org_id: orgID, project_id: projectID } = selection.scope
  const agentID = selection.agent_id
  const scope = { orgID, projectID, agentID }
  const sender = useRef<((text: string) => Promise<void>) | null>(null)
  const page = useAssistantPage(getContext)
  const chat = useAgentChat(scope, { source: 'web', getContext: page.context })
  const agentQuery = useAgentQuery(orgID, projectID, agentID)
  const config = useAgentConfig(orgID, projectID, agentQuery.data?.agent.current_config_id)
  const interactions = useAgentInteractions(orgID, projectID, agentID)
  const cancel = useCancelAgent(orgID, projectID, agentID)
  const { data: me } = useMe()
  const currentActorId = useCurrentActorId(orgID, projectID, me.user.id)
  const archived = panelArchived || agentQuery.data?.agent.state === 'archived'
  const canOperate =
    selection.can_operate && !archived && agentQuery.isSuccess && agentQuery.data.managed
  const surface = useContext(AssistantContext)
  usePageActions(scope, chat, currentActorId, page, canOperate, surface)
  useLayoutEffect(() => {
    cancelLocalTurnRef.current = () => {
      if (!canOperate) return
      const input =
        chat.pendingConversationInput() ??
        (chat.isWorking
          ? localTurnInput(
              chat.events,
              { actorID: currentActorId, sent: chat.sentInput },
              chat.hasOlderMessages,
            )
          : undefined)
      if (input != null) {
        void Promise.resolve(input).then((id) => {
          if (id != null) cancel.mutate({ if_replying_to_input_id: id })
        })
      }
    }
    return () => {
      cancelLocalTurnRef.current = null
    }
  }, [canOperate, chat, currentActorId, cancel, cancelLocalTurnRef])
  const canSendNow =
    canOperate &&
    interactions.data != null &&
    !interactions.data.data.some((interaction) => interaction.agent_id === agentID)
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <MessageScrollerProvider autoScroll>
        {agentQuery.error != null && (
          <p role="alert" className="text-destructive p-3 text-sm">
            This agent could not be loaded. Check your access or choose another agent.
          </p>
        )}
        <div className="min-h-0 flex-1">
          <AgentConversation
            chat={chat}
            currentActorId={currentActorId}
            {...scope}
            intro={
              <AssistantWelcome
                canAsk={canOperate && chat.historyStatus === 'success'}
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
                onAskable={(next) => {
                  sender.current = next
                }}
              />
            </>
          )}
        </div>
      </MessageScrollerProvider>
    </div>
  )
}
