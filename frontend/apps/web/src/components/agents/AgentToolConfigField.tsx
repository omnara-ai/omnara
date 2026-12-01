import { useAgents } from '@omnara/react'
import type { ToolCatalogEntry } from '@omnara/sdk'
import { useId, useState } from 'react'
import { z } from 'zod'

import type { BasicTool } from '@/components/agents/AgentConfigToolsField'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { createResourceMultiCombobox } from '@/components/ui/resource-multi-combobox'
import { Textarea } from '@/components/ui/textarea'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

const configSchema = z.record(z.string(), z.json())
const agentConfigSchema = z.object({ agent_ids: z.array(z.string()).default([]) })
const agentPickerSchema = z.object({
  properties: z
    .object({
      agent_ids: z.object({ 'x-omnara-control': z.literal('agents') }),
    })
    .strict(),
})

interface AgentOption {
  id: string
  name: string
}

const AgentPicker = createResourceMultiCombobox<AgentOption>({
  itemKey: (agent) => agent.id,
  itemLabel: (agent) => agent.name,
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
  const [editing, setEditing] = useState<{
    text: string
    config: BasicTool['config']
    configDraft?: string
  } | null>(null)
  const textDraft =
    editing !== null &&
    editing.config === tool.config &&
    (editing.configDraft === undefined || editing.configDraft === tool.configDraft)
      ? editing.text
      : undefined
  const config = agentConfigSchema.safeParse(tool.config ?? { agent_ids: [] })
  if (scope != null && agentPickerSchema.safeParse(schema).success && config.success) {
    return (
      <AgentTargetsField
        scope={scope}
        name={tool.name}
        value={config.data.agent_ids}
        onChange={(agent_ids) => {
          onChange({
            config: { ...tool.config, agent_ids },
            configDraft: agent_ids.length > 0 ? undefined : '',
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
        value={textDraft ?? tool.configDraft ?? JSON.stringify(tool.config ?? {}, null, 2)}
        aria-invalid={tool.configDraft !== undefined}
        onChange={(event) => {
          const text = event.target.value
          try {
            const config = configSchema.parse(JSON.parse(text))
            setEditing({ text, config })
            onChange({ config, configDraft: undefined })
          } catch {
            setEditing({ text, config: tool.config, configDraft: text })
            onChange({ configDraft: text })
          }
        }}
        onBlur={() => {
          if (tool.configDraft === undefined) setEditing(null)
        }}
      />
      {tool.configDraft !== undefined && <p role="alert">Enter a valid configuration object.</p>}
      {schema != null && (
        <details className="text-muted-foreground text-xs">
          <summary>Settings schema</summary>
          <pre className="max-h-48 overflow-auto whitespace-pre-wrap">
            {JSON.stringify(schema, null, 2)}
          </pre>
        </details>
      )}
    </Field>
  )
}

function AgentTargetsField({
  scope,
  name,
  value,
  onChange,
}: {
  scope: { orgId: string; projectId: string }
  name: string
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
  const items = useInfiniteQueryItems(query).map((agent) => ({
    id: agent.id,
    name: agent.name || agent.id,
  }))
  return (
    <Field>
      <FieldLabel htmlFor={id}>{name} allowed agents</FieldLabel>
      <AgentPicker
        id={id}
        items={items}
        query={query}
        search={search}
        value={value.map((id) => items.find((agent) => agent.id === id) ?? { id, name: id })}
        onValueChange={(agents) => {
          onChange(agents.map((agent) => agent.id))
        }}
      />
      <FieldDescription>
        Select 1–100 agents in this project. Each tool has its own selection.
      </FieldDescription>
    </Field>
  )
}
