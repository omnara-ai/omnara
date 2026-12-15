import { describe, expect, it } from 'vitest'

import { formatDurationMs, formatUsd } from '@/lib/format'

describe('formatUsd', () => {
  it('rounds to the nearest cent', () => {
    expect(formatUsd('12.3456')).toBe('$12.35')
    expect(formatUsd('0.016')).toBe('$0.02')
    expect(formatUsd('0')).toBe('$0.00')
  })

  it('shows positive amounts below a cent as <$0.01', () => {
    expect(formatUsd('0.0049')).toBe('<$0.01')
    expect(formatUsd('0.000000000000001')).toBe('<$0.01')
  })
})

describe('machine durations', () => {
  it('keeps short durations readable and promotes rounded units', () => {
    expect([0, 1, 500, 999.9, 1775, 2000, 59_949, 59_950, 3_598_800].map(formatDurationMs)).toEqual(
      ['0 min', '1 ms', '500 ms', '1 sec', '1.78 sec', '2 sec', '59.9 sec', '1 min', '1 hr'],
    )
  })

  it('shows minutes and compact hours', () => {
    expect(formatDurationMs(120_000)).toBe('2 min')
    expect(
      [0.25, 0.75, 1.25, 12.5, 1250].map((hours) => formatDurationMs(hours * 3_600_000)),
    ).toEqual(['15 min', '45 min', '1.25 hr', '12.5 hr', '1.25K hr'])
  })
})
