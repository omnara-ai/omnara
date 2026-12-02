import { useAgentProfiles, useAgents, useOmnaraClient } from '@omnara/react'
import type { AgentConfigDefinitionAgents } from '@omnara/sdk'
import { getAgentOptions, getAgentProfileOptions } from '@omnara/sdk/tanstack'
import { useQueries } from '@tanstack/react-query'
import { Popover } from 'radix-ui'
import { type ReactNode, type RefObject, useContext, useRef, useState } from 'react'

import { AgentConfigSectionCard } from '@/components/agents/AgentConfigSectionCard'
import { InfoIcon, PlusIcon, Trash2Icon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Combobox, ComboboxInput } from '@/components/ui/combobox'
import { DialogContainerContext } from '@/components/ui/dialog-container-context'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { ResourceComboboxContent } from '@/components/ui/resource-combobox-content'
import { useResourceComboboxRootProps } from '@/components/ui/resource-combobox-core'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

const allProjectAgentsLabel = 'All other project agents (excludes subagents)'
const accessLabel = 'Timeline & message access'

type TargetKind = 'agent_ids' | 'agent_profile_ids'

interface Target {
  id: string
  name: string
  state?: string
}

function targetLabel(target: Target) {
  return (target.name || target.id) + (target.state === 'archived' ? ' · archived' : '')
}

export function AgentConfigAgentsField({
  orgId,
  projectId,
  value = {},
  onChange,
  onAddSubagent,
  currentAgentId,
  children,
}: {
  orgId: string
  projectId: string
  value?: AgentConfigDefinitionAgents
  onChange?: (access: AgentConfigDefinitionAgents | undefined) => void
  onAddSubagent?: () => void
  currentAgentId?: string
  children?: ReactNode
}) {
  const [adding, setAdding] = useState<TargetKind | null>(null)
  const searchRef = useRef<HTMLInputElement>(null)
  const addRef = useRef<HTMLButtonElement>(null)
  const agents = value.agent_ids ?? []
  const profiles = value.agent_profile_ids ?? []
  const all = value.all_project_agents === true
  function update<K extends keyof AgentConfigDefinitionAgents>(
    key: K,
    setting?: AgentConfigDefinitionAgents[K],
  ) {
    const { [key]: _previous, ...rest } = value
    const next = setting === undefined ? rest : { ...rest, [key]: setting }
    onChange?.(Object.keys(next).length ? next : undefined)
  }

  const hasRecipients = all || agents.length > 0 || profiles.length > 0
  return (
    <AgentConfigSectionCard
      title="Agents"
      action={
        <div className="flex items-center gap-1">
          <AgentsHelp
            ownSubagents={value.include_own_subagents !== false}
            peerAccess={!!onChange}
          />
          <AddAgentMenu
            value={value}
            addRef={addRef}
            searchRef={searchRef}
            onAddSubagent={onAddSubagent}
            onAddAccess={
              onChange &&
              ((kind) => {
                if (kind === 'all_project_agents') update(kind, true)
                else setAdding(kind)
              })
            }
          />
        </div>
      }
    >
      {children}
      {onChange && (hasRecipients || adding) && (
        <div className="flex flex-col gap-1 px-3 pb-3">
          <h4 className="text-muted-foreground px-2 text-xs font-medium">{accessLabel}</h4>
          {all && (
            <RecipientRow
              label={allProjectAgentsLabel}
              onRemove={() => {
                update('all_project_agents')
              }}
            />
          )}
          <SavedRecipients
            orgId={orgId}
            projectId={projectId}
            agents={agents}
            profiles={profiles}
            onRemove={(kind, id) => {
              const remaining = value[kind]?.filter((item) => item !== id)
              update(kind, remaining?.length ? remaining : undefined)
            }}
          />
          {adding && (
            <RecipientSearch
              key={adding}
              kind={adding}
              orgId={orgId}
              projectId={projectId}
              inputRef={searchRef}
              excludedIds={
                adding === 'agent_ids' && currentAgentId
                  ? [...agents, currentAgentId]
                  : (value[adding] ?? [])
              }
              onDismiss={(focusAdd) => {
                setAdding(null)
                if (focusAdd) addRef.current?.focus()
              }}
              onSelect={(target) => {
                update(adding, [...(value[adding] ?? []), target.id])
                setAdding(null)
                addRef.current?.focus()
              }}
            />
          )}
        </div>
      )}
    </AgentConfigSectionCard>
  )
}

function AddAgentMenu({
  value,
  addRef,
  searchRef,
  onAddSubagent,
  onAddAccess,
}: {
  value: AgentConfigDefinitionAgents
  addRef: RefObject<HTMLButtonElement | null>
  searchRef: RefObject<HTMLInputElement | null>
  onAddSubagent?: () => void
  onAddAccess?: (kind: TargetKind | 'all_project_agents') => void
}) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          ref={addRef}
          type="button"
          size="icon"
          variant="ghost"
          className="text-muted-foreground size-10 sm:size-8"
          aria-label="Add agent connection"
        >
          <PlusIcon />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent
        align="end"
        onCloseAutoFocus={(event) => {
          if (searchRef.current) {
            event.preventDefault()
            searchRef.current.focus()
          }
        }}
      >
        {onAddSubagent && (
          <DropdownMenuItem onSelect={onAddSubagent}>Add subagent</DropdownMenuItem>
        )}
        {onAddSubagent && onAddAccess && <DropdownMenuSeparator />}
        {onAddAccess && (
          <>
            <DropdownMenuLabel>{accessLabel}</DropdownMenuLabel>
            <DropdownMenuItem
              disabled={value.all_project_agents}
              onSelect={() => {
                onAddAccess('all_project_agents')
              }}
            >
              {allProjectAgentsLabel}
            </DropdownMenuItem>
            <DropdownMenuItem
              disabled={
                value.all_project_agents === true || (value.agent_profile_ids?.length ?? 0) >= 100
              }
              onSelect={() => {
                onAddAccess('agent_profile_ids')
              }}
            >
              Agents from a profile…
            </DropdownMenuItem>
            <DropdownMenuItem
              disabled={value.all_project_agents === true || (value.agent_ids?.length ?? 0) >= 100}
              onSelect={() => {
                onAddAccess('agent_ids')
              }}
            >
              Specific agent…
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function AgentsHelp({ ownSubagents, peerAccess }: { ownSubagents: boolean; peerAccess: boolean }) {
  const dialogContainer = useContext(DialogContainerContext)
  return (
    <Popover.Root>
      <Popover.Trigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="text-muted-foreground size-8"
          aria-label="About agents"
        >
          <InfoIcon />
        </Button>
      </Popover.Trigger>
      <Popover.Portal container={dialogContainer ?? undefined}>
        <Popover.Content
          aria-label="About agents"
          sideOffset={6}
          className="bg-popover text-popover-foreground type-caption ring-border z-50 max-w-xs rounded-md px-3 py-2 shadow-md ring-1"
        >
          Subagents take a task and report back.
          {!ownSubagents
            ? ' This config disables listing, reading, and messaging its own subagents in YAML.'
            : ' Their parent can read and message them by default.'}
          {peerAccess &&
            ' Only agents launched directly in the project can reach the peers you choose. Under Tools, choose whether this agent can list them, read their timelines, or send messages.'}
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}

function SavedRecipients({
  orgId,
  projectId,
  agents,
  profiles,
  onRemove,
}: {
  orgId: string
  projectId: string
  agents: string[]
  profiles: string[]
  onRemove: (kind: TargetKind, id: string) => void
}) {
  const client = useOmnaraClient()
  const selectedAgents = useQueries({
    queries: agents.map((agentID) =>
      getAgentOptions({ path: { orgID: orgId, projectID: projectId, agentID }, client }),
    ),
  })
  const selectedProfiles = useQueries({
    queries: profiles.map((agentProfileID) =>
      getAgentProfileOptions({
        path: { orgID: orgId, projectID: projectId, agentProfileID },
        client,
      }),
    ),
  })

  return (
    <>
      {profiles.map((id, i) => (
        <RecipientRow
          key={id}
          id={id}
          label={selectedProfiles[i]?.data?.name ?? id}
          kind="Profile"
          onRemove={() => {
            onRemove('agent_profile_ids', id)
          }}
        />
      ))}
      {agents.map((id, i) => {
        const agent = selectedAgents[i]?.data?.agent
        return (
          <RecipientRow
            key={id}
            id={id}
            label={agent ? targetLabel(agent) : id}
            kind="Agent"
            onRemove={() => {
              onRemove('agent_ids', id)
            }}
          />
        )
      })}
    </>
  )
}

function RecipientRow({
  id,
  label,
  kind,
  onRemove,
}: {
  id?: string
  label: string
  kind?: string
  onRemove: () => void
}) {
  return (
    <div className="flex items-center gap-2 px-2 py-1">
      <span title={id} className="min-w-0 truncate text-sm font-medium">
        {label}
      </span>
      {kind && <span className="text-muted-foreground text-xs">{kind}</span>}
      <Button
        type="button"
        size="icon"
        variant="ghost"
        className="text-muted-foreground ml-auto size-10 shrink-0 sm:size-8"
        aria-label={`Remove ${kind?.toLowerCase() ?? 'access to'} ${label}`}
        onClick={onRemove}
      >
        <Trash2Icon />
      </Button>
    </div>
  )
}

function RecipientSearch({
  orgId,
  projectId,
  kind,
  excludedIds,
  inputRef,
  onSelect,
  onDismiss,
}: {
  orgId: string
  projectId: string
  kind: TargetKind
  excludedIds: string[]
  inputRef: RefObject<HTMLInputElement | null>
  onSelect: (target: Target) => void
  onDismiss: (focusAdd: boolean) => void
}) {
  const search = useTypeaheadSearch()
  const isAgent = kind === 'agent_ids'
  const agents = useAgents(orgId, projectId, {
    filters: { ...search.filters, include_archived: true },
    sort: 'name',
    pageSize: 25,
    poll: false,
    enabled: isAgent,
  })
  const profiles = useAgentProfiles(orgId, projectId, {
    filters: search.filters,
    sort: 'name',
    pageSize: 25,
    enabled: !isAgent,
  })
  const agentItems = useInfiniteQueryItems(agents)
  const profileItems = useInfiniteQueryItems(profiles)
  const excluded = new Set(excludedIds)
  const items = (isAgent ? agentItems : profileItems).filter((item) => !excluded.has(item.id))
  const query = isAgent ? agents : profiles
  const config = {
    itemKey: (target: Target) => target.id,
    itemLabel: targetLabel,
    placeholder: isAgent ? 'Search agents…' : 'Search profiles…',
    renderItem: (target: Target) => (
      <span className="min-w-0">
        <span className="block truncate">{targetLabel(target)}</span>
        {target.name && (
          <span className="text-muted-foreground block truncate text-xs">{target.id}</span>
        )}
      </span>
    ),
  }
  const props = useResourceComboboxRootProps(config, search, search.debouncing ? [] : items, false)
  return (
    <Combobox
      {...props}
      defaultOpen
      value={null}
      onValueChange={(target) => {
        if (target) onSelect(target)
      }}
      onOpenChange={(open, details) => {
        if (!open) onDismiss(details.reason === 'escape-key')
      }}
    >
      <ComboboxInput
        ref={inputRef}
        showTrigger={false}
        placeholder={config.placeholder}
        aria-label={config.placeholder}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && !event.nativeEvent.isComposing) event.preventDefault()
        }}
      />
      <ResourceComboboxContent
        config={config}
        query={query}
        pending={query.isPending || search.debouncing}
        emptyMessage={isAgent ? 'No agents found.' : 'No profiles found.'}
      />
    </Combobox>
  )
}
