import { useAgentSubagents } from '@omnara/react'
import type { Agent, AgentSubagentTreeNode } from '@omnara/sdk'
import { type ReactNode, useId, useMemo, useState } from 'react'

import {
  buildSubagentTree,
  isSubagentNodeExpandedByDefault,
  subagentStatusAppearance,
  subagentTreeLabel,
} from '@/components/agents/subagentTree'
import {
  SubagentTreeNodeContent,
  SubagentTreeNodeToggle,
  treeBranchItemClass,
} from '@/components/agents/SubagentTreeRow'
import { Button } from '@/components/ui/button'
import { SidebarGroup, SidebarGroupContent, SidebarGroupLabel } from '@/components/ui/sidebar'
import type { AgentViewMode } from '@/lib/agent-view-mode'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { cn } from '@/lib/utils'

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
  const query = useAgentSubagents(orgId, projectId, agent.id)
  const tree = useMemo(
    () => (query.data ? buildSubagentTree(query.data, agent) : undefined),
    [query.data, agent],
  )

  if (query.isPending) {
    if (agent.parent_agent_id === undefined) return null
    return (
      <SubagentTreeGroup>
        <p className="text-muted-foreground truncate py-1.5 text-sm">Loading…</p>
      </SubagentTreeGroup>
    )
  }

  if (query.isError && query.data === undefined) {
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
            disabled={query.isFetching}
            onClick={() => {
              void query.refetch()
            }}
          >
            Retry
          </Button>
        </div>
      </SubagentTreeGroup>
    )
  }

  if (!tree?.hasSubagents) return null

  return (
    <SubagentTreeGroup>
      <SubagentTreeBody
        key={tree.rootNode.id}
        view={view}
        rootNode={tree.rootNode}
        childrenByParent={tree.childrenByParent}
        ancestorIds={tree.ancestorIds}
        currentAgentId={agent.id}
        truncated={query.data.truncated}
        shownCount={query.data.agents.length}
        totalCount={query.data.total_count}
      />
    </SubagentTreeGroup>
  )
}

interface ExpansionOverrides {
  /** The agent being viewed when these overrides were last reconciled. */
  agentId: string
  overrides: ReadonlyMap<string, boolean>
}

interface SubagentTreeSharedProps {
  view: AgentViewMode
  currentAgentId: string
  childrenByParent: ReadonlyMap<string, readonly AgentSubagentTreeNode[]>
  isExpanded: (nodeId: string) => boolean
  onToggle: (nodeId: string) => void
}

function SubagentTreeBody({
  view,
  rootNode,
  childrenByParent,
  ancestorIds,
  currentAgentId,
  truncated,
  shownCount,
  totalCount,
}: {
  view: AgentViewMode
  rootNode: AgentSubagentTreeNode
  childrenByParent: ReadonlyMap<string, readonly AgentSubagentTreeNode[]>
  ancestorIds: ReadonlySet<string>
  currentAgentId: string
  truncated: boolean
  shownCount: number
  totalCount: number
}) {
  const [expansion, setExpansion] = useState<ExpansionOverrides>(() => ({
    agentId: currentAgentId,
    overrides: new Map(),
  }))

  // Opening another agent in this tree (a link, or browser Back/Forward) must reveal
  // it, so drop manual collapses on its path while keeping those elsewhere.
  let overrides = expansion.overrides
  if (expansion.agentId !== currentAgentId) {
    const next = new Map(overrides)
    for (const nodeId of [rootNode.id, ...ancestorIds, currentAgentId]) next.delete(nodeId)
    overrides = next
    setExpansion({ agentId: currentAgentId, overrides: next })
  }

  function expandedByDefault(nodeId: string) {
    return isSubagentNodeExpandedByDefault(nodeId, rootNode.id, ancestorIds, currentAgentId)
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
    view,
    currentAgentId,
    childrenByParent,
    isExpanded,
    onToggle: toggleNode,
  }

  return (
    <div className="min-w-0 py-0.5">
      <ul aria-label="Subagent tree" className="min-w-0">
        <SubagentTreeNodeView node={rootNode} isRoot shared={shared} />
      </ul>
      {truncated && (
        <p className="text-muted-foreground pt-1.5 text-xs">
          Showing {shownCount} most recent of {totalCount} agents.
        </p>
      )}
    </div>
  )
}

function SubagentTreeNodeView({
  node,
  isRoot,
  shared,
}: {
  node: AgentSubagentTreeNode
  isRoot: boolean
  shared: SubagentTreeSharedProps
}) {
  const childrenListId = useId()
  const childrenNodes = shared.childrenByParent.get(node.id) ?? []
  const hasChildren = childrenNodes.length > 0
  const expanded = hasChildren && shared.isExpanded(node.id)
  const isCurrent = node.id === shared.currentAgentId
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
          collapsedChildCount={hasChildren && !expanded ? String(childrenNodes.length) : undefined}
        />
      </div>

      {expanded && (
        <ul id={childrenListId} className="ml-[0.875rem] pl-3">
          {childrenNodes.map((child) => (
            <SubagentTreeNodeView key={child.id} node={child} isRoot={false} shared={shared} />
          ))}
        </ul>
      )}
    </li>
  )
}
