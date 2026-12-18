import {
  isAgentActive,
  SUBAGENT_PAGE_SIZE,
  useAgentSubagentBranch,
  useAgentSubagents,
} from '@omnara/react'
import type { Agent, AgentSubagentTreeNode } from '@omnara/sdk'
import { type ReactNode, useId, useMemo, useState } from 'react'

import {
  buildSubagentTree,
  type BuiltSubagentTree,
  subagentStatusAppearance,
  subagentTreeLabel,
  withPathChild,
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

function TreeLinkButton({
  disabled,
  onClick,
  children,
}: {
  disabled: boolean
  onClick: () => void
  children: ReactNode
}) {
  return (
    <Button
      ref={registerViewOnlyControl}
      variant="link"
      size="sm"
      className="h-auto shrink-0 p-0"
      disabled={disabled}
      onClick={onClick}
    >
      {children}
    </Button>
  )
}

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
  const query = useAgentSubagents(orgId, projectId, agent.id, { agentActive: isAgentActive(agent) })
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
          <TreeLinkButton disabled={query.isFetching} onClick={() => void query.refetch()}>
            Retry
          </TreeLinkButton>
        </div>
      </SubagentTreeGroup>
    )
  }

  if (!tree?.rootNode.has_subagents) return null

  return (
    <SubagentTreeGroup>
      <SubagentTreeBody
        key={tree.rootNode.id}
        orgId={orgId}
        projectId={projectId}
        view={view}
        tree={tree}
        currentAgentId={agent.id}
      />
    </SubagentTreeGroup>
  )
}

interface SubagentTreeShared {
  orgId: string
  projectId: string
  view: AgentViewMode
  currentAgentId: string
  tree: BuiltSubagentTree
  isExpanded: (nodeId: string) => boolean
  onToggle: (nodeId: string) => void
}

function SubagentTreeBody({
  orgId,
  projectId,
  view,
  tree,
  currentAgentId,
}: {
  orgId: string
  projectId: string
  view: AgentViewMode
  tree: BuiltSubagentTree
  currentAgentId: string
}) {
  const [expansion, setExpansion] = useState(() => ({
    agentId: currentAgentId,
    overrides: new Map<string, boolean>(),
  }))

  let overrides = expansion.overrides
  if (expansion.agentId !== currentAgentId) {
    overrides = new Map(overrides)
    for (const nodeId of [...tree.ancestorIds, currentAgentId]) overrides.delete(nodeId)
    setExpansion({ agentId: currentAgentId, overrides })
  }

  const expandedByDefault = (nodeId: string) =>
    nodeId === currentAgentId || tree.ancestorIds.has(nodeId)

  const shared: SubagentTreeShared = {
    orgId,
    projectId,
    view,
    currentAgentId,
    tree,
    isExpanded: (nodeId) => overrides.get(nodeId) ?? expandedByDefault(nodeId),
    onToggle: (nodeId) => {
      setExpansion((previous) => {
        const next = new Map(previous.overrides)
        next.set(nodeId, !(previous.overrides.get(nodeId) ?? expandedByDefault(nodeId)))
        return { agentId: previous.agentId, overrides: next }
      })
    },
  }

  return (
    <div className="min-w-0 overflow-x-auto py-0.5">
      <ul aria-label="Subagent tree" className="min-w-0">
        <SubagentTreeNodeView node={tree.rootNode} isRoot shared={shared} />
      </ul>
    </div>
  )
}

function useSubagentChildren(node: AgentSubagentTreeNode, shared: SubagentTreeShared) {
  const [pagedInBranch, setPagedInBranch] = useState(false)
  const { tree } = shared
  const treeNextCursor = tree.nextCursorByParent.get(node.id)
  const inTreeResponse = treeNextCursor !== undefined
  const usesBranchQuery = !inTreeResponse || pagedInBranch
  const expanded = shared.isExpanded(node.id)
  const branch = useAgentSubagentBranch(shared.orgId, shared.projectId, node.id, {
    enabled: node.has_subagents && expanded && usesBranchQuery,
    limit: inTreeResponse ? SUBAGENT_PAGE_SIZE * 2 : SUBAGENT_PAGE_SIZE,
    parentActive: isAgentActive(node),
  })
  const branchChildren = usesBranchQuery
    ? branch.data?.pages.flatMap((page) => page.agents)
    : undefined
  const children = withPathChild(
    branchChildren ?? tree.childrenByParent.get(node.id) ?? [],
    tree.pathChildByParent.get(node.id),
    tree.currentNode,
  )
  return {
    expanded,
    children,
    hasMore: branchChildren ? branch.hasNextPage : Boolean(treeNextCursor),
    loading: usesBranchQuery && branch.isPending,
    loadingMore: usesBranchQuery && (branch.isPending || branch.isFetching),
    error: usesBranchQuery && branch.isError,
    retrying: usesBranchQuery && (branch.isFetching || branch.isFetchingNextPage),
    retry: () => {
      if (branch.isFetchNextPageError) void branch.fetchNextPage({ cancelRefetch: false })
      else void branch.refetch()
    },
    showMore: () => {
      if (!usesBranchQuery) {
        setPagedInBranch(true)
        return
      }
      if (!branch.isFetching) void branch.fetchNextPage({ cancelRefetch: false })
    },
  }
}

function SubagentBranchStatus({ branch }: { branch: ReturnType<typeof useSubagentChildren> }) {
  const rowClass = cn(treeBranchItemClass, 'flex items-center gap-2 py-1 pl-1 text-xs')
  if (branch.error) {
    return (
      <li className={rowClass}>
        <span role="alert" className="text-destructive truncate">
          Could not load subagents.
        </span>
        <TreeLinkButton disabled={branch.retrying} onClick={branch.retry}>
          Retry
        </TreeLinkButton>
      </li>
    )
  }
  if (branch.loading && branch.children.length === 0) {
    return <li className={cn(rowClass, 'text-muted-foreground')}>Loading…</li>
  }
  if (!branch.hasMore) return null
  return (
    <li className={rowClass}>
      <TreeLinkButton disabled={branch.loadingMore} onClick={branch.showMore}>
        Show more
      </TreeLinkButton>
    </li>
  )
}

function SubagentTreeNodeView({
  node,
  isRoot,
  shared,
}: {
  node: AgentSubagentTreeNode
  isRoot: boolean
  shared: SubagentTreeShared
}) {
  const childrenListId = useId()
  const branch = useSubagentChildren(node, shared)
  const { children, expanded } = branch
  const hasChildren = node.has_subagents || children.length > 0
  const showChildren = hasChildren && expanded
  const isCurrent = node.id === shared.currentAgentId
  const label = subagentTreeLabel(node)
  const status = subagentStatusAppearance(node)
  const collapsedChildCount =
    hasChildren && !expanded && children.length > 0
      ? `${children.length}${branch.hasMore ? '+' : ''}`
      : undefined

  return (
    <li className={isRoot ? 'relative' : treeBranchItemClass}>
      <div
        className={cn(
          'relative flex min-w-40 items-start gap-1 rounded-md py-1 pr-1.5 pl-1 transition-colors',
          isCurrent
            ? 'bg-sidebar-accent text-sidebar-accent-foreground'
            : 'hover:bg-sidebar-accent/60',
        )}
      >
        <SubagentTreeNodeToggle
          hasChildren={hasChildren}
          expanded={showChildren}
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

      {showChildren && (
        <ul id={childrenListId} className="ml-[0.875rem] pl-3">
          {children.map((child) => (
            <SubagentTreeNodeView key={child.id} node={child} isRoot={false} shared={shared} />
          ))}
          <SubagentBranchStatus branch={branch} />
        </ul>
      )}
    </li>
  )
}
