import { useModelProviders } from '@omnara/react'
import type { ModelProviderConfig } from '@omnara/sdk'
import { useState } from 'react'

import { useCompleteInfiniteQueryItems } from '@/hooks/use-complete-infinite-query-items'

export function useProjectModelCreation(
  orgId: string,
  { enabled = true, preloadOnly = false }: { enabled?: boolean; preloadOnly?: boolean } = {},
) {
  const query = useModelProviders(orgId, { pageSize: 100, enabled })
  const { items, hasCompleteItems } = useCompleteInfiniteQueryItems(query, enabled && !preloadOnly)
  const [providers, setProviders] = useState<ModelProviderConfig[]>([])
  const [open, setOpen] = useState(false)
  return {
    providers,
    open,
    canStart: hasCompleteItems,
    error: query.isError,
    retry: query.refetch,
    start: () => {
      setProviders(items)
      setOpen(true)
    },
    close: () => {
      setOpen(false)
    },
  }
}
