import {
  type CronTriggerListFilters,
  useCronTriggers,
  useDeleteCronTrigger,
  useRunCronTrigger,
  useUpdateCronTrigger,
} from '@omnara/react'
import { type CronTrigger, type CronTriggerFailureReport } from '@omnara/sdk'
import { useNavigate } from '@tanstack/react-router'
import { type ReactNode, useState } from 'react'

import { cronTriggerDeliveryModeLabel } from '@/components/agents/cron-trigger-delivery-mode'
import { EditCronTriggerDialog } from '@/components/agents/CronTriggerDialog'
import { InsufficientCreditsMessage } from '@/components/agents/InsufficientCreditsMessage'
import { BoltIcon, PauseIcon, PencilIcon, PlayIcon, Trash2 } from '@/components/icons'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { formatDateTime } from '@/lib/format'
import { isInsufficientCreditsCode, isInsufficientCreditsError } from '@/lib/insufficient-credits'
import { errorMessage } from '@/lib/submit-status'
import { cn } from '@/lib/utils'
import { useWebConfig } from '@/lib/web-config'

const nextFireFormatter = new Intl.DateTimeFormat(undefined, {
  year: 'numeric',
  month: 'short',
  day: 'numeric',
  hour: 'numeric',
  minute: '2-digit',
  timeZoneName: 'short',
})

function nextFireLabel(value: string) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  return ` · next ${nextFireFormatter.format(date)}`
}

function integrationRunLabel(trigger: CronTrigger) {
  if (!trigger.last_run) {
    return 'No recent run details'
  }
  switch (trigger.last_run.state) {
    case 'queued':
      return 'Last run: queued'
    case 'processing':
      return 'Last run: processing'
    case 'completed':
      return 'Last run: integration action completed'
    case 'failed':
      return `Last run: ${trigger.last_run.failure_message ?? 'failed'}`
  }
}

function CronTriggerCreditsBadge() {
  const { data: webConfig } = useWebConfig()
  return <Badge variant="destructive">{webConfig?.billingURL ? 'Out of credits' : 'Failing'}</Badge>
}

function CronTriggerFailureLine({ report }: { report: CronTriggerFailureReport }) {
  return (
    <p className="text-destructive text-xs break-words">
      Failed {formatDateTime(report.failed_at)}: {report.message} ·{' '}
      {report.will_retry ? 'will retry' : 'will not retry'}
    </p>
  )
}

function CronTriggerCreditsSkip({
  report,
  enabled,
}: {
  report: CronTriggerFailureReport
  enabled: boolean
}) {
  const { data: webConfig } = useWebConfig()
  if (!webConfig?.billingURL) {
    return <CronTriggerFailureLine report={report} />
  }
  return (
    <p className="text-destructive text-xs break-words">
      Skipped {formatDateTime(report.failed_at)} ·{' '}
      {webConfig.billingHref ? (
        <a
          className="font-medium whitespace-nowrap underline underline-offset-2"
          href={webConfig.billingHref}
        >
          Add credits
        </a>
      ) : (
        'Ask an organization admin to add credits'
      )}
      {enabled && ' · runs resume automatically'}
    </p>
  )
}

function CronTriggerFailure({
  report,
  enabled,
}: {
  report: CronTriggerFailureReport
  enabled: boolean
}) {
  return isInsufficientCreditsCode(report.code) ? (
    <CronTriggerCreditsSkip report={report} enabled={enabled} />
  ) : (
    <CronTriggerFailureLine report={report} />
  )
}

function useCronTriggerRunErrors() {
  const [creditsError, setCreditsError] = useState<Error>()
  return {
    notice: creditsError ? <CronTriggerRunCreditsNotice error={creditsError} /> : null,
    onStart: () => {
      setCreditsError(undefined)
    },
    onError: (error: Error) => {
      if (isInsufficientCreditsError(error)) {
        setCreditsError(error)
      } else {
        window.alert(errorMessage(error, 'Could not run schedule'))
      }
    },
  }
}

function CronTriggerRunCreditsNotice({ error }: { error: Error }) {
  const { data: webConfig } = useWebConfig()
  return (
    <p className="text-destructive text-sm whitespace-pre-wrap" role="alert">
      {webConfig?.billingURL ? (
        <InsufficientCreditsMessage billingHref={webConfig.billingHref} />
      ) : (
        error.message
      )}
    </p>
  )
}

function CronTriggerRunButton({
  orgId,
  projectId,
  trigger,
  disabled,
  beforeRun,
  onStart,
  onError,
}: {
  orgId: string
  projectId: string
  trigger: CronTrigger
  disabled: boolean
  beforeRun?: () => boolean
  onStart: () => void
  onError: (error: Error) => void
}) {
  const runTrigger = useRunCronTrigger(orgId, projectId)
  const navigate = useNavigate()
  return (
    <Button
      size="icon"
      variant="ghost"
      className="text-muted-foreground size-8 sm:size-7"
      aria-label={`Run schedule ${trigger.name} now`}
      title="Run now"
      disabled={disabled || runTrigger.isPending}
      onClick={() => {
        if (beforeRun && !beforeRun()) return
        onStart()
        runTrigger.mutate(trigger, {
          onSuccess: (result) => {
            if (trigger.target.type === 'profile' && result.agent_id) {
              void navigate({
                to: '/projects/$projectId/agents/$agentId/events',
                params: { projectId, agentId: result.agent_id },
                ignoreBlocker: true,
              })
            }
          },
          onError,
        })
      }}
    >
      <BoltIcon />
    </Button>
  )
}

interface CronTriggersListProps {
  orgId: string
  projectId: string
  canManage: boolean
  emptyMessage: string
  emptyAction?: ReactNode
  emptyState?: ReactNode
  plain?: boolean
  runDisabled?: boolean
  beforeRun?: () => boolean
}

export function CronTriggersList({
  filters,
  ...props
}: CronTriggersListProps & { filters: CronTriggerListFilters }) {
  const query = useCronTriggers(props.orgId, props.projectId, { filters })
  return <CronTriggersListContent {...props} query={query} />
}

export function CronTriggersListContent({
  orgId,
  projectId,
  canManage,
  emptyMessage,
  emptyAction,
  emptyState,
  plain = false,
  runDisabled = false,
  beforeRun,
  query,
}: CronTriggersListProps & { query: ReturnType<typeof useCronTriggers> }) {
  const triggers = useInfiniteQueryItems(query)
  const updateTrigger = useUpdateCronTrigger(orgId, projectId)
  const deleteTrigger = useDeleteCronTrigger(orgId, projectId)
  const [editing, setEditing] = useState<CronTrigger>()
  const runErrors = useCronTriggerRunErrors()

  return (
    <div className="flex flex-col gap-2">
      {runErrors.notice}
      {triggers.length > 0 ? (
        <ul
          className={cn(
            'flex flex-col divide-y',
            plain ? 'border-y' : 'bg-background rounded-md border',
          )}
        >
          {triggers.map((trigger) => (
            <li
              key={trigger.id}
              className={cn('flex items-center justify-between gap-3 py-2', !plain && 'px-3')}
            >
              <div className="flex min-w-0 flex-col gap-0.5">
                <div className="flex min-w-0 items-center gap-2 text-sm">
                  <Tooltip>
                    <TooltipTrigger asChild>
                      {canManage ? (
                        <button
                          type="button"
                          className="truncate text-left font-medium hover:underline"
                          onClick={() => {
                            setEditing(trigger)
                          }}
                        >
                          {trigger.name}
                        </button>
                      ) : (
                        <span className="truncate font-medium">{trigger.name}</span>
                      )}
                    </TooltipTrigger>
                    <TooltipContent
                      side="bottom"
                      align="start"
                      className="max-w-sm px-4 py-2 text-left text-sm leading-relaxed whitespace-pre-wrap"
                    >
                      {trigger.message_template ?? 'Scheduled integration action'}
                    </TooltipContent>
                  </Tooltip>
                  {trigger.failure_report &&
                    (isInsufficientCreditsCode(trigger.failure_report.code) ? (
                      <CronTriggerCreditsBadge />
                    ) : (
                      <Badge variant="destructive">Failing</Badge>
                    ))}
                </div>
                <p className="text-muted-foreground truncate text-xs">
                  <span className="font-mono">{trigger.cron}</span> · {trigger.timezone}
                  {trigger.target.type === 'agent' && (
                    <span>{` · ${cronTriggerDeliveryModeLabel(trigger.target.delivery_mode ?? 'queued')}`}</span>
                  )}
                  {trigger.next_fire_at && <span>{nextFireLabel(trigger.next_fire_at)}</span>}
                </p>
                {trigger.target.type === 'integration' && (
                  <p className="text-muted-foreground text-xs break-words">
                    {integrationRunLabel(trigger)}
                    {trigger.last_run && (
                      <>
                        {' · '}
                        <time dateTime={trigger.last_run.updated_at}>
                          {formatDateTime(trigger.last_run.updated_at)}
                        </time>
                      </>
                    )}
                  </p>
                )}
                {trigger.failure_report && (
                  <CronTriggerFailure report={trigger.failure_report} enabled={trigger.enabled} />
                )}
              </div>
              <div className="flex shrink-0 items-center">
                <CronTriggerRunButton
                  orgId={orgId}
                  projectId={projectId}
                  trigger={trigger}
                  disabled={!canManage || runDisabled}
                  beforeRun={beforeRun}
                  onStart={runErrors.onStart}
                  onError={runErrors.onError}
                />
                <Button
                  size="icon"
                  variant="ghost"
                  className="text-muted-foreground size-8 sm:size-7"
                  aria-label={`Edit schedule ${trigger.name}`}
                  disabled={!canManage}
                  onClick={() => {
                    setEditing(trigger)
                  }}
                >
                  <PencilIcon />
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  className="text-muted-foreground size-8 sm:size-7"
                  aria-label={`${trigger.enabled ? 'Disable' : 'Enable'} schedule ${trigger.name}`}
                  title={trigger.enabled ? 'Disable' : 'Enable'}
                  disabled={
                    !canManage ||
                    (updateTrigger.isPending &&
                      updateTrigger.variables.cronTriggerID === trigger.id)
                  }
                  onClick={() => {
                    updateTrigger.mutate(
                      { cronTriggerID: trigger.id, enabled: !trigger.enabled },
                      {
                        onError: (error) => {
                          window.alert(errorMessage(error, 'Could not update schedule'))
                        },
                      },
                    )
                  }}
                >
                  {trigger.enabled ? <PauseIcon /> : <PlayIcon />}
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  className="text-muted-foreground size-8 sm:size-7"
                  aria-label={`Delete schedule ${trigger.name}`}
                  disabled={
                    !canManage ||
                    (deleteTrigger.isPending && deleteTrigger.variables === trigger.id)
                  }
                  onClick={() => {
                    if (!window.confirm(`Delete schedule ${trigger.name}?`)) return
                    deleteTrigger.mutate(trigger.id, {
                      onError: (error) => {
                        window.alert(errorMessage(error, 'Could not delete schedule'))
                      },
                    })
                  }}
                >
                  <Trash2 />
                </Button>
              </div>
            </li>
          ))}
        </ul>
      ) : query.isPending ? (
        <Spinner className="text-muted-foreground size-4" />
      ) : query.isError ? (
        <div className="flex items-center gap-3">
          <p className="text-muted-foreground text-sm">Couldn&rsquo;t load schedules.</p>
          <Button
            size="sm"
            variant="outline"
            onClick={() => {
              void query.refetch()
            }}
          >
            Retry
          </Button>
        </div>
      ) : (
        (emptyState ??
        (plain ? (
          <p className="text-muted-foreground text-sm">{emptyMessage}</p>
        ) : (
          <div className="border-border bg-background/60 text-muted-foreground flex min-h-16 flex-col items-center justify-center gap-3 rounded-md border border-dashed px-4 py-4 text-center text-sm">
            <p>{emptyMessage}</p>
            {emptyAction}
          </div>
        )))
      )}
      {query.hasNextPage && (
        <Button
          size="sm"
          variant="outline"
          className="self-start"
          disabled={query.isFetchingNextPage}
          onClick={() => {
            void query.fetchNextPage()
          }}
        >
          Show more
        </Button>
      )}
      {canManage && editing && (
        <EditCronTriggerDialog
          open
          onOpenChange={(open) => {
            if (!open) setEditing(undefined)
          }}
          orgId={orgId}
          projectId={projectId}
          trigger={editing}
        />
      )}
    </div>
  )
}
