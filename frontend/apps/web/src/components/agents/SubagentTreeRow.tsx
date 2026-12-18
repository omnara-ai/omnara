import { isAgentActive } from '@omnara/react'
import type { AgentSubagentTreeNode } from '@omnara/sdk'
import { Link } from '@tanstack/react-router'

import { AgentIcon } from '@/components/agents/AgentIcon'
import { agentLastActiveAt, subagentStatusAppearance } from '@/components/agents/subagentTree'
import { ChevronRight } from '@/components/icons'
import { agentIcon } from '@/lib/agent-icon'
import { type AgentViewMode, agentViewPaths } from '@/lib/agent-view-mode'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { formatDateTime, formatTimeAgo } from '@/lib/format'
import { cn } from '@/lib/utils'

export const treeBranchItemClass =
  "relative before:bg-border before:pointer-events-none before:absolute before:top-0 before:bottom-0 before:-left-3 before:w-px before:content-[''] last:before:bottom-auto last:before:h-[calc(0.875rem+1px)] after:bg-border after:pointer-events-none after:absolute after:top-[0.875rem] after:-left-3 after:h-px after:w-2.5 after:content-['']"

export function SubagentTreeNodeToggle({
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

export function SubagentTreeNodeContent({
  node,
  view,
  label,
  isCurrent,
  collapsedChildCount,
}: {
  node: AgentSubagentTreeNode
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
