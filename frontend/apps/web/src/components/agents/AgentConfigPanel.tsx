import { useAgentConfig, useOmnaraClient, useUpdateAgentConfig } from '@omnara/react'
import { type Agent, type AgentConfig, ApiError } from '@omnara/sdk'
import { getAgentConfigGeneratedSourceOptions } from '@omnara/sdk/tanstack'
import { useQuery } from '@tanstack/react-query'
import { type RefObject, type SyntheticEvent, useState } from 'react'

import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigEditorFields } from '@/components/agents/AgentConfigEditor'
import { type AgentConfigMode } from '@/components/agents/agentConfigModeMachine'
import { AgentConfigVersionHistory } from '@/components/agents/AgentConfigVersionHistory'
import { SubmitCheckFeedback } from '@/components/agents/SubmitCheckFeedback'
import { replaceEditorDraft, useAgentConfigEditor } from '@/components/agents/useAgentConfigEditor'
import { Button } from '@/components/ui/button'
import { FieldGroup } from '@/components/ui/field'
import { Spinner } from '@/components/ui/spinner'
import { type ConfigSubmitError, configSubmitError, noConfigError } from '@/lib/agent-config-issues'

export const discardConfigEditsPrompt = 'You have unsaved configuration changes. Discard them?'

export function AgentConfigPanel({
  orgId,
  projectId,
  agent,
  managed,
  canManage,
  dirtyRef,
  onClose,
}: {
  orgId: string
  projectId: string
  agent: Agent
  managed: boolean
  canManage: boolean
  dirtyRef: RefObject<boolean | null>
  onClose: () => void
}) {
  const configQuery = useAgentConfig(orgId, projectId, agent.current_config_id)
  const [resetNonce, setResetNonce] = useState(0)
  const [preferredMode, setPreferredMode] = useState<AgentConfigMode>('builder')
  const [baseline, setBaseline] = useState<AgentConfig | null>(null)
  const editable = canManage && agent.state !== 'archived'
  const draftBaseline = editable ? (baseline ?? configQuery.data ?? null) : null
  if (draftBaseline !== baseline) setBaseline(draftBaseline)
  const config = editable ? draftBaseline : (configQuery.data ?? null)
  const { source, loadingSource, refetchSource } = useEditableSource(orgId, projectId, config)

  return (
    <div className="flex min-h-full flex-col gap-4">
      {config !== null && source !== undefined ? (
        <AgentConfigPanelEditor
          key={`${config.id}:${String(editable)}:${resetNonce}`}
          orgId={orgId}
          projectId={projectId}
          agent={agent}
          config={config}
          source={source}
          managed={managed}
          canManage={editable}
          preferredMode={preferredMode}
          onModeChange={setPreferredMode}
          onDirtyChange={(dirty) => {
            dirtyRef.current = dirty
          }}
          onDiscard={() => {
            setBaseline(configQuery.data ?? null)
            setResetNonce((nonce) => nonce + 1)
            dirtyRef.current = false
          }}
          onClose={onClose}
        />
      ) : configQuery.isPending || loadingSource ? (
        <>
          <h2 className="type-card-title">Agent configuration</h2>
          <Spinner className="mx-auto my-8" />
        </>
      ) : (
        <>
          <h2 className="type-card-title">Agent configuration</h2>
          <div className="flex items-center gap-3">
            <p className="text-muted-foreground text-sm">Couldn&rsquo;t load the agent config.</p>
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                void (config === null ? configQuery.refetch() : refetchSource())
              }}
            >
              Retry
            </Button>
          </div>
          <div className="pinned-actions mt-auto flex border-t py-3">
            <Button type="button" variant="ghost" onClick={onClose}>
              Close
            </Button>
          </div>
        </>
      )}
    </div>
  )
}

function useEditableSource(orgId: string, projectId: string, config: AgentConfig | null) {
  const client = useOmnaraClient()
  const generated = useQuery({
    ...getAgentConfigGeneratedSourceOptions({
      path: { orgID: orgId, projectID: projectId, agentConfigID: config?.id ?? '' },
      client,
    }),
    enabled: config !== null && config.source === undefined,
    staleTime: Infinity,
    gcTime: 0,
  })
  return {
    source: config?.source ?? generated.data?.source,
    loadingSource: generated.isLoading,
    refetchSource: generated.refetch,
  }
}

function AgentConfigPanelEditor({
  orgId,
  projectId,
  agent,
  config,
  source,
  managed,
  canManage,
  preferredMode,
  onModeChange,
  onDirtyChange,
  onDiscard,
  onClose,
}: {
  orgId: string
  projectId: string
  agent: Agent
  config: AgentConfig
  source: string
  managed: boolean
  canManage: boolean
  preferredMode: AgentConfigMode
  onModeChange: (mode: AgentConfigMode) => void
  onDirtyChange: (dirty: boolean) => void
  onDiscard: () => void
  onClose: () => void
}) {
  const updateConfig = useUpdateAgentConfig(orgId, projectId, agent.id)
  const editor = useAgentConfigEditor({
    orgId,
    projectId,
    source,
    sourceFormat: config.source_format ?? 'yaml',
    saved: canManage ? undefined : config,
    canManage,
    preferredMode,
    onModeChange,
    onDirtyChange,
  })
  const [error, setError] = useState<ConfigSubmitError>(noConfigError)

  function submit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault()
    setError(noConfigError)
    if (!editor.saveCheck.check()) return
    updateConfig.mutate(
      {
        source: editor.yaml,
        source_format: editor.sourceFormat,
        expected_current_config_id: config.id,
      },
      {
        onSuccess: onClose,
        onError: (err) => {
          if (err instanceof ApiError && err.code === 'state_transition_conflict') {
            setError({
              message:
                'The agent’s configuration changed while you were editing. Discard your changes to load the latest version, then reapply them.',
              issues: [],
            })
            return
          }
          setError(configSubmitError(err, 'Could not update the agent config'))
        },
      },
    )
  }

  return (
    <form noValidate className="mx-auto flex w-full max-w-3xl flex-1 flex-col" onSubmit={submit}>
      <FieldGroup
        inert={updateConfig.isPending}
        className="before-pinned-actions:floating-launcher:pb-20 pb-6"
      >
        <AgentConfigEditorFields
          agent={agent}
          editor={editor}
          orgId={orgId}
          projectId={projectId}
          header={
            <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
              <h2 className="type-card-title">Agent configuration</h2>
              <AgentConfigVersionHistory
                orgId={orgId}
                projectId={projectId}
                agent={agent}
                expectedCurrentConfigId={config.id}
                canManage={canManage}
                draft={{
                  source: { source: editor.yaml, format: editor.sourceFormat },
                  dirty: editor.dirty,
                  onChange: (next) => {
                    replaceEditorDraft(editor, next)
                  },
                }}
                onRestored={onClose}
              />
            </div>
          }
          yamlFieldId="agent-config-panel-yaml"
          yamlFieldClassName="h-[24rem]"
          issues={error.issues}
          omnaraManaged={managed}
        />
        {editor.mode.mode === 'yaml' && (
          <AgentCompiledConfig definition={config.compiled_definition} />
        )}
      </FieldGroup>
      <div className="bg-background pinned-actions sticky bottom-0 z-10 mt-auto flex flex-col gap-2 border-t py-3">
        <SubmitCheckFeedback
          problems={editor.saveCheck.problems}
          unchanged={editor.saveCheck.unchanged}
        />
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
          <Button
            type="button"
            variant="ghost"
            className="w-full sm:w-auto"
            onClick={() => {
              if (editor.dirty && !window.confirm(discardConfigEditsPrompt)) return
              onClose()
            }}
          >
            {canManage ? 'Cancel editing' : 'Close'}
          </Button>
          <div className="flex w-full flex-col gap-2 sm:w-auto sm:flex-row sm:items-center sm:gap-3">
            {error.message && (
              <p className="text-destructive text-sm whitespace-pre-wrap">{error.message}</p>
            )}
            {canManage && editor.dirty && !updateConfig.isPending && (
              <Button
                type="button"
                variant="ghost"
                className="w-full sm:w-auto"
                onClick={onDiscard}
              >
                Discard changes
              </Button>
            )}
            {canManage && (
              <Button
                type="submit"
                disabled={updateConfig.isPending}
                loading={updateConfig.isPending}
                className="w-full sm:w-auto"
              >
                Save config
              </Button>
            )}
          </div>
        </div>
      </div>
    </form>
  )
}
