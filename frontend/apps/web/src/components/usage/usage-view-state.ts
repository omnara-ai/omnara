import { useSyncExternalStore } from 'react'

import {
  defaultUsageRange,
  type UsageDateRange,
  useCurrentUsageRange,
} from '@/components/usage/usage-date-range'
import type { UsageChartSelection } from '@/components/usage/UsageTimeseriesPanel'

export interface UsageViewState extends UsageChartSelection {
  range: UsageDateRange
}

/**
 * The org and project usage pages share one selection for the session, so switching
 * between all projects and a single project keeps the range, measure, and breakdown.
 */
let state: UsageViewState = { range: defaultUsageRange(), measure: 'tokens', breakdown: 'model' }
const listeners = new Set<() => void>()

export function useUsageViewState() {
  const view = useSyncExternalStore(subscribe, getSnapshot)
  const range = useCurrentUsageRange(view.range)
  return { ...view, range }
}

export function updateUsageViewState(patch: Partial<UsageViewState>) {
  state = { ...state, ...patch }
  for (const listener of listeners) listener()
}

function subscribe(onStoreChange: () => void) {
  listeners.add(onStoreChange)
  return () => {
    listeners.delete(onStoreChange)
  }
}

function getSnapshot() {
  return state
}
