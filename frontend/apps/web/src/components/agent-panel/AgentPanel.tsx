import { useCreateAssistantAgent, useCurrentOrgMembership } from '@omnara/react'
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
import { createPortal } from 'react-dom'

import { ChevronDown, MessageCircleQuestion } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { containFileDrop } from '@/lib/file-drop-guard'
import { cn } from '@/lib/utils'

import { AssistantCursor } from '../dashboard-actions/AssistantCursor'
import type { PagePointer as Pointer } from '../dashboard-actions/page-actions'
import { dashboardPageContext } from '../dashboard-actions/page-context'
import { PagePointer } from '../dashboard-actions/PagePointer'
import { AgentPanelHeader } from './AgentPanelHeader'
import { AssistantContext } from './assistant-context'
import { AssistantIntro, AssistantStatus } from './AssistantIntro'
import { useAssistantDetails } from './useAssistantDetails'
import { useReadableAssistantData } from './useReadableAssistantData'

const AgentPanelChat = lazy(async () => ({
  default: (await import('./AgentPanelChat')).AgentPanelChat,
}))
const AgentPanelSetup = lazy(async () => ({
  default: (await import('./AgentPanelSetup')).AgentPanelSetup,
}))

function createHost() {
  const host = document.createElement('div')
  host.setAttribute('data-assistant-surface', '')
  host.className = 'flex min-h-0 flex-1 flex-col'
  return host
}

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

export function AgentPanel({ org, children }: { org: CurrentUserOrg; children: ReactNode }) {
  const query = useCurrentOrgMembership(org.id)
  const create = usePanelCreation(org.id, query.data)
  const { data: membership } = useReadableAssistantData(query)
  const assistant = membership?.assistant ?? null
  const [visibility, setVisibility] = useState<'closed' | 'open' | 'tucked'>('closed')
  const [settingsFor, setSettingsFor] = useState<string | null>(null)
  const [dock, setDockElement] = useState<HTMLElement | null>(null)
  const [pointer, setPointer] = useState<Pointer | null>(null)
  const [host] = useState(createHost)
  const floating = useRef<HTMLDialogElement>(null)
  const launcher = useRef<HTMLButtonElement>(null)
  const cancelLocalTurnRef = useRef<(() => void) | null>(null)
  const settings = settingsFor === assistant?.agent_id
  const visible = dock == null && visibility === 'open'

  const mounted = dock != null || visibility !== 'closed'
  const details = useAssistantDetails(org.id, mounted ? assistant : null, query.refetch)

  const setDock = useCallback((element: HTMLElement | null) => {
    setDockElement(element)
    if (element != null) setVisibility('tucked')
  }, [])

  function open() {
    setSettingsFor(null)
    setVisibility('open')
  }
  function close() {
    cancelLocalTurnRef.current?.()
    setVisibility('closed')
    setPointer(null)
    launcher.current?.focus()
  }
  function point(next: Pointer | null) {
    setPointer(next)
    if (!visible || next == null || floating.current == null) return
    const a = next.element.getBoundingClientRect()
    const b = floating.current.getBoundingClientRect()
    if (a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom) {
      setVisibility('tucked')
    }
  }
  useLayoutEffect(() => {
    const home = dock ?? floating.current
    home?.append(host)
    return () => {
      host.remove()
    }
  }, [dock, host])
  useEffect(() => {
    if (visible) floating.current?.focus()
  }, [visible])

  return (
    <AssistantContext value={{ setDock, point, follow: open }}>
      {children}
      <div
        data-assistant-surface
        className="above-pinned-actions pointer-events-none fixed inset-x-3 top-3 z-40 flex flex-col items-end justify-end gap-3 *:pointer-events-auto sm:inset-x-4 sm:top-16"
      >
        <dialog
          open={visible}
          ref={floating}
          tabIndex={-1}
          id="agent-panel"
          aria-label="Assistant"
          className={cn(
            visible
              ? 'bg-background animate-in fade-in-0 zoom-in-95 static m-0 flex max-h-[40rem] min-h-0 w-full max-w-[27.5rem] min-w-0 origin-bottom-right flex-col overflow-hidden rounded-2xl border p-0 shadow-xl duration-[var(--duration-panel)] outline-none motion-reduce:animate-none'
              : 'hidden',
            visible && assistant != null && 'flex-1',
          )}
          onCancel={(event) => {
            event.preventDefault()
            close()
          }}
        />
        {dock == null && (
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                ref={launcher}
                data-floating-launcher
                size="icon"
                className="size-11 rounded-full shadow-lg"
                aria-expanded={visible}
                aria-controls="agent-panel"
                onClick={visible ? close : open}
              >
                {visible ? (
                  <ChevronDown className="size-5" />
                ) : (
                  <MessageCircleQuestion className="size-5" />
                )}
                <span className="sr-only">Assistant</span>
              </Button>
            </TooltipTrigger>
            <TooltipContent side="left">Assistant</TooltipContent>
          </Tooltip>
        )}
      </div>
      {mounted &&
        createPortal(
          <div
            role="presentation"
            className="flex min-h-0 flex-1 flex-col"
            onDragOver={containFileDrop}
            onDrop={containFileDrop}
            onKeyDown={(event) => {
              if (visible && event.key === 'Escape' && !event.defaultPrevented) {
                event.preventDefault()
                close()
              }
            }}
          >
            {(dock == null || assistant != null) && (
              <AgentPanelHeader
                orgName={org.name}
                details={details}
                assistant={assistant}
                settings={settings}
                docked={dock != null}
                onClose={close}
                onOpenAgent={() => {
                  setVisibility('tucked')
                }}
                onSettings={() => {
                  setSettingsFor(settings ? null : (assistant?.agent_id ?? null))
                }}
              />
            )}
            <PanelContents
              create={create}
              query={query}
              membership={membership}
              details={details}
              org={org}
              settings={settings}
              docked={dock != null}
              cancelLocalTurnRef={cancelLocalTurnRef}
            />
          </div>,
          host,
        )}
      <AssistantCursor />
      <PagePointer
        pointer={pointer}
        onDismiss={() => {
          setPointer(null)
        }}
      />
    </AssistantContext>
  )
}

function PanelContents({
  create,
  query,
  membership,
  details,
  org,
  settings,
  docked,
  cancelLocalTurnRef,
}: {
  create: ReturnType<typeof useCreateAssistantAgent>
  query: ReturnType<typeof useCurrentOrgMembership>
  membership: CurrentOrgMembership | undefined
  details: ReturnType<typeof useAssistantDetails>
  org: CurrentUserOrg
  settings: boolean
  docked: boolean
  cancelLocalTurnRef: RefObject<(() => void) | null>
}) {
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  const params = useParams({ strict: false })
  const assistant = membership?.assistant
  const missing = assistant != null && (details.agent == null || details.project == null)
  if (query.isPending || (missing && !settings && details.isPending))
    return <p className="text-muted-foreground p-4 text-sm">Loading assistant…</p>
  if (membership == null || (missing && !settings)) {
    return (
      <div className="p-4">
        <p role="alert">Could not load your assistant.</p>
        <Button variant="outline" onClick={details.retry}>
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
            <AssistantIntro docked={docked}>
              <AssistantStatus>Loading…</AssistantStatus>
            </AssistantIntro>
          }
        >
          <AgentPanelSetup org={org} membership={membership} create={create} docked={docked} />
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
              key={assistant.agent_id}
              orgID={org.id}
              assistant={assistant}
              details={details}
              cancelLocalTurnRef={cancelLocalTurnRef}
              getContext={(snapshot) =>
                dashboardPageContext({
                  pathname,
                  route,
                  params,
                  snapshot,
                  docked,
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
              docked={docked}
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
