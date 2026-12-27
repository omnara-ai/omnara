import { isAgentActive, useAgentSubagents } from '@omnara/react'
import type { Agent, AgentSubagentTreeNode } from '@omnara/sdk'
import { type ReactNode, useId, useMemo, useState } from 'react'

import {
  agentAsTreeNode,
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

const emptyAncestors: readonly AgentSubagentTreeNode[] = []

export function AgentSubagentTree({
  orgId,
  projectId,
  agent,
  ancestors = emptyAncestors,
  view,
}: {
  orgId: string
  projectId: string
  agent: Agent
  ancestors?: readonly AgentSubagentTreeNode[]
  view: AgentViewMode
}) {
  const currentNode = useMemo(() => agentAsTreeNode(agent), [agent])
  const lineage = useMemo(() => [...ancestors, currentNode], [ancestors, currentNode])
  const rootNode = lineage[0] ?? currentNode
  const ancestorIds = useMemo(() => new Set(ancestors.map((item) => item.id)), [ancestors])
  const pathChildByParent = useMemo(() => {
    const map = new Map<string, AgentSubagentTreeNode>()
    for (let index = 0; index < lineage.length - 1; index += 1) {
      const parent = lineage[index]
      const child = lineage[index + 1]
      if (parent && child) map.set(parent.id, child)
    }
    return map
  }, [lineage])

  return (
    <SubagentTreeRoot
      key={rootNode.id}
      orgId={orgId}
      projectId={projectId}
      view={view}
      rootNode={rootNode}
      currentNode={currentNode}
      hasAncestors={ancestors.length > 0}
      ancestorIds={ancestorIds}
      pathChildByParent={pathChildByParent}
    />
  )
}

type SubagentsQueryResult = ReturnType<typeof useAgentSubagents>

interface SubagentTreeShared {
  orgId: string
  projectId: string
  view: AgentViewMode
  currentNode: AgentSubagentTreeNode
  pathChildByParent: ReadonlyMap<string, AgentSubagentTreeNode>
  isExpanded: (nodeId: string) => boolean
  onToggle: (nodeId: string) => void
}

function SubagentTreeRoot({
  orgId,
  projectId,
  view,
  rootNode,
  currentNode,
  hasAncestors,
  ancestorIds,
  pathChildByParent,
}: {
  orgId: string
  projectId: string
  view: AgentViewMode
  rootNode: AgentSubagentTreeNode
  currentNode: AgentSubagentTreeNode
  hasAncestors: boolean
  ancestorIds: ReadonlySet<string>
  pathChildByParent: ReadonlyMap<string, AgentSubagentTreeNode>
}) {
  const [expansion, setExpansion] = useState(() => ({
    agentId: currentNode.id,
    overrides: new Map<string, boolean>(),
  }))

  let overrides = expansion.overrides
  if (expansion.agentId !== currentNode.id) {
    overrides = new Map(overrides)
    for (const nodeId of [rootNode.id, ...ancestorIds, currentNode.id]) {
      if (overrides.get(nodeId) === false) overrides.delete(nodeId)
    }
    setExpansion({ agentId: currentNode.id, overrides })
  }

  const expandedByDefault = (nodeId: string) =>
    nodeId === rootNode.id || nodeId === currentNode.id || ancestorIds.has(nodeId)
  const isExpanded = (nodeId: string) => overrides.get(nodeId) ?? expandedByDefault(nodeId)

  const rootHasKnownSubagents =
    hasAncestors || rootNode.has_subagents || rootNode.activity.working_subagents.count > 0
  const rootQuery = useAgentSubagents(orgId, projectId, rootNode.id, {
    enabled: true,
    parentActive: isAgentActive(rootNode),
    hasKnownSubagents: rootHasKnownSubagents,
    selectedAgentID: currentNode.id,
  })
  const rootLoaded = rootQuery.data?.pages.flatMap((page) => page.data) ?? []

  if (!hasAncestors && rootLoaded.length === 0 && !rootQuery.isError) {
    return null
  }

  if (!hasAncestors && rootQuery.isError && rootLoaded.length === 0) {
    return (
      <SubagentTreeGroup>
        <div className="flex items-center justify-between gap-2 py-1.5 text-sm">
          <p role="alert" className="text-destructive truncate">
            Could not load the subagent tree.
          </p>
          <TreeLinkButton disabled={rootQuery.isFetching} onClick={() => void rootQuery.refetch()}>
            Retry
          </TreeLinkButton>
        </div>
      </SubagentTreeGroup>
    )
  }

  const shared: SubagentTreeShared = {
    orgId,
    projectId,
    view,
    currentNode,
    pathChildByParent,
    isExpanded,
    onToggle: (nodeId) => {
      setExpansion((previous) => {
        const next = new Map(previous.overrides)
        next.set(nodeId, !(previous.overrides.get(nodeId) ?? expandedByDefault(nodeId)))
        return { agentId: previous.agentId, overrides: next }
      })
    },
  }

  return (
    <SubagentTreeGroup>
      <div className="min-w-0 overflow-x-auto py-0.5">
        <ul aria-label="Subagent tree" className="min-w-0">
          <SubagentTreeNodeView
            node={rootNode}
            isRoot
            query={rootQuery}
            queryEnabled
            shared={shared}
          />
        </ul>
      </div>
    </SubagentTreeGroup>
  )
}

function SubagentChildNode({
  node,
  shared,
}: {
  node: AgentSubagentTreeNode
  shared: SubagentTreeShared
}) {
  const expanded = shared.isExpanded(node.id)
  const isCurrent = node.id === shared.currentNode.id
  const [discoveredChildren, setDiscoveredChildren] = useState(false)
  const hasKnownSubagents =
    node.has_subagents || node.activity.working_subagents.count > 0 || discoveredChildren
  const enabled = expanded && (hasKnownSubagents || isCurrent)
  const onPath = isCurrent || shared.pathChildByParent.has(node.id)
  const query = useAgentSubagents(shared.orgId, shared.projectId, node.id, {
    enabled,
    parentActive: isAgentActive(node),
    hasKnownSubagents,
    selectedAgentID: onPath ? shared.currentNode.id : undefined,
  })
  if (!discoveredChildren && (query.data?.pages[0]?.data.length ?? 0) > 0) {
    setDiscoveredChildren(true)
  }
  return (
    <SubagentTreeNodeView
      node={node}
      isRoot={false}
      query={query}
      queryEnabled={enabled}
      shared={shared}
    />
  )
}

function SubagentBranchStatus({
  query,
  hasChildren,
}: {
  query: SubagentsQueryResult
  hasChildren: boolean
}) {
  const rowClass = cn(treeBranchItemClass, 'flex items-center gap-2 py-1 pl-1 text-xs')
  if (query.isError) {
    return (
      <li className={rowClass}>
        <span role="alert" className="text-destructive truncate">
          Could not load subagents.
        </span>
        <TreeLinkButton
          disabled={query.isFetching || query.isFetchingNextPage}
          onClick={() => {
            if (query.isFetchNextPageError) void query.fetchNextPage({ cancelRefetch: false })
            else void query.refetch()
          }}
        >
          Retry
        </TreeLinkButton>
      </li>
    )
  }
  if (query.isPending && !hasChildren) {
    return <li className={cn(rowClass, 'text-muted-foreground')}>Loading…</li>
  }
  if (!query.hasNextPage) return null
  return (
    <li className={rowClass}>
      <TreeLinkButton
        disabled={query.isFetching}
        onClick={() => {
          if (!query.isFetching) void query.fetchNextPage({ cancelRefetch: false })
        }}
      >
        Show more
      </TreeLinkButton>
    </li>
  )
}

function collapsedCountLabel(
  hasChildren: boolean,
  expanded: boolean,
  count: number,
  hasNextPage: boolean,
) {
  if (!hasChildren || expanded || count === 0) return undefined
  return `${count}${hasNextPage ? '+' : ''}`
}

function SubagentBranchList({
  id,
  showChildren,
  nodes,
  query,
  queryEnabled,
  shared,
}: {
  id: string
  showChildren: boolean
  nodes: readonly AgentSubagentTreeNode[]
  query: SubagentsQueryResult
  queryEnabled: boolean
  shared: SubagentTreeShared
}) {
  return (
    <ul id={id} className="ml-[0.875rem] pl-3">
      {showChildren &&
        nodes.map((child) => <SubagentChildNode key={child.id} node={child} shared={shared} />)}
      {queryEnabled && <SubagentBranchStatus query={query} hasChildren={nodes.length > 0} />}
    </ul>
  )
}

function SubagentTreeNodeView({
  node,
  isRoot,
  query,
  queryEnabled,
  shared,
}: {
  node: AgentSubagentTreeNode
  isRoot: boolean
  query: SubagentsQueryResult
  queryEnabled: boolean
  shared: SubagentTreeShared
}) {
  const childrenListId = useId()
  const expanded = shared.isExpanded(node.id)
  const loaded = query.data?.pages.flatMap((page) => page.data) ?? []
  const children = withPathChild(loaded, shared.pathChildByParent.get(node.id), shared.currentNode)
  const hasChildren =
    node.has_subagents || node.activity.working_subagents.count > 0 || children.length > 0
  const showChildren = hasChildren && expanded
  const showBranch = showChildren || (queryEnabled && expanded && query.isError)
  const isCurrent = node.id === shared.currentNode.id
  const label = subagentTreeLabel(node)
  const status = subagentStatusAppearance(node)
  const collapsedChildCount = collapsedCountLabel(
    hasChildren,
    expanded,
    children.length,
    query.hasNextPage,
  )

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

      {showBranch && (
        <SubagentBranchList
          id={childrenListId}
          showChildren={showChildren}
          nodes={children}
          query={query}
          queryEnabled={queryEnabled}
          shared={shared}
        />
      )}
    </li>
  )
}
