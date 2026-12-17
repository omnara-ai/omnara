import { isAgentActive, useAgentQuery, useAgents, useOmnaraClient } from '@omnara/react'
import type { Agent } from '@omnara/sdk'
import { getAgentOptions } from '@omnara/sdk/tanstack'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { useId, useMemo, useState } from 'react'

import { AgentIcon } from '@/components/agents/AgentIcon'
import {
  agentLastActiveAt,
  isSubagentNodeExpandedByDefault,
  mergeSubagentChildren,
  subagentStatusAppearance,
  subagentTreeLabel,
} from '@/components/agents/subagentTree'
import { ChevronRight } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { SidebarGroup, SidebarGroupContent, SidebarGroupLabel } from '@/components/ui/sidebar'
import { agentIcon } from '@/lib/agent-icon'
import { type AgentViewMode, agentViewPaths } from '@/lib/agent-view-mode'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { formatDateTime, formatTimeAgo } from '@/lib/format'
import { cn } from '@/lib/utils'

const subagentTreePageSize = 50
const maxAncestorDepth = 64

function useAgentLineage(orgId: string, projectId: string, agent: Agent) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const parentId = agent.parent_agent_id

  const query = useQuery({
    queryKey: ['agent-lineage', orgId, projectId, parentId],
    enabled: parentId !== undefined,
    queryFn: async () => {
      const ancestors: Agent[] = []
      const visited = new Set<string>()
      let nextParentId: string | undefined = parentId
      while (nextParentId !== undefined && ancestors.length < maxAncestorDepth) {
        if (visited.has(nextParentId)) break
        visited.add(nextParentId)
        try {
          const detail = await queryClient.query({
            ...getAgentOptions({
              path: { orgID: orgId, projectID: projectId, agentID: nextParentId },
              client,
            }),
            staleTime: 'static',
          })
          ancestors.unshift(detail.agent)
          nextParentId = detail.agent.parent_agent_id
        } catch {
          break
        }
      }
      return ancestors
    },
  })

  const ancestors = useMemo(
    () => (parentId === undefined ? [] : (query.data ?? [])),
    [parentId, query.data],
  )
  const lineage = useMemo(() => [...ancestors, agent], [ancestors, agent])
  const rootAgent = ancestors[0] ?? agent
  const isResolvingRoot = parentId !== undefined && query.isPending

  return { rootAgent, ancestors, lineage, isResolvingRoot }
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
  const { rootAgent, ancestors, lineage, isResolvingRoot } = useAgentLineage(
    orgId,
    projectId,
    agent,
  )
  const { data: liveRootDetail } = useAgentQuery(
    orgId,
    projectId,
    !isResolvingRoot && rootAgent.id !== agent.id ? rootAgent.id : undefined,
  )
  const liveRoot = rootAgent.id === agent.id ? agent : (liveRootDetail?.agent ?? rootAgent)

  const rootChildrenQuery = useAgents(orgId, projectId, {
    filters: { parent_agent_id: liveRoot.id, include_archived: true },
    sort: '-updated_at',
    pageSize: subagentTreePageSize,
    enabled: !isResolvingRoot,
  })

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

  const rootChildren = useMemo(() => {
    const fetched = rootChildrenQuery.data?.pages.flatMap((page) => page.data) ?? []
    return mergeSubagentChildren(fetched, lineageChildByParent.get(liveRoot.id), agent)
  }, [rootChildrenQuery.data, lineageChildByParent, liveRoot.id, agent])

  if (isResolvingRoot) {
    return (
      <SidebarGroup>
        <SidebarGroupLabel className="px-0 text-sm">Subagents</SidebarGroupLabel>
        <SidebarGroupContent>
          <p className="text-muted-foreground truncate py-1.5 text-sm">Loading…</p>
        </SidebarGroupContent>
      </SidebarGroup>
    )
  }

  if (
    agent.parent_agent_id === undefined &&
    (rootChildrenQuery.isPending || rootChildren.length === 0)
  ) {
    return null
  }

  return (
    <SidebarGroup>
      <SidebarGroupLabel className="px-0 text-sm">Subagents</SidebarGroupLabel>
      <SidebarGroupContent>
        <SubagentTreeBody
          key={liveRoot.id}
          orgId={orgId}
          projectId={projectId}
          view={view}
          rootAgent={liveRoot}
          rootChildren={rootChildren}
          rootHasNextPage={rootChildrenQuery.hasNextPage}
          rootIsFetchingNextPage={rootChildrenQuery.isFetchingNextPage}
          onFetchMoreRoot={() => {
            void rootChildrenQuery.fetchNextPage()
          }}
          currentAgent={agent}
          ancestorIds={ancestorIds}
          lineageChildByParent={lineageChildByParent}
        />
      </SidebarGroupContent>
    </SidebarGroup>
  )
}

interface SubagentTreeSharedProps {
  orgId: string
  projectId: string
  view: AgentViewMode
  rootId: string
  currentAgent: Agent
  ancestorIds: ReadonlySet<string>
  lineageChildByParent: ReadonlyMap<string, Agent>
  isExpanded: (nodeId: string) => boolean
  onToggle: (nodeId: string) => void
}

function SubagentTreeBody({
  orgId,
  projectId,
  view,
  rootAgent,
  rootChildren,
  rootHasNextPage,
  rootIsFetchingNextPage,
  onFetchMoreRoot,
  currentAgent,
  ancestorIds,
  lineageChildByParent,
}: {
  orgId: string
  projectId: string
  view: AgentViewMode
  rootAgent: Agent
  rootChildren: Agent[]
  rootHasNextPage: boolean
  rootIsFetchingNextPage: boolean
  onFetchMoreRoot: () => void
  currentAgent: Agent
  ancestorIds: ReadonlySet<string>
  lineageChildByParent: ReadonlyMap<string, Agent>
}) {
  const [expandedOverrides, setExpandedOverrides] = useState<ReadonlyMap<string, boolean>>(
    () => new Map(),
  )

  function isExpanded(nodeId: string) {
    const override = expandedOverrides.get(nodeId)
    if (override !== undefined) return override
    return isSubagentNodeExpandedByDefault(nodeId, rootAgent.id, ancestorIds, currentAgent.id)
  }

  function toggleNode(nodeId: string) {
    setExpandedOverrides((previous) => {
      const next = new Map(previous)
      const currentlyExpanded =
        previous.get(nodeId) ??
        isSubagentNodeExpandedByDefault(nodeId, rootAgent.id, ancestorIds, currentAgent.id)
      next.set(nodeId, !currentlyExpanded)
      return next
    })
  }

  const shared: SubagentTreeSharedProps = {
    orgId,
    projectId,
    view,
    rootId: rootAgent.id,
    currentAgent,
    ancestorIds,
    lineageChildByParent,
    isExpanded,
    onToggle: toggleNode,
  }

  return (
    <ul aria-label="Subagent tree" className="min-w-0 py-0.5">
      <SubagentTreeNodeView
        node={rootAgent}
        childrenAgents={rootChildren}
        hasNextPage={rootHasNextPage}
        isFetchingNextPage={rootIsFetchingNextPage}
        onFetchMore={onFetchMoreRoot}
        isRoot
        shared={shared}
      />
    </ul>
  )
}

function SubagentChildNode({ node, shared }: { node: Agent; shared: SubagentTreeSharedProps }) {
  const query = useAgents(shared.orgId, shared.projectId, {
    filters: { parent_agent_id: node.id, include_archived: true },
    sort: '-updated_at',
    pageSize: subagentTreePageSize,
  })
  const childrenAgents = useMemo(() => {
    const fetched = query.data?.pages.flatMap((page) => page.data) ?? []
    return mergeSubagentChildren(
      fetched,
      shared.lineageChildByParent.get(node.id),
      shared.currentAgent,
    )
  }, [query.data, shared.lineageChildByParent, node.id, shared.currentAgent])

  return (
    <SubagentTreeNodeView
      node={node}
      childrenAgents={childrenAgents}
      hasNextPage={query.hasNextPage}
      isFetchingNextPage={query.isFetchingNextPage}
      onFetchMore={() => {
        void query.fetchNextPage()
      }}
      isRoot={false}
      shared={shared}
    />
  )
}

const treeBranchItemClass =
  "relative before:bg-border before:pointer-events-none before:absolute before:top-0 before:bottom-0 before:-left-3 before:w-px before:content-[''] last:before:bottom-auto last:before:h-[calc(0.875rem+1px)] after:bg-border after:pointer-events-none after:absolute after:top-[0.875rem] after:-left-3 after:h-px after:w-2.5 after:content-['']"

function SubagentTreeNodeToggle({
  hasChildren,
  expanded,
  childrenListId,
  label,
  dotClass,
  onToggle,
}: {
  hasChildren: boolean
  expanded: boolean
  childrenListId: string
  label: string
  dotClass: string
  onToggle: () => void
}) {
  if (!hasChildren) {
    return (
      <span className="flex size-5 shrink-0 items-center justify-center" aria-hidden="true">
        <span className={cn('size-1.5 rounded-full', dotClass)} />
      </span>
    )
  }
  return (
    <button
      type="button"
      aria-expanded={expanded}
      aria-controls={childrenListId}
      aria-label={`${expanded ? 'Collapse' : 'Expand'} subagents of ${label}`}
      className="text-muted-foreground hover:text-foreground focus-visible:ring-ring/50 relative z-10 flex size-5 shrink-0 items-center justify-center rounded-sm outline-none focus-visible:ring-2"
      onClick={onToggle}
    >
      <ChevronRight
        aria-hidden="true"
        className={cn(
          'size-3.5 transition-transform duration-150 motion-reduce:transition-none',
          expanded && 'rotate-90',
        )}
      />
    </button>
  )
}

function SubagentTreeNodeContent({
  node,
  view,
  label,
  isCurrent,
  collapsedChildCount,
}: {
  node: Agent
  view: AgentViewMode
  label: string
  isCurrent: boolean
  collapsedChildCount: string | undefined
}) {
  const status = subagentStatusAppearance(node)
  const lastActiveAt = agentLastActiveAt(node)
  const trailingStatus = status.compactLabel ?? formatTimeAgo(lastActiveAt)
  const showSubagentKey = Boolean(node.subagent_key && node.subagent_key !== label)
  const lastActiveFormatted = formatDateTime(lastActiveAt)
  const tooltipText = lastActiveFormatted
    ? `${label} · ${status.label} · Last active ${lastActiveFormatted}`
    : `${label} · ${status.label}`

  return (
    <div className="flex min-w-0 flex-1 flex-col">
      <div className="flex h-5 min-w-0 items-center justify-between gap-1.5">
        <Link
          ref={registerViewOnlyControl}
          to={agentViewPaths[view]}
          params={{ projectId: node.project_id, agentId: node.id }}
          aria-current={isCurrent ? 'page' : undefined}
          title={tooltipText}
          className={cn(
            'focus-visible:ring-ring/50 flex min-w-0 items-center gap-1.5 rounded-sm outline-none after:absolute after:inset-0 after:rounded-md focus-visible:ring-2',
            status.archived && !isCurrent && 'text-muted-foreground',
          )}
        >
          <AgentIcon
            icon={agentIcon(node.agent_profile_id, node.id)}
            animated={isAgentActive(node)}
            className={cn('size-4 shrink-0 rounded-[2px]', status.archived && 'opacity-65')}
          />
          <span
            className={cn('truncate text-sm leading-5', isCurrent ? 'font-medium' : 'font-normal')}
          >
            {label}
          </span>
        </Link>
        <span className="flex shrink-0 items-center gap-1.5">
          {collapsedChildCount !== undefined && (
            <span
              className="bg-muted text-muted-foreground rounded px-1 text-[10px] leading-4 font-medium tabular-nums"
              aria-label={`${collapsedChildCount} subagents`}
            >
              {collapsedChildCount}
            </span>
          )}
          <span
            className={cn('text-[11px] leading-4 whitespace-nowrap tabular-nums', status.textClass)}
          >
            {trailingStatus}
          </span>
        </span>
      </div>
      {showSubagentKey && (
        <span className="text-muted-foreground truncate pl-[1.375rem] font-mono text-[11px] leading-4">
          {node.subagent_key}
        </span>
      )}
    </div>
  )
}

function SubagentTreeNodeView({
  node,
  childrenAgents,
  hasNextPage,
  isFetchingNextPage,
  onFetchMore,
  isRoot,
  shared,
}: {
  node: Agent
  childrenAgents: Agent[]
  hasNextPage: boolean
  isFetchingNextPage: boolean
  onFetchMore: () => void
  isRoot: boolean
  shared: SubagentTreeSharedProps
}) {
  const childrenListId = useId()
  const hasChildren = childrenAgents.length > 0
  const expanded = hasChildren && shared.isExpanded(node.id)
  const isCurrent = node.id === shared.currentAgent.id
  const label = subagentTreeLabel(node)
  const status = subagentStatusAppearance(node)
  const collapsedChildCount =
    hasChildren && !expanded ? `${childrenAgents.length}${hasNextPage ? '+' : ''}` : undefined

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
          collapsedChildCount={collapsedChildCount}
        />
      </div>

      {expanded && (
        <ul id={childrenListId} className="ml-[0.875rem] pl-3">
          {childrenAgents.map((child) => (
            <SubagentChildNode key={child.id} node={child} shared={shared} />
          ))}
          {hasNextPage && (
            <li className={cn(treeBranchItemClass, 'py-1 pl-1 text-xs')}>
              <Button
                variant="link"
                size="sm"
                className="h-5 p-0 text-xs"
                disabled={isFetchingNextPage}
                onClick={onFetchMore}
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
