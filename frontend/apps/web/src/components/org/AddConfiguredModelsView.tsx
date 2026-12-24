import type { DiscoveredProviderModel, ModelCatalog, ModelProviderConfig } from '@omnara/sdk'
import { useState } from 'react'

import {
  ConfiguredModelPickerFooter,
  ConfiguredModelPickerHeader,
} from './ConfiguredModelPickerChrome'
import { ConfiguredModelPickerList } from './ConfiguredModelPickerList'
import {
  type ConfiguredModelDraft,
  configuredModelDraft,
  configuredModelDraftError,
} from './CreateConfiguredModelDialogState'
import { parseBedrockEndpoint } from './CreateModelProviderDialogState'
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
  onEditProvider,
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
  /** Discards the provider and returns to its settings, offered while its catalog fails. */
  onEditProvider?: () => Promise<void>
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
    loading,
    empty,
  } = useModelPickerOptions({
    orgId,
    provider,
    drafts,
    search,
  })
  const bedrockHint = bedrockModelHint(provider, catalog)
  const { retrying, submitting } = submission
  const locked = submitting || retrying

  /** Names a draft must not reuse: the provider's models and the other drafts. */
  function takenNames(exceptId?: string) {
    const names = new Set(existingNames)
    for (const draft of drafts) if (draft.id !== exceptId) names.add(draft.name)
    return names
  }

  function draftError(draft: ConfiguredModelDraft) {
    return configuredModelDraftError(draft, takenNames(draft.id))
  }

  function newDraft(model: DiscoveredProviderModel) {
    return configuredModelDraft(model, takenNames(), provider?.api_format)
  }

  const ready = drafts.length > 0 && drafts.every((draft) => !draftError(draft))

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
    onSubmitShortcut: () => {
      if (retrying) void retrySharing()
      else if (ready && !submitting) void addModels()
    },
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

  function retrySharing() {
    return submission.retrySharing(drafts.length)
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
        compact={!!bedrockHint && !catalog?.models?.length && existingNames.size === 0}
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
        // Once models are added the provider is in use, so it's no longer discarded.
        onEditProvider={submission.addedCount === 0 ? onEditProvider : undefined}
      />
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
        submitting={submitting}
        dismissLabel={dismissButtonLabel(dismissLabel, retrying, submission.addedCount)}
        onDismiss={onDone}
        primaryLabel={retrying ? 'Retry sharing' : addModelsLabel(drafts.length)}
        primaryDisabled={submitting || (!retrying && !ready)}
        onPrimary={() => {
          void (retrying ? retrySharing() : addModels())
        }}
        inline={inline}
      />
    </div>
  )
}

function bedrockModelHint(provider: ModelProviderConfig | undefined, catalog?: ModelCatalog) {
  if (!provider || catalog?.status !== 'ok') return null
  const endpoint = parseBedrockEndpoint(provider.base_url, provider.endpoint_path)
  if (!endpoint && provider.api_variant !== 'bedrock') return null
  if (catalog.models?.length) {
    return (
      <p role="status" className="text-muted-foreground text-sm">
        Some listed models may require a different Bedrock API or URL path.
      </p>
    )
  }
  const skipped =
    provider.auth_kind === 'sigv4' || (endpoint?.service === 'bedrock' && !endpoint.gateway)
  if (!skipped && (provider.api_variant !== 'bedrock' || endpoint?.gateway)) return null
  return (
    <p role="status" className="text-muted-foreground text-sm">
      {endpoint?.gateway ? (
        'Enter a model alias or inference profile allowed by your gateway.'
      ) : (
        <>
          Enter a model ID above. Check the API, path and context window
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
        </>
      )}{' '}
      {skipped
        ? 'Credentials and model access haven’t been tested.'
        : 'Listing models does not verify inference access.'}
    </p>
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
