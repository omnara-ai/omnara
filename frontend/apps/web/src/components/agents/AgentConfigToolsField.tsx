import type {
  CompiledTool,
  ResolvedAgentConfigTool,
  ToolCatalog,
  ToolCatalogEntry,
} from '@omnara/sdk'
import { type ReactNode, useState } from 'react'

import {
  type PermissionSelection,
  permissionSelection,
} from '@/components/agents/agentConfigBasicExtract'
import { AgentConfigSectionCard } from '@/components/agents/AgentConfigSectionCard'
import { PermissionModeGroup } from '@/components/agents/PermissionModeGroup'
import {
  disabledPermissionOption,
  permissionModeOptions,
  savedPermissionOption,
} from '@/components/agents/permissionModeOptions'
import { ChevronDownIcon, PlusIcon, Trash2Icon } from '@/components/icons'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { cn } from '@/lib/utils'

export interface BasicTool {
  name: string
  enabled?: boolean
  permission: PermissionSelection | null
  deferred?: boolean
}

interface ToolRowValue {
  name: string
  type?: CompiledTool['type']
  description?: string
  enabled?: boolean
  permission: { mode: string } | null
}

const toolDescriptions = new Map([
  ['run_command', 'Run shell commands on an attached machine.'],
  ['write_process', 'Send input to a command that is still running.'],
  ['stop_process', 'Stop a command that is still running.'],
  ['watch_process', 'Get a message when a running command prints matching output.'],
  ['read_process', 'Read output from a command, including after it finishes.'],
  ['list_processes', 'List commands and processes that are currently running.'],
  ['create_machine', 'Create another machine for the agent to use.'],
  ['delete_machine', 'Delete a machine created for the agent.'],
  ['list_machines', 'List the machines and machine pools available to the agent.'],
  ['inspect_machine', 'View details about a machine available to the agent.'],
  ['storage_list', 'List files and directories in Omnara matching a glob.'],
  ['storage_read', 'Read a text or image file stored in Omnara.'],
  ['storage_search', 'Search text in files stored in Omnara.'],
  ['storage_write', 'Create or edit a memory text file.'],
  ['storage_upload', 'Copy a file from an attached machine into Omnara.'],
  ['storage_download', 'Copy a file stored in Omnara to an attached machine.'],
  ['ask_question', 'Ask the user a question and wait for their response.'],
  ['web_search', 'Search the public web for current information.'],
  ['web_fetch', 'Read the contents of a public webpage.'],
  ['get_current_time', 'Check the current date and time.'],
  ['create_scheduled_message', 'Schedule a message to itself for a later time.'],
  ['list_scheduled_messages', 'List the messages it has scheduled for itself.'],
  ['delete_scheduled_message', 'Delete a message it scheduled for itself.'],
])

export function AgentConfigToolsField({
  catalog,
  tools,
  resolvedTools,
  reservedNames = [],
  savedTools,
  onToolsChange,
  onAddCustomTool,
  children,
}: {
  catalog?: ToolCatalog
  tools: BasicTool[]
  reservedNames?: string[]
  resolvedTools?: Pick<ResolvedAgentConfigTool, 'name' | 'enabled' | 'type'>[]
  savedTools?: Record<string, CompiledTool>
  onToolsChange: (tools: BasicTool[]) => void
  onAddCustomTool?: () => void
  children?: ReactNode
}) {
  const catalogTools = catalog?.built_in_tools ?? []
  const catalogByName = new Map(catalogTools.map((entry) => [entry.name, entry]))
  const implicit = (tool: ToolRowValue) =>
    tool.type !== 'custom' && catalogByName.get(tool.name)?.implicit === true
  const reserved = new Set(reservedNames)
  const configured = new Set(tools.map((tool) => tool.name))
  const saved = savedTools && Object.entries(savedTools).map(([name, tool]) => ({ name, ...tool }))
  const displayedTools: ToolRowValue[] = saved ?? [
    ...tools.filter((tool) => !reserved.has(tool.name)),
    ...(resolvedTools ?? [])
      .filter(
        (tool) => tool.type !== 'custom' && !reserved.has(tool.name) && !configured.has(tool.name),
      )
      .map((tool) => ({ name: tool.name, enabled: tool.enabled, permission: null })),
  ]
  const includedTools = displayedTools.filter(implicit).sort((a, b) => a.name.localeCompare(b.name))
  const visibleTools = saved
    ? saved
        .filter((tool) => !implicit(tool))
        .sort((a, b) => Number(a.type === 'custom') - Number(b.type === 'custom'))
    : catalog
      ? tools.filter((tool) => !implicit(tool))
      : []
  const availableTools = catalogTools.filter(
    (entry) => !reserved.has(entry.name) && !entry.implicit && !configured.has(entry.name),
  )
  function setPermission(name: string, mode: string) {
    const current = tools.find((tool) => tool.name === name)
    const updated = {
      ...current,
      name,
      enabled: mode === 'disabled' ? false : undefined,
      permission: mode === 'disabled' ? (current?.permission ?? null) : { mode, parameters: {} },
    }
    onToolsChange(
      current ? tools.map((tool) => (tool.name === name ? updated : tool)) : [...tools, updated],
    )
  }

  function renderTool(tool: ToolRowValue) {
    const included = implicit(tool)
    const canDisable = included
      ? tool.name !== 'tool_search' ||
        configured.has(tool.name) ||
        (!!saved && tool.enabled === false)
      : tool.enabled === false
    return (
      <AgentConfigToolRow
        key={tool.name}
        tool={tool}
        catalog={catalog}
        allowDisable={canDisable}
        onPermissionChange={
          saved
            ? undefined
            : (mode) => {
                setPermission(tool.name, mode)
              }
        }
        onRemove={
          included
            ? undefined
            : () => {
                onToolsChange(tools.filter((current) => current.name !== tool.name))
              }
        }
      />
    )
  }

  return (
    <AgentConfigSectionCard
      title="Tools"
      action={
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              type="button"
              size="icon"
              variant="ghost"
              className="text-muted-foreground size-10 sm:size-8"
              disabled={availableTools.length === 0 && !onAddCustomTool}
              aria-label="Add tools"
            >
              <PlusIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="max-h-72 overflow-y-auto">
            {availableTools.map((entry) => (
              <DropdownMenuItem
                key={entry.name}
                onSelect={() => {
                  onToolsChange([
                    ...tools,
                    {
                      name: entry.name,
                      permission: permissionSelection(entry.default_permission),
                    },
                  ])
                }}
              >
                {entry.name}
              </DropdownMenuItem>
            ))}
            {onAddCustomTool && (
              <>
                {availableTools.length > 0 && <DropdownMenuSeparator />}
                <DropdownMenuItem onSelect={onAddCustomTool}>Custom tool</DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      }
    >
      {visibleTools.length > 0 && <div>{visibleTools.map(renderTool)}</div>}
      {children}
      <AgentConfigIncludedTools defaultOpen={saved !== undefined}>
        {includedTools.map(renderTool)}
      </AgentConfigIncludedTools>
    </AgentConfigSectionCard>
  )
}

export function AgentConfigToolRow({
  tool,
  catalog,
  onPermissionChange,
  onRemove,
  onEdit,
  permissionDisabled,
  allowDisable = tool.enabled === false,
}: {
  tool: ToolRowValue
  catalog?: ToolCatalog
  onPermissionChange?: (mode: string) => void
  onRemove?: () => void
  onEdit?: () => void
  permissionDisabled?: boolean
  allowDisable?: boolean
}) {
  const entry =
    tool.type === 'custom'
      ? catalog && { name: tool.name, description: '', ...catalog.custom_tool_permissions }
      : catalog?.built_in_tools.find((item) => item.name === tool.name)
  return (
    <div
      className={cn(
        'relative flex flex-wrap items-center justify-end gap-2 px-4 py-2.5 sm:flex-nowrap sm:gap-3 sm:px-5',
        onEdit && 'hover:bg-muted/50',
      )}
    >
      <ToolName tool={tool} entry={entry} onEdit={onEdit} />
      <div className="relative flex items-center gap-2 sm:gap-3">
        <PermissionModeSelect
          tool={tool}
          entry={entry}
          allowDisable={allowDisable}
          disabled={permissionDisabled}
          onChange={onPermissionChange}
        />
        {onRemove && (
          <Button
            type="button"
            size="icon"
            variant="ghost"
            aria-label={`Remove ${tool.name}`}
            onClick={onRemove}
          >
            <Trash2Icon />
          </Button>
        )}
      </div>
    </div>
  )
}

function AgentConfigIncludedTools({
  defaultOpen = false,
  children,
}: {
  defaultOpen?: boolean
  children: ReactNode[]
}) {
  if (children.length === 0) return null
  return (
    <Collapsible defaultOpen={defaultOpen} className="border-y last:border-b-0">
      <Tooltip>
        <CollapsibleTrigger asChild>
          <TooltipTrigger className="text-muted-foreground group flex w-fit items-center gap-2 px-4 py-3 text-left text-sm sm:px-5">
            <ChevronDownIcon className="size-4 transition-transform group-data-[state=open]:rotate-180" />
            Built-in tools
          </TooltipTrigger>
        </CollapsibleTrigger>
        <TooltipContent
          side="right"
          className="max-w-xs px-4 py-2 text-left text-sm leading-relaxed text-wrap"
        >
          Tools added automatically based on the agent&apos;s configuration.
        </TooltipContent>
      </Tooltip>
      <CollapsibleContent className="collapsible-animate-height">{children}</CollapsibleContent>
    </Collapsible>
  )
}

function PermissionModeSelect({
  tool,
  entry,
  allowDisable = false,
  disabled = false,
  onChange,
}: {
  tool: ToolRowValue
  entry?: ToolCatalogEntry
  allowDisable?: boolean
  disabled?: boolean
  onChange?: (mode: string) => void
}) {
  const permissionMode = tool.permission?.mode ?? entry?.default_permission.mode ?? ''
  const options = permissionModeOptions(entry?.permission_modes, permissionMode)
  if (!onChange && permissionMode && !options.some((option) => option.value === permissionMode)) {
    options.push(savedPermissionOption(permissionMode))
  }
  return (
    <PermissionModeGroup
      label={`${tool.name} permission`}
      options={allowDisable ? [...options, disabledPermissionOption] : options}
      value={tool.enabled === false ? 'disabled' : permissionMode}
      disabled={!onChange || disabled || entry == null || (!allowDisable && options.length === 1)}
      onChange={(mode) => onChange?.(mode)}
    />
  )
}

function ToolName({
  tool,
  entry,
  onEdit,
}: {
  tool: ToolRowValue
  entry?: ToolCatalogEntry
  onEdit?: () => void
}) {
  const [open, setOpen] = useState(false)
  const { name } = tool
  const description = tool.description?.length
    ? tool.description
    : onEdit
      ? 'Click to edit this custom tool’s definition.'
      : (toolDescriptions.get(name) ?? entry?.description)
  return (
    <div
      className="-my-2.5 flex min-w-0 flex-1 basis-full items-center gap-2 self-stretch py-2.5 sm:basis-auto"
      onPointerEnter={() => {
        setOpen(true)
      }}
      onPointerLeave={() => {
        setOpen(false)
      }}
    >
      {description ? (
        <Tooltip open={open}>
          <TooltipTrigger asChild>
            <button
              type="button"
              className={cn(
                'bg-muted inline-flex max-w-full min-w-0 items-center rounded-md px-2 py-1 text-left font-mono text-xs outline-none',
                onEdit
                  ? 'focus-visible:after:ring-ring cursor-pointer after:absolute after:inset-0 focus-visible:after:ring-2 focus-visible:after:ring-inset'
                  : 'cursor-default focus-visible:ring-2',
              )}
              aria-label={`${onEdit ? 'Edit' : 'About'} ${name}`}
              aria-haspopup={onEdit ? 'dialog' : undefined}
              onClick={onEdit}
              onFocus={() => {
                setOpen(true)
              }}
              onBlur={() => {
                setOpen(false)
              }}
            >
              <span className="truncate">{name}</span>
            </button>
          </TooltipTrigger>
          <TooltipContent side="right" className="max-w-sm px-4 py-2 text-sm leading-relaxed">
            {description}
          </TooltipContent>
        </Tooltip>
      ) : (
        <span className="bg-muted truncate rounded-md px-2 py-1 font-mono text-xs">{name}</span>
      )}
      {tool.type === 'custom' && (
        <Badge variant="outline" className="text-muted-foreground">
          Custom
        </Badge>
      )}
    </div>
  )
}
