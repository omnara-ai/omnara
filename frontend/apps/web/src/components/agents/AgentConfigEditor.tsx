import type { Agent, AgentConfigErrorIssue } from '@omnara/sdk'
import type { ReactNode } from 'react'

import { AgentConfigBasicForm } from '@/components/agents/AgentConfigBasicForm'
import { AgentConfigDiagnostics } from '@/components/agents/AgentConfigDiagnostics'
import { AgentConfigIssueList } from '@/components/agents/AgentConfigIssueList'
import { AgentConfigModelField } from '@/components/agents/AgentConfigModelField'
import { AgentConfigYamlField } from '@/components/agents/AgentConfigYamlField'
import { ConfirmDiscardYamlDialog } from '@/components/agents/ConfirmDiscardYamlDialog'
import { PillTabs } from '@/components/agents/PillTabs'
import type { AgentConfigEditorState } from '@/components/agents/useAgentConfigEditor'

export function AgentConfigEditorFields({
  editor,
  agent,
  orgId,
  projectId,
  header,
  yamlFieldId,
  yamlFieldClassName,
  issues,
}: {
  editor: AgentConfigEditorState
  agent?: Agent
  orgId: string
  projectId: string
  header?: ReactNode
  yamlFieldId: string
  yamlFieldClassName: string
  issues?: readonly AgentConfigErrorIssue[]
}) {
  const { builderSession, canManage, dispatchMode, mode, showBuilder } = editor
  return (
    <>
      {(header != null || canManage) && (
        <div
          className={
            header != null ? 'flex items-center justify-between gap-3' : 'flex justify-end'
          }
        >
          {header}
          {canManage && (
            <PillTabs
              value={mode.mode}
              onValueChange={editor.switchMode}
              tabs={[
                { value: 'builder', label: 'Builder' },
                { value: 'yaml', label: editor.sourceFormat.toUpperCase() },
              ]}
            />
          )}
        </div>
      )}
      {builderSession != null && (
        <div className={showBuilder ? 'flex flex-col gap-5' : 'hidden'}>
          {editor.form.isManaged('model') && (
            <AgentConfigModelField
              orgId={orgId}
              projectId={projectId}
              value={editor.form.model}
              onChange={editor.form.setModel}
              onUnavailableChange={editor.form.reportModelUnavailable}
            />
          )}
          <AgentConfigBasicForm
            agent={agent}
            orgId={orgId}
            projectId={projectId}
            form={editor.form}
            configurationDirty={editor.dirty}
            onBeforeOAuthRedirect={editor.suppressUnsavedChangesWarning}
          />
          <AgentConfigIssueList issues={issues ?? []} />
        </div>
      )}
      {!showBuilder && (
        <AgentConfigYamlField
          id={yamlFieldId}
          value={editor.editorYaml}
          format={editor.sourceFormat}
          onChange={(value) => {
            dispatchMode({
              type: 'editor-yaml-changed',
              yaml: value,
              builderYaml: editor.builderYaml,
            })
          }}
          readOnly={!canManage}
          className={yamlFieldClassName}
          issues={issues}
        />
      )}
      {canManage && <AgentConfigDiagnostics issues={editor.compatibility} />}
      <ConfirmDiscardYamlDialog
        open={mode.confirmDiscard}
        onOpenChange={(open) => {
          dispatchMode({ type: 'set-confirm-discard', open })
        }}
        onConfirm={() => {
          dispatchMode({ type: 'discard-yaml-edits' })
        }}
      />
    </>
  )
}
