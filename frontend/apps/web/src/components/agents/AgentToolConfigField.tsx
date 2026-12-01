import { useAgents } from '@omnara/react'
import type { ToolCatalogEntry } from '@omnara/sdk'
import { useId, useState } from 'react'
import { z } from 'zod'

import type { BasicTool } from '@/components/agents/AgentConfigToolsField'
import { toolConfigValid } from '@/components/agents/agentToolConfig'
import { Button } from '@/components/ui/button'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { createResourceMultiCombobox } from '@/components/ui/resource-multi-combobox'
import { Textarea } from '@/components/ui/textarea'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

const configSchema = z.record(z.string(), z.json())
const agentConfigSchema = z.strictObject({ agent_ids: z.array(z.string()).default([]) })
const agentPickerSchema = z.object({
  properties: z.strictObject({
    agent_ids: z.object({
      'x-omnara-control': z.literal('agents'),
      minItems: z.number(),
      maxItems: z.number(),
    }),
  }),
})

interface AgentOption {
  id: string
  name: string
  state?: string
}

const AgentPicker = createResourceMultiCombobox<AgentOption>({
  itemKey: (agent) => agent.id,
  itemLabel: (agent) =>
    (agent.name ? `${agent.name} (${agent.id})` : agent.id) +
    (agent.state === 'archived' ? ' · archived' : ''),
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
  const config = agentConfigSchema.safeParse(tool.config ?? { agent_ids: [] })
  if (scope != null && picker.success && config.success && tool.configDraft === undefined) {
    return (
      <AgentTargetsField
        scope={scope}
        name={tool.name}
        valid={valid}
        bounds={picker.data.properties.agent_ids}
        value={config.data.agent_ids}
        onChange={(agent_ids) => {
          onChange({
            config: { ...tool.config, agent_ids },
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
  bounds: { minItems: number; maxItems: number }
  value: string[]
  onChange: (value: string[]) => void
}) {
  const id = useId()
  const search = useTypeaheadSearch()
  const query = useAgents(scope.orgId, scope.projectId, {
    filters: { ...search.filters, include_subagents: true, include_archived: true },
    sort: 'name',
    pageSize: 25,
    poll: false,
  })
  const items = useInfiniteQueryItems(query)
  const byID = new Map(items.map((agent) => [agent.id, agent]))
  const atLimit = value.length >= bounds.maxItems
  return (
    <Field>
      <FieldLabel htmlFor={id}>{name} allowed agents</FieldLabel>
      <AgentPicker
        id={id}
        items={atLimit ? [] : items}
        emptyMessage={atLimit ? 'Remove an agent to select another.' : undefined}
        query={atLimit ? undefined : query}
        search={search}
        value={value.map((id) => byID.get(id) ?? { id, name: '' })}
        onValueChange={(agents) => {
          onChange(agents.map((agent) => agent.id))
        }}
      />
      <FieldDescription role={valid ? undefined : 'alert'}>
        Select {bounds.minItems}–{bounds.maxItems} distinct agents in this project. Each tool has
        its own selection.
      </FieldDescription>
    </Field>
  )
}
