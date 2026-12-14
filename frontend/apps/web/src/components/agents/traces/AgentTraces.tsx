import { useAgentTurns, useTurnTrace } from '@omnara/react'
import { useMemo, useState } from 'react'

import { LoaderCircleIcon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

import { parseTrace, type Trace } from './otlpTrace'
import { SpanDetails } from './SpanDetails'
import { TraceWaterfall } from './TraceWaterfall'

interface Scope {
  orgID: string
  projectID: string
  agentID: string
}

function turnListError(query: ReturnType<typeof useAgentTurns>) {
  if (query.fetchStatus !== 'idle' || !query.isError) return undefined
  if (query.isFetchNextPageError) return 'Could not load older turns.'
  if (query.isRefetchError) return 'Could not refresh turns. New turns may be missing.'
  return 'Could not load turns.'
}

function turnTraceError(query: ReturnType<typeof useTurnTrace>, trace: Trace | undefined) {
  if (query.fetchStatus !== 'idle' || query.isPending) return undefined
  if (!trace) return 'Could not load this turn’s trace.'
  return query.isError ? 'Could not refresh the trace. Showing the previous snapshot.' : undefined
}

function TraceToolbar({
  activeTurnId,
  turnsQuery,
  loadingTrace,
  onSelect,
  onRefresh,
  trace,
}: {
  activeTurnId?: string
  turnsQuery: ReturnType<typeof useAgentTurns>
  loadingTrace: boolean
  onSelect: (turnId: string) => void
  onRefresh: () => void
  trace?: Trace
}) {
  const busy = turnsQuery.fetchStatus !== 'idle' || loadingTrace
  const turns = turnsQuery.data?.turns ?? []
  const activeTurn = turns.find((item) => item.id === activeTurnId)
  const label = activeTurn ? `Turn ${String(activeTurn.turn_sequence)}` : 'Linked turn'
  return (
    <div className="flex shrink-0 flex-wrap items-center gap-2">
      {activeTurnId && (
        <Select value={activeTurnId} onValueChange={onSelect}>
          <SelectTrigger aria-label="Turn" size="sm" className="w-auto shrink-0">
            <SelectValue>{label}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            {!activeTurn && <SelectItem value={activeTurnId}>Linked turn</SelectItem>}
            {turns.map((item) => (
              <SelectItem key={item.id} value={item.id}>
                Turn {item.turn_sequence}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
      <Tooltip>
        <TooltipTrigger asChild>
          <Button
            size="icon"
            variant="ghost"
            className="text-muted-foreground size-9 disabled:aria-busy:opacity-100"
            aria-label="Refresh"
            icon={<LoaderCircleIcon />}
            disabled={busy}
            loading={busy && !turnsQuery.isFetchingNextPage}
            onClick={onRefresh}
          />
        </TooltipTrigger>
        <TooltipContent>Refresh</TooltipContent>
      </Tooltip>
      {turnsQuery.hasNextPage && (
        <Button
          size="sm"
          variant="outline"
          className="shrink-0"
          disabled={turnsQuery.fetchStatus !== 'idle'}
          loading={turnsQuery.isFetchingNextPage}
          onClick={() => void turnsQuery.fetchNextPage()}
        >
          Load older turns
        </Button>
      )}
      {trace && <SpanCount trace={trace} />}
    </div>
  )
}

/** The chosen turn's trace: its spans above the selected span's details. */
export function AgentTraces({
  orgID,
  projectID,
  agentID,
  initialTurnId,
  initialSpanId,
}: Scope & {
  /** Turn ID requested via URL search (e.g. from a linked agent trace). */
  initialTurnId?: string
  /** Span ID requested via URL search (e.g. from a linked agent trace). */
  initialSpanId?: string
}) {
  const scope = { orgID, projectID, agentID }
  const turnsQuery = useAgentTurns(scope)
  const [picked, setPicked] = useState<{ forInitial?: string; turnId: string }>()
  const chosenTurnId =
    picked !== undefined && picked.forInitial === initialTurnId ? picked.turnId : undefined
  const activeTurnId = chosenTurnId ?? initialTurnId ?? turnsQuery.data?.turns.at(0)?.id
  const linkedSpanId = activeTurnId === initialTurnId ? initialSpanId : undefined
  const query = useTurnTrace(scope, activeTurnId)
  const trace = useMemo(() => (query.data ? parseTrace(query.data) : undefined), [query.data])
  const listError = turnListError(turnsQuery)
  const traceError = turnTraceError(query, trace)

  function selectTurn(turnId: string) {
    setPicked({ forInitial: initialTurnId, turnId })
  }

  function refresh() {
    if (activeTurnId) {
      selectTurn(activeTurnId)
      void query.refetch()
    }
    void turnsQuery.refetch()
  }

  return (
    <div className="flex h-full min-h-0 w-full flex-col gap-3">
      <TraceToolbar
        activeTurnId={activeTurnId}
        turnsQuery={turnsQuery}
        loadingTrace={query.fetchStatus !== 'idle'}
        onSelect={selectTurn}
        onRefresh={refresh}
        trace={trace}
      />
      {turnsQuery.isSuccess && !activeTurnId && (
        <p className="text-muted-foreground text-sm">This agent has no turns yet.</p>
      )}
      {listError && (
        <p role="alert" className="text-destructive text-sm">
          {listError}
        </p>
      )}
      {traceError && (
        <p role="alert" className="text-destructive text-sm">
          {traceError}
        </p>
      )}
      {trace && (
        <TurnTrace
          key={`${activeTurnId}:${linkedSpanId ?? ''}`}
          scope={scope}
          trace={trace}
          initialSpanId={linkedSpanId}
        />
      )}
    </div>
  )
}

function SpanCount({ trace }: { trace: Trace }) {
  if (!trace.spans.length) return null
  const truncated = trace.spans.some((span) =>
    span.attributes.some(
      ({ key }) => key === 'omnara.trace.truncated' || key === 'omnara.trace.content_truncated',
    ),
  )

  return (
    <p className="text-muted-foreground truncate text-sm">
      {trace.spans.length === 1 ? '1 span' : `${String(trace.spans.length)} spans`}
      {truncated && ' · Truncated'}
    </p>
  )
}

function TurnTrace({
  scope,
  trace,
  initialSpanId,
}: {
  scope: Scope
  trace: Trace
  initialSpanId?: string
}) {
  const [chosenSpanId, setChosenSpanId] = useState<string | undefined>(initialSpanId)
  const selected = trace.spans.find((span) => span.id === chosenSpanId) ?? trace.spans.at(0)
  if (!selected)
    return <p className="text-muted-foreground text-sm">Nothing in this turn has finished yet.</p>
  return (
    <>
      <div className="bg-background relative z-10 max-h-[40%] shrink-0 overflow-y-auto rounded-xl border p-1 shadow-sm">
        <TraceWaterfall trace={trace} selectedId={selected.id} onSelect={setChosenSpanId} />
      </div>
      <div className="bg-muted/40 -mt-7 min-h-0 flex-1 overflow-y-auto rounded-xl border px-4 pt-8 pb-4">
        <SpanDetails orgId={scope.orgID} projectId={scope.projectID} span={selected} />
      </div>
    </>
  )
}
