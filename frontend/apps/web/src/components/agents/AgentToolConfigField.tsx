import { useAgentProfiles, useAgents } from '@omnara/react'
import type { ToolCatalogEntry } from '@omnara/sdk'
import { useId, useState } from 'react'
import { z } from 'zod'

import type { BasicTool } from '@/components/agents/AgentConfigToolsField'
import { toolConfigValid } from '@/components/agents/agentToolConfig'
import { Button } from '@/components/ui/button'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import type { ResourceComboboxBaseProps } from '@/components/ui/resource-combobox-core'
import { createResourceMultiCombobox } from '@/components/ui/resource-multi-combobox'
import { Textarea } from '@/components/ui/textarea'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

const configSchema = z.record(z.string(), z.json())
const agentConfigSchema = z.strictObject({
  agent_ids: z.array(z.string()).default([]),
  agent_profile_ids: z.array(z.string()).default([]),
})
const agentPickerSchema = z.object({
  properties: z.strictObject({
    agent_ids: z.object({
      'x-omnara-control': z.literal('agents'),
      maxItems: z.number(),
    }),
    agent_profile_ids: z.object({
      'x-omnara-control': z.literal('agent_profiles'),
      maxItems: z.number(),
    }),
  }),
})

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
  scope?: { orgId: string; projectId: string }
  tool: BasicTool
  schema?: ToolCatalogEntry['config_schema']
  onChange: (patch: Partial<BasicTool>) => void
}

export function AgentToolConfigField({ scope, tool, schema, onChange }: Props) {
  const id = useId()
  const [editing, setEditing] = useState<{ text: string; config: BasicTool['config'] } | null>(null)
  if (schema == null) {
    return (
      <Field>
        <FieldDescription role="alert">{tool.name} does not accept configuration.</FieldDescription>
        <Button
          type="button"
          variant="outline"
          onClick={() => {
            onChange({ config: undefined, configDraft: undefined })
          }}
        >
          Remove settings
        </Button>
      </Field>
    )
  }
  const valid = toolConfigValid(tool, schema)
  const picker = agentPickerSchema.safeParse(schema)
  const config = agentConfigSchema.safeParse(tool.config ?? {})
  if (scope != null && picker.success && config.success && tool.configDraft === undefined) {
    return (
      <AgentTargetsField
        scope={scope}
        name={tool.name}
        valid={valid}
        bounds={picker.data.properties}
        value={config.data}
        onChange={(field, ids) => {
          onChange({
            config: { ...tool.config, [field]: ids },
            configDraft: undefined,
          })
        }}
      />
    )
  }
  return (
    <Field>
      <FieldLabel htmlFor={id}>{tool.name} settings</FieldLabel>
      <Textarea
        id={id}
        className="font-mono"
        rows={4}
        value={
          tool.configDraft ??
          (editing?.config === tool.config ? editing?.text : undefined) ??
          JSON.stringify(tool.config ?? {}, null, 2)
        }
        aria-invalid={!valid}
        onChange={(event) => {
          const text = event.target.value
          try {
            const config = configSchema.parse(JSON.parse(text))
            setEditing({ text, config })
            onChange({ config, configDraft: undefined })
          } catch {
            setEditing(null)
            onChange({ configDraft: text })
          }
        }}
        onBlur={() => {
          setEditing(null)
        }}
      />
      {!valid && <p role="alert">Enter a configuration object that matches the settings schema.</p>}
      <details className="text-muted-foreground text-xs">
        <summary>Settings schema</summary>
        <pre className="max-h-48 overflow-auto whitespace-pre-wrap">
          {JSON.stringify(schema, null, 2)}
        </pre>
      </details>
    </Field>
  )
}

function AgentTargetsField({
  scope,
  name,
  value,
  bounds,
  valid,
  onChange,
}: {
  scope: { orgId: string; projectId: string }
  name: string
  valid: boolean
  bounds: z.infer<typeof agentPickerSchema>['properties']
  value: z.infer<typeof agentConfigSchema>
  onChange: (field: keyof z.infer<typeof agentConfigSchema>, ids: string[]) => void
}) {
  const agentsSearch = useTypeaheadSearch()
  const profilesSearch = useTypeaheadSearch()
  const agents = useAgents(scope.orgId, scope.projectId, {
    filters: { ...agentsSearch.filters, include_archived: true },
    sort: 'name',
    pageSize: 25,
    poll: false,
  })
  const profiles = useAgentProfiles(scope.orgId, scope.projectId, {
    filters: profilesSearch.filters,
    sort: 'name',
    pageSize: 25,
  })
  const agentItems = useInfiniteQueryItems(agents)
  const profileItems = useInfiniteQueryItems(profiles)
  return (
    <>
      <TargetSelection
        label={name + ' allowed agents'}
        noun="agent"
        items={agentItems}
        query={agents}
        search={agentsSearch}
        value={value.agent_ids}
        max={bounds.agent_ids.maxItems}
        onChange={(ids) => {
          onChange('agent_ids', ids)
        }}
      />
      <TargetSelection
        label={name + ' allowed profiles'}
        noun="profile"
        items={profileItems}
        query={profiles}
        search={profilesSearch}
        value={value.agent_profile_ids}
        max={bounds.agent_profile_ids.maxItems}
        onChange={(ids) => {
          onChange('agent_profile_ids', ids)
        }}
      />
      <FieldDescription role={valid ? undefined : 'alert'}>
        Choose at least one top-level agent or agent profile in this project. A profile grants
        access to its top-level agents. Select up to {bounds.agent_ids.maxItems} agents and{' '}
        {bounds.agent_profile_ids.maxItems} profiles.
      </FieldDescription>
    </>
  )
}

function TargetSelection({
  label,
  noun,
  value,
  max,
  onChange,
  items,
  query,
  search,
}: Pick<ResourceComboboxBaseProps<TargetOption>, 'items' | 'search' | 'query'> & {
  label: string
  noun: 'agent' | 'profile'
  value: string[]
  max: number
  onChange: (ids: string[]) => void
}) {
  const id = useId()
  const byID = new Map(items.map((item) => [item.id, item]))
  const atLimit = value.length >= max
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
        value={value.map((id) => byID.get(id) ?? { id, name: '' })}
        onValueChange={(selection) => {
          onChange(selection.map((item) => item.id))
        }}
      />
    </Field>
  )
}
