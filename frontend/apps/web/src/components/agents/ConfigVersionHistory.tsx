import { useState } from 'react'

import { ConfigVersionDetail } from '@/components/agents/ConfigVersionDetail'
import {
  type ConfigVersionHistoryProps,
  defaultCompareKey,
  sameConfigAs,
} from '@/components/agents/configVersions'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet'
import { Spinner } from '@/components/ui/spinner'
import { formatDateTime, formatTimeAgo } from '@/lib/format'
import { cn } from '@/lib/utils'

export function ConfigVersionHistory(props: ConfigVersionHistoryProps) {
  return (
    <Sheet open={props.open} onOpenChange={props.onOpenChange}>
      <SheetContent side="right" className="w-full gap-0 sm:max-w-5xl">
        <SheetHeader className="border-b pr-12">
          <SheetTitle>Version history</SheetTitle>
          <SheetDescription>
            Compare, restore, or combine saved configurations of {props.subject}. Restoring adds a
            new version, so earlier versions are never lost.
          </SheetDescription>
        </SheetHeader>
        <HistoryBody {...props} />
      </SheetContent>
    </Sheet>
  )
}

function HistoryBody({
  orgId,
  projectId,
  entries,
  status,
  onRetry,
  hasMore,
  loadingMore,
  onLoadMore,
  reasonLabel,
  draft,
  restore,
}: ConfigVersionHistoryProps) {
  const [selectedNumber, setSelectedNumber] = useState<number | null>(null)
  const [compareChoice, setCompareChoice] = useState<string | null>(null)
  const [notice, setNotice] = useState<{ message: string; error?: boolean } | null>(null)
  const selected =
    entries.find((entry) => entry.number === selectedNumber) ??
    entries.find((entry) => entry.current) ??
    entries[0]

  if (status === 'pending') return <Spinner className="mx-auto my-12" />
  if (status === 'error' || !selected) {
    return (
      <div className="flex items-center gap-3 p-4">
        <p className="text-muted-foreground text-sm">
          {status === 'error' ? 'Couldn’t load the version history.' : 'No versions yet.'}
        </p>
        {status === 'error' && (
          <Button size="sm" variant="outline" onClick={onRetry}>
            Retry
          </Button>
        )}
      </div>
    )
  }

  const compareKey = compareChoice ?? defaultCompareKey(entries, selected)

  return (
    <div className="flex min-h-0 flex-1 flex-col md:flex-row">
      <nav
        aria-label="Versions"
        className="max-h-56 shrink-0 overflow-y-auto border-b md:max-h-none md:w-64 md:border-r md:border-b-0"
      >
        <ul>
          {entries.map((entry) => {
            const isSelected = entry.number === selected.number
            const same = sameConfigAs(entries, entry)
            return (
              <li key={entry.number}>
                <button
                  type="button"
                  aria-current={isSelected ? 'true' : undefined}
                  className={cn(
                    'control-focus hover:bg-accent flex w-full flex-col items-start gap-0.5 border-l-2 border-transparent px-4 py-2.5 text-left',
                    isSelected && 'border-primary bg-accent',
                  )}
                  onClick={() => {
                    setSelectedNumber(entry.number)
                    setCompareChoice(null)
                    setNotice(null)
                  }}
                >
                  <span className="flex w-full items-center gap-2 text-sm">
                    <span className="font-medium tabular-nums">Version {entry.number}</span>
                    {entry.current && <Badge variant="secondary">Current</Badge>}
                  </span>
                  <span className="text-muted-foreground text-xs">
                    {reasonLabel(entry.reason)} ·{' '}
                    <time dateTime={entry.createdAt} title={formatDateTime(entry.createdAt)}>
                      {formatTimeAgo(entry.createdAt)}
                    </time>
                  </span>
                  <span className="text-muted-foreground w-full truncate text-xs">
                    {entry.config.model.name}
                  </span>
                  {same !== undefined && (
                    <span className="text-muted-foreground text-xs">
                      Same config as version {same}
                    </span>
                  )}
                </button>
              </li>
            )
          })}
        </ul>
        {hasMore && (
          <div className="p-3">
            <Button
              size="sm"
              variant="ghost"
              className="w-full"
              loading={loadingMore}
              disabled={loadingMore}
              onClick={onLoadMore}
            >
              Load older versions
            </Button>
          </div>
        )}
      </nav>
      <ConfigVersionDetail
        key={selected.number}
        orgId={orgId}
        projectId={projectId}
        entries={entries}
        selected={selected}
        compareKey={compareKey}
        onCompareChange={setCompareChoice}
        reasonLabel={reasonLabel}
        draft={draft}
        restore={restore}
        notice={notice}
        onNotice={setNotice}
        onRestored={() => {
          setSelectedNumber(null)
          setCompareChoice(null)
        }}
      />
    </div>
  )
}
