import type { AgentConfigDefinitionCodeMode } from '@omnara/sdk'
import { useId } from 'react'

import { TriangleAlert } from '@/components/icons'
import { CheckboxField, FieldGroup } from '@/components/ui/field'

export function AgentConfigCodeModeField({
  value,
  onChange,
}: {
  value: AgentConfigDefinitionCodeMode | undefined
  onChange: (value: AgentConfigDefinitionCodeMode | undefined) => void
}) {
  const warningId = useId()
  return (
    <FieldGroup className="bg-card gap-3 rounded-xl border px-4 py-4 sm:px-5">
      <CheckboxField
        className="items-start"
        inputClassName="mt-0.5"
        label="Code mode"
        description={
          <>
            Let commands this agent runs call its tools with <code>omnarad call</code>.
          </>
        }
        aria-describedby={warningId}
        checked={value?.enabled === true}
        onChange={(event) => {
          if (event.target.checked) {
            onChange({ ...value, enabled: true })
            return
          }
          const hasPolicy = Object.keys(value ?? {}).some((key) => key !== 'enabled')
          onChange(hasPolicy ? { ...value, enabled: false } : undefined)
        }}
      />
      <div
        id={warningId}
        className="border-warning/30 bg-warning/5 text-warning flex items-start gap-2 rounded-md border px-3 py-2 text-sm"
      >
        <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
        <p>
          <span className="font-medium">
            Anyone with access to this machine can call this agent’s tools,
          </span>{' '}
          including other agents running on it. Only turn this on for machines dedicated to agents
          you trust.
        </p>
      </div>
    </FieldGroup>
  )
}
