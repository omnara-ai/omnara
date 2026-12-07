import { useOmnaraClient, useToolCatalog } from '@omnara/react'
import { type AgentConfig, type AgentModel, sdk } from '@omnara/sdk'
import { getAgentQueryKey } from '@omnara/sdk/tanstack'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, type Ref, useImperativeHandle, useState } from 'react'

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
  fallback,
  canManage,
  dirtyRef,
  onClose,
  discardPrompt,
}: {
  orgId: string
  projectId: string
  agentId: string
  config: AgentConfig | null
  source: string | undefined
  fallback: ReactNode
  canManage: boolean
  dirtyRef?: Ref<boolean>
  onClose: () => void
  discardPrompt: string
}) {
  const [mode, setMode] = useState<'builder' | 'yaml'>('builder')
  const { models, query, selected, value, dirty, setSelectedId, save } = useAssistantModelEdit(
    orgId,
    projectId,
    agentId,
    canManage,
    config?.model.configured_model_id,
  )
  const toolCatalog = useToolCatalog()
  useAgentUnsavedChangesWarning(dirty)
  useImperativeHandle(dirtyRef, () => dirty, [dirty])
  if (config === null || source === undefined) return fallback
  const format = config.source_format ?? 'yaml'
  const current = `${config.model.provider_config}/${config.model.name}`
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
              <ModelPicker
                id="assistant-model"
                items={models}
                value={value}
                placeholder={current}
                clearable={false}
                query={query}
                disabled={save.isPending}
                onValueChange={(item) => {
                  setSelectedId(item?.model.id ?? null)
                  save.reset()
                }}
              />
            ) : (
              <Input id="assistant-model" readOnly value={current} />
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
                disabled={selected === undefined || save.isPending}
                loading={save.isPending}
                className="w-full sm:w-auto"
                onClick={() => {
                  if (selected !== undefined) save.mutate(selected.model, { onSuccess: onClose })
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

function useAssistantModelEdit(
  orgId: string,
  projectId: string,
  agentId: string,
  canManage: boolean,
  currentId: string | undefined,
) {
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const { models, query, selected } = useAssistantModels(orgId, projectId, {
    enabled: canManage,
    selectedId,
  })
  const missing =
    query.isSuccess && !query.isFetching && !query.hasNextPage && selected === undefined
  if (selectedId !== null && (!canManage || selectedId === currentId || missing)) {
    setSelectedId(null)
  }
  const dirty = selectedId !== null
  const client = useOmnaraClient()
  const cache = useQueryClient()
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
    onSuccess: () =>
      cache.invalidateQueries({
        queryKey: getAgentQueryKey({
          client,
          path: { orgID: orgId, projectID: projectId, agentID: agentId },
        }),
      }),
  })
  const value = selected ?? models.find((item) => item.model.id === currentId) ?? null
  return { models, query, selected, value, dirty, setSelectedId, save }
}
