import {
  useAgentChat,
  useAgentConfig,
  useAgentInteractions,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import type { MemberAssistant } from '@omnara/sdk'
import { type Ref, type RefObject, useImperativeHandle, useRef, useState } from 'react'

import { AgentComposer, type Ask } from '@/components/agents/AgentComposer'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentInputQueue } from '@/components/agents/AgentInputQueue'
import { AgentInteractions } from '@/components/agents/AgentInteractions'
import { cancelAgentChatTurn } from '@/components/agents/cancel-agent-chat-turn'
import { webChatContext } from '@/components/agents/chat-context'
import { Button } from '@/components/ui/button'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'

import type { PagePointer as Pointer } from '../dashboard-actions/page-actions'
import { PagePointer } from '../dashboard-actions/PagePointer'
import { useAssistantPage, usePageActions } from '../dashboard-actions/usePageActions'
import { useAssistantDrafts } from './assistant-drafts'
import { AssistantWelcome } from './AssistantWelcome'
import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelChat({
  onAsk,
  onSent,
  open,
  orgID,
  assistant,
  details,
  getContext,
  onCloseRef,
  composerRef,
}: {
  onAsk: (ask: { send: Ask } | null) => void
  onSent: () => void
  open: boolean
  orgID: string
  assistant: MemberAssistant
  details: ReturnType<typeof useAssistantDetails>
  getContext: (snapshot: () => string) => string
  onCloseRef: RefObject<(() => void) | null>
  composerRef: Ref<HTMLTextAreaElement>
}) {
  const { project_id: projectID, agent_id: agentID } = assistant
  const scope = { orgID, projectID, agentID }
  const sender = useRef<Ask | null>(null)
  const { chat: draft, retry } = useAssistantDrafts()
  const composerBusy = draft[0].operation != null
  const [pointer, setPointer] = useState<Pointer | null>(null)
  const page = useAssistantPage(getContext)
  const chat = useAgentChat(scope, {
    retry,
    getContext: (key) => webChatContext(details.agent?.agent, page.context(key)),
  })
  const config = useAgentConfig(orgID, projectID, details.agent?.agent.current_config_id)
  const interactions = useAgentInteractions(orgID, projectID, agentID)
  const cancel = useCancelAgent(orgID, projectID, agentID)
  const { data: me } = useMe()
  const currentActorId = useCurrentActorId(orgID, projectID, me.user.id)
  const archived = details.access === 'archived'
  const managed = details.agent?.managed === true
  const hasOperateAccess = details.access === 'operate'
  const canOperate = hasOperateAccess && !details.failed
  const canAsk = canOperate && chat.historyStatus === 'success'
  useImperativeHandle(
    canAsk && !composerBusy ? onAsk : null,
    () => ({ send: (text, clearSource) => sender.current?.(text, clearSource) ?? false }),
    [],
  )
  usePageActions(scope, chat, currentActorId, page, open && canOperate, setPointer)
  useImperativeHandle(
    onCloseRef,
    () => () => {
      setPointer(null)
      page.inputs.clear()
      if (!hasOperateAccess) return
      void chat.localTurnInputKey().then((key) => {
        if (key != null) cancel.mutate({ for_input_idempotency_key: key })
      })
    },
    [hasOperateAccess, chat, cancel, page.inputs],
  )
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
                  sender.current?.(text)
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
                draftState={draft}
                model={config.data?.model}
                cancelPending={cancel.isPending}
                cancelError={cancel.error}
                onCancel={() => cancelAgentChatTurn(chat, () => cancel.mutateAsync())}
                canOperate={hasOperateAccess}
                disabled={details.failed}
                hidden={false}
                variant="panel"
                askRef={sender}
                textareaRef={canAsk ? composerRef : null}
                onSent={onSent}
              />
            </>
          )}
        </div>
      </MessageScrollerProvider>
      <PagePointer
        pointer={pointer}
        onDismiss={() => {
          setPointer(null)
        }}
      />
    </div>
  )
}
