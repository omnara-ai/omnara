import { useCurrentOrgMembership, useMe } from '@omnara/react'
import type { CurrentOrgMembership, CurrentUserOrg } from '@omnara/sdk'
import { CatchBoundary, useParams, useRouterState } from '@tanstack/react-router'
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

import type { Ask } from '@/components/agents/AgentComposer'
import { MessageCircleQuestion } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { containFileDrop } from '@/lib/file-drop-guard'
import { cn } from '@/lib/utils'

import { AssistantCursor } from '../dashboard-actions/AssistantCursor'
import { dashboardPageContext } from '../dashboard-actions/page-context'
import { AgentPanelHeader } from './AgentPanelHeader'
import {
  AssistantLaunchContext,
  useFullPageChat,
  useOverviewPrompt,
  useWelcome,
} from './assistant-launch-context'
import { AssistantIntro, AssistantStatus } from './AssistantIntro'
import { AssistantPromptBar } from './AssistantPromptBar'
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
  const { data: readable } = useReadableAssistantData(query)
  const identified = identity != null && otherUser == null
  return {
    userID: me.user.id,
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
  children: (overlay: ReactNode) => ReactNode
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
  const { inline, promptVisible, setOverviewLauncher, setupBoundsRef } = floatingWindow
  const { fullPage, onSent } = useFullPageChat(floatingWindow.open, assistant?.agent_id, welcome)
  const onCloseRef = useRef<(() => void) | null>(null)
  const mounted = floatingWindow.shown || prompt.prepared
  const details = useAssistantDetails(org.id, mounted ? assistant : null, refetchMembership)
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

  function close() {
    onCloseRef.current?.()
    floatingWindow.close()
  }

  const overlay = (
    <>
      <AssistantPromptBar />
      <PanelSurface
        floatingWindow={floatingWindow}
        fullPage={fullPage}
        sized={assistant != null}
        close={close}
      >
        <PanelContents
          key={assistant?.agent_id}
          mounted={mounted}
          floatingWindow={floatingWindow}
          fullPage={fullPage}
          onAsk={prompt.setAsk}
          onSent={onSent}
          close={close}
          setup={setup}
          retry={retry}
          membership={membership}
          details={details}
          org={org}
          onCloseRef={onCloseRef}
        />
      </PanelSurface>
    </>
  )

  return (
    <>
      <AssistantLaunchContext
        value={{
          membership,
          open: floatingWindow.openFrom,
          prepare: prompt.prepare,
          send: promptVisible ? prompt.send : null,
          promptVisible,
          setOverviewLauncher,
          setupBoundsRef,
          creating: actions.creating,
          setup: inline && (!pending || actions.pending) ? setup : null,
          welcome,
          fullPage,
        }}
      >
        {children(overlay)}
      </AssistantLaunchContext>
      <AssistantCursor />
    </>
  )
}

function PanelSurface({
  floatingWindow,
  fullPage,
  sized,
  close,
  children,
}: {
  floatingWindow: ReturnType<typeof useFloatingWindow>
  fullPage: boolean
  sized: boolean
  close: () => void
  children: ReactNode
}) {
  const { dock, open: visible, orbVisible } = floatingWindow
  useLayoutEffect(() => (fullPage ? dock() : undefined), [dock, fullPage])

  return (
    <div
      role="presentation"
      data-assistant-surface
      className={cn(
        'z-40 flex flex-col',
        fullPage
          ? 'absolute inset-x-0 top-12 bottom-0'
          : 'above-pinned-actions pointer-events-none fixed inset-x-3 top-3 items-end justify-end gap-3 *:pointer-events-auto sm:inset-x-4 sm:top-16',
      )}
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
          'relative m-0 hidden min-h-0 w-full min-w-0 flex-col overflow-hidden p-0 outline-none open:flex',
          fullPage
            ? 'bg-background flex-1'
            : 'bg-background/65 forced-colors:bg-background [@media(prefers-reduced-transparency:reduce)]:bg-background max-h-[48rem] max-w-xl rounded-2xl border shadow-xl backdrop-blur-xs',
          !fullPage && sized && 'max-h-[40rem] flex-1 sm:max-h-[clamp(20rem,100svh-13rem,48rem)]',
        )}
        onCancel={(event) => {
          event.preventDefault()
          close()
        }}
      >
        {!fullPage && <ResizeHandles resize={floatingWindow.resize} />}
        <div
          role="presentation"
          data-floating-content
          className={cn(
            'flex min-h-0 flex-1 flex-col px-1 pointer-coarse:px-2',
            fullPage && 'mx-auto w-full max-w-3xl',
          )}
          onDragOver={containFileDrop}
          onDrop={containFileDrop}
        >
          {children}
        </div>
      </dialog>
      {!floatingWindow.inline && (
        <Button
          ref={floatingWindow.launcher}
          data-floating-launcher
          inert={!orbVisible}
          size="icon"
          className={cn(
            'size-11 rounded-full shadow-lg',
            !orbVisible && 'invisible',
            fullPage && 'hidden',
          )}
          title="Assistant"
          aria-keyshortcuts={assistantShortcut}
          aria-expanded={visible}
          aria-controls="agent-panel"
          onClick={(event) => {
            floatingWindow.openFrom(event.currentTarget)
          }}
        >
          <MessageCircleQuestion className="size-5" />
          <span className="sr-only">Assistant</span>
        </Button>
      )}
    </div>
  )
}

function PanelContents({
  mounted,
  floatingWindow,
  fullPage,
  onAsk,
  onSent,
  close,
  setup,
  retry,
  membership,
  details,
  org,
  onCloseRef,
}: {
  mounted: boolean
  onAsk: (ask: { send: Ask } | null) => void
  onSent: () => void
  floatingWindow: ReturnType<typeof useFloatingWindow>
  fullPage: boolean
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
  const composerRef = useAssistantShortcut(!floatingWindow.inline, (from) => {
    if (fullPage) {
      setSettings(false)
      return true
    }
    if (floatingWindow.open) {
      close()
      return false
    }
    floatingWindow.openFrom(from)
    return true
  })
  if (!mounted) return null

  function content() {
    if (membership == null) return <div className="p-4">{setup}</div>
    if (assistant == null) return <AssistantIntro>{setup}</AssistantIntro>
    if (details.agent == null || details.project == null)
      return settings ? (
        setup
      ) : (
        <div className="p-4">
          <AssistantStatusView pending={details.isPending} retry={retry} />
        </div>
      )
    return (
      <>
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
        {settings && setup}
      </>
    )
  }
  return (
    <>
      <AgentPanelHeader
        details={details}
        assistant={assistant}
        settings={settings}
        custom={floatingWindow.custom && !fullPage}
        dragHandle={fullPage ? undefined : floatingWindow.move}
        onReset={floatingWindow.reset}
        onClose={close}
        onSettings={() => {
          setSettings(!settings)
        }}
      />
      {content()}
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
