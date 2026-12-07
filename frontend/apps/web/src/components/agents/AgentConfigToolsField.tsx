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
  onToolsChange,
  onAddCustomTool,
  children,
}: {
  catalog?: ToolCatalog
  tools: BasicTool[]
  reservedNames?: string[]
  resolvedTools?: Pick<ResolvedAgentConfigTool, 'name' | 'enabled' | 'type'>[]
  onToolsChange: (tools: BasicTool[]) => void
  onAddCustomTool?: () => void
  children?: ReactNode
}) {
  const catalogTools = catalog?.built_in_tools ?? []
  const catalogByName = new Map(catalogTools.map((entry) => [entry.name, entry]))
  const reserved = new Set(reservedNames)
  const configured = new Set(tools.map((tool) => tool.name))
  const displayedTools: BasicTool[] = [
    ...tools.filter((tool) => !reserved.has(tool.name)),
    ...(resolvedTools ?? [])
      .filter(
        (tool) => tool.type !== 'custom' && !reserved.has(tool.name) && !configured.has(tool.name),
      )
      .map((tool) => ({ name: tool.name, enabled: tool.enabled, permission: null })),
  ]
  const includedTools = displayedTools
    .filter((tool) => catalogByName.get(tool.name)?.implicit)
    .sort((a, b) => a.name.localeCompare(b.name))
  const visibleTools = catalog
    ? tools.filter((tool) => !catalogByName.get(tool.name)?.implicit)
    : []
  const availableTools = catalogTools.filter(
    (entry) => !reserved.has(entry.name) && !entry.implicit && !configured.has(entry.name),
  )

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
      {visibleTools.length > 0 ? (
        <div>
          {visibleTools.map((tool) => {
            const entry = catalogByName.get(tool.name)
            return (
              <AgentConfigToolRow
                key={tool.name}
                tool={tool}
                entry={entry}
                onPermissionChange={(mode) => {
                  onToolsChange(
                    tools.map((currentTool) =>
                      currentTool.name === tool.name
                        ? {
                            ...currentTool,
                            enabled: mode === 'disabled' ? false : undefined,
                            permission:
                              mode === 'disabled'
                                ? currentTool.permission
                                : { mode, parameters: {} },
                          }
                        : currentTool,
                    ),
                  )
                }}
                onRemove={() => {
                  onToolsChange(tools.filter((currentTool) => currentTool.name !== tool.name))
                }}
              />
            )
          })}
        </div>
      ) : null}
      {children}
      <AgentConfigIncludedTools
        catalog={catalog}
        tools={includedTools}
        configured={configured}
        onToolChange={(updated) => {
          onToolsChange(
            tools.some((tool) => tool.name === updated.name)
              ? tools.map((tool) => (tool.name === updated.name ? updated : tool))
              : [...tools, updated],
          )
        }}
      />
    </AgentConfigSectionCard>
  )
}

export function AgentConfigToolRow({
  tool,
  entry,
  onPermissionChange,
  onRemove,
  onEdit,
  permissionDisabled,
  allowDisable = tool.enabled === false,
}: {
  tool: BasicTool
  entry?: ToolCatalogEntry
  onPermissionChange: (mode: string) => void
  onRemove?: () => void
  onEdit?: () => void
  permissionDisabled?: boolean
  allowDisable?: boolean
}) {
  return (
    <div
      className={cn(
        'relative flex flex-wrap items-center justify-end gap-2 px-4 py-2.5 sm:flex-nowrap sm:gap-3 sm:px-5',
        onEdit && 'hover:bg-muted/50',
      )}
    >
      <ToolName name={tool.name} entry={entry} onEdit={onEdit} />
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

export function AgentConfigToolSummary({
  name,
  tool,
  catalog,
}: {
  name: string
  tool: CompiledTool
  catalog?: ToolCatalog
}) {
  const custom = tool.type === 'custom'
  const description = custom ? tool.description : toolDescriptions.get(name)
  const modes = custom
    ? catalog?.custom_tool_permissions.permission_modes
    : catalog?.built_in_tools.find((entry) => entry.name === name)?.permission_modes
  const permission = permissionModeOptions(modes, tool.permission.mode).find(
    (option) => option.value === tool.permission.mode,
  )
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5 sm:flex-nowrap sm:px-5">
      <div className="flex min-w-0 flex-1 basis-full flex-col gap-1 sm:basis-auto">
        <div className="flex min-w-0 items-center gap-2">
          <span className="bg-muted truncate rounded-md px-2 py-1 font-mono text-xs">{name}</span>
          {custom && (
            <Badge variant="outline" className="text-muted-foreground">
              Custom
            </Badge>
          )}
        </div>
        {description && <p className="text-muted-foreground line-clamp-2 text-sm">{description}</p>}
      </div>
      {permission && (
        <span className="text-muted-foreground flex shrink-0 items-center gap-1.5 text-sm">
          <permission.icon className="size-4.5" aria-hidden="true" />
          {permission.label}
        </span>
      )}
    </li>
  )
}

function AgentConfigIncludedTools({
  catalog,
  tools,
  configured,
  onToolChange,
}: {
  catalog?: ToolCatalog
  tools: BasicTool[]
  configured: ReadonlySet<string>
  onToolChange: (tool: BasicTool) => void
}) {
  if (tools.length === 0) return null
  const catalogByName = new Map(catalog?.built_in_tools.map((entry) => [entry.name, entry]))

  return (
    <Collapsible className="border-y last:border-b-0">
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
      <CollapsibleContent className="collapsible-animate-height">
        {tools.map((tool) => {
          const { name } = tool
          const entry = catalogByName.get(name)
          return (
            <AgentConfigToolRow
              key={name}
              tool={tool}
              entry={entry}
              allowDisable={name !== 'tool_search' || configured.has(name)}
              onPermissionChange={(mode) => {
                onToolChange({
                  ...tool,
                  enabled: mode === 'disabled' ? false : undefined,
                  permission: mode === 'disabled' ? tool.permission : { mode, parameters: {} },
                })
              }}
            />
          )
        })}
      </CollapsibleContent>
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
  tool: BasicTool
  entry?: ToolCatalogEntry
  allowDisable?: boolean
  disabled?: boolean
  onChange: (mode: string) => void
}) {
  const permissionMode = tool.permission?.mode ?? entry?.default_permission.mode ?? ''
  const options = permissionModeOptions(entry?.permission_modes, permissionMode)
  return (
    <PermissionModeGroup
      label={`${tool.name} permission`}
      options={allowDisable ? [...options, disabledPermissionOption] : options}
      value={tool.enabled === false ? 'disabled' : permissionMode}
      disabled={disabled || entry == null || (!allowDisable && options.length === 1)}
      onChange={onChange}
    />
  )
}

function ToolName({
  name,
  entry,
  onEdit,
}: {
  name: string
  entry?: ToolCatalogEntry
  onEdit?: () => void
}) {
  const [open, setOpen] = useState(false)
  const description = onEdit
    ? entry?.description.length
      ? entry.description
      : 'Click to edit this custom tool’s definition.'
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
      {onEdit && (
        <Badge variant="outline" className="text-muted-foreground">
          Custom
        </Badge>
      )}
    </div>
  )
}
