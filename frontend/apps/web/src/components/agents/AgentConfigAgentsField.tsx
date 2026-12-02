import { useAgentProfiles, useAgents, useOmnaraClient } from '@omnara/react'
import type { AgentConfigDefinitionAgents } from '@omnara/sdk'
import { getAgentOptions, getAgentProfileOptions } from '@omnara/sdk/tanstack'
import { useQueries } from '@tanstack/react-query'
import { useId } from 'react'

import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { CheckboxField, Field, FieldLabel } from '@/components/ui/field'
import type { ResourceComboboxBaseProps } from '@/components/ui/resource-combobox-core'
import { createResourceMultiCombobox } from '@/components/ui/resource-multi-combobox'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

interface TargetOption {
  id: string
  name: string
  state?: string
}

const TargetPicker = createResourceMultiCombobox<TargetOption>({
  itemKey: (target) => target.id,
  itemLabel: (target) =>
    (target.name ? `${target.name} (${target.id})` : target.id) +
    (target.state === 'archived' ? ' · archived' : ''),
  placeholder: 'Choose agents…',
  emptyMessage: 'No agents found.',
})

interface Props {
  orgId: string
  projectId: string
  value?: AgentConfigDefinitionAgents
  onChange: (access: AgentConfigDefinitionAgents | undefined) => void
}

export function AgentConfigAgentsField(props: Props) {
  return (
    <Collapsible defaultOpen={props.value !== undefined} className="bg-card rounded-xl border">
      <CollapsibleTrigger className="type-label w-full px-4 py-3 text-left sm:px-5">
        Agent access
      </CollapsibleTrigger>
      <CollapsibleContent>
        <AgentAccessSettings {...props} />
      </CollapsibleContent>
    </Collapsible>
  )
}

function AgentAccessSettings({ orgId, projectId, value, onChange }: Props) {
  const client = useOmnaraClient()
  const agentsSearch = useTypeaheadSearch()
  const profilesSearch = useTypeaheadSearch()
  const agents = useAgents(orgId, projectId, {
    filters: { ...agentsSearch.filters, include_archived: true },
    sort: 'name',
    pageSize: 25,
    poll: false,
  })
  const profiles = useAgentProfiles(orgId, projectId, {
    filters: profilesSearch.filters,
    sort: 'name',
    pageSize: 25,
  })
  const agentItems = useInfiniteQueryItems(agents)
  const profileItems = useInfiniteQueryItems(profiles)
  const agentIDs = value?.agent_ids ?? []
  const profileIDs = value?.agent_profile_ids ?? []
  const selectedAgents = useQueries({
    queries: agentIDs.map((agentID) =>
      getAgentOptions({ path: { orgID: orgId, projectID: projectId, agentID }, client }),
    ),
  })
  const selectedProfiles = useQueries({
    queries: profileIDs.map((agentProfileID) =>
      getAgentProfileOptions({
        path: { orgID: orgId, projectID: projectId, agentProfileID },
        client,
      }),
    ),
  })
  function update<K extends keyof AgentConfigDefinitionAgents>(
    key: K,
    setting: AgentConfigDefinitionAgents[K],
  ) {
    const { [key]: _previous, ...rest } = value ?? {}
    const access = setting === undefined ? rest : { ...rest, [key]: setting }
    onChange(Object.keys(access).length ? access : undefined)
  }
  return (
    <div className="space-y-3 px-4 pb-4 text-sm sm:px-5">
      <CheckboxField
        label="Include own direct subagents"
        checked={value?.include_own_subagents ?? true}
        onChange={(e) => {
          update('include_own_subagents', e.target.checked ? undefined : false)
        }}
      />
      <CheckboxField
        label="Allow all other top-level agents in this project"
        checked={value?.all_project_agents ?? false}
        onChange={(e) => {
          update('all_project_agents', e.target.checked || undefined)
        }}
      />
      <TargetSelection
        label="Allowed top-level agents"
        noun="agent"
        items={agentItems}
        query={agents}
        search={agentsSearch}
        value={agentIDs}
        selected={selectedAgents.map((r) => r.data?.agent)}
        onChange={(ids) => {
          update('agent_ids', ids.length ? ids : undefined)
        }}
      />
      <TargetSelection
        label="Allowed agent profiles"
        noun="profile"
        items={profileItems}
        query={profiles}
        search={profilesSearch}
        value={profileIDs}
        selected={selectedProfiles.map((r) => r.data)}
        onChange={(ids) => {
          update('agent_profile_ids', ids.length ? ids : undefined)
        }}
      />
    </div>
  )
}

function TargetSelection({
  label,
  noun,
  value,
  selected,
  onChange,
  items,
  query,
  search,
}: Pick<ResourceComboboxBaseProps<TargetOption>, 'items' | 'search' | 'query'> & {
  label: string
  noun: 'agent' | 'profile'
  value: string[]
  selected: (TargetOption | undefined)[]
  onChange: (ids: string[]) => void
}) {
  const id = useId()
  const byID = new Map(items.map((item) => [item.id, item]))
  const atLimit = value.length >= 100
  return (
    <Field>
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <TargetPicker
        id={id}
        items={atLimit ? [] : items}
        query={atLimit ? undefined : query}
        search={search}
        placeholder={`Choose ${noun}s…`}
        emptyMessage={
          atLimit ? `Remove a selected ${noun} to select another.` : `No ${noun}s found.`
        }
        value={value.map((id, index) => selected[index] ?? byID.get(id) ?? { id, name: '' })}
        onValueChange={(selection) => {
          onChange(selection.map((item) => item.id))
        }}
      />
    </Field>
  )
}
