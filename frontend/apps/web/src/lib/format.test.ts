import { describe, expect, it } from 'vitest'

import { formatHours, formatUsd } from '@/lib/format'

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

describe('formatHours', () => {
  it('shows minutes under an hour and keeps every chart tick exact', () => {
    expect(formatHours(2 / 60)).toBe('2 min')
    expect([0.25, 0.75, 1.25, 12.5, 1250].map(formatHours)).toEqual([
      '15 min',
      '45 min',
      '1.25 hr',
      '12.5 hr',
      '1.25K hr',
    ])
  })
})
