/** @vitest-environment happy-dom */

import { act, createElement } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { setupTestRoot } from '@/test/react-act'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllEnvs()
  vi.resetModules()
})

async function loadIn(timeZone: string) {
  vi.stubEnv('TZ', timeZone)
  vi.resetModules()
  return {
    range: await import('@/components/usage/usage-date-range'),
    chart: await import('@/components/usage/usage-chart-data'),
  }
}

describe('usageDateRange', () => {
  let usage: Awaited<ReturnType<typeof loadIn>>['range']

  beforeEach(async () => {
    usage = (await loadIn('Asia/Tokyo')).range
  })

  it('leaves all time unbounded', () => {
    expect(usage.allTimeUsageRange.window).toEqual({})
    expect(usage.usageDateRangeLabel(usage.allTimeUsageRange)).toBe('All time')
  })

  it('covers whole local days, ending at the start of the day after the end date', () => {
    const range = usage.usageDateRange(new Date(2026, 8, 1, 15), new Date(2026, 8, 3, 9))
    expect(range.window.since).toBe(new Date(2026, 8, 1).toISOString())
    expect(range.window.until).toBe(new Date(2026, 8, 4).toISOString())
    expect(usage.usageDateRangeLabel(range)).toBe('Sep 1, 2026 – Sep 3, 2026')
  })

  it('leaves a missing end open-ended', () => {
    const range = usage.usageDateRange(new Date(2026, 8, 1))
    expect(range.window.until).toBeUndefined()
    expect(usage.usageDateRangeLabel(range)).toBe('From Sep 1, 2026')
  })

  it('defaults to the last 30 days, starting at local midnight and ending now', () => {
    const range = usage.defaultUsageRange()
    const since = new Date()
    since.setHours(0, 0, 0, 0)
    since.setDate(since.getDate() - 29)
    expect(range.window).toEqual({ since: since.toISOString(), until: undefined })
    expect(usage.isDefaultUsageRange(range)).toBe(true)
    expect(usage.usageDateRangeLabel(range)).toBe('Last 30 days')
    expect(usage.isDefaultUsageRange(usage.lastDaysUsageRange(7))).toBe(false)
  })

  it('covers the last 24 hours in hourly buckets, starting on the hour', () => {
    const range = usage.lastHoursUsageRange(24)
    const since = new Date()
    since.setMinutes(0, 0, 0)
    since.setHours(since.getHours() - 23)
    expect(range.window).toEqual({ since: since.toISOString() })
    expect(range.interval).toBe('hour')
    expect(usage.isDefaultUsageRange(range)).toBe(false)
    expect(usage.usageDateRangeLabel(range)).toBe('Last 24 hours')
  })

  it('moves last-hours and last-days ranges to end now, leaving picked dates alone', () => {
    const picked = new Date('2026-09-01T10:30:00Z')
    const later = new Date('2026-09-02T11:30:00Z')
    const hours = usage.currentUsageRange(usage.lastHoursUsageRange(24, picked), later)
    expect(hours).toEqual(usage.lastHoursUsageRange(24, later))
    expect(hours.window.since).toBe('2026-09-01T12:00:00.000Z')
    const days = usage.currentUsageRange(usage.lastDaysUsageRange(7, picked), later)
    expect(days).toEqual(usage.lastDaysUsageRange(7, later))
    expect(days.window.since).toBe('2026-08-26T15:00:00.000Z')
    const dates = usage.usageDateRange(new Date(2026, 7, 1), new Date(2026, 7, 3))
    expect(usage.currentUsageRange(dates, later)).toBe(dates)
  })
})

describe('useCurrentUsageRange', () => {
  const mounted = setupTestRoot()

  it('moves the range forward each hour and when the tab is shown again later', async () => {
    vi.useFakeTimers({
      now: new Date('2026-09-01T10:30:00Z'),
      toFake: ['Date', 'setTimeout', 'clearTimeout'],
    })
    const { range } = await loadIn('UTC')
    const picked = range.lastHoursUsageRange(24)
    let since: string | undefined
    function Probe() {
      since = range.useCurrentUsageRange(picked).window.since
      return null
    }
    act(() => {
      mounted.root.render(createElement(Probe))
    })
    expect(since).toBe('2026-08-31T11:00:00.000Z')
    act(() => {
      vi.advanceTimersByTime(30 * 60 * 1000)
    })
    expect(since).toBe('2026-08-31T12:00:00.000Z')
    vi.setSystemTime(new Date('2026-09-01T14:05:00Z'))
    act(() => {
      document.dispatchEvent(new Event('visibilitychange'))
    })
    expect(since).toBe('2026-08-31T15:00:00.000Z')
  })
})

describe('usage time zone', () => {
  it('shows UTC days and hours when the browser is part of an hour off UTC', async () => {
    const { range, chart } = await loadIn('Asia/Kolkata')
    expect(range.usageInUTC).toBe(true)
    expect(range.usageTimeZone).toBe('UTC')
    const days = range.usageDateRange(
      new Date(Date.UTC(2026, 8, 1, 20)),
      new Date(Date.UTC(2026, 8, 3, 9)),
    )
    expect(days.window).toEqual({
      since: '2026-09-01T00:00:00.000Z',
      until: '2026-09-04T00:00:00.000Z',
    })
    expect(range.usageDateRangeLabel(days)).toBe('Sep 1, 2026 – Sep 3, 2026')
    expect(range.lastHoursUsageRange(24).window.since).toMatch(/:00:00\.000Z$/)
    expect(chart.formatBucketLabel(new Date('2026-09-01T00:00:00Z'), 'hour')).toBe('12 AM')
  })

  it('keeps hourly and daily presets aligned to UTC across the half-hour DST change on Lord Howe', async () => {
    const { range } = await loadIn('Australia/Lord_Howe')
    const now = new Date('2026-10-04T02:00:00Z')
    expect(range.lastHoursUsageRange(24, now).window.since).toBe('2026-10-03T03:00:00.000Z')
    const later = new Date('2026-11-02T02:00:00Z')
    expect(range.lastDaysUsageRange(30, later).window.since).toBe('2026-10-04T00:00:00.000Z')
  })

  it('covers exactly 24 hours in the repeated hour when clocks fall back', async () => {
    vi.useFakeTimers({ now: new Date('2026-11-01T09:35:00Z') })
    const { range } = await loadIn('America/Los_Angeles')
    expect(range.lastHoursUsageRange(24).window.since).toBe('2026-10-31T10:00:00.000Z')
  })

  it('shows local days in a zone a whole number of hours off UTC, even when midnight is skipped', async () => {
    const { range, chart } = await loadIn('America/Santiago')
    expect(range.usageInUTC).toBe(false)
    expect(range.usageTimeZone).toBe('America/Santiago')
    const days = range.usageDateRange(new Date(2026, 8, 1, 15), new Date(2026, 8, 6, 9))
    expect(days.window).toEqual({
      since: '2026-09-01T04:00:00.000Z',
      until: '2026-09-07T03:00:00.000Z',
    })
    expect(chart.usageBucketEnd(new Date('2026-09-06T04:00:00Z'), 'day').getTime()).toBe(
      Date.parse('2026-09-07T03:00:00Z'),
    )
  })
})
