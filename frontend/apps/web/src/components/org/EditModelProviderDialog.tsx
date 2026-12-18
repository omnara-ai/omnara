import { useConfiguredModels, useUpdateModelProvider } from '@omnara/react'
import { type ModelProviderConfig } from '@omnara/sdk'
import { type SyntheticEvent, useId, useState } from 'react'

import { KeyValueEditor } from '@/components/key-value/KeyValueEditor'
import {
  recordFromSecretRows,
  recordFromTextRows,
  type SecretRow,
  secretRowsFromRecord,
  secretRowsValid,
  type TextRow,
  textRowsFromRecord,
  textRowsValid,
} from '@/components/key-value/keyValueRows'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  CheckboxField,
  Field,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { useCompleteInfiniteQueryItems } from '@/hooks/use-complete-infinite-query-items'
import type { SubmitStatus } from '@/lib/submit-status'
import { idle, statusError, submitError } from '@/lib/submit-status'

import {
  awsRegionPattern,
  type FallbackKeyRow,
  fallbackKeyRowsValid,
  newFallbackKeyRow,
  parseBedrockEndpoint,
} from './CreateModelProviderDialogState'
import { FallbackKeysEditor } from './FallbackKeysEditor'

interface EditModelProviderState {
  baseUrl: string
  endpointPath: string
  timeout: string
  idleTimeout: string
  region: string
  fallbackKeyRows: FallbackKeyRow[]
  headerRows: TextRow[]
  secretHeaderRows: SecretRow[]
  status: SubmitStatus
}

function endpointEdits(
  provider: ModelProviderConfig,
  state: EditModelProviderState,
  repairService: boolean,
) {
  const baseUrl = state.baseUrl.trim()
  const path = state.endpointPath.trim()
  const region = state.region.trim()
  const signed = provider.auth_kind === 'sigv4'
  const original = parseBedrockEndpoint(provider.base_url, provider.endpoint_path)
  if (
    baseUrl === provider.base_url &&
    path === provider.endpoint_path &&
    (!signed || region === provider.auth_options.region)
  ) {
    const suggestedService =
      signed && original?.service !== provider.auth_options.service ? original?.service : undefined
    return {
      suggestedService,
      changes:
        suggestedService && repairService
          ? { auth_options: { service: suggestedService, region } }
          : {},
    }
  }
  const next = parseBedrockEndpoint(baseUrl, path)
  return {
    switchedTo:
      original && next && !original.gateway && !next.gateway && original.service !== next.service
        ? next.service
        : undefined,
    changes: {
      base_url: baseUrl,
      endpoint_path: path,
      auth_options: signed
        ? { service: next?.service ?? provider.auth_options.service, region }
        : undefined,
    },
  }
}

function BedrockModelIdHints({
  provider,
  toRuntime,
}: {
  provider: ModelProviderConfig
  toRuntime: boolean
}) {
  const query = useConfiguredModels(provider.org_id, provider.id)
  const { items } = useCompleteInfiniteQueryItems(query, true)
  return items.map((model) => {
    const slug = model.provider_model_slug
    const base = slug.replace(/-1:0$/, '')
    if (base !== 'openai.gpt-oss-20b' && base !== 'openai.gpt-oss-120b') return null
    const target = toRuntime ? `${base}-1:0` : base
    if (target === slug) return null
    return (
      <span key={model.id} className="block break-words">
        Edit {model.name} separately to change <code>{slug}</code> to <code>{target}</code>.
      </span>
    )
  })
}

function changedFallbackKeys(rows: FallbackKeyRow[], saved: string[]) {
  const ids = rows.map((row) => row.secretId)
  const unchanged = ids.length === saved.length && ids.every((id, index) => id === saved[index])
  return unchanged ? undefined : ids
}

export function EditModelProviderDialog({
  open,
  onOpenChange,
  orgId,
  provider,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  orgId: string
  provider: ModelProviderConfig
}) {
  const idPrefix = useId()
  const mutation = useUpdateModelProvider(orgId)
  const [state, setState] = useState<EditModelProviderState>({
    baseUrl: provider.base_url,
    endpointPath: provider.endpoint_path,
    timeout: String(provider.request_timeout_ms),
    idleTimeout: String(provider.idle_timeout_ms),
    region: provider.auth_options.region ?? '',
    fallbackKeyRows: provider.fallback_credential_secret_ids.map((secretId) =>
      newFallbackKeyRow(secretId),
    ),
    headerRows: textRowsFromRecord(provider.headers),
    secretHeaderRows: secretRowsFromRecord(provider.secret_headers),
    status: idle,
  })
  const errorMessage = statusError(state.status)
  const [repairService, setRepairService] = useState(false)
  const { changes, switchedTo, suggestedService } = endpointEdits(provider, state, repairService)

  async function submit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault()
    setState((prev) => ({ ...prev, status: idle }))
    try {
      await mutation.mutateAsync({
        modelProviderConfigID: provider.id,
        ...changes,
        request_timeout_ms: Number(state.timeout),
        idle_timeout_ms: Number(state.idleTimeout),
        fallback_credential_secret_ids: changedFallbackKeys(
          state.fallbackKeyRows,
          provider.fallback_credential_secret_ids,
        ),
        headers: recordFromTextRows(state.headerRows) ?? {},
        secret_headers: recordFromSecretRows(state.secretHeaderRows) ?? {},
      })
      onOpenChange(false)
    } catch (err) {
      const status = submitError(err, 'Could not update model provider')
      setState((prev) => ({
        ...prev,
        status,
      }))
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Edit {provider.name}</DialogTitle>
        </DialogHeader>
        <form onSubmit={(event) => void submit(event)}>
          <FieldGroup>
            <Field>
              <FieldLabel htmlFor={`${idPrefix}-base-url`}>Base URL</FieldLabel>
              <Input
                id={`${idPrefix}-base-url`}
                value={state.baseUrl}
                onChange={(event) => {
                  setState((prev) => ({ ...prev, baseUrl: event.target.value }))
                }}
              />
              {switchedTo && (
                <FieldDescription>
                  Model IDs can differ between Runtime and Mantle. Check existing IDs before saving.
                  {provider.api_format === 'openai-chat-completions' && (
                    <BedrockModelIdHints provider={provider} toRuntime={switchedTo === 'bedrock'} />
                  )}
                </FieldDescription>
              )}
            </Field>
            <Field>
              <FieldLabel htmlFor={`${idPrefix}-endpoint-path`}>Endpoint path</FieldLabel>
              <Input
                id={`${idPrefix}-endpoint-path`}
                value={state.endpointPath}
                onChange={(event) => {
                  setState((prev) => ({ ...prev, endpointPath: event.target.value }))
                }}
              />
            </Field>
            <Field>
              <FieldLabel htmlFor={`${idPrefix}-timeout`}>Total request timeout (ms)</FieldLabel>
              <Input
                id={`${idPrefix}-timeout`}
                type="number"
                min="1"
                max="2147483647"
                required
                value={state.timeout}
                onChange={(event) => {
                  setState((prev) => ({ ...prev, timeout: event.target.value }))
                }}
              />
              <FieldDescription>
                The total deadline includes reasoning and streaming for one attempt. Retries start a
                new deadline.
              </FieldDescription>
            </Field>
            <Field>
              <FieldLabel htmlFor={`${idPrefix}-idle-timeout`}>Idle timeout (ms)</FieldLabel>
              <Input
                id={`${idPrefix}-idle-timeout`}
                type="number"
                min="1"
                max="2147483647"
                required
                value={state.idleTimeout}
                onChange={(event) => {
                  setState((prev) => ({ ...prev, idleTimeout: event.target.value }))
                }}
              />
              <FieldDescription>
                Maximum wait for response headers or more response data. Heartbeats count as
                activity.
              </FieldDescription>
            </Field>
            {provider.auth_kind === 'sigv4' && (
              <Field>
                <FieldLabel htmlFor={`${idPrefix}-region`}>AWS signing region</FieldLabel>
                <Input
                  id={`${idPrefix}-region`}
                  required
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  pattern={awsRegionPattern.source}
                  value={state.region}
                  onChange={(event) => {
                    setState((prev) => ({ ...prev, region: event.target.value }))
                  }}
                />
              </Field>
            )}
            {suggestedService && (
              <CheckboxField
                name="repairService"
                label={`Fix signing service on save (${provider.auth_options.service} → ${suggestedService})`}
                checked={repairService}
                onChange={(event) => {
                  setRepairService(event.target.checked)
                }}
              />
            )}
            <FallbackKeysEditor
              orgId={orgId}
              enabled={open}
              kind={provider.auth_kind === 'sigv4' ? 'aws_credentials' : 'generic'}
              rows={state.fallbackKeyRows}
              onChange={(update) => {
                setState((prev) => ({ ...prev, fallbackKeyRows: update(prev.fallbackKeyRows) }))
              }}
            />
            <KeyValueEditor
              orgId={orgId}
              enabled={open}
              label="Headers"
              itemLabel="Header"
              keyPlaceholder="Header-Name"
              textRows={state.headerRows}
              secretRows={state.secretHeaderRows}
              onChange={({ textRows, secretRows }) => {
                setState((prev) => ({
                  ...prev,
                  headerRows: textRows,
                  secretHeaderRows: secretRows,
                }))
              }}
            />
            {errorMessage && <p className="text-destructive text-sm">{errorMessage}</p>}
            <DialogFooter>
              <Button
                type="submit"
                disabled={
                  mutation.isPending ||
                  state.baseUrl.trim() === '' ||
                  (provider.auth_kind === 'sigv4' && !awsRegionPattern.test(state.region.trim())) ||
                  !fallbackKeyRowsValid(state.fallbackKeyRows, provider.credential_secret_id) ||
                  !textRowsValid(state.headerRows) ||
                  !secretRowsValid(state.secretHeaderRows)
                }
                loading={mutation.isPending}
              >
                Save changes
              </Button>
            </DialogFooter>
          </FieldGroup>
        </form>
      </DialogContent>
    </Dialog>
  )
}
