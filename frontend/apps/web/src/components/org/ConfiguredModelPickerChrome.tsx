import type { ModelProviderConfig } from '@omnara/sdk'
import type { KeyboardEvent, ReactNode, Ref } from 'react'

import { ProjectShareChips } from '@/components/projects/ProjectShareChips'
import { Button } from '@/components/ui/button'
import { DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { errorMessage } from '@/lib/submit-status'
import { cn } from '@/lib/utils'

/** The picker's top bar: which provider to pick from, then the search box. */
export function ConfiguredModelPickerHeader({
  providers,
  providerId,
  onProviderChange,
  search,
  onSearchChange,
  onSearchKeyDown,
  searchRef,
  disabled,
  inline,
}: {
  providers: ModelProviderConfig[]
  providerId: string
  onProviderChange: (providerId: string) => void
  search: string
  onSearchChange: (search: string) => void
  onSearchKeyDown: (event: KeyboardEvent<HTMLInputElement>) => void
  searchRef: Ref<HTMLInputElement>
  disabled: boolean
  inline?: boolean
}) {
  const provider = providers.find((candidate) => candidate.id === providerId)
  return (
    <>
      {!inline && (
        <DialogHeader className="sr-only">
          <DialogTitle>Add models</DialogTitle>
          <DialogDescription>
            Choose models from {provider?.name ?? 'the provider'} to configure.
          </DialogDescription>
        </DialogHeader>
      )}
      <div
        className={cn(
          'flex items-center gap-2 border-b',
          inline
            ? 'pb-3'
            : '-mx-4 -mt-4 py-3 pr-12 pl-4 sm:-mx-6 sm:-mt-6 sm:py-4 sm:pr-14 sm:pl-6',
        )}
      >
        {providers.length > 1 ? (
          <Select value={providerId} disabled={disabled} onValueChange={onProviderChange}>
            <SelectTrigger
              aria-label="Provider"
              className="text-muted-foreground h-8 w-auto max-w-[min(12rem,40%)] shrink-0 border-0 bg-transparent px-1.5 shadow-none"
            >
              <SelectValue>{provider?.name}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              {providers.map((option) => (
                <SelectItem key={option.id} value={option.id}>
                  {option.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : (
          <span className="text-muted-foreground max-w-[min(12rem,40%)] shrink-0 truncate text-sm">
            {provider?.name}
          </span>
        )}
        <span aria-hidden="true" className="text-muted-foreground/50">
          /
        </span>
        <input
          ref={searchRef}
          aria-label="Search models"
          autoComplete="off"
          spellCheck={false}
          value={search}
          disabled={disabled}
          placeholder="Search models or enter a slug"
          className="placeholder:text-muted-foreground min-w-0 flex-1 bg-transparent font-mono text-sm outline-none placeholder:font-sans"
          onChange={(event) => {
            onSearchChange(event.target.value)
          }}
          onKeyDown={onSearchKeyDown}
        />
      </div>
    </>
  )
}

export interface DiscardProviderAction {
  pending: boolean
  error: Error | null
  onClick: () => void
}

export function DiscardProviderButton({
  action,
  disabled,
  hasDrafts,
}: {
  action: DiscardProviderAction
  disabled: boolean
  hasDrafts: boolean
}) {
  return (
    <div className="space-y-2 text-sm">
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={disabled}
        loading={action.pending}
        onClick={action.onClick}
      >
        Discard provider and edit settings
      </Button>
      {hasDrafts && (
        <p className="text-muted-foreground">
          This clears model drafts and keeps your credentials.
        </p>
      )}
      {action.error && (
        <p role="alert" className="text-destructive">
          {errorMessage(action.error, 'Could not delete the model provider')}
        </p>
      )}
    </div>
  )
}

/** The picker's bottom bar: projects to share with, then dismiss and the primary action. */
export function ConfiguredModelPickerFooter({
  orgId,
  projectIds,
  onProjectIdsChange,
  failedProjectIds,
  busy,
  submitting,
  dismissLabel,
  onDismiss,
  primaryLabel,
  primaryDisabled,
  onPrimary,
  inline,
}: {
  orgId: string
  projectIds: string[]
  onProjectIdsChange: (projectIds: string[]) => void
  /** Selected projects whose share failed, highlighted so they can be removed before a retry. */
  failedProjectIds: string[]
  busy: boolean
  submitting: boolean
  /** Omitted to hide the secondary button. */
  dismissLabel?: ReactNode
  onDismiss: () => void
  primaryLabel: string
  primaryDisabled: boolean
  onPrimary: () => void
  inline?: boolean
}) {
  return (
    <div
      className={cn(
        'flex flex-wrap items-center gap-3 border-t',
        inline ? 'flex-col pt-3' : '-mx-4 -mb-4 px-4 py-3 sm:-mx-6 sm:-mb-6 sm:px-6 sm:py-4',
      )}
    >
      <ProjectShareChips
        orgId={orgId}
        value={projectIds}
        onChange={onProjectIdsChange}
        failedProjectIds={failedProjectIds}
        disabled={busy}
        isProjectEligible={(project) => project.access.can_manage_access}
      />
      <div className={cn('flex gap-2', !inline && 'ml-auto')}>
        {dismissLabel !== undefined && (
          <Button type="button" variant="ghost" disabled={busy} onClick={onDismiss}>
            {dismissLabel}
          </Button>
        )}
        <Button
          type="button"
          aria-keyshortcuts="Meta+Enter Control+Enter"
          disabled={primaryDisabled}
          loading={submitting}
          onClick={onPrimary}
        >
          {primaryLabel}
        </Button>
      </div>
    </div>
  )
}
