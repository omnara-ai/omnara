import { useOmnaraClient } from '@omnara/react'
import { type AgentConfigModel, type AgentModel, sdk } from '@omnara/sdk'
import { getAgentQueryKey } from '@omnara/sdk/tanstack'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'

import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'

import { ModelPicker } from './pickers'
import { useAssistantModels } from './useAssistantModels'

export function AssistantModelForm({
  orgID,
  projectID,
  agentID,
  current,
  onClose,
}: {
  orgID: string
  projectID: string
  agentID: string
  current: AgentConfigModel
  onClose: () => void
}) {
  const { models, query } = useAssistantModels(orgID, projectID)
  const [modelID, setModelID] = useState('')
  const selected = models.find((item) => item.model.id === modelID) ?? null
  const active = models.find((item) => item.model.id === current.configured_model_id)
  const client = useOmnaraClient()
  const cache = useQueryClient()
  const save = useMutation({
    mutationFn: async (model: AgentModel) => {
      const { data } = await sdk.editAgentConfigs({
        client,
        path: { orgID, projectID },
        body: {
          targets: [{ type: 'agent', agent_id: agentID }],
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
        queryKey: getAgentQueryKey({ client, path: { orgID, projectID, agentID } }),
      })
      onClose()
    },
  })
  return (
    <section className="space-y-2">
      <Label htmlFor="assistant-model">Assistant model</Label>
      <ModelPicker
        id="assistant-model"
        items={models}
        value={selected ?? active ?? null}
        placeholder={`${current.provider_config}/${current.name}`}
        clearable={false}
        query={query}
        disabled={save.isPending}
        onValueChange={(item) => {
          setModelID(item?.model.id ?? '')
          save.reset()
        }}
      />
      <Button
        size="sm"
        disabled={save.isPending || selected == null || selected === active}
        loading={save.isPending}
        onClick={() => {
          if (selected != null) save.mutate(selected.model)
        }}
      >
        Save model
      </Button>
      {save.error != null && (
        <p role="alert" className="text-destructive text-sm">
          {save.error.message}
        </p>
      )}
    </section>
  )
}
