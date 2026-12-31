import {
  diffHunks,
  type DiffLine,
  diffLines,
  diffStats,
  type SectionChange,
  type VersionSource,
} from '@/components/agents/agentConfigVersionDiff'
import { cn } from '@/lib/utils'

const lineStyles: Record<DiffLine['kind'], string> = {
  same: 'text-muted-foreground',
  added: 'bg-success/10 text-foreground',
  removed: 'bg-destructive/10 text-foreground',
}

const lineMarkers: Record<DiffLine['kind'], string> = { same: ' ', added: '+', removed: '−' }

const lineLabels: Record<DiffLine['kind'], string> = {
  same: 'Unchanged',
  added: 'Added',
  removed: 'Removed',
}

/** Unified line diff of two config sources, folding long unchanged runs. */
export function ConfigSourceDiff({
  before,
  after,
}: {
  before: VersionSource
  after: VersionSource
}) {
  const lines = diffLines(before.source, after.source)
  const stats = diffStats(lines)
  if (stats.added === 0 && stats.removed === 0) {
    return (
      <p className="text-muted-foreground rounded-md border border-dashed px-3 py-6 text-center text-sm">
        The configuration text is identical.
      </p>
    )
  }
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <p className="text-muted-foreground text-xs tabular-nums">
        <span className="text-success font-medium">+{stats.added}</span>{' '}
        <span className="text-destructive font-medium">−{stats.removed}</span> lines
      </p>
      <div
        role="table"
        aria-label="Line changes"
        className="overflow-x-auto rounded-md border font-mono text-xs leading-5"
      >
        {diffHunks(lines).map((hunk, index) =>
          hunk.kind === 'skipped' ? (
            <div
              key={`skip-${String(index)}`}
              role="row"
              className="bg-muted/50 text-muted-foreground border-y px-3 py-0.5 text-[11px] first:border-t-0 last:border-b-0"
            >
              <span role="cell">
                {hunk.count} unchanged {hunk.count === 1 ? 'line' : 'lines'}
              </span>
            </div>
          ) : (
            hunk.lines.map((line) => (
              <div
                key={`${line.kind}-${String(line.oldLine)}-${String(line.newLine)}`}
                role="row"
                className={cn('flex min-w-max', lineStyles[line.kind])}
              >
                <span
                  role="cell"
                  className="text-muted-foreground w-9 shrink-0 pr-1 text-right tabular-nums select-none"
                >
                  {line.oldLine ?? ''}
                </span>
                <span
                  role="cell"
                  className="text-muted-foreground w-9 shrink-0 pr-1 text-right tabular-nums select-none"
                >
                  {line.newLine ?? ''}
                </span>
                <span
                  role="cell"
                  aria-label={lineLabels[line.kind]}
                  className="w-4 shrink-0 text-center select-none"
                >
                  {lineMarkers[line.kind]}
                </span>
                <span role="cell" className="pr-3 whitespace-pre">
                  {line.text}
                </span>
              </div>
            ))
          ),
        )}
      </div>
    </div>
  )
}

const changeLabels: Record<SectionChange['change'], string> = {
  added: 'Added',
  removed: 'Removed',
  changed: 'Changed',
}

const changeStyles: Record<SectionChange['change'], string> = {
  added: 'text-success',
  removed: 'text-destructive',
  changed: 'text-warning',
}

export function SectionChangeLabel({ change }: { change: SectionChange['change'] }) {
  return (
    <span className={cn('text-xs font-medium', changeStyles[change])}>{changeLabels[change]}</span>
  )
}
