import type { AgentConfig } from '@omnara/sdk'
import type { ConfigSourceFormat } from '@omnara/sdk/config-source'
import { useEffect, useState } from 'react'

import type { AgentConfigMode } from '@/components/agents/agentConfigModeMachine'
import { useMcpBuilderOAuthRestore } from '@/components/agents/pendingMcpBuilderOAuth'
import {
  createBasicConfigSession,
  emptyBasicConfig,
  useAgentBuilderForm,
} from '@/components/agents/useAgentBuilderForm'
import { useAgentConfigMode } from '@/components/agents/useAgentConfigMode'
import { useAgentUnsavedChangesWarning } from '@/components/agents/useAgentUnsavedChangesWarning'
import { useSubmitCheck } from '@/components/agents/useSubmitCheck'

export type AgentConfigEditorState = ReturnType<typeof useAgentConfigEditor>

export function useAgentConfigEditor({
  orgId,
  projectId,
  source,
  sourceFormat,
  saved,
  canManage,
  preferredMode,
  onModeChange,
  onDirtyChange,
}: {
  orgId: string
  projectId: string
  source: string
  sourceFormat: ConfigSourceFormat
  saved?: AgentConfig
  canManage: boolean
  preferredMode: AgentConfigMode
  onModeChange: (mode: AgentConfigMode) => void
  onDirtyChange: (dirty: boolean) => void
}) {
  const restored = useMcpBuilderOAuthRestore(canManage)
  const [session, setSession] = useState(() =>
    createBasicConfigSession(restored?.draft.originalSource ?? source, sourceFormat),
  )
  const builderAvailable = (canManage || saved !== undefined) && session.initialDraft != null
  const restoredSource = restored?.draft.savedSource ?? restored?.draft.originalSource
  const restoreProblem =
    restoredSource !== undefined && restoredSource !== source
      ? 'The configuration changed during OAuth authorization. This restored draft cannot be saved. Review your pending changes, reload the latest configuration, and reapply only your intended edits.'
      : null
  const form = useAgentBuilderForm(
    session,
    {
      ...(restored?.draft ?? session.initialDraft ?? emptyBasicConfig),
      savedSource: restored?.draft.savedSource ?? source,
    },
    { orgId, projectId },
    saved?.compiled_definition,
  )
  const controller = useAgentConfigMode({
    session,
    setSession,
    form,
    source,
    builderAvailable,
    initialMode: builderAvailable ? preferredMode : 'yaml',
  })
  const { mode, yaml } = controller
  const dirty = yaml !== source || form.dirty
  const suppressUnsavedChangesWarning = useAgentUnsavedChangesWarning(dirty)
  const problems = [...controller.problems, ...(restoreProblem ? [restoreProblem] : [])]
  const saveCheck = useSubmitCheck(problems, !dirty)

  useEffect(() => {
    onModeChange(mode.mode)
  }, [mode.mode, onModeChange])

  useEffect(() => {
    onDirtyChange(dirty)
  }, [dirty, onDirtyChange])

  return {
    ...controller,
    problems,
    compatibility: restoreProblem
      ? [
          ...controller.compatibility,
          {
            path: [],
            kind: 'fatal' as const,
            error: true,
            message: restoreProblem,
          },
        ]
      : controller.compatibility,
    canManage,
    saved,
    builderAvailable,
    form,
    dirty,
    suppressUnsavedChangesWarning,
    saveCheck,
  }
}

/**
 * Replaces the editor's text with `source` as an unsaved draft, switching to
 * the source editor so the whole draft is visible. The Builder adopts the
 * draft again when the user switches back to it.
 */
export function replaceEditorDraft(editor: AgentConfigEditorState, source: string) {
  editor.dispatchMode({ type: 'switch-mode', mode: 'yaml' })
  editor.dispatchMode({
    type: 'editor-yaml-changed',
    yaml: source,
    builderYaml: editor.builderYaml,
  })
}
