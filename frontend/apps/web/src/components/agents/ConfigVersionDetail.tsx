import { useOmnaraClient } from '@omnara/react'
import type { AgentConfigSummary } from '@omnara/sdk'
import { getAgentConfigGeneratedSourceOptions } from '@omnara/sdk/tanstack'
import { useQuery } from '@tanstack/react-query'
import type { ReactNode } from 'react'

import {
  ConfigMergeError,
  diffSections,
  mergeConfigSection,
  sourceForFormat,
  type VersionSource,
} from '@/components/agents/agentConfigVersionDiff'
import { ConfigSourceDiff, SectionChangeLabel } from '@/components/agents/ConfigVersionDiff'
import {
  type ConfigVersionDraft,
  type ConfigVersionEntry,
  type ConfigVersionRestore,
  draftCompareKey,
} from '@/components/agents/configVersions'
import { ArrowsRightLeftIcon, Copy } from '@/components/icons'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Spinner } from '@/components/ui/spinner'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { formatDateTime } from '@/lib/format'
import { cn } from '@/lib/utils'

function useVersionSource(
  orgId: string,
  projectId: string,
  config: AgentConfigSummary | undefined,
) {
  const client = useOmnaraClient()
  const generated = useQuery({
    ...getAgentConfigGeneratedSourceOptions({
      path: { orgID: orgId, projectID: projectId, agentConfigID: config?.id ?? '' },
      client,
    }),
    enabled: config !== undefined && config.source === undefined,
    staleTime: Infinity,
  })
  if (config === undefined) return { version: undefined, generated: false, loading: false }
  if (config.source !== undefined) {
    const version: VersionSource = { source: config.source, format: config.source_format ?? 'yaml' }
    return { version, generated: false, loading: false }
  }
  const version: VersionSource | undefined = generated.data && {
    source: generated.data.source,
    format: 'yaml',
  }
  return { version, generated: true, loading: generated.isLoading }
}

export function ConfigVersionDetail({
  orgId,
  projectId,
  entries,
  selected,
  compareKey,
  onCompareChange,
  reasonLabel,
  draft,
  restore,
  notice,
  onNotice,
  onRestored,
}: {
  orgId: string
  projectId: string
  entries: ConfigVersionEntry[]
  selected: ConfigVersionEntry
  compareKey: string | null
  onCompareChange: (key: string) => void
  reasonLabel: (reason: string) => string
  draft?: ConfigVersionDraft
  restore?: ConfigVersionRestore
  notice: { message: string; error?: boolean } | null
  onNotice: (notice: { message: string; error?: boolean } | null) => void
  onRestored: () => void
}) {
  const compareEntry =
    compareKey === draftCompareKey
      ? undefined
      : entries.find((entry) => String(entry.number) === compareKey)
  const selectedSource = useVersionSource(orgId, projectId, selected.config)
  const compareSource = useVersionSource(orgId, projectId, compareEntry?.config)
  const before = compareKey === draftCompareKey ? draft?.source : compareSource.version
  const after = selectedSource.version
  const compareLabel =
    compareKey === draftCompareKey
      ? 'your draft'
      : compareEntry
        ? `version ${String(compareEntry.number)}${compareEntry.current ? ' (current)' : ''}`
        : undefined
  const sections = before && after ? diffSections(before, after) : null
  const draftDiff = draft && after ? diffSections(draft.source, after) : null
  const model = selected.config.model
  const matchesCurrent =
    !selected.current &&
    entries.some((entry) => entry.current && entry.config.id === selected.config.id)

  function copySection(key: string, label: string) {
    if (!draft || !after) return
    try {
      draft.onChange(mergeConfigSection(draft.source, after, key))
      onNotice({
        message: `Copied ${label} from version ${String(selected.number)} into your draft.`,
      })
    } catch (error) {
      onNotice({
        message: error instanceof ConfigMergeError ? error.message : 'Couldn’t copy that section.',
        error: true,
      })
    }
  }

  function loadIntoEditor() {
    if (!draft || !after) return
    if (
      draft.dirty &&
      !window.confirm('Replace your unsaved configuration changes with this version?')
    ) {
      return
    }
    try {
      draft.onChange(sourceForFormat(after, draft.source.format))
      draft.onReview()
    } catch (error) {
      onNotice({
        message: error instanceof ConfigMergeError ? error.message : 'Couldn’t load this version.',
        error: true,
      })
    }
  }

  async function restoreVersion() {
    if (!restore || !after) return
    const confirmation = draft?.dirty
      ? `Restore version ${String(selected.number)}? Your unsaved configuration changes will be discarded.`
      : `Restore version ${String(selected.number)}? It becomes a new current version; the version history is kept.`
    if (!window.confirm(confirmation)) return
    const error = await restore.onRestore(selected, after)
    if (error) {
      onNotice({ message: error, error: true })
      return
    }
    onNotice({ message: `Restored version ${String(selected.number)}.` })
    onRestored()
  }

  async function copySource() {
    if (!after) return
    try {
      await navigator.clipboard.writeText(after.source)
      onNotice({ message: 'Copied the configuration to the clipboard.' })
    } catch {
      onNotice({ message: 'Couldn’t copy to the clipboard.', error: true })
    }
  }

  const compareOptions = [
    ...(draft?.dirty ? [{ key: draftCompareKey, label: 'Your draft (unsaved)' }] : []),
    ...entries
      .filter((entry) => entry.number !== selected.number)
      .map((entry) => ({
        key: String(entry.number),
        label: `Version ${String(entry.number)}${entry.current ? ' (current)' : ''}`,
      })),
  ]

  return (
    <section
      aria-label={`Version ${String(selected.number)}`}
      className="flex min-h-0 min-w-0 flex-1 flex-col gap-4 overflow-y-auto p-4"
    >
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex min-w-0 flex-col gap-1">
          <h3 className="type-card-title flex items-center gap-2">
            Version {selected.number}
            {selected.current && <Badge variant="secondary">Current</Badge>}
          </h3>
          <p className="text-muted-foreground text-sm">
            {reasonLabel(selected.reason)} {formatDateTime(selected.createdAt)} ·{' '}
            {model.provider_config}/{model.name}
          </p>
          {matchesCurrent && (
            <p className="text-muted-foreground text-sm">
              Same config as the current version, so there is nothing to restore.
            </p>
          )}
        </div>
        <div className="flex flex-wrap gap-2">
          {draft && (
            <Button
              size="sm"
              variant="outline"
              disabled={!after}
              title="Replace the editor’s draft with this version, then review and save it"
              onClick={loadIntoEditor}
            >
              Load into editor
            </Button>
          )}
          {restore && !selected.current && !matchesCurrent && (
            <Button
              size="sm"
              disabled={!after || restore.pending}
              loading={restore.pending}
              onClick={() => {
                void restoreVersion()
              }}
            >
              Restore version {selected.number}
            </Button>
          )}
        </div>
      </div>

      {notice && (
        <div
          role={notice.error ? 'alert' : 'status'}
          className={cn(
            'flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2 text-sm',
            notice.error
              ? 'border-destructive/30 bg-destructive/5 text-destructive'
              : 'bg-muted/50',
          )}
        >
          <span>{notice.message}</span>
          {!notice.error && draft?.dirty && (
            <Button size="sm" variant="ghost" onClick={draft.onReview}>
              Review draft
            </Button>
          )}
        </div>
      )}

      <Tabs defaultValue="changes" className="min-w-0">
        <TabsList>
          <TabsTrigger value="changes">Changes</TabsTrigger>
          <TabsTrigger value="configuration">Configuration</TabsTrigger>
        </TabsList>
        <TabsContent value="changes" className="flex min-w-0 flex-col gap-4 pt-2">
          {compareOptions.length === 0 ? (
            <p className="text-muted-foreground text-sm">
              This is the only version, so there is nothing to compare yet.
            </p>
          ) : (
            <>
              <div className="flex flex-wrap items-center gap-2 text-sm">
                <ArrowsRightLeftIcon className="text-muted-foreground size-4" aria-hidden="true" />
                <label htmlFor="config-version-compare" className="text-muted-foreground">
                  Compare with
                </label>
                <Select value={compareKey ?? undefined} onValueChange={onCompareChange}>
                  <SelectTrigger id="config-version-compare" size="sm" className="min-w-48">
                    <SelectValue placeholder="Choose a version">
                      {compareOptions.find((option) => option.key === compareKey)?.label}
                    </SelectValue>
                  </SelectTrigger>
                  <SelectContent>
                    {compareOptions.map((option) => (
                      <SelectItem key={option.key} value={option.key}>
                        {option.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              {before && after ? (
                <>
                  <p className="text-muted-foreground text-sm">
                    Changes from {compareLabel} to version {selected.number}
                    {draft
                      ? '. Use a section to copy it into your draft and combine versions.'
                      : '.'}
                  </p>
                  <SectionChanges
                    sections={sections}
                    selectedNumber={selected.number}
                    inDraft={(key) =>
                      draftDiff !== null && !draftDiff.some((change) => change.key === key)
                    }
                    onUse={draft ? copySection : undefined}
                  />
                  <ConfigSourceDiff before={before} after={after} />
                </>
              ) : selectedSource.loading || compareSource.loading ? (
                <Spinner className="mx-auto my-6" />
              ) : (
                <p className="text-muted-foreground text-sm">
                  {compareLabel ? 'Couldn’t load this comparison.' : 'Choose a version to compare.'}
                </p>
              )}
            </>
          )}
        </TabsContent>
        <TabsContent value="configuration" className="flex min-w-0 flex-col gap-3 pt-2">
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
            <dt className="text-muted-foreground">Model</dt>
            <dd className="min-w-0 truncate">
              {model.provider_config}/{model.name}
            </dd>
            <dt className="text-muted-foreground">Saved</dt>
            <dd>{formatDateTime(selected.config.created_at)}</dd>
            <dt className="text-muted-foreground">Config ID</dt>
            <dd className="min-w-0 truncate font-mono text-xs leading-5">{selected.config.id}</dd>
          </dl>
          {selectedSource.generated && (
            <p className="text-muted-foreground text-sm">
              This config was saved without source, so Omnara generated the source below from it.
            </p>
          )}
          {after ? (
            <ConfigSourceBlock
              source={after.source}
              action={
                <Button size="sm" variant="ghost" onClick={() => void copySource()}>
                  <Copy aria-hidden="true" />
                  Copy
                </Button>
              }
            />
          ) : selectedSource.loading ? (
            <Spinner className="mx-auto my-6" />
          ) : (
            <p className="text-muted-foreground text-sm">Couldn’t load this configuration.</p>
          )}
        </TabsContent>
      </Tabs>
    </section>
  )
}

function SectionChanges({
  sections,
  selectedNumber,
  inDraft,
  onUse,
}: {
  sections: ReturnType<typeof diffSections>
  selectedNumber: number
  inDraft: (key: string) => boolean
  onUse?: (key: string, label: string) => void
}) {
  if (sections === null) {
    return (
      <p className="text-muted-foreground text-sm">
        One of these configurations can’t be compared section by section. The line changes are shown
        below.
      </p>
    )
  }
  if (sections.length === 0) {
    return <p className="text-muted-foreground text-sm">No settings differ.</p>
  }
  return (
    <ul aria-label="Changed sections" className="divide-y rounded-md border">
      {sections.map((section) => {
        const copied = inDraft(section.key)
        return (
          <li key={section.key} className="flex items-center justify-between gap-3 px-3 py-2">
            <span className="flex min-w-0 items-center gap-2">
              <span className="truncate text-sm">{section.label}</span>
              <SectionChangeLabel change={section.change} />
            </span>
            {onUse && (
              <Button
                size="sm"
                variant="ghost"
                disabled={copied}
                aria-label={`Use ${section.label} from version ${String(selectedNumber)} in your draft`}
                onClick={() => {
                  onUse(section.key, section.label)
                }}
              >
                {copied ? 'In draft' : 'Use in draft'}
              </Button>
            )}
          </li>
        )
      })}
    </ul>
  )
}

function ConfigSourceBlock({ source, action }: { source: string; action: ReactNode }) {
  return (
    <div className="relative min-w-0">
      <div className="absolute top-1 right-1">{action}</div>
      <pre className="bg-muted/40 max-h-[60vh] overflow-auto rounded-md border p-3 pr-20 font-mono text-xs leading-5 whitespace-pre">
        {source === '' ? '# Empty configuration' : source}
      </pre>
    </div>
  )
}
