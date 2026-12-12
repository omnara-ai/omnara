import { useCurrentOrgMembership, useMe } from '@omnara/react'
import type { CurrentOrgMembership, CurrentUserOrg } from '@omnara/sdk'
import { CatchBoundary, useParams, useRouterState } from '@tanstack/react-router'
import {
  lazy,
  type ReactNode,
  type Ref,
  type RefObject,
  Suspense,
  useCallback,
  useEffect,
  useRef,
  useState,
} from 'react'

import type { Ask } from '@/components/agents/AgentComposer'
import { MessageCircleQuestion } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { containFileDrop } from '@/lib/file-drop-guard'
import { cn } from '@/lib/utils'

import { AssistantCursor } from '../dashboard-actions/AssistantCursor'
import { dashboardPageContext } from '../dashboard-actions/page-context'
import { AgentPanelHeader } from './AgentPanelHeader'
import { DraftContext, useDrafts } from './assistant-drafts'
import { AssistantLaunchContext, useOverviewPrompt, useWelcome } from './assistant-launch-context'
import { AssistantIntro, AssistantStatus } from './AssistantIntro'
import { ResizeHandles } from './ResizeHandles'
import { useAssistantDetails } from './useAssistantDetails'
import { useAssistantSetup } from './useAssistantSetup'
import { assistantShortcut, useAssistantShortcut } from './useAssistantShortcut'
import { useFloatingWindow } from './useFloatingWindow'
import { useReadableAssistantData } from './useReadableAssistantData'

const AgentPanelChat = lazy(async () => ({
  default: (await import('./AgentPanelChat')).AgentPanelChat,
}))
const AgentPanelSetup = lazy(async () => ({
  default: (await import('./AgentPanelSetup')).AgentPanelSetup,
}))

function useOwnMembership(orgID: string) {
  const userQuery = useMe()
  const { data: me, isFetching: fetchingUser, refetch: refetchUser } = userQuery
  const { data: identity } = useReadableAssistantData(userQuery)
  const query = useCurrentOrgMembership(orgID)
  const { data, refetch: refetchMembership } = query
  const otherUser = identity && data && data.user_id !== identity.user.id ? data.user_id : null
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
    if (otherUser == null) return
    let active = true
    void recheck().then(() => {
      if (active) setSettled(otherUser)
    })
    return () => {
      active = false
    }
  }, [otherUser, recheck])
  const { data: readable, accessLost } = useReadableAssistantData(query)
  const identified = identity != null && otherUser == null
  return {
    userID: me.user.id,
    draftOwner:
      !identified || accessLost ? null : readable && (readable.assistant?.agent_id ?? null),
    membership: identified ? readable : undefined,
    pending:
      query.isPending ||
      (otherUser != null && (settled !== otherUser || fetchingUser || query.isFetching)),
    refetchMembership,
    recheck: identified ? undefined : recheck,
  }
}

interface PanelProps {
  org: CurrentUserOrg
  children: ReactNode
}

export function AgentPanel(props: PanelProps) {
  const session = useOwnMembership(props.org.id)
  return (
    <AssistantDrafts key={session.userID} agentID={session.draftOwner}>
      <Panel {...props} session={session} />
    </AssistantDrafts>
  )
}

function AssistantDrafts({
  agentID,
  children,
}: {
  agentID: string | null | undefined
  children: ReactNode
}) {
  const drafts = useDrafts(agentID)
  return <DraftContext value={drafts}>{children}</DraftContext>
}

function Panel({
  org,
  children,
  session,
}: PanelProps & { session: ReturnType<typeof useOwnMembership> }) {
  const { userID, pending, refetchMembership, recheck } = session
  const actions = useAssistantSetup(org.id, session.membership)
  const { membership } = actions
  const assistant = membership?.assistant ?? null
  const prompt = useOverviewPrompt(membership)
  const welcome = useWelcome(org.id, session.membership, pending, actions.creatingFromWelcome)
  const floatingWindow = useFloatingWindow(
    `omnara:assistant-window:${userID}:${org.id}`,
    prompt.home,
    actions.created,
  )
  const { inline, promptVisible, orbVisible, setOverviewLauncher, setupBoundsRef } = floatingWindow
  const onCloseRef = useRef<(() => void) | null>(null)
  const visible = floatingWindow.open
  const mounted = floatingWindow.shown || prompt.prepared
  const details = useAssistantDetails(
    org.id,
    mounted || promptVisible ? assistant : null,
    refetchMembership,
  )
  const retry = recheck ?? details.retry
  const { projectId } = useParams({ strict: false })
  const setup =
    membership == null ? (
      <AssistantStatusView creating={actions.creating} pending={pending} retry={retry} />
    ) : (
      <CatchBoundary
        getResetKey={() => assistant?.agent_id ?? 'setup'}
        errorComponent={PanelContentError}
      >
        <Suspense fallback={<AssistantStatus>Loading…</AssistantStatus>}>
          <AgentPanelSetup
            key={assistant?.agent_id}
            org={org}
            membership={membership}
            actions={actions}
            preferredProjectID={projectId}
          />
        </Suspense>
      </CatchBoundary>
    )

  function open(from: HTMLElement | null) {
    details.revalidate()
    floatingWindow.openFrom(from)
  }

  function close() {
    onCloseRef.current?.()
    floatingWindow.close()
  }

  const composerRef = useAssistantShortcut(!inline, (from) => {
    if (visible) {
      close()
      return false
    }
    open(from)
    return true
  })

  return (
    <>
      <AssistantLaunchContext
        value={{
          membership,
          open,
          prepare: () => {
            details.revalidate()
            prompt.prepare()
          },
          access: details.access,
          send: promptVisible ? prompt.send : null,
          panelShown: floatingWindow.shown,
          promptVisible,
          setOverviewLauncher,
          setupBoundsRef,
          creating: actions.creating,
          setup: inline && (!pending || actions.pending) ? setup : null,
          welcome,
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
          ref={floatingWindow.dialog}
          tabIndex={-1}
          id="agent-panel"
          aria-label="Assistant"
          className={cn(
            'bg-background/75 forced-colors:bg-background [@media(prefers-reduced-transparency:reduce)]:bg-background relative m-0 hidden max-h-[48rem] min-h-0 w-full max-w-xl min-w-0 flex-col overflow-hidden rounded-2xl border p-0 shadow-xl backdrop-blur-sm outline-none open:flex',
            assistant != null && 'max-h-[40rem] flex-1 sm:max-h-[clamp(20rem,100svh-13rem,48rem)]',
          )}
          onCancel={(event) => {
            event.preventDefault()
            close()
          }}
        >
          <ResizeHandles resize={floatingWindow.resize} />
          {mounted && (
            <div
              role="presentation"
              data-floating-content
              className="flex min-h-0 flex-1 flex-col px-1 pointer-coarse:px-2"
              onDragOver={containFileDrop}
              onDrop={containFileDrop}
            >
              <PanelContents
                key={assistant?.agent_id}
                floatingWindow={floatingWindow}
                onAsk={prompt.setAsk}
                onSent={welcome.dismiss}
                composerRef={composerRef}
                close={close}
                setup={setup}
                retry={retry}
                membership={membership}
                details={details}
                org={org}
                onCloseRef={onCloseRef}
              />
            </div>
          )}
        </dialog>
        {!inline && (
          <Button
            ref={floatingWindow.launcher}
            data-floating-launcher
            inert={!orbVisible}
            size="icon"
            className={cn('size-11 rounded-full shadow-lg', !orbVisible && 'invisible')}
            title="Assistant"
            aria-keyshortcuts={assistantShortcut}
            aria-expanded={visible}
            aria-controls="agent-panel"
            onClick={(event) => {
              open(event.currentTarget)
            }}
          >
            <MessageCircleQuestion className="size-5" />
            <span className="sr-only">Assistant</span>
          </Button>
        )}
      </div>
      <AssistantCursor />
    </>
  )
}

function PanelContents({
  floatingWindow,
  onAsk,
  onSent,
  composerRef,
  close,
  setup,
  retry,
  membership,
  details,
  org,
  onCloseRef,
}: {
  onAsk: (ask: { send: Ask } | null) => void
  onSent: () => void
  composerRef: Ref<HTMLTextAreaElement>
  floatingWindow: ReturnType<typeof useFloatingWindow>
  close: () => void
  setup: ReactNode
  retry: () => void
  membership: CurrentOrgMembership | undefined
  details: ReturnType<typeof useAssistantDetails>
  org: CurrentUserOrg
  onCloseRef: RefObject<(() => void) | null>
}) {
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  const params = useParams({ strict: false })
  const assistant = membership?.assistant ?? null
  const [settings, setSettings] = useState(false)
  if (!floatingWindow.shown && settings) setSettings(false)

  function content() {
    if (membership == null) return <div className="p-4">{setup}</div>
    if (assistant == null) return <AssistantIntro>{setup}</AssistantIntro>
    if (details.agent == null || details.project == null)
      return settings ? null : (
        <div className="p-4">
          <AssistantStatusView pending={details.isPending} retry={retry} />
        </div>
      )
    return (
      <div className={settings ? 'hidden' : 'flex min-h-0 flex-1 flex-col'}>
        <CatchBoundary getResetKey={() => assistant.agent_id} errorComponent={PanelContentError}>
          <Suspense
            fallback={<p className="text-muted-foreground p-4 text-sm">Loading assistant…</p>}
          >
            <AgentPanelChat
              onAsk={onAsk}
              onSent={onSent}
              open={floatingWindow.open}
              orgID={org.id}
              assistant={assistant}
              details={details}
              onCloseRef={onCloseRef}
              composerRef={settings ? null : composerRef}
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
    )
  }
  return (
    <>
      <AgentPanelHeader
        details={details}
        assistant={assistant}
        settings={settings}
        custom={floatingWindow.custom}
        dragHandle={floatingWindow.move}
        onReset={floatingWindow.reset}
        onClose={close}
        onSettings={() => {
          setSettings(!settings)
        }}
      />
      {content()}
      {settings && setup}
    </>
  )
}

function AssistantStatusView({
  creating = false,
  pending,
  retry,
}: {
  creating?: boolean
  pending: boolean
  retry: () => void
}) {
  if (creating) return <AssistantStatus>Finishing setup…</AssistantStatus>
  if (pending) return <p className="text-muted-foreground text-sm">Loading assistant…</p>
  return (
    <div className="flex flex-col items-center gap-3 text-center">
      <p role="alert">Could not load your assistant.</p>
      <Button variant="outline" onClick={retry}>
        Try again
      </Button>
    </div>
  )
}

function PanelContentError() {
  return (
    <div className="flex flex-col items-center gap-3 p-4 text-center">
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
