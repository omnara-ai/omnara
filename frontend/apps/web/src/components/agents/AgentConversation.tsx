import type { UseAgentChatResult } from '@omnara/react'
import type { ReactNode } from 'react'

import { AgentChatMessage } from '@/components/agents/AgentChatMessage'
import { useChatWorking } from '@/components/agents/useChatWorking'
import { WorkingLine } from '@/components/agents/WorkingRibbon'
import { Bot } from '@/components/icons'
import { Button } from '@/components/ui/button'
import {
  MessageScroller,
  MessageScrollerButton,
  MessageScrollerContent,
  MessageScrollerItem,
  MessageScrollerViewport,
} from '@/components/ui/message-scroller'
import { Skeleton } from '@/components/ui/skeleton'

export function AgentConversation({
  chat,
  currentActorId,
  orgID,
  projectID,
  agentID,
  intro,
  managedAssistant,
}: {
  chat: UseAgentChatResult
  currentActorId?: string
  orgID: string
  projectID: string
  agentID: string
  managedAssistant: boolean
  intro?: ReactNode
}) {
  const { working, requested } = useChatWorking(chat, { orgID, projectID, agentID })
  const workingMessage = working ? chat.currentTurnMessage : undefined
  const showIntro =
    intro != null &&
    !chat.hasOlderMessages &&
    chat.messages.every((message) => message.metadata?.inputKind === 'config_change')
  return (
    <MessageScroller>
      <MessageScrollerViewport
        onWheelCapture={(event) => {
          if (event.deltaY >= 0) event.stopPropagation()
        }}
      >
        <MessageScrollerContent className="before-pinned-actions:floating-launcher:pb-20 mx-auto w-full max-w-3xl px-4 pt-6 pb-2 sm:px-6">
          {chat.historyStatus === 'pending' ? (
            <div className="space-y-6 py-4">
              <Skeleton className="h-20 w-2/3" />
              <Skeleton className="ml-auto h-14 w-1/2" />
              <Skeleton className="h-28 w-3/4" />
            </div>
          ) : chat.historyStatus === 'error' ? (
            <div className="m-auto max-w-sm py-16 text-center">
              <p className="font-medium">Conversation unavailable</p>
              <p className="text-muted-foreground mt-1 text-sm">
                The conversation history could not be loaded.
              </p>
              <Button variant="outline" size="sm" className="mt-4" onClick={chat.retryHistory}>
                Try again
              </Button>
            </div>
          ) : intro == null && !chat.hasOlderMessages && chat.messages.length === 0 ? (
            <div className="m-auto flex max-w-sm flex-col items-center py-16 text-center">
              <div className="bg-muted mb-4 flex size-10 items-center justify-center rounded-full">
                <Bot className="size-5" />
              </div>
              <p className="font-medium">Start a conversation</p>
              <p className="text-muted-foreground mt-1 text-sm">
                Send a message to give this agent its next task.
              </p>
            </div>
          ) : (
            <>
              {chat.hasOlderMessages && (
                <div className="flex justify-center pb-4">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={chat.isLoadingOlderMessages}
                    loading={chat.isLoadingOlderMessages}
                    onClick={chat.loadOlderMessages}
                  >
                    Load earlier messages
                  </Button>
                </div>
              )}
              {chat.messages.map((message) => (
                <MessageScrollerItem key={message.id} messageId={message.id}>
                  <AgentChatMessage
                    managedAssistant={managedAssistant}
                    message={message}
                    working={message === workingMessage}
                    requested={requested}
                    currentActorId={currentActorId}
                    orgID={orgID}
                    projectID={projectID}
                    agentID={agentID}
                  />
                </MessageScrollerItem>
              ))}
              {showIntro && intro}
              {working && workingMessage == null && (
                <MessageScrollerItem>
                  <WorkingLine />
                </MessageScrollerItem>
              )}
            </>
          )}
        </MessageScrollerContent>
      </MessageScrollerViewport>
      <MessageScrollerButton />
    </MessageScroller>
  )
}
