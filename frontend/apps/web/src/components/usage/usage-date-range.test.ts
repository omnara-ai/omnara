import { describe, expect, it, vi } from 'vitest'

import {
  allTimeUsageRange,
  defaultUsageRange,
  isDefaultUsageRange,
  lastDaysUsageRange,
  lastHoursUsageRange,
  usageDateRange,
  usageDateRangeLabel,
  utcToday,
} from '@/components/usage/usage-date-range'

describe('usageDateRange', () => {
  it('leaves all time unbounded', () => {
    expect(allTimeUsageRange.window).toEqual({})
    expect(usageDateRangeLabel(allTimeUsageRange)).toBe('All time')
  })

  it('covers whole UTC days, ending at the start of the day after the end date', () => {
    const range = usageDateRange(new Date(2026, 8, 1, 15), new Date(2026, 8, 3, 9))
    expect(range.window.since).toBe('2026-09-01T00:00:00.000Z')
    expect(range.window.until).toBe('2026-09-04T00:00:00.000Z')
    expect(usageDateRangeLabel(range)).toBe('Sep 1, 2026 – Sep 3, 2026')
  })

  it('leaves a missing end open-ended', () => {
    const range = usageDateRange(new Date(2026, 8, 1))
    expect(range.window.until).toBeUndefined()
    expect(usageDateRangeLabel(range)).toBe('From Sep 1, 2026')
  })

  it('defaults to the last 30 days, starting at UTC midnight and ending now', () => {
    const range = defaultUsageRange()
    const now = new Date()
    const since = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - 29))
    expect(range.window).toEqual({ since: since.toISOString(), until: undefined })
    expect(isDefaultUsageRange(range)).toBe(true)
    expect(usageDateRangeLabel(range)).toBe('Last 30 days')
    expect(isDefaultUsageRange(lastDaysUsageRange(7))).toBe(false)
  })

  it('uses the UTC date when it differs from the local one', () => {
    const timezone = process.env.TZ
    process.env.TZ = 'Asia/Tokyo'
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-11-25T23:30:00Z'))
    try {
      expect(utcToday()).toEqual(new Date(2026, 10, 25))
      expect(lastDaysUsageRange(1).window.since).toBe('2026-11-25T00:00:00.000Z')
    } finally {
      vi.useRealTimers()
      if (timezone === undefined) delete process.env.TZ
      else process.env.TZ = timezone
    }
  })

  it('covers the last 24 hours in hourly buckets, starting on the hour', () => {
    const range = lastHoursUsageRange(24)
    const since = new Date()
    since.setMinutes(0, 0, 0)
    since.setHours(since.getHours() - 23)
    expect(range.window).toEqual({ since: since.toISOString() })
    expect(range.interval).toBe('hour')
    expect(isDefaultUsageRange(range)).toBe(false)
    expect(usageDateRangeLabel(range)).toBe('Last 24 hours')
  })
})
