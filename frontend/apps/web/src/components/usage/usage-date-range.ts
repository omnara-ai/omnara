import { tz } from '@date-fns/tz'
import type { UsageWindow } from '@omnara/react'
import type { UsageTimeseriesInterval } from '@omnara/sdk'
import { addDays, format, startOfDay, startOfHour, subDays, subHours } from 'date-fns'
import { useSyncExternalStore } from 'react'

export interface UsageDateRange {
  from?: Date
  to?: Date
  /** Set when the range is the last `days` days, ending now. */
  days?: number
  /** Set when the range is the last `hours` hours, ending now. */
  hours?: number
  window: UsageWindow
  /** Chart bucket width; omitted lets the API choose from the window length. */
  interval?: UsageTimeseriesInterval
}

export const allTimeUsageRange: UsageDateRange = { window: {} }

export const defaultUsageDays = 30

export const usageRangePresetDays = [7, defaultUsageDays, 90] as const

export const usageRangePresetHours = [24] as const

const browserTimeZone = Intl.DateTimeFormat().resolvedOptions().timeZone
const currentYear = new Date().getFullYear()

export const usageInUTC = [0, 6].some(
  (month) => new Date(currentYear, month, 1).getTimezoneOffset() % 60 !== 0,
)

export const usageTimeZone = usageInUTC ? 'UTC' : browserTimeZone

export const inUsageTimeZone = { in: tz(usageTimeZone) }

function utcString(date?: Date) {
  return date && new Date(date.getTime()).toISOString()
}

export function usageDateRange(from?: Date, to?: Date): UsageDateRange {
  const since = from ? startOfDay(from, inUsageTimeZone) : undefined
  const last = to ? startOfDay(to, inUsageTimeZone) : undefined
  const until = last ? startOfDay(addDays(last, 1, inUsageTimeZone), inUsageTimeZone) : undefined
  return {
    from: since,
    to: last,
    window: { since: utcString(since), until: utcString(until) },
  }
}

export function lastDaysUsageRange(days: number, now = new Date()): UsageDateRange {
  return { ...usageDateRange(subDays(now, days - 1, inUsageTimeZone)), days }
}

/** The last `hours` whole hours, the current one included, in hourly buckets. */
export function lastHoursUsageRange(hours: number, now = new Date()): UsageDateRange {
  const since = subHours(startOfHour(now, { in: tz('UTC') }), hours - 1)
  return { hours, interval: 'hour', window: { since: utcString(since) } }
}

export function currentUsageRange(range: UsageDateRange, now: Date) {
  if (range.hours !== undefined) return lastHoursUsageRange(range.hours, now)
  if (range.days !== undefined) return lastDaysUsageRange(range.days, now)
  return range
}

export function useCurrentUsageRange(range: UsageDateRange) {
  return currentUsageRange(range, new Date(useCurrentHour()))
}

export function useCurrentHour() {
  return useSyncExternalStore(subscribeToHour, currentHour)
}

const hourMs = 60 * 60 * 1000

function currentHour() {
  return Math.floor(Date.now() / hourMs) * hourMs
}

function subscribeToHour(onStoreChange: () => void) {
  let timer: ReturnType<typeof setTimeout>
  function scheduleNextHour() {
    timer = setTimeout(
      () => {
        onStoreChange()
        scheduleNextHour()
      },
      hourMs - (Date.now() % hourMs),
    )
  }
  scheduleNextHour()
  document.addEventListener('visibilitychange', onStoreChange)
  return () => {
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onStoreChange)
  }
}

export function defaultUsageRange() {
  return lastDaysUsageRange(defaultUsageDays)
}

export function isDefaultUsageRange(range: UsageDateRange) {
  return range.days === defaultUsageDays
}

export function useLastDaysUsageWindow(days: number) {
  return lastDaysUsageRange(days, new Date(useCurrentHour())).window
}

export function usageDateRangeLabel(range: UsageDateRange) {
  if (range.hours !== undefined) return `Last ${range.hours} hours`
  if (range.days !== undefined) return `Last ${range.days} days`
  if (!range.from) return 'All time'
  const from = format(range.from, 'MMM d, yyyy', inUsageTimeZone)
  if (!range.to) return `From ${from}`
  return `${from} – ${format(range.to, 'MMM d, yyyy', inUsageTimeZone)}`
}
