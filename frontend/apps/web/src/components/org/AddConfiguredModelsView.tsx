import type { DiscoveredProviderModel, ModelCatalog, ModelProviderConfig } from '@omnara/sdk'
import { useState } from 'react'

import {
  ConfiguredModelPickerFooter,
  ConfiguredModelPickerHeader,
  type DiscardProviderAction,
  DiscardProviderButton,
} from './ConfiguredModelPickerChrome'
import { ConfiguredModelPickerList } from './ConfiguredModelPickerList'
import {
  type ConfiguredModelDraft,
  configuredModelDraft,
  configuredModelDraftError,
} from './CreateConfiguredModelDialogState'
import { bedrockModelError, parseBedrockEndpoint } from './CreateModelProviderDialogState'
import { useConfiguredModelSubmission } from './useConfiguredModelSubmission'
import { useModelPickerKeyboard } from './useModelPickerKeyboard'
import { useModelPickerOptions } from './useModelPickerOptions'

function useProviderSelection(providers: ModelProviderConfig[], defaultProviderId?: string) {
  const [selected, setSelected] = useState<ModelProviderConfig>()
  const providerId = selected?.id ?? defaultProviderId ?? providers[0]?.id ?? ''
  const listed = providers.find((candidate) => candidate.id === providerId)
  if (!selected && listed) setSelected(listed)
  const provider = listed ?? selected
  const options = selected && !listed ? [selected, ...providers] : providers
  return { provider, providerId, options, setSelected }
}

/**
 * Pick models from a provider's catalog (or by slug), adjust each one's name and
 * token limits, and create them together, optionally sharing them with projects.
 */
export function AddConfiguredModelsView({
  orgId,
  providers,
  defaultProviderId,
  defaultProjectIds,
  dismissLabel,
  onDone,
  discardProvider,
  inline,
}: {
  orgId: string
  providers: ModelProviderConfig[]
  defaultProviderId?: string
  /** Projects the new models are shared with unless deselected. */
  defaultProjectIds?: string[]
  /** Shows a secondary button that closes without adding models. */
  dismissLabel?: string
  onDone: () => void
  discardProvider?: DiscardProviderAction
  inline?: boolean
}) {
  const submission = useConfiguredModelSubmission(orgId, onDone, defaultProjectIds)
  const { provider, providerId, options, setSelected } = useProviderSelection(
    providers,
    defaultProviderId,
  )
  const [search, setSearch] = useState('')
  const [drafts, setDrafts] = useState<ConfiguredModelDraft[]>([])
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const {
    catalog,
    catalogError,
    customSlug,
    restricted,
    canAddCustom,
    availableModels,
    addedModels,
    existingNames,
    providerNeedsCorrection,
    loading,
    empty,
  } = useModelPickerOptions({
    orgId,
    provider,
    drafts,
    search,
  })
  const { retrying, submitting } = submission
  const busy = submitting || !!discardProvider?.pending
  const locked = busy || retrying
  const bedrockHint = bedrockModelHint(provider, catalog)

  /** Names a draft must not reuse: the provider's models and the other drafts. */
  function takenNames(exceptId?: string) {
    const names = new Set(existingNames)
    for (const draft of drafts) if (draft.id !== exceptId) names.add(draft.name)
    return names
  }

  function draftError(draft: ConfiguredModelDraft) {
    return (
      bedrockModelError(provider, draft.slug) ||
      configuredModelDraftError(draft, takenNames(draft.id))
    )
  }

  function newDraft(model: DiscoveredProviderModel) {
    return configuredModelDraft(model, takenNames())
  }

  const ready = drafts.length > 0 && drafts.every((draft) => !draftError(draft))

  const canSubmit = !busy && (retrying || ready)

  function submit() {
    if (!canSubmit) return
    void (retrying ? submission.retrySharing(drafts.length) : addModels())
  }

  function switchProvider(nextProviderId: string) {
    const next = providers.find((candidate) => candidate.id === nextProviderId)
    if (!next || next.id === providerId) return
    setSelected(next)
    setDrafts([])
    setExpandedId(null)
    submission.clearError()
  }

  const {
    searchRef,
    listRef,
    holdFocusedRow,
    releaseHeldRow,
    onSearchKeyDown,
    onRowKeyDown,
    onViewKeyDown,
  } = useModelPickerKeyboard({
    onTypeAhead: (key) => {
      setSearch((current) => (key === 'Backspace' ? current.slice(0, -1) : current + key))
    },
    onSearchEnter: () => {
      if (!provider || restricted) return
      // An exact slug wins over others it is a prefix of, like gpt-5 over gpt-5-mini.
      const matches = [...availableModels, ...addedModels]
      const [onlyMatch, ...others] = matches
      const match =
        matches.find((model) => model.slug === customSlug) ??
        (others.length === 0 ? onlyMatch : undefined)
      if (match) {
        select(newDraft(match))
        setSearch('')
      } else {
        addCustom()
      }
    },
    onSubmitShortcut: submit,
  })

  function select(draft: ConfiguredModelDraft) {
    holdFocusedRow()
    setDrafts((previous) => [...previous, draft])
    // Open the fields for a missing limit, or for a slug the provider already has or that is
    // already picked, whose next configuration is only worth adding with other settings.
    const repeated = addedModels.some((model) => model.slug === draft.slug)
    if (repeated || draftError(draft)) setExpandedId(draft.id)
  }

  function addCustom() {
    if (!canAddCustom) return
    releaseHeldRow()
    select(newDraft({ slug: customSlug }))
    setSearch('')
  }

  async function addModels() {
    const failed = await submission.add(providerId, drafts)
    setDrafts(failed)
    setExpandedId(null)
  }

  return (
    // display: contents keeps the dialog's layout while catching ⌘/Ctrl+Enter anywhere in the view.
    // eslint-disable-next-line jsx-a11y/no-static-element-interactions -- a keyboard shortcut scope; every control inside stays individually focusable
    <div className="contents" onKeyDown={onViewKeyDown}>
      <ConfiguredModelPickerHeader
        providers={options}
        providerId={providerId}
        onProviderChange={switchProvider}
        search={search}
        onSearchChange={setSearch}
        onSearchKeyDown={onSearchKeyDown}
        searchRef={searchRef}
        disabled={locked}
        inline={inline}
      />
      {bedrockHint}
      <ConfiguredModelPickerList
        listRef={listRef}
        providerName={provider?.name ?? 'the provider'}
        catalog={catalog}
        catalogError={catalogError}
        loading={loading}
        empty={empty && !bedrockHint}
        search={search}
        drafts={drafts}
        draftError={draftError}
        expandedId={expandedId}
        availableModels={availableModels}
        addedModels={addedModels}
        customSlug={customSlug}
        restricted={restricted}
        canAddCustom={canAddCustom}
        disabled={locked}
        onToggleExpanded={(id) => {
          setExpandedId((current) => (current === id ? null : id))
        }}
        onDraftChange={(next) => {
          setDrafts((previous) =>
            previous.map((candidate) => (candidate.id === next.id ? next : candidate)),
          )
        }}
        onRemoveDraft={(id) => {
          holdFocusedRow()
          setDrafts((previous) => previous.filter((candidate) => candidate.id !== id))
          setExpandedId((current) => (current === id ? null : current))
        }}
        onSelect={(model) => {
          select(newDraft(model))
        }}
        onAddCustom={addCustom}
        onRowKeyDown={onRowKeyDown}
      />
      {discardProvider && submission.addedCount === 0 && providerNeedsCorrection && (
        <DiscardProviderButton
          action={discardProvider}
          disabled={locked || loading}
          hasDrafts={drafts.length > 0}
        />
      )}
      {submission.error && (
        <p role="alert" className="text-destructive text-sm">
          {submission.error}
        </p>
      )}
      <ConfiguredModelPickerFooter
        orgId={orgId}
        projectIds={submission.projectIds}
        onProjectIdsChange={submission.setProjectIds}
        failedProjectIds={submission.failedProjectIds}
        busy={busy}
        submitting={submitting}
        dismissLabel={dismissButtonLabel(dismissLabel, retrying, submission.addedCount)}
        onDismiss={onDone}
        primaryLabel={retrying ? 'Retry sharing' : addModelsLabel(drafts.length)}
        primaryDisabled={!canSubmit}
        onPrimary={submit}
        inline={inline}
      />
    </div>
  )
}

function bedrockModelHint(provider: ModelProviderConfig | undefined, catalog?: ModelCatalog) {
  if (!provider) return null
  const endpoint = parseBedrockEndpoint(provider.base_url, provider.endpoint_path)
  if (
    endpoint &&
    (provider.api_variant === 'default' || endpoint.gateway) &&
    catalog?.models?.length
  ) {
    return (
      <p role="status" className="text-muted-foreground text-sm">
        Some listed models may require a different Bedrock API or URL path.
      </p>
    )
  }
  if (provider.api_variant !== 'bedrock' && (endpoint?.service !== 'bedrock' || endpoint.gateway)) {
    return null
  }
  if (endpoint?.gateway && provider.auth_kind !== 'sigv4') return null
  const untested = 'Credentials and model access haven’t been tested.'
  if (endpoint?.gateway) {
    return (
      <p role="status" className="text-muted-foreground text-sm">
        Enter a model alias or inference profile allowed by your gateway. {untested}
      </p>
    )
  }
  return (
    <div role="status" className="text-muted-foreground text-sm">
      Enter a model ID above. Check the API and context window
      {endpoint && ' for ' + endpoint.region} on the{' '}
      <a
        className="underline"
        href="https://docs.aws.amazon.com/bedrock/latest/userguide/model-cards.html"
        target="_blank"
        rel="noreferrer"
      >
        AWS model card
      </a>
      .
      {endpoint?.service === 'bedrock' &&
        ' If in-region inference is unavailable, use a supported geographic or global profile ID.'}
      {endpoint?.service === 'bedrock-mantle' &&
        ' Mantle availability varies by region. Use Runtime for cross-region profiles.'}{' '}
      {endpoint?.service === 'bedrock' || provider.auth_kind === 'sigv4'
        ? untested
        : 'Listing models does not verify inference access.'}
    </div>
  )
}

function addModelsLabel(count: number) {
  if (count === 0) return 'Add models'
  return `Add ${String(count)} ${count === 1 ? 'model' : 'models'}`
}

/** The secondary button's label, or undefined to hide it. */
function dismissButtonLabel(dismissLabel: string | undefined, retrying: boolean, added: number) {
  if (dismissLabel === undefined && !retrying) return undefined
  return added > 0 ? 'Done' : (dismissLabel ?? 'Done')
}
