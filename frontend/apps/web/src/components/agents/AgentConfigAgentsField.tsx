import { useAgentProfiles, useAgents, useOmnaraClient } from '@omnara/react'
import type { AgentConfigDefinitionAgents } from '@omnara/sdk'
import { getAgentOptions, getAgentProfileOptions } from '@omnara/sdk/tanstack'
import { useQueries } from '@tanstack/react-query'
import { Popover } from 'radix-ui'
import { type ReactNode, type RefObject, useContext, useRef, useState } from 'react'

import { AgentConfigSectionCard } from '@/components/agents/AgentConfigSectionCard'
import { AgentIcon } from '@/components/agents/AgentIcon'
import { Folder, InfoIcon, PlusIcon, Trash2Icon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Combobox, ComboboxInput } from '@/components/ui/combobox'
import { DialogContainerContext } from '@/components/ui/dialog-container-context'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { ResourceComboboxContent } from '@/components/ui/resource-combobox-content'
import { useResourceComboboxRootProps } from '@/components/ui/resource-combobox-core'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useIsMobile } from '@/hooks/use-mobile'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'
import { agentIcon, profileIcon } from '@/lib/agent-icon'
import { docsUrl, guides } from '@/lib/docs'

const allProjectAgentsLabel = 'All other agents in this project'
const agentMessagingLabel = 'Agent messaging'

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
      }
    >
      {children}
      {onChange && (hasRecipients || adding) && (
        <div className="flex flex-col gap-2 px-4 pb-4 sm:px-5">
          <h4 className="text-sm font-medium">{agentMessagingLabel}</h4>
          {hasRecipients && (
            <ul aria-label="Message recipients" className="divide-y rounded-lg border">
              {all && (
                <RecipientRow
                  label={allProjectAgentsLabel}
                  icon={<Folder className="text-muted-foreground size-4" aria-hidden="true" />}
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
            </ul>
          )}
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
          <DropdownMenuGroup aria-label="Subagents">
            <AgentMenuHeading title="Subagents">
              Choose which subagents this agent can spawn for a task.{' '}
              {value.include_own_subagents !== false
                ? 'It can message them by default.'
                : 'Messaging its subagents is turned off in this config.'}{' '}
              Each subagent automatically sends its final answer back to this agent.
            </AgentMenuHeading>
            <DropdownMenuItem onSelect={onAddSubagent}>Add subagent</DropdownMenuItem>
          </DropdownMenuGroup>
        )}
        {onAddSubagent && onAddAccess && <DropdownMenuSeparator />}
        {onAddAccess && (
          <DropdownMenuGroup aria-label={agentMessagingLabel}>
            <AgentMenuHeading title={agentMessagingLabel}>
              Choose who this agent can message in this project, excluding subagents. Those agents
              can reply if they also have access to message this agent.
            </AgentMenuHeading>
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
          </DropdownMenuGroup>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function AgentMenuHeading({ title, children }: { title: string; children: ReactNode }) {
  const dialogContainer = useContext(DialogContainerContext)
  const isMobile = useIsMobile()
  const helpLabel = `About ${title.toLowerCase()}`
  return (
    <Popover.Root>
      <Popover.Anchor asChild>
        <div className="flex items-center gap-1 px-2">
          <DropdownMenuLabel className="text-muted-foreground px-0 text-xs">
            {title}
          </DropdownMenuLabel>
          <Popover.Trigger asChild>
            <DropdownMenuItem
              asChild
              className="text-muted-foreground size-8 justify-center p-0 sm:size-6 sm:p-0"
              onSelect={(event) => {
                event.preventDefault()
              }}
            >
              <button type="button" aria-label={helpLabel}>
                <InfoIcon className="size-3.5" />
              </button>
            </DropdownMenuItem>
          </Popover.Trigger>
        </div>
      </Popover.Anchor>
      <Popover.Portal container={dialogContainer ?? undefined}>
        <Popover.Content
          aria-label={helpLabel}
          side={isMobile ? 'bottom' : 'right'}
          align="start"
          sideOffset={8}
          collisionPadding={8}
          onFocusOutside={(event) => {
            // The menu moves focus as the pointer crosses its items on the way to the guide.
            if (event.target instanceof Element && event.target.closest('[role="menu"]')) {
              event.preventDefault()
            }
          }}
          className="bg-popover text-popover-foreground type-caption ring-border z-50 w-72 max-w-[calc(100vw-1rem)] rounded-lg p-3 shadow-md ring-1"
        >
          <p>{children}</p>
          <a
            href={docsUrl(guides.agentCommunication)}
            target="_blank"
            rel="noreferrer"
            className="mt-2 inline-block font-medium underline underline-offset-2"
          >
            Read the agent tools guide
          </a>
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
          icon={<AgentIcon icon={profileIcon(id)} className="size-4 rounded-[2px]" />}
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
            icon={
              <AgentIcon
                icon={agentIcon(agent?.agent_profile_id, id)}
                className="size-4 rounded-[2px]"
              />
            }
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
  icon,
  onRemove,
}: {
  id?: string
  label: string
  kind?: 'Profile' | 'Agent'
  icon: ReactNode
  onRemove: () => void
}) {
  return (
    <li className="flex items-center gap-2.5 px-3 py-1">
      <span className="shrink-0" aria-hidden="true">
        {icon}
      </span>
      <span title={id} className="min-w-0 flex-1 text-sm wrap-anywhere">
        {kind === 'Profile' && <span className="text-muted-foreground">Agents from the </span>}
        <span className="font-medium">{label}</span>
        {kind === 'Profile' && <span className="text-muted-foreground"> profile</span>}
      </span>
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
    </li>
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
    filters: search.filters,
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
