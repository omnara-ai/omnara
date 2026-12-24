import { useModelProviders } from '@omnara/react'
import type { ModelProviderConfig } from '@omnara/sdk'
import { useState } from 'react'

import { useCompleteInfiniteQueryItems } from '@/hooks/use-complete-infinite-query-items'

export function useProjectModelCreation(
  orgId: string,
  { enabled = true, preloadOnly = false }: { enabled?: boolean; preloadOnly?: boolean } = {},
) {
  const query = useModelProviders(orgId, { pageSize: 100, enabled, preloadOnly })
  const { items, hasCompleteItems } = useCompleteInfiniteQueryItems(query, enabled && !preloadOnly)
  const [providers, setProviders] = useState<ModelProviderConfig[] | null>(null)
  if (preloadOnly && providers != null) setProviders(null)
  return {
    providers: providers ?? [],
    open: providers != null,
    canStart: hasCompleteItems,
    error: query.isError,
    retry: query.refetch,
    start: () => {
      setProviders(items)
    },
    close: () => {
      setProviders(null)
    },
  }
}
