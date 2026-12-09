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

import type { Ask } from '@/components/agents/AgentComposer'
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
import { ResizeHandles } from './ResizeHandles'
import { useAssistantDetails } from './useAssistantDetails'
import { useFloatingWindow } from './useFloatingWindow'
import { useReadableAssistantData } from './useReadableAssistantData'

const AgentPanelChat = lazy(async () => ({
  default: (await import('./AgentPanelChat')).AgentPanelChat,
}))
const AgentPanelSetup = lazy(async () => ({
  default: (await import('./AgentPanelSetup')).AgentPanelSetup,
}))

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
    if (otherUser != null)
      void recheck().then(() => {
        setSettled(otherUser)
      })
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
  const home = !onOverview ? 'orb' : assistant != null ? 'bar' : pending ? 'loading' : 'none'
  const inline = home === 'none' || home === 'loading'
  const floatingWindow = useFloatingWindow(
    floating,
    launcher,
    `omnara:assistant-window:${userID}:${org.id}`,
    overviewLauncher,
    home,
  )
  const invoker = useRef<HTMLElement>(null)
  const [preparedFor, setPreparedFor] = useState<string>()
  const prepared = preparedFor != null && preparedFor === assistant?.agent_id && onOverview
  if (preparedFor != null && !prepared) setPreparedFor(undefined)
  const [ask, setAsk] = useState<{ send: Ask } | null>(null)
  const routerIdle = useRouterState({ select: (state) => state.status === 'idle' })
  const { beforeNavigate } = floatingWindow
  useLayoutEffect(
    () =>
      router.subscribe('onBeforeNavigate', ({ hrefChanged }) => {
        if (hrefChanged) beforeNavigate()
      }),
    [router, beforeNavigate],
  )
  const onCloseRef = useRef<(() => void) | null>(null)
  const settings = settingsFor === assistant?.agent_id
  if (membership != null && settingsFor != null && !settings) setSettingsFor(null)
  const visible = floatingWindow.open
  if (!visible && pointer != null) setPointer(null)
  const promptVisible = home === 'bar' && !floatingWindow.shown
  const orbVisible = home === 'orb' && !floatingWindow.shown
  const mounted = floatingWindow.shown || prepared
  const details = useAssistantDetails(org.id, mounted ? assistant : null, refetchMembership)
  const retry = recheck ?? details.retry
  const { projectId } = useParams({ strict: false })
  const setup =
    membership == null ? (
      <Unavailable pending={pending} retry={retry} />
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
            create={create}
            preferredProjectID={projectId}
          />
        </Suspense>
      </CatchBoundary>
    )

  function open(from: HTMLElement) {
    invoker.current = from
    if (!visible) {
      setSettingsFor(null)
      floatingWindow.setOpen(true)
    }
    floating.current?.focus()
  }
  function close() {
    onCloseRef.current?.()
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
          prepare: () => {
            setPreparedFor(assistant?.agent_id)
          },
          send:
            promptVisible && ask != null && routerIdle
              ? (text, clearSource) => router.state.status === 'idle' && ask.send(text, clearSource)
              : null,
          promptVisible,
          setOverviewLauncher,
          setup: inline && (!pending || create.isPending) ? setup : null,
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
            'bg-background/65 forced-colors:bg-background [@media(prefers-reduced-transparency:reduce)]:bg-background relative m-0 hidden max-h-[48rem] min-h-0 w-full max-w-xl min-w-0 flex-col overflow-hidden rounded-2xl border p-0 shadow-xl backdrop-blur-xs outline-none open:flex',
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
                onAsk={setAsk}
                open={visible}
                setup={setup}
                retry={retry}
                membership={membership}
                details={details}
                org={org}
                settings={settings}
                onPoint={setPointer}
                onCloseRef={onCloseRef}
              />
            </div>
          )}
        </dialog>
        {!inline && (
          <Button
            ref={launcher}
            data-floating-launcher
            inert={!orbVisible}
            size="icon"
            className={cn('size-11 rounded-full shadow-lg', !orbVisible && 'invisible')}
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
        )}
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
  onAsk,
  open,
  setup,
  retry,
  membership,
  details,
  org,
  settings,
  onPoint,
  onCloseRef,
}: {
  onAsk: (ask: { send: Ask } | null) => void
  open: boolean
  setup: ReactNode
  retry: () => void
  membership: CurrentOrgMembership | undefined
  details: ReturnType<typeof useAssistantDetails>
  org: CurrentUserOrg
  settings: boolean
  onPoint: (pointer: Pointer) => void
  onCloseRef: RefObject<(() => void) | null>
}) {
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  const params = useParams({ strict: false })
  const assistant = membership?.assistant
  const missing = assistant != null && (details.agent == null || details.project == null)
  if (membership == null) return <div className="p-4">{setup}</div>
  if (missing && !settings)
    return (
      <div className="p-4">
        <Unavailable pending={details.isPending} retry={retry} />
      </div>
    )
  if (assistant == null) return <AssistantIntro>{setup}</AssistantIntro>
  if (missing) return setup
  return (
    <>
      <div className={settings ? 'hidden' : 'flex min-h-0 flex-1 flex-col'}>
        <CatchBoundary getResetKey={() => assistant.agent_id} errorComponent={PanelContentError}>
          <Suspense
            fallback={<p className="text-muted-foreground p-4 text-sm">Loading assistant…</p>}
          >
            <AgentPanelChat
              onAsk={onAsk}
              key={assistant.agent_id}
              open={open}
              orgID={org.id}
              assistant={assistant}
              details={details}
              onCloseRef={onCloseRef}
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
      {settings && setup}
    </>
  )
}

function Unavailable({ pending, retry }: { pending: boolean; retry: () => void }) {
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
