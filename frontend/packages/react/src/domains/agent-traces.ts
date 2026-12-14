import { type OtelTraceVariant, sdk } from '@omnara/sdk'
import { getTurnTraceOptions } from '@omnara/sdk/tanstack'
import { type Query, type QueryClient, useInfiniteQuery, useQuery } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import type { AgentChatScope } from './agent-chat-types'
import { generatedQueryKey } from './query-keys'

const turnsPageSize = 25

export function agentTurnsQueryKey({ orgID, projectID, agentID }: AgentChatScope) {
  return ['agent-turns', orgID, projectID, agentID] as const
}

function turnTraceQueryPredicate(scope: AgentChatScope, turnIDs?: ReadonlySet<string>) {
  return (query: Query) => {
    const entry = generatedQueryKey(query)
    if (entry?._id !== 'getTurnTrace') return false
    const path = entry.path
    if (!path) return false
    if (
      path.orgID !== scope.orgID ||
      path.projectID !== scope.projectID ||
      path.agentID !== scope.agentID
    ) {
      return false
    }
    return turnIDs === undefined || (path.turnID !== undefined && turnIDs.has(path.turnID))
  }
}

export class TraceInvalidationCoalescer {
  private readonly seenTurnIDs = new Set<string>()
  private pendingTurns = false
  private pendingAllTraces = false
  private readonly pendingTurnIDs = new Set<string>()
  private readonly waiting = new Map<Query, Promise<unknown>>()
  private scheduled = false

  constructor(
    private readonly queryClient: QueryClient,
    private readonly scope: AgentChatScope,
    private readonly delayMs: number,
  ) {}

  onEvent(turnID: string | undefined, isOpening: boolean): void {
    if (turnID) {
      if (isOpening || !this.seenTurnIDs.has(turnID)) {
        this.seenTurnIDs.add(turnID)
        this.pendingTurns = true
      }
      this.pendingTurnIDs.add(turnID)
    } else {
      this.pendingTurns = true
    }
    this.schedule()
  }

  onReconnect(): void {
    this.pendingTurns = true
    this.pendingAllTraces = true
    this.schedule()
  }

  private schedule(): void {
    if (this.scheduled) return
    this.scheduled = true
    setTimeout(this.flush, this.delayMs)
  }

  private flush = (): void => {
    this.scheduled = false
    const cache = this.queryClient.getQueryCache()
    const queries = new Set(this.waiting.keys())
    if (this.pendingTurns) {
      const turns = cache.find({ queryKey: agentTurnsQueryKey(this.scope) })
      if (turns) queries.add(turns)
    }
    if (this.pendingAllTraces || this.pendingTurnIDs.size > 0) {
      const predicate = turnTraceQueryPredicate(
        this.scope,
        this.pendingAllTraces ? undefined : this.pendingTurnIDs,
      )
      for (const trace of cache.findAll({ predicate })) queries.add(trace)
    }
    this.pendingTurns = false
    this.pendingAllTraces = false
    this.pendingTurnIDs.clear()

    for (const query of queries) {
      const request = query.promise
      if (request) {
        queries.delete(query)
        this.refreshAfter(query, request)
      } else {
        this.waiting.delete(query)
      }
    }
    if (queries.size > 0) {
      void this.queryClient.invalidateQueries({ predicate: (query) => queries.has(query) })
    }
  }

  private refreshAfter(query: Query, request: Promise<unknown>): void {
    if (this.waiting.get(query) === request) return
    this.waiting.set(query, request)
    const settled = () => {
      // A pending batch will include this query and any newer events in one refresh.
      if (!this.scheduled && this.waiting.get(query) === request) this.flush()
    }
    void request.then(settled, settled)
  }
}

/** An agent's turns, newest first, with older pages loaded on demand. */
export function useAgentTurns(scope: AgentChatScope) {
  const client = useOmnaraClient()
  const { orgID, projectID, agentID } = scope
  return useInfiniteQuery({
    queryKey: agentTurnsQueryKey(scope),
    // Turn sequences start at 1, so 0 stands for the newest page.
    initialPageParam: 0,
    queryFn: async ({ pageParam, signal }) => {
      const { data: page } = await sdk.listTurns({
        client,
        path: { orgID, projectID, agentID },
        query: {
          before_turn_sequence: pageParam > 0 ? pageParam : undefined,
          limit: turnsPageSize,
        },
        signal,
      })
      return page
    },
    getNextPageParam: (lastPage) => lastPage.next_before_turn_sequence ?? undefined,
    select: (data) => ({ ...data, turns: data.pages.flatMap((page) => page.data) }),
  })
}

/** One turn rendered as an OpenTelemetry trace. A running turn returns the spans finished so far. */
export function useTurnTrace(
  scope: AgentChatScope,
  turnID: string | undefined,
  variant?: OtelTraceVariant,
) {
  const client = useOmnaraClient()
  return useQuery({
    ...getTurnTraceOptions({
      client,
      path: { ...scope, turnID: turnID ?? '' },
      query: variant ? { variant } : undefined,
    }),
    enabled: turnID !== undefined,
  })
}
