import { useCreateModelProvider, useDeleteModelProvider } from '@omnara/react'
import type { CreateModelProviderConfigRequest, ModelProviderConfig } from '@omnara/sdk'
import { type SyntheticEvent, useState } from 'react'

import { KeyValueEditor } from '@/components/key-value/KeyValueEditor'
import { recordFromSecretRows, recordFromTextRows } from '@/components/key-value/keyValueRows'
import { OverridesCollapsible } from '@/components/machines/MachineOverrideFields'
import { CredentialSecretField } from '@/components/secrets/CredentialSecretField'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Field, FieldGroup, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { ResourceNameFieldError } from '@/components/ui/resource-name-error'
import type { SubmitStatus } from '@/lib/submit-status'
import { idle, statusError, submitError } from '@/lib/submit-status'

import { AddConfiguredModelsView } from './AddConfiguredModelsView'
import {
  bedrockAPIOption,
  bedrockBaseUrl,
  createModelProviderFormDefaults,
  createModelProviderFormValid,
  type CreateModelProviderFormValues,
  modelProviderEndpointDefaults,
  modelProviderOption,
  providerSecretName,
} from './CreateModelProviderDialogState'
import { FallbackKeysEditor } from './FallbackKeysEditor'
import { BedrockRegionField, ModelProviderEndpointSettings } from './ModelProviderEndpoint'
import { ModelProviderTypeSelect } from './ModelProviderTypeSelect'

type ProviderStep =
  | { step: 'provider' }
  | {
      step: 'models'
      provider: ModelProviderConfig
    }

function modelProviderRequest(
  values: CreateModelProviderFormValues,
): CreateModelProviderConfigRequest {
  const common = {
    name: values.name,
    credential_secret_id: values.secretId,
    fallback_credential_secret_ids:
      values.fallbackKeyRows.length === 0
        ? undefined
        : values.fallbackKeyRows.map((row) => row.secretId),
    headers: recordFromTextRows(values.headerRows),
    secret_headers: recordFromSecretRows(values.secretHeaderRows),
  }
  if (values.provider !== 'bedrock') {
    const preset = modelProviderOption(values.provider).endpoint
    const baseUrl = values.baseUrl.trim()
    // An untouched preset endpoint stays a preset; an edited one is sent explicitly.
    if (
      values.provider !== 'custom' &&
      preset?.baseUrl === baseUrl &&
      preset.apiFormat === values.apiFormat
    ) {
      return { ...common, preset: values.provider }
    }
    const request: CreateModelProviderConfigRequest = {
      ...common,
      api_format: values.apiFormat,
      base_url: baseUrl,
    }
    if (values.provider === 'openrouter' && values.apiFormat === 'openai-chat-completions') {
      request.api_variant = 'openrouter'
    }
    return request
  }

  const api = bedrockAPIOption(values.bedrockAPI)
  const region = values.region.trim()
  const request: CreateModelProviderConfigRequest = {
    ...common,
    api_format: api.apiFormat,
    api_variant: 'bedrock',
    base_url: bedrockBaseUrl(values.bedrockAPI, region),
  }
  if (values.bedrockAuth !== 'sigv4') return request
  return {
    ...request,
    auth_kind: 'sigv4',
    auth_options: { service: 'bedrock-mantle', region },
  }
}

function credentialFieldCopy(
  values: CreateModelProviderFormValues,
  provider: ReturnType<typeof modelProviderOption>,
) {
  if (values.provider === 'bedrock' && values.bedrockAuth === 'sigv4') {
    return {
      label: 'AWS credentials',
      placeholder: 'Search AWS credential secrets…',
      emptyDescription: 'No AWS credentials yet — use New secret to create one.',
      defaultSecretName: 'bedrock-aws-credentials',
      kind: 'aws_credentials' as const,
    }
  }
  return {
    label: 'API key',
    placeholder: 'Search secrets…',
    emptyDescription: `No secrets yet — use New secret to store your ${provider.label} API key.`,
    defaultSecretName: providerSecretName(values.provider),
    kind: 'generic' as const,
  }
}

export function CreateModelProviderDialog({
  open,
  onOpenChange,
  orgId,
  defaultProjectIds,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  orgId: string
  /** Projects the provider's first models are shared with unless deselected. */
  defaultProjectIds?: string[]
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <ModelProviderWizard
          orgId={orgId}
          defaultProjectIds={defaultProjectIds}
          onDone={() => {
            onOpenChange(false)
          }}
        />
      </DialogContent>
    </Dialog>
  )
}

export function ModelProviderWizard({
  orgId,
  defaultProjectIds,
  inline,
  onDone,
}: {
  orgId: string
  defaultProjectIds?: string[]
  inline?: boolean
  onDone: () => void
}) {
  const createModelProvider = useCreateModelProvider(orgId)
  const deleteModelProvider = useDeleteModelProvider(orgId)
  const [phase, setPhase] = useState<ProviderStep>({ step: 'provider' })
  const [values, setValues] = useState<CreateModelProviderFormValues>(
    createModelProviderFormDefaults,
  )
  const [status, setStatus] = useState<SubmitStatus>(idle)
  const [advancedOpen, setAdvancedOpen] = useState(false)
  const providerPending = createModelProvider.isPending
  const canSubmit = !providerPending && createModelProviderFormValid(values)

  function setHeaderSecret(rowId: string, secretId: string) {
    setValues((prev) => ({
      ...prev,
      secretHeaderRows: prev.secretHeaderRows.map((row) =>
        row.id === rowId ? { ...row, secretId } : row,
      ),
    }))
  }

  async function submitProvider(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!canSubmit) return
    setStatus(idle)
    try {
      const result = await createModelProvider.mutateAsync(modelProviderRequest(values))
      setPhase({
        step: 'models',
        provider: result.config,
      })
    } catch (err) {
      setStatus(submitError(err, 'Could not add provider'))
    }
  }

  // Deletes the provider whose catalog failed so its settings, kept in the form, can be fixed.
  async function backToProviderSettings(providerId: string) {
    await deleteModelProvider.mutateAsync(providerId)
    setPhase({ step: 'provider' })
  }

  const provider = modelProviderOption(values.provider)
  const credential = credentialFieldCopy(values, provider)

  if (phase.step === 'models') {
    return (
      <AddConfiguredModelsView
        orgId={orgId}
        providers={[phase.provider]}
        defaultProviderId={phase.provider.id}
        defaultProjectIds={defaultProjectIds}
        dismissLabel={inline ? 'Back' : 'Skip for now'}
        inline={inline}
        onDone={onDone}
        onEditProvider={() => backToProviderSettings(phase.provider.id)}
      />
    )
  }

  return (
    <>
      {!inline && (
        <DialogHeader>
          <DialogTitle>Add model provider</DialogTitle>
          <DialogDescription className="sr-only">
            Connect OpenAI, OpenRouter, Anthropic, Google Gemini, Amazon Bedrock, OpenLake, or a
            custom endpoint.
          </DialogDescription>
        </DialogHeader>
      )}
      <form
        className="@container"
        onSubmit={(event) => {
          void submitProvider(event)
        }}
      >
        <FieldGroup className={inline ? 'gap-4' : undefined}>
          <ModelProviderTypeSelect
            value={values.provider}
            onValueChange={(nextProvider) => {
              setValues((prev) => ({
                ...prev,
                ...modelProviderEndpointDefaults(nextProvider),
                provider: nextProvider,
                secretId: '',
                fallbackKeyRows: [],
                secretHeaderRows: [],
              }))
              if (nextProvider === 'custom') setAdvancedOpen(true)
            }}
          />
          <div
            className={
              inline
                ? '@container/credentials grid gap-4'
                : 'grid items-start gap-4 @lg:grid-cols-2'
            }
          >
            <Field>
              <FieldLabel htmlFor="mp-name">Name</FieldLabel>
              <Input
                id="mp-name"
                required
                value={values.name}
                placeholder={`Production ${provider.label}`}
                onChange={(event) => {
                  setValues((prev) => ({ ...prev, name: event.target.value }))
                }}
              />
              <ResourceNameFieldError value={values.name} />
            </Field>
            <CredentialSecretField
              key={`${values.provider}-${values.bedrockAuth}`}
              orgId={orgId}
              enabled
              value={values.secretId}
              onChange={(secretId) => {
                setValues((prev) => ({ ...prev, secretId }))
              }}
              label={credential.label}
              placeholder={credential.placeholder}
              emptyDescription={inline ? undefined : credential.emptyDescription}
              defaultSecretName={credential.defaultSecretName}
              secretValuePlaceholder={provider.keyPlaceholder}
              kind={credential.kind}
            />
            {values.provider === 'bedrock' && (
              <BedrockRegionField
                values={values}
                onChange={(patch) => {
                  setValues((prev) => ({ ...prev, ...patch }))
                }}
              />
            )}
          </div>
          <OverridesCollapsible title="Advanced" open={advancedOpen} onOpenChange={setAdvancedOpen}>
            <FieldGroup>
              <ModelProviderEndpointSettings
                values={values}
                onChange={(patch) => {
                  setValues((prev) => ({ ...prev, ...patch }))
                }}
              />
              <FallbackKeysEditor
                orgId={orgId}
                enabled
                kind={credential.kind}
                rows={values.fallbackKeyRows}
                onChange={(update) => {
                  setValues((prev) => ({ ...prev, fallbackKeyRows: update(prev.fallbackKeyRows) }))
                }}
              />
              <KeyValueEditor
                onInlineSecretChange={inline ? setHeaderSecret : undefined}
                orgId={orgId}
                enabled
                label="Headers"
                itemLabel="Header"
                keyPlaceholder="Header-Name"
                textRows={values.headerRows}
                secretRows={values.secretHeaderRows}
                onChange={({ textRows, secretRows }) => {
                  setValues((prev) => ({
                    ...prev,
                    headerRows: textRows,
                    secretHeaderRows: secretRows,
                  }))
                }}
              />
            </FieldGroup>
          </OverridesCollapsible>
          {statusError(status) && <p className="text-destructive text-sm">{statusError(status)}</p>}
          <DialogFooter
            className={
              inline
                ? 'flex-row justify-center sm:justify-center'
                : '-mx-4 border-t px-4 pt-4 sm:-mx-6 sm:px-6'
            }
          >
            <Button type="button" variant="outline" disabled={providerPending} onClick={onDone}>
              Cancel
            </Button>
            <Button type="submit" disabled={!canSubmit} loading={providerPending}>
              Add provider
            </Button>
          </DialogFooter>
        </FieldGroup>
      </form>
    </>
  )
}
