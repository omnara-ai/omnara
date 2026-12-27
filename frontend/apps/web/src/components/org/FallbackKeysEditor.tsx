import { useId } from 'react'

import { PlusIcon, Trash2Icon } from '@/components/icons'
import { CredentialSecretField } from '@/components/secrets/CredentialSecretField'
import { Button } from '@/components/ui/button'
import { Field, FieldDescription } from '@/components/ui/field'

import {
  type FallbackKeyRow,
  maxFallbackKeys,
  newFallbackKeyRow,
} from './CreateModelProviderDialogState'

export function FallbackKeysEditor({
  orgId,
  enabled,
  kind,
  rows,
  onChange,
}: {
  orgId: string
  enabled: boolean
  kind: 'generic' | 'aws_credentials'
  rows: FallbackKeyRow[]
  onChange: (update: (rows: FallbackKeyRow[]) => FallbackKeyRow[]) => void
}) {
  const titleId = useId()
  const label = kind === 'generic' ? 'Fallback API keys' : 'Fallback AWS credentials'
  return (
    <Field aria-labelledby={titleId}>
      <div className="flex items-center justify-between gap-3">
        <div id={titleId} className="type-label">
          {label}
        </div>
        <Button
          type="button"
          size="sm"
          variant="ghost"
          className="text-muted-foreground -my-1"
          disabled={rows.length >= maxFallbackKeys}
          onClick={() => {
            const row = newFallbackKeyRow()
            onChange((current) => [...current, row])
          }}
        >
          <PlusIcon />
          Add fallback
        </Button>
      </div>
      {rows.map((row, index) => (
        <div key={row.id} className="flex items-start gap-2">
          <div className="min-w-0 flex-1">
            <CredentialSecretField
              orgId={orgId}
              enabled={enabled}
              kind={kind}
              label={`Fallback ${String(index + 1)}`}
              value={row.secretId}
              placeholder={
                kind === 'generic' ? 'Search secrets…' : 'Search AWS credential secrets…'
              }
              onChange={(secretId) => {
                onChange((current) =>
                  current.map((item) => (item.id === row.id ? { ...item, secretId } : item)),
                )
              }}
            />
          </div>
          <Button
            type="button"
            size="icon"
            variant="ghost"
            className="text-muted-foreground size-8"
            aria-label={`Remove fallback ${index + 1}`}
            onClick={() => {
              onChange((current) => current.filter((candidate) => candidate.id !== row.id))
            }}
          >
            <Trash2Icon />
          </Button>
        </div>
      ))}
      <FieldDescription>
        Tried in order when the main key is rejected, lacks access to the model, or is out of
        credit.
      </FieldDescription>
    </Field>
  )
}
