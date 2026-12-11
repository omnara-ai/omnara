import type { Secret } from '@omnara/sdk'
import { useId, useState } from 'react'

import { PlusIcon, Trash2Icon } from '@/components/icons'
import { NewSecretDialog } from '@/components/secrets/NewSecretDialog'
import { SecretSelect } from '@/components/secrets/SecretTypeaheadField'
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
  onChange: (rows: FallbackKeyRow[]) => void
}) {
  const titleId = useId()
  const [creatingSecretFor, setCreatingSecretFor] = useState<string | null>(null)
  const [createdSecrets, setCreatedSecrets] = useState<ReadonlyMap<string, Secret>>(new Map())
  const label = kind === 'generic' ? 'Fallback API keys' : 'Fallback AWS credentials'
  function updateRow(id: string, secretId: string) {
    onChange(rows.map((row) => (row.id === id ? { ...row, secretId } : row)))
  }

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
            onChange([...rows, newFallbackKeyRow()])
          }}
        >
          <PlusIcon />
          Add fallback
        </Button>
      </div>
      {rows.map((row, index) => (
        <div key={row.id} className="flex items-center gap-2">
          <div className="min-w-0 flex-1">
            <label htmlFor={`${titleId}-${row.id}`} className="sr-only">
              Fallback {index + 1}
            </label>
            <SecretSelect
              inputId={`${titleId}-${row.id}`}
              orgId={orgId}
              enabled={enabled}
              kind={kind}
              value={row.secretId}
              knownSecret={createdSecrets.get(row.secretId)}
              placeholder={
                kind === 'generic' ? 'Search secrets…' : 'Search AWS credential secrets…'
              }
              onChange={(secretId) => {
                updateRow(row.id, secretId)
              }}
              onCreateSecret={
                kind === 'generic'
                  ? () => {
                      setCreatingSecretFor(row.id)
                    }
                  : undefined
              }
            />
          </div>
          <Button
            type="button"
            size="icon"
            variant="ghost"
            className="text-muted-foreground size-8"
            aria-label={`Remove fallback ${index + 1}`}
            onClick={() => {
              onChange(rows.filter((candidate) => candidate.id !== row.id))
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
      {creatingSecretFor !== null && (
        <NewSecretDialog
          orgId={orgId}
          onClose={() => {
            setCreatingSecretFor(null)
          }}
          onCreated={(secret) => {
            setCreatedSecrets((current) => new Map(current).set(secret.id, secret))
            updateRow(creatingSecretFor, secret.id)
            setCreatingSecretFor(null)
          }}
        />
      )}
    </Field>
  )
}
