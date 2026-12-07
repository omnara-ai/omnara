import { useOmnaraClient, useToolCatalog } from '@omnara/react'
import {
  type AgentConfig,
  type AgentConfigModel,
  type AgentModel,
  type ProjectModelGrantListItem,
  sdk,
} from '@omnara/sdk'
import { getAgentQueryKey } from '@omnara/sdk/tanstack'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { type Ref, useImperativeHandle, useState } from 'react'

import { ModelPicker } from '@/components/agent-panel/pickers'
import { useAssistantModels } from '@/components/agent-panel/useAssistantModels'
import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigSectionCard } from '@/components/agents/AgentConfigSectionCard'
import { AgentConfigToolSummary } from '@/components/agents/AgentConfigToolsField'
import { AgentConfigYamlField } from '@/components/agents/AgentConfigYamlField'
import { PillTabs } from '@/components/agents/PillTabs'
import { useAgentUnsavedChangesWarning } from '@/components/agents/useAgentUnsavedChangesWarning'
import { Button } from '@/components/ui/button'
import { Field, FieldGroup, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'

export function AssistantConfigPanel({
  orgId,
  projectId,
  agentId,
  config,
  source,
  canManage,
  dirtyRef,
  onClose,
  discardPrompt,
}: {
  orgId: string
  projectId: string
  agentId: string
  config: AgentConfig
  source: string
  canManage: boolean
  dirtyRef?: Ref<boolean>
  onClose: () => void
  discardPrompt: string
}) {
  const [mode, setMode] = useState<'builder' | 'yaml'>('builder')
  const [selected, setSelected] = useState<ProjectModelGrantListItem | null>(null)
  if (selected != null && (!canManage || selected.model.id === config.model.configured_model_id)) {
    setSelected(null)
  }
  const dirty = selected != null
  const client = useOmnaraClient()
  const cache = useQueryClient()
  const toolCatalog = useToolCatalog()
  const save = useMutation({
    mutationFn: async (model: AgentModel) => {
      const { data } = await sdk.editAgentConfigs({
        client,
        path: { orgID: orgId, projectID: projectId },
        body: {
          targets: [{ type: 'agent', agent_id: agentId }],
          edits: [
            { type: 'set', path: '/model/provider_config', value: model.provider_config },
            { type: 'set', path: '/model/name', value: model.name },
          ],
        },
      })
      const result = data.data[0]
      if (result?.status !== 'updated' && result?.status !== 'unchanged')
        throw new Error(result?.error ?? 'Could not update the assistant model.')
    },
    onSuccess: async () => {
      await cache.invalidateQueries({
        queryKey: getAgentQueryKey({
          client,
          path: { orgID: orgId, projectID: projectId, agentID: agentId },
        }),
      })
      onClose()
    },
  })
  useAgentUnsavedChangesWarning(dirty)
  useImperativeHandle(dirtyRef, () => dirty, [dirty])
  const format = config.source_format ?? 'yaml'
  const tools = Object.entries(config.compiled_definition.tools ?? {}).filter(
    ([, tool]) => tool.enabled,
  )

  return (
    <div className="mx-auto flex w-full max-w-3xl flex-1 flex-col">
      <FieldGroup className="before-pinned-actions:floating-launcher:pb-20 pb-6">
        <div className="flex items-center justify-between gap-3">
          <h2 className="type-card-title">Agent configuration</h2>
          <PillTabs
            value={mode}
            onValueChange={setMode}
            tabs={[
              { value: 'builder', label: 'Builder' },
              { value: 'yaml', label: format.toUpperCase() },
            ]}
          />
        </div>
        <div className={mode === 'builder' ? 'flex flex-col gap-5' : 'hidden'}>
          <Field>
            <FieldLabel htmlFor="assistant-model">Model</FieldLabel>
            {canManage ? (
              <AssistantModelPicker
                orgId={orgId}
                projectId={projectId}
                current={config.model}
                selected={selected}
                disabled={save.isPending}
                onSelect={(item) => {
                  setSelected(item)
                  save.reset()
                }}
              />
            ) : (
              <Input
                id="assistant-model"
                readOnly
                value={`${config.model.provider_config}/${config.model.name}`}
              />
            )}
          </Field>
          <Field>
            <FieldLabel htmlFor="assistant-instructions">Instructions</FieldLabel>
            <Textarea
              id="assistant-instructions"
              readOnly
              value={config.compiled_definition.instruction}
              className="max-h-96 min-h-20 resize-y"
            />
          </Field>
          {tools.length > 0 && (
            <AgentConfigSectionCard title="Tools" action={null}>
              <ul className="divide-y border-t">
                {tools.map(([name, tool]) => (
                  <AgentConfigToolSummary
                    key={name}
                    name={name}
                    tool={tool}
                    catalog={toolCatalog.data}
                  />
                ))}
              </ul>
            </AgentConfigSectionCard>
          )}
        </div>
        {mode === 'yaml' && (
          <>
            <AgentConfigYamlField
              id="agent-config-panel-yaml"
              value={source}
              format={format}
              readOnly
              className="h-[24rem]"
            />
            <AgentCompiledConfig definition={config.compiled_definition} />
          </>
        )}
      </FieldGroup>
      <div className="bg-background pinned-actions sticky bottom-0 z-10 mt-auto flex flex-col gap-2 border-t py-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
        <Button
          type="button"
          variant="ghost"
          className="w-full sm:w-auto"
          onClick={() => {
            if (dirty && !window.confirm(discardPrompt)) return
            onClose()
          }}
        >
          Close
        </Button>
        <div className="flex w-full flex-col gap-2 sm:w-auto sm:flex-row sm:items-center sm:gap-3">
          <p className="text-muted-foreground text-sm">
            Omnara manages this assistant’s instructions and dashboard tools.
          </p>
          {canManage && mode === 'builder' && (
            <>
              {dirty && save.error != null && (
                <p role="alert" className="text-destructive text-sm">
                  {save.error.message}
                </p>
              )}
              <Button
                type="button"
                disabled={!dirty || save.isPending}
                loading={save.isPending}
                className="w-full sm:w-auto"
                onClick={() => {
                  if (selected != null) save.mutate(selected.model)
                }}
              >
                Save model
              </Button>
            </>
          )}
        </div>
      </div>
    </div>
  )
}

function AssistantModelPicker({
  orgId,
  projectId,
  current,
  selected,
  disabled,
  onSelect,
}: {
  orgId: string
  projectId: string
  current: AgentConfigModel
  selected: ProjectModelGrantListItem | null
  disabled: boolean
  onSelect: (item: ProjectModelGrantListItem | null) => void
}) {
  const { models, query } = useAssistantModels(orgId, projectId)
  const active = models.find((item) => item.model.id === current.configured_model_id)
  return (
    <ModelPicker
      id="assistant-model"
      items={models}
      value={selected ?? active ?? null}
      placeholder={`${current.provider_config}/${current.name}`}
      clearable={false}
      query={query}
      disabled={disabled}
      onValueChange={onSelect}
    />
  )
}
