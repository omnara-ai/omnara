import { useCreateAssistantAgent, useCurrentOrgMembership, useMe } from '@omnara/react'
import type { CurrentOrgMembership, CurrentUserOrg } from '@omnara/sdk'
import { CatchBoundary, useParams, useRouter, useRouterState } from '@tanstack/react-router'
import {
  lazy,
  type ReactNode,
  type RefObject,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from 'react'

import { MessageCircleQuestion } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { containFileDrop } from '@/lib/file-drop-guard'
import { cn } from '@/lib/utils'

import { AssistantCursor } from '../dashboard-actions/AssistantCursor'
import type { PagePointer as Pointer } from '../dashboard-actions/page-actions'
import { dashboardPageContext } from '../dashboard-actions/page-context'
import { PagePointer } from '../dashboard-actions/PagePointer'
import { AgentPanelHeader } from './AgentPanelHeader'
import { AssistantLaunchContext } from './assistant-launch-context'
import { AssistantIntro, AssistantStatus } from './AssistantIntro'
import { useAssistantDetails } from './useAssistantDetails'
import { useFloatingWindow } from './useFloatingWindow'
import { useReadableAssistantData } from './useReadableAssistantData'

const AgentPanelChat = lazy(async () => ({
  default: (await import('./AgentPanelChat')).AgentPanelChat,
}))
const AgentPanelSetup = lazy(async () => ({
  default: (await import('./AgentPanelSetup')).AgentPanelSetup,
}))

const corner =
  'pointer-coarse:size-6 pointer-coarse:[clip-path:polygon(0_0,100%_0,0_100%)] absolute z-20 size-4 touch-none'

function usePanelCreation(orgID: string, membership: CurrentOrgMembership | undefined) {
  const create = useCreateAssistantAgent(orgID)
  const { isPending: creating, reset: resetCreate } = create
  const selectedAgentID = membership && (membership.assistant?.agent_id ?? null)
  const previousSelection = useRef(selectedAgentID)
  useEffect(() => {
    if (creating || selectedAgentID === undefined || selectedAgentID === previousSelection.current)
      return
    previousSelection.current = selectedAgentID
    resetCreate()
  }, [creating, selectedAgentID, resetCreate])
  return create
}

function useOwnMembership(orgID: string) {
  const { data: me, isFetching: fetchingUser, refetch: refetchUser } = useMe()
  const query = useCurrentOrgMembership(orgID)
  const { data, refetch: refetchMembership } = query
  const otherUser = data && data.user_id !== me.user.id ? data.user_id : null
  const [settled, setSettled] = useState<string>()
  const recheck = useCallback(
    () =>
      Promise.all([
        refetchUser({ cancelRefetch: false }),
        refetchMembership({ cancelRefetch: false }),
      ]),
    [refetchUser, refetchMembership],
  )
  useEffect(() => {
    if (otherUser != null)
      void recheck().then(() => {
        setSettled(otherUser)
      })
  }, [otherUser, recheck])
  const { data: readable } = useReadableAssistantData(query)
  return {
    userID: me.user.id,
    membership: otherUser == null ? readable : undefined,
    pending:
      query.isPending ||
      (otherUser != null && (settled !== otherUser || fetchingUser || query.isFetching)),
    refetchMembership,
    recheck: otherUser == null ? undefined : recheck,
  }
}

interface PanelProps {
  org: CurrentUserOrg
  children: ReactNode
}

export function AgentPanel(props: PanelProps) {
  const session = useOwnMembership(props.org.id)
  return <Panel key={session.userID} {...props} session={session} />
}

function Panel({
  org,
  children,
  session,
}: PanelProps & { session: ReturnType<typeof useOwnMembership> }) {
  const { userID, membership, pending, refetchMembership, recheck } = session
  const create = usePanelCreation(org.id, membership)
  const assistant = membership?.assistant ?? null
  const [settingsFor, setSettingsFor] = useState<string | null>(null)
  const [pointer, setPointer] = useState<Pointer | null>(null)
  const floating = useRef<HTMLDialogElement>(null)
  const router = useRouter()
  const launcher = useRef<HTMLButtonElement>(null)
  const [overviewLauncher, setOverviewLauncher] = useState<HTMLFormElement | null>(null)
  const onOverview = useRouterState({
    select: (state) => {
      const route = state.matches.at(-1)?.fullPath
      return route === '/' || route === '/projects/$projectId'
    },
  })
  const promptActive = onOverview && overviewLauncher != null
  const floatingWindow = useFloatingWindow(
    floating,
    launcher,
    `omnara:assistant-window:${userID}:${org.id}`,
    overviewLauncher,
    onOverview,
  )
  const invoker = useRef<HTMLElement>(null)
  const pendingMessage = useRef<{ agentID: string; text: string; form: HTMLFormElement } | null>(
    null,
  )
  const takeMessage = useCallback((agentID: string) => {
    const message = pendingMessage.current
    pendingMessage.current = null
    if (message?.agentID !== agentID) return
    message.form.reset()
    return message.text
  }, [])
  const { beforeNavigate } = floatingWindow
  useLayoutEffect(() => {
    const unsubscribe = router.subscribe('onBeforeNavigate', ({ hrefChanged }) => {
      if (hrefChanged) {
        beforeNavigate()
        pendingMessage.current = null
      }
    })
    return () => {
      unsubscribe()
      pendingMessage.current = null
    }
  }, [router, assistant?.agent_id, beforeNavigate])
  const cancelLocalTurnRef = useRef<(() => void) | null>(null)
  const settings = settingsFor === assistant?.agent_id
  if (membership != null && settingsFor != null && !settings) setSettingsFor(null)
  const visible = floatingWindow.open
  const details = useAssistantDetails(
    org.id,
    floatingWindow.shown ? assistant : null,
    refetchMembership,
  )
  const cannotSend = details.failed || (!details.isPending && !details.hasOperateAccess)
  useLayoutEffect(() => {
    if (visible && cannotSend) pendingMessage.current = null
  }, [visible, cannotSend])

  function open(from: HTMLElement, message?: string) {
    invoker.current = from
    if (!visible) {
      if (message !== undefined && assistant != null && overviewLauncher != null) {
        pendingMessage.current = {
          agentID: assistant.agent_id,
          text: message,
          form: overviewLauncher,
        }
      }
      setSettingsFor(null)
      floatingWindow.setOpen(true)
    }
    floating.current?.focus()
  }
  function close() {
    pendingMessage.current = null
    cancelLocalTurnRef.current?.()
    setPointer(null)
    floatingWindow.setOpen(false, () => {
      const focused = document.activeElement
      if (focused !== document.body && !floating.current?.contains(focused)) return
      const returnTo = [
        invoker.current,
        overviewLauncher?.querySelector('input'),
        launcher.current,
      ].find((element) => element?.isConnected && element.closest('[inert]') == null)
      returnTo?.focus()
    })
  }
  useEffect(() => {
    if (visible && invoker.current != null) floating.current?.focus()
  }, [visible])

  return (
    <>
      <AssistantLaunchContext
        value={{
          membership,
          open,
          promptVisible: onOverview && !floatingWindow.shown,
          setOverviewLauncher,
        }}
      >
        {children}
      </AssistantLaunchContext>
      <div
        role="presentation"
        data-assistant-surface
        className="above-pinned-actions pointer-events-none fixed inset-x-3 top-3 z-40 flex flex-col items-end justify-end gap-3 *:pointer-events-auto sm:inset-x-4 sm:top-16"
        onKeyDown={(event) => {
          if (visible && event.key === 'Escape' && !event.defaultPrevented) {
            event.preventDefault()
            close()
          }
        }}
      >
        <dialog
          open={floatingWindow.shown}
          inert={!visible}
          ref={floating}
          tabIndex={-1}
          id="agent-panel"
          aria-label="Assistant"
          className={cn(
            'bg-background/65 forced-colors:bg-background [@media(prefers-reduced-transparency:reduce)]:bg-background relative m-0 hidden max-h-[40rem] min-h-0 w-full max-w-[27.5rem] min-w-0 flex-col overflow-hidden rounded-2xl border p-0 shadow-xl backdrop-blur-xs outline-none open:flex sm:max-h-[min(40rem,65svh)]',
            assistant != null && 'flex-1',
          )}
          onCancel={(event) => {
            event.preventDefault()
            close()
          }}
        >
          <button
            type="button"
            aria-label="Resize assistant"
            title="Drag a corner or use the arrow keys to resize"
            className={cn(
              corner,
              'focus-visible:ring-ring top-0 left-0 cursor-nwse-resize rounded-tl-2xl focus-visible:ring-2 focus-visible:ring-inset',
            )}
            {...floatingWindow.resize('nw')}
          />
          <span
            aria-hidden
            className={cn(corner, 'top-0 right-0 cursor-nesw-resize pointer-coarse:rotate-90')}
            {...floatingWindow.resize('ne')}
          />
          <span
            aria-hidden
            className={cn(corner, 'bottom-0 left-0 cursor-nesw-resize pointer-coarse:-rotate-90')}
            {...floatingWindow.resize('sw')}
          />
          <span
            aria-hidden
            className={cn(corner, 'right-0 bottom-0 cursor-nwse-resize pointer-coarse:rotate-180')}
            {...floatingWindow.resize('se')}
          />
          {floatingWindow.shown && (
            <div
              role="presentation"
              data-floating-content
              className="flex min-h-0 flex-1 flex-col"
              onDragOver={containFileDrop}
              onDrop={containFileDrop}
            >
              <AgentPanelHeader
                details={details}
                assistant={assistant}
                settings={settings}
                custom={floatingWindow.custom}
                dragHandle={floatingWindow.move}
                onReset={floatingWindow.reset}
                onClose={close}
                onSettings={() => {
                  setSettingsFor(settings ? null : (assistant?.agent_id ?? null))
                }}
              />
              <PanelContents
                takeMessage={takeMessage}
                open={visible}
                create={create}
                pending={pending}
                retry={recheck ?? details.retry}
                membership={membership}
                details={details}
                org={org}
                settings={settings}
                onPoint={setPointer}
                cancelLocalTurnRef={cancelLocalTurnRef}
              />
            </div>
          )}
        </dialog>
        <Button
          ref={launcher}
          data-floating-launcher
          inert={floatingWindow.shown || promptActive}
          size="icon"
          className={cn(
            'size-11 rounded-full shadow-lg',
            (floatingWindow.shown || promptActive) && 'invisible',
          )}
          title="Assistant"
          aria-expanded={visible}
          aria-controls="agent-panel"
          onClick={(event) => {
            open(event.currentTarget)
          }}
        >
          <MessageCircleQuestion className="size-5" />
          <span className="sr-only">Assistant</span>
        </Button>
      </div>
      <AssistantCursor />
      <PagePointer
        pointer={pointer}
        onDismiss={() => {
          setPointer(null)
        }}
      />
    </>
  )
}

function PanelContents({
  takeMessage,
  open,
  create,
  pending,
  retry,
  membership,
  details,
  org,
  settings,
  onPoint,
  cancelLocalTurnRef,
}: {
  takeMessage: (agentID: string) => string | undefined
  open: boolean
  create: ReturnType<typeof useCreateAssistantAgent>
  pending: boolean
  retry: () => void
  membership: CurrentOrgMembership | undefined
  details: ReturnType<typeof useAssistantDetails>
  org: CurrentUserOrg
  settings: boolean
  onPoint: (pointer: Pointer) => void
  cancelLocalTurnRef: RefObject<(() => void) | null>
}) {
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  const params = useParams({ strict: false })
  const assistant = membership?.assistant
  const missing = assistant != null && (details.agent == null || details.project == null)
  if (pending || (missing && !settings && details.isPending))
    return <p className="text-muted-foreground p-4 text-sm">Loading assistant…</p>
  if (membership == null || (missing && !settings)) {
    return (
      <div className="p-4">
        <p role="alert">Could not load your assistant.</p>
        <Button variant="outline" onClick={retry}>
          Try again
        </Button>
      </div>
    )
  }
  if (assistant == null || missing) {
    return (
      <CatchBoundary getResetKey={() => 'setup'} errorComponent={PanelContentError}>
        <Suspense
          fallback={
            <AssistantIntro>
              <AssistantStatus>Loading…</AssistantStatus>
            </AssistantIntro>
          }
        >
          <AgentPanelSetup org={org} membership={membership} create={create} />
        </Suspense>
      </CatchBoundary>
    )
  }
  return (
    <>
      <div className={settings ? 'hidden' : 'flex min-h-0 flex-1 flex-col'}>
        <CatchBoundary getResetKey={() => assistant.agent_id} errorComponent={PanelContentError}>
          <Suspense
            fallback={<p className="text-muted-foreground p-4 text-sm">Loading assistant…</p>}
          >
            <AgentPanelChat
              takeMessage={takeMessage}
              key={assistant.agent_id}
              open={open}
              orgID={org.id}
              assistant={assistant}
              details={details}
              cancelLocalTurnRef={cancelLocalTurnRef}
              onPoint={onPoint}
              getContext={(snapshot) =>
                dashboardPageContext({
                  pathname,
                  route,
                  params,
                  snapshot,
                  viewedOrg: org,
                  assistantOrgID: membership.org_id,
                  assistant,
                })
              }
            />
          </Suspense>
        </CatchBoundary>
      </div>
      {settings && (
        <CatchBoundary getResetKey={() => assistant.agent_id} errorComponent={PanelContentError}>
          <Suspense fallback={<p className="text-muted-foreground p-4 text-sm">Loading setup…</p>}>
            <AgentPanelSetup
              key={assistant.agent_id}
              create={create}
              org={org}
              membership={membership}
            />
          </Suspense>
        </CatchBoundary>
      )}
    </>
  )
}

function PanelContentError() {
  return (
    <div className="p-4">
      <p role="alert" className="text-destructive text-sm">
        Could not load your assistant.
      </p>
      <Button
        variant="outline"
        onClick={() => {
          window.location.reload()
        }}
      >
        Reload page
      </Button>
    </div>
  )
}
