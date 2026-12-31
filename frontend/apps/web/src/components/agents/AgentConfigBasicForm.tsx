import { useToolCatalog } from '@omnara/react'
import type { Agent } from '@omnara/sdk'
import type { ReactNode } from 'react'

import { AgentConfigAgentsField } from '@/components/agents/AgentConfigAgentsField'
import { AgentConfigCodeModeField } from '@/components/agents/AgentConfigCodeModeField'
import { AgentConfigGitCredentialsField } from '@/components/agents/AgentConfigGitCredentialsField'
import { AgentConfigMachineSourcesField } from '@/components/agents/AgentConfigMachineSourcesField'
import { AgentConfigMcpServersField } from '@/components/agents/AgentConfigMcpServersField'
import { AgentConfigMemoryField } from '@/components/agents/AgentConfigMemoryField'
import { AgentConfigSectionCard } from '@/components/agents/AgentConfigSectionCard'
import { AgentConfigSkillsField } from '@/components/agents/AgentConfigSkillsField'
import { newSubagent } from '@/components/agents/agentConfigSubagents'
import { AgentConfigSubagentsField } from '@/components/agents/AgentConfigSubagentsField'
import { AgentConfigToolsSection } from '@/components/agents/AgentConfigToolsSection'
import type { AgentBuilderForm } from '@/components/agents/useAgentBuilderForm'
import { ChevronRightIcon } from '@/components/icons'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Field, FieldGroup, RequiredFieldLabel } from '@/components/ui/field'
import { Separator } from '@/components/ui/separator'
import { Spinner } from '@/components/ui/spinner'
import { Textarea } from '@/components/ui/textarea'
import type { BudgetDraft } from '@/components/usage/budget-form'

export function AgentConfigBasicForm({
  orgId,
  projectId,
  form,
  configurationDirty = form.dirty,
  omnaraManaged = false,
  agent,
  agentName,
  onBeforeOAuthRedirect,
  budget,
  advanced,
}: {
  orgId: string
  projectId: string
  form: AgentBuilderForm
  configurationDirty?: boolean
  omnaraManaged?: boolean
  agent?: Agent
  agentName?: string
  onBeforeOAuthRedirect?: () => void
  budget?: BudgetDraft
  advanced?: ReactNode
}) {
  const toolCatalog = useToolCatalog()
  const presetReadOnly = form.locked || omnaraManaged

  return (
    <FieldGroup className="gap-5">
      {form.isManaged('instruction') && (
        <Field>
          <RequiredFieldLabel htmlFor="agent-config-basic-instruction">
            Instructions
          </RequiredFieldLabel>
          <Textarea
            id="agent-config-basic-instruction"
            required
            value={form.instruction}
            placeholder="You are a research assistant. When given a topic, gather sources and produce a short summary with citations."
            className="max-h-96 min-h-20 resize-y"
            readOnly={presetReadOnly}
            onChange={(event) => {
              form.setInstruction(event.target.value)
            }}
          />
        </Field>
      )}
      <div className="flex flex-col gap-4">
        <div className="flex items-center gap-3 pt-2">
          <Separator className="flex-1" />
          <span className="text-muted-foreground shrink-0 text-xs">Optional</span>
        </div>
        <div className="flex min-w-0 flex-col gap-3">
          {form.isManaged('machine_sources') && (
            <fieldset disabled={form.locked} className="min-w-0">
              <AgentConfigMachineSourcesField
                orgId={orgId}
                projectId={projectId}
                sources={form.machineSources}
                onSourcesChange={form.setMachineSources}
                onUnavailableIdsChange={form.reportUnavailableSourceIds}
              />
            </fieldset>
          )}
          {form.isManaged('tools') && (
            <AgentConfigToolsSection
              catalog={toolCatalog.data}
              form={form}
              configurationDirty={configurationDirty}
              readOnly={presetReadOnly}
            />
          )}
          <ToolLoadStatus catalog={toolCatalog} form={form} />
          <fieldset disabled={form.locked} className="flex min-w-0 flex-col gap-3 empty:hidden">
            {Object.keys(form.interactionHandlers).length > 0 && (
              <AgentConfigSectionCard title="Integration capabilities" action={null}>
                <div className="space-y-2 px-4 pb-4 text-sm sm:px-5">
                  <p>Interaction handlers: {Object.keys(form.interactionHandlers).join(', ')}</p>
                  <p className="text-muted-foreground">
                    Edit interaction settings in YAML. Sending tools are configured separately.
                  </p>
                </div>
              </AgentConfigSectionCard>
            )}
            {form.isManaged('skills') && (
              <AgentConfigSkillsField
                orgId={orgId}
                projectId={projectId}
                selectedIds={form.skillIds}
                onSelectedIdsChange={form.setSkillIds}
                onUnavailableIdsChange={form.reportUnavailableSkillIds}
              />
            )}
            <AgentRelationshipFields
              agent={agent}
              form={form}
              orgId={orgId}
              projectId={projectId}
            />
            {form.isManaged('mcp') && (
              <AgentConfigMcpServersField
                orgId={orgId}
                projectId={projectId}
                permissionProfile={toolCatalog.data?.mcp_tool_permissions}
                servers={form.mcpServers}
                onServersChange={form.setMcpServers}
                builderDraft={form.draft}
                agentName={agentName}
                budget={budget}
                onBeforeOAuthRedirect={onBeforeOAuthRedirect}
                locked={form.locked}
              />
            )}
            {form.isManaged('memory_stores') && (
              <AgentConfigMemoryField
                orgId={orgId}
                projectId={projectId}
                stores={form.memoryStores}
                onChange={form.setMemoryStores}
              />
            )}
          </fieldset>
        </div>
        <Collapsible className="pt-1">
          <CollapsibleTrigger className="text-muted-foreground hover:text-foreground focus-visible:ring-ring group flex items-center gap-1.5 rounded-sm py-1 text-left text-sm focus-visible:ring-2 focus-visible:ring-offset-2">
            <ChevronRightIcon className="size-3.5 transition-transform group-data-[state=open]:rotate-90" />
            Advanced
          </CollapsibleTrigger>
          <CollapsibleContent asChild forceMount>
            <fieldset
              disabled={form.locked}
              className="flex min-w-0 flex-col gap-3 pt-4 data-[state=closed]:hidden"
            >
              {advanced}
              {form.isManaged('git_credentials') && (
                <AgentConfigGitCredentialsField
                  orgId={orgId}
                  projectId={projectId}
                  value={form.gitCredentials}
                  onChange={form.setGitCredentials}
                />
              )}
              {form.isManaged('code_mode') && (
                <AgentConfigCodeModeField value={form.codeMode} onChange={form.setCodeMode} />
              )}
            </fieldset>
          </CollapsibleContent>
        </Collapsible>
      </div>
    </FieldGroup>
  )
}

function ToolLoadStatus({
  catalog,
  form,
}: {
  catalog: ReturnType<typeof useToolCatalog>
  form: AgentBuilderForm
}) {
  function retryTools() {
    if (catalog.isLoadingError) void catalog.refetch()
    if (form.toolsError) form.retryTools()
  }

  return (
    <>
      {(catalog.isPending || form.toolsPending) && (
        <p role="status" className="text-muted-foreground flex items-center gap-2 text-sm">
          <Spinner className="size-4" /> Loading tools…
        </p>
      )}
      {(catalog.isLoadingError || form.toolsError) && (
        <p className="text-destructive text-sm" role="alert">
          {form.toolsError ? form.toolsErrorMessage : 'Couldn’t load tools.'}{' '}
          <button type="button" className="underline" onClick={retryTools}>
            Retry
          </button>
        </p>
      )}
    </>
  )
}

function AgentRelationshipFields({
  form,
  agent,
  orgId,
  projectId,
}: {
  form: AgentBuilderForm
  agent?: Agent
  orgId: string
  projectId: string
}) {
  const manageSubagents = form.isManaged('subagents')
  const manageAgents = !agent?.parent_agent_id && form.isManaged('agents')
  if (!manageSubagents && !manageAgents) return null
  return (
    <AgentConfigAgentsField
      orgId={orgId}
      projectId={projectId}
      value={form.agents}
      currentAgentId={agent?.id}
      onChange={manageAgents ? form.setAgents : undefined}
      onAddSubagent={
        manageSubagents
          ? () => {
              form.setSubagents([...form.subagents, newSubagent()])
            }
          : undefined
      }
    >
      {manageSubagents && form.subagents.length > 0 && (
        <AgentConfigSubagentsField
          orgId={orgId}
          projectId={projectId}
          subagents={form.subagents}
          parentReasoningEffort={form.model.reasoningEffort}
          maxSubagents={form.maxSubagents}
          maxDepth={form.maxDepth}
          onSubagentsChange={form.setSubagents}
          onMaxSubagentsChange={form.isManaged('max_subagents') ? form.setMaxSubagents : undefined}
          onMaxDepthChange={form.isManaged('max_depth') ? form.setMaxDepth : undefined}
        />
      )}
    </AgentConfigAgentsField>
  )
}
