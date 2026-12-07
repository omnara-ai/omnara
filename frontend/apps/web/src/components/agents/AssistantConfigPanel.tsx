import { useClusterModelPricing, useOmnaraClient } from '@omnara/react'
import { type AgentConfig, type AgentModel, sdk } from '@omnara/sdk'
import { getAgentQueryKey } from '@omnara/sdk/tanstack'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, type Ref, useImperativeHandle, useState } from 'react'

import { useAssistantModels } from '@/components/agent-panel/useAssistantModels'
import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigBasicForm } from '@/components/agents/AgentConfigBasicForm'
import { AgentConfigDiagnostics } from '@/components/agents/AgentConfigDiagnostics'
import { modelChoice } from '@/components/agents/agentConfigModelChoice'
import { AgentConfigModelSelect } from '@/components/agents/AgentConfigModelField'
import { AgentConfigYamlField } from '@/components/agents/AgentConfigYamlField'
import { PillTabs } from '@/components/agents/PillTabs'
import {
  createBasicConfigSession,
  useAgentBuilderForm,
} from '@/components/agents/useAgentBuilderForm'
import { useAgentUnsavedChangesWarning } from '@/components/agents/useAgentUnsavedChangesWarning'
import { Button } from '@/components/ui/button'
import { FieldGroup } from '@/components/ui/field'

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
  const { models, query, selected, value, dirty, pricingPending, setSelectedId, save } =
    useAssistantModelEdit(orgId, projectId, agentId, canManage, config?.model.configured_model_id)
  useAgentUnsavedChangesWarning(dirty)
  useImperativeHandle(dirtyRef, () => dirty, [dirty])
  if (config === null || source === undefined) return fallback
  const format = config.source_format ?? 'yaml'
  const canSave = canManage && mode === 'builder' && selected !== undefined && !save.isPending

  return (
    <form
      noValidate
      className="mx-auto flex w-full max-w-3xl flex-1 flex-col"
      onSubmit={(event) => {
        event.preventDefault()
        if (canSave) save.mutate(selected, { onSuccess: onClose })
      }}
    >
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
          <AgentConfigModelSelect
            items={models}
            value={value}
            placeholder={`${config.model.name} · ${config.model.provider_config}`}
            clearable={false}
            query={query}
            disabled={!canManage || save.isPending}
            effort={config.compiled_definition.model.reasoning?.effort ?? ''}
            pricingPending={pricingPending}
            onValueChange={(model) => {
              setSelectedId(model?.id ?? null)
              save.reset()
            }}
          />
          <AssistantBuilderFields
            key={config.id}
            orgId={orgId}
            projectId={projectId}
            config={config}
            source={source}
          />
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
                type="submit"
                disabled={!canSave}
                loading={save.isPending}
                className="w-full sm:w-auto"
              >
                Save model
              </Button>
            </>
          )}
        </div>
      </div>
    </form>
  )
}

function AssistantBuilderFields({
  orgId,
  projectId,
  config,
  source,
}: {
  orgId: string
  projectId: string
  config: AgentConfig
  source: string
}) {
  const [session] = useState(() => createBasicConfigSession(source, config.source_format ?? 'yaml'))
  const form = useAgentBuilderForm(
    session,
    undefined,
    { orgId, projectId },
    config.compiled_definition,
  )
  return session.initialDraft ? (
    <AgentConfigBasicForm orgId={orgId} projectId={projectId} form={form} />
  ) : (
    <AgentConfigDiagnostics issues={session.diagnostics} />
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
  const grants = useAssistantModels(orgId, projectId, {
    enabled: canManage,
    selectedId: selectedId ?? currentId,
  })
  const pricing = useClusterModelPricing(orgId, canManage)
  const { query } = grants
  const models = grants.models.map((item) => modelChoice(item, pricing))
  const selected = models.find((model) => model.id === selectedId)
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
  const value = selected ?? models.find((model) => model.id === currentId) ?? null
  return {
    models,
    query,
    selected,
    value,
    dirty,
    pricingPending: pricing.isPending,
    setSelectedId,
    save,
  }
}
