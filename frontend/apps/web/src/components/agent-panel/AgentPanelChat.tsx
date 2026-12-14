import {
  useAgentChat,
  useAgentConfig,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import type { MemberAssistant } from '@omnara/sdk'
import { useParams, useRouterState } from '@tanstack/react-router'
import { type Ref, type RefObject, useImperativeHandle, useRef, useState } from 'react'

import type { Ask } from '@/components/agents/AgentComposer'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentDock } from '@/components/agents/AgentDock'
import { webChatContext } from '@/components/agents/chat-context'
import { Button } from '@/components/ui/button'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'
import { useActiveOrg } from '@/lib/use-active-org'

import type { PagePointer as Pointer } from '../dashboard-actions/page-actions'
import { dashboardPageContext } from '../dashboard-actions/page-context'
import { PagePointer } from '../dashboard-actions/PagePointer'
import { useAssistantPage, usePageActions } from '../dashboard-actions/usePageActions'
import { useAssistantDrafts } from './assistant-drafts'
import { AssistantWelcome } from './AssistantWelcome'
import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelChat({
  onAsk,
  onSent,
  open,
  assistantOrgID,
  assistant,
  details,
  onCloseRef,
  composerRef,
}: {
  onAsk: (ask: { send: Ask } | null) => void
  onSent: () => void
  open: boolean
  assistantOrgID: string
  assistant: MemberAssistant
  details: ReturnType<typeof useAssistantDetails>
  onCloseRef: RefObject<(() => void) | null>
  composerRef: Ref<HTMLTextAreaElement>
}) {
  const { project_id: projectID, agent_id: agentID } = assistant
  const { activeOrg } = useActiveOrg()
  const orgID = activeOrg.id
  const scope = { orgID, projectID, agentID }
  const sender = useRef<Ask | null>(null)
  const { chat: draft, retry } = useAssistantDrafts()
  const composerBusy = draft[0].operation != null
  const [pointer, setPointer] = useState<Pointer | null>(null)
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  const params = useParams({ strict: false })
  const page = useAssistantPage((snapshot) =>
    dashboardPageContext({
      pathname,
      route,
      params,
      snapshot,
      viewedOrg: activeOrg,
      assistantOrgID,
      assistant,
    }),
  )
  const chat = useAgentChat(scope, {
    retry,
    getContext: (key) => webChatContext(details.agent?.agent, page.context(key)),
  })
  const config = useAgentConfig(orgID, projectID, details.agent?.agent.current_config_id)
  const cancel = useCancelAgent(orgID, projectID, agentID)
  const { data: me } = useMe()
  const currentActorId = useCurrentActorId(orgID, projectID, me.user.id)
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
          <AgentDock
            archived={details.access === 'archived'}
            scope={scope}
            cancel={cancel}
            chat={chat}
            draftState={draft}
            model={config.data?.model}
            canOperate={hasOperateAccess}
            disabled={details.failed}
            hidden={false}
            variant="panel"
            askRef={sender}
            textareaRef={canAsk ? composerRef : null}
            onSent={onSent}
          />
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
