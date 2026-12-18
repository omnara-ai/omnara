import { useAgentQuery, useAgents } from '@omnara/react'
import type { Agent } from '@omnara/sdk'
import { type ReactNode, useEffect, useId, useMemo, useRef, useState } from 'react'

import {
  collapsedSubagentCount,
  isSubagentNodeExpandedByDefault,
  mergeSubagentChildren,
  subagentRowMayHaveChildren,
  subagentStatusAppearance,
  subagentTreeLabel,
} from '@/components/agents/subagentTree'
import {
  SubagentTreeNodeContent,
  SubagentTreeNodeToggle,
  treeBranchItemClass,
} from '@/components/agents/SubagentTreeRow'
import { useAgentLineage } from '@/components/agents/useAgentLineage'
import { Button } from '@/components/ui/button'
import { SidebarGroup, SidebarGroupContent, SidebarGroupLabel } from '@/components/ui/sidebar'
import type { AgentViewMode } from '@/lib/agent-view-mode'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { cn } from '@/lib/utils'

const subagentTreePageSize = 50
const subagentTreeSort = '-last_activity_at'

function SubagentTreeGroup({ children }: { children: ReactNode }) {
  return (
    <SidebarGroup>
      <SidebarGroupLabel className="px-0 text-sm">Subagents</SidebarGroupLabel>
      <SidebarGroupContent>{children}</SidebarGroupContent>
    </SidebarGroup>
  )
}

/**
 * Expandable subagent hierarchy shown in the agent details sidebar whenever
 * the agent has subagents or is itself part of a subagent tree.
 */
export function AgentSubagentTree({
  orgId,
  projectId,
  agent,
  view,
}: {
  orgId: string
  projectId: string
  agent: Agent
  view: AgentViewMode
}) {
  const { rootAgent, ancestors, lineage, status, isRetrying, retry } = useAgentLineage(
    orgId,
    projectId,
    agent,
  )
  const { data: liveRootDetail } = useAgentQuery(
    orgId,
    projectId,
    status === 'resolved' && rootAgent.id !== agent.id ? rootAgent.id : undefined,
  )
  const liveRoot = rootAgent.id === agent.id ? agent : (liveRootDetail?.agent ?? rootAgent)

  if (status === 'pending') {
    return (
      <SubagentTreeGroup>
        <p className="text-muted-foreground truncate py-1.5 text-sm">Loading…</p>
      </SubagentTreeGroup>
    )
  }

  if (status === 'error') {
    return (
      <SubagentTreeGroup>
        <div className="flex items-center justify-between gap-2 py-1.5 text-sm">
          <p role="alert" className="text-destructive truncate">
            Could not load the subagent tree.
          </p>
          <Button
            ref={registerViewOnlyControl}
            variant="link"
            size="sm"
            className="h-auto shrink-0 p-0"
            disabled={isRetrying}
            onClick={retry}
          >
            Retry
          </Button>
        </div>
      </SubagentTreeGroup>
    )
  }

  // Keyed by root so the root's child list query starts fresh for each tree instead
  // of showing the previous root's children as placeholder data.
  return (
    <SubagentTreeRoot
      key={liveRoot.id}
      orgId={orgId}
      projectId={projectId}
      view={view}
      rootAgent={liveRoot}
      currentAgent={agent}
      ancestors={ancestors}
      lineage={lineage}
    />
  )
}

/**
 * One parent's subagents, most recently active first, including archived ones.
 * When the parent's own row reports a `reportedCount`, a change to it reloads the
 * list; it is compared with the count the list was last loaded under, so a change
 * while collapsed (disabled) still reloads the list once it is expanded again.
 */
function useSubagentList(
  orgId: string,
  projectId: string,
  parentId: string,
  { enabled, reportedCount }: { enabled: boolean; reportedCount?: number },
) {
  const query = useAgents(orgId, projectId, {
    filters: { parent_agent_id: parentId, include_archived: true },
    sort: subagentTreeSort,
    pageSize: subagentTreePageSize,
    enabled,
  })
  const { data, refetch, fetchNextPage } = query

  const listedCount = useRef(reportedCount)
  useEffect(() => {
    if (!enabled || listedCount.current === reportedCount) return
    listedCount.current = reportedCount
    void refetch()
  }, [enabled, reportedCount, refetch])

  const fetched = useMemo(() => data?.pages.flatMap((page) => page.data) ?? [], [data])
  const state: SubagentChildrenState = {
    isLoading: enabled && query.isPending,
    isError: query.isError,
    hasNextPage: query.hasNextPage,
    isFetchingNextPage: query.isFetchingNextPage,
    isFetching: query.isFetching,
    onFetchMore: () => {
      void fetchNextPage()
    },
    onRetry: () => {
      void refetch()
    },
  }
  return { fetched, loaded: data !== undefined, state }
}

function SubagentTreeRoot({
  orgId,
  projectId,
  view,
  rootAgent,
  currentAgent,
  ancestors,
  lineage,
}: {
  orgId: string
  projectId: string
  view: AgentViewMode
  rootAgent: Agent
  currentAgent: Agent
  ancestors: readonly Agent[]
  lineage: readonly Agent[]
}) {
  const rootList = useSubagentList(orgId, projectId, rootAgent.id, { enabled: true })

  const lineageChildByParent = useMemo(() => {
    const map = new Map<string, Agent>()
    for (let index = 0; index < lineage.length - 1; index += 1) {
      const parent = lineage[index]
      const child = lineage[index + 1]
      if (parent && child) map.set(parent.id, child)
    }
    return map
  }, [lineage])

  const ancestorIds = useMemo(() => new Set(ancestors.map((item) => item.id)), [ancestors])

  const rootChildren = useMemo(
    () =>
      mergeSubagentChildren(rootList.fetched, lineageChildByParent.get(rootAgent.id), currentAgent),
    [rootList.fetched, lineageChildByParent, rootAgent.id, currentAgent],
  )

  // A top-level agent shows the tree only once it has subagents, or to offer a retry.
  const { state: rootChildrenState } = rootList
  if (
    currentAgent.parent_agent_id === undefined &&
    rootChildren.length === 0 &&
    !rootChildrenState.isError
  ) {
    return null
  }

  return (
    <SubagentTreeGroup>
      <SubagentTreeBody
        orgId={orgId}
        projectId={projectId}
        view={view}
        rootAgent={rootAgent}
        rootChildren={rootChildren}
        rootChildrenState={rootChildrenState}
        currentAgent={currentAgent}
        ancestorIds={ancestorIds}
        lineageChildByParent={lineageChildByParent}
      />
    </SubagentTreeGroup>
  )
}

interface SubagentChildrenState {
  isLoading: boolean
  isError: boolean
  hasNextPage: boolean
  isFetchingNextPage: boolean
  isFetching: boolean
  onFetchMore: () => void
  onRetry: () => void
}

interface SubagentTreeSharedProps {
  orgId: string
  projectId: string
  view: AgentViewMode
  currentAgent: Agent
  lineageChildByParent: ReadonlyMap<string, Agent>
  isExpanded: (nodeId: string) => boolean
  onToggle: (nodeId: string) => void
}

interface ExpansionOverrides {
  /** The agent being viewed when these overrides were last reconciled. */
  agentId: string
  overrides: ReadonlyMap<string, boolean>
}

function SubagentTreeBody({
  orgId,
  projectId,
  view,
  rootAgent,
  rootChildren,
  rootChildrenState,
  currentAgent,
  ancestorIds,
  lineageChildByParent,
}: {
  orgId: string
  projectId: string
  view: AgentViewMode
  rootAgent: Agent
  rootChildren: Agent[]
  rootChildrenState: SubagentChildrenState
  currentAgent: Agent
  ancestorIds: ReadonlySet<string>
  lineageChildByParent: ReadonlyMap<string, Agent>
}) {
  const [expansion, setExpansion] = useState<ExpansionOverrides>(() => ({
    agentId: currentAgent.id,
    overrides: new Map(),
  }))

  // Opening another agent in this tree (a link, or browser Back/Forward) must reveal
  // it, so drop manual collapses on its path while keeping those elsewhere. Adjusting
  // state while rendering (rather than in an effect) avoids painting it hidden first.
  let overrides = expansion.overrides
  if (expansion.agentId !== currentAgent.id) {
    const next = new Map(overrides)
    for (const nodeId of [rootAgent.id, ...ancestorIds, currentAgent.id]) next.delete(nodeId)
    overrides = next
    setExpansion({ agentId: currentAgent.id, overrides: next })
  }

  function expandedByDefault(nodeId: string) {
    return isSubagentNodeExpandedByDefault(nodeId, rootAgent.id, ancestorIds, currentAgent.id)
  }

  function isExpanded(nodeId: string) {
    return overrides.get(nodeId) ?? expandedByDefault(nodeId)
  }

  function toggleNode(nodeId: string) {
    setExpansion((previous) => {
      const next = new Map(previous.overrides)
      next.set(nodeId, !(previous.overrides.get(nodeId) ?? expandedByDefault(nodeId)))
      return { agentId: previous.agentId, overrides: next }
    })
  }

  const shared: SubagentTreeSharedProps = {
    orgId,
    projectId,
    view,
    currentAgent,
    lineageChildByParent,
    isExpanded,
    onToggle: toggleNode,
  }

  return (
    <ul aria-label="Subagent tree" className="min-w-0 py-0.5">
      <SubagentTreeNodeView
        node={rootAgent}
        childrenAgents={rootChildren}
        hasChildren={rootChildren.length > 0 || rootChildrenState.isError}
        collapsedChildCount={
          rootChildren.length > 0
            ? collapsedSubagentCount(undefined, rootChildren.length, rootChildrenState.hasNextPage)
            : undefined
        }
        childrenState={rootChildrenState}
        isRoot
        shared={shared}
      />
    </ul>
  )
}

/**
 * A non-root row. Its subagent count comes with the parent's list page, so a
 * collapsed row never lists its children; the list loads only while expanded and
 * reloads when the parent's page reports a different count.
 */
function SubagentChildNode({
  node,
  parentListPending,
  shared,
}: {
  node: Agent
  /** While the parent's page loads, a row known only from the lineage has no count yet. */
  parentListPending: boolean
  shared: SubagentTreeSharedProps
}) {
  const lineageChild = shared.lineageChildByParent.get(node.id)
  const reportedCount = node.subagent_count
  const mayHaveChildren = subagentRowMayHaveChildren(
    reportedCount,
    lineageChild !== undefined,
    parentListPending,
  )
  const list = useSubagentList(shared.orgId, shared.projectId, node.id, {
    enabled: mayHaveChildren && shared.isExpanded(node.id),
    reportedCount,
  })

  const childrenAgents = useMemo(
    () =>
      mayHaveChildren ? mergeSubagentChildren(list.fetched, lineageChild, shared.currentAgent) : [],
    [mayHaveChildren, list.fetched, lineageChild, shared.currentAgent],
  )
  const hasChildren = childrenAgents.length > 0 || (reportedCount ?? 0) > 0

  return (
    <SubagentTreeNodeView
      node={node}
      childrenAgents={childrenAgents}
      hasChildren={hasChildren}
      collapsedChildCount={
        hasChildren
          ? collapsedSubagentCount(
              reportedCount,
              list.loaded ? childrenAgents.length : undefined,
              list.state.hasNextPage,
            )
          : undefined
      }
      childrenState={list.state}
      isRoot={false}
      shared={shared}
    />
  )
}

function SubagentTreeNodeView({
  node,
  childrenAgents,
  hasChildren,
  collapsedChildCount,
  childrenState,
  isRoot,
  shared,
}: {
  node: Agent
  childrenAgents: Agent[]
  hasChildren: boolean
  /** Badge shown while collapsed, e.g. "3" or "50+". */
  collapsedChildCount: string | undefined
  childrenState: SubagentChildrenState
  isRoot: boolean
  shared: SubagentTreeSharedProps
}) {
  const childrenListId = useId()
  const expanded = hasChildren && shared.isExpanded(node.id)
  const isCurrent = node.id === shared.currentAgent.id
  const label = subagentTreeLabel(node)
  const status = subagentStatusAppearance(node)

  return (
    <li className={isRoot ? 'relative' : treeBranchItemClass}>
      <div
        className={cn(
          'relative flex min-w-0 items-start gap-1 rounded-md py-1 pr-1.5 pl-1 transition-colors',
          isCurrent
            ? 'bg-sidebar-accent text-sidebar-accent-foreground'
            : 'hover:bg-sidebar-accent/60',
        )}
      >
        <SubagentTreeNodeToggle
          hasChildren={hasChildren}
          expanded={expanded}
          childrenListId={childrenListId}
          label={label}
          dotClass={status.dotClass}
          onToggle={() => {
            shared.onToggle(node.id)
          }}
        />
        <SubagentTreeNodeContent
          node={node}
          view={shared.view}
          label={label}
          isCurrent={isCurrent}
          collapsedChildCount={expanded ? undefined : collapsedChildCount}
        />
      </div>

      {expanded && (
        <ul id={childrenListId} className="ml-[0.875rem] pl-3">
          {childrenAgents.map((child) => (
            <SubagentChildNode
              key={child.id}
              node={child}
              parentListPending={childrenState.isLoading}
              shared={shared}
            />
          ))}
          {childrenState.isLoading && childrenAgents.length === 0 && (
            <li className={cn(treeBranchItemClass, 'text-muted-foreground py-1 pl-1 text-xs')}>
              Loading…
            </li>
          )}
          {childrenState.isError && (
            <li className={cn(treeBranchItemClass, 'flex items-center gap-2 py-1 pl-1 text-xs')}>
              <span role="alert" className="text-destructive truncate">
                Could not load subagents.
              </span>
              <Button
                ref={registerViewOnlyControl}
                variant="link"
                size="sm"
                className="h-5 shrink-0 p-0 text-xs"
                disabled={childrenState.isFetching}
                onClick={childrenState.onRetry}
              >
                Retry
              </Button>
            </li>
          )}
          {childrenState.hasNextPage && (
            <li className={cn(treeBranchItemClass, 'py-1 pl-1 text-xs')}>
              <Button
                variant="link"
                size="sm"
                className="h-5 p-0 text-xs"
                disabled={childrenState.isFetchingNextPage}
                onClick={childrenState.onFetchMore}
              >
                Show more
              </Button>
            </li>
          )}
        </ul>
      )}
    </li>
  )
}
