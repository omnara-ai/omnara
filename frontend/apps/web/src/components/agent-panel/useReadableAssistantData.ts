import { ApiError } from '@omnara/sdk'
import type { UseQueryResult } from '@tanstack/react-query'
import { useState } from 'react'

export function useReadableAssistantData<T>(
  query: Pick<UseQueryResult<T, unknown>, 'data' | 'error' | 'isSuccess' | 'isRefetchError'>,
) {
  const [confirmed, setConfirmed] = useState(() => (query.isSuccess ? query.data : undefined))
  const accessLost = query.error instanceof ApiError && [401, 403, 404].includes(query.error.status)
  const readable =
    query.isSuccess || (query.isRefetchError && !accessLost && query.data === confirmed)
  const data = readable ? query.data : undefined
  if (data !== confirmed) setConfirmed(() => data)
  return { data, accessLost }
}
