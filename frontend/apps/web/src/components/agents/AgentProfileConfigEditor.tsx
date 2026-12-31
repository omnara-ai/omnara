import { useCreateAgentConfig, useUpdateAgentProfile } from '@omnara/react'
import type { AgentProfile } from '@omnara/sdk'
import { type Ref, type SyntheticEvent, useImperativeHandle, useState } from 'react'

import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigEditorFields } from '@/components/agents/AgentConfigEditor'
import { type AgentConfigMode } from '@/components/agents/agentConfigModeMachine'
import type { VersionSource } from '@/components/agents/agentConfigVersionDiff'
import { SubmitCheckFeedback } from '@/components/agents/SubmitCheckFeedback'
import { replaceEditorDraft, useAgentConfigEditor } from '@/components/agents/useAgentConfigEditor'
import { Button } from '@/components/ui/button'
import { FieldGroup } from '@/components/ui/field'
import { type ConfigSubmitError, configSubmitError, noConfigError } from '@/lib/agent-config-issues'

/** Reads and replaces the editor's unsaved draft from outside the form. */
export interface AgentConfigDraftHandle {
  draft: () => VersionSource
  replaceDraft: (source: string) => void
}

export function AgentProfileConfigEditor({
  ref,
  orgId,
  projectId,
  profile,
  canManage,
  preferredMode,
  onModeChange,
  onDirtyChange,
  onDiscard,
  onDelete,
}: {
  ref?: Ref<AgentConfigDraftHandle>
  orgId: string
  projectId: string
  profile: AgentProfile
  canManage: boolean
  preferredMode: AgentConfigMode
  onModeChange: (mode: AgentConfigMode) => void
  onDirtyChange: (dirty: boolean) => void
  onDiscard: () => void
  onDelete: () => void
}) {
  const createConfig = useCreateAgentConfig(orgId, projectId)
  const updateProfile = useUpdateAgentProfile(orgId, projectId)
  const source = profile.current_config.source ?? ''
  const editor = useAgentConfigEditor({
    orgId,
    projectId,
    source,
    sourceFormat: profile.current_config.source_format ?? 'yaml',
    canManage,
    preferredMode,
    onModeChange,
    onDirtyChange,
  })
  const [error, setError] = useState<ConfigSubmitError>(noConfigError)
  const pending = createConfig.isPending || updateProfile.isPending
  useImperativeHandle(
    ref,
    () => ({
      draft: () => ({ source: editor.yaml, format: editor.sourceFormat }),
      replaceDraft: (next) => {
        replaceEditorDraft(editor, next)
      },
    }),
    [editor],
  )

  async function submit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault()
    setError(noConfigError)
    if (!editor.saveCheck.check()) return
    try {
      const config = await createConfig.mutateAsync({
        source: editor.yaml,
        source_format: editor.sourceFormat,
      })
      await updateProfile.mutateAsync({
        agentProfileID: profile.id,
        config: config.id,
        expected_current_config_id: profile.current_config_id,
      })
    } catch (err) {
      setError(configSubmitError(err, 'Could not update agent profile'))
    }
  }

  return (
    <form
      noValidate
      className="mx-auto w-full max-w-3xl"
      onSubmit={(event) => {
        void submit(event)
      }}
    >
      <FieldGroup>
        <AgentConfigEditorFields
          editor={editor}
          orgId={orgId}
          projectId={projectId}
          yamlFieldId="agent-profile-config-yaml"
          yamlFieldClassName="h-[28rem]"
          issues={error.issues}
        />
        {editor.mode.mode === 'yaml' && (
          <AgentCompiledConfig definition={profile.current_config.compiled_definition} />
        )}
        {profile.current_config.source === undefined && editor.yaml.trim() === '' && (
          <p className="text-muted-foreground text-sm">
            The current source is unavailable. Paste the replacement configuration.
          </p>
        )}
        {error.message && (
          <p className="text-destructive text-sm whitespace-pre-wrap">{error.message}</p>
        )}
        <SubmitCheckFeedback
          problems={editor.saveCheck.problems}
          unchanged={editor.saveCheck.unchanged}
        />
        {canManage && (
          <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-end">
            {editor.dirty && !pending && (
              <Button
                type="button"
                variant="ghost"
                className="w-full sm:w-auto"
                onClick={onDiscard}
              >
                Discard changes
              </Button>
            )}
            <Button
              type="button"
              variant="ghost"
              className="text-destructive hover:text-destructive w-full sm:w-auto"
              onClick={onDelete}
            >
              Delete profile
            </Button>
            <Button type="submit" disabled={pending} loading={pending} className="w-full sm:w-auto">
              Save revision
            </Button>
          </div>
        )}
      </FieldGroup>
    </form>
  )
}
