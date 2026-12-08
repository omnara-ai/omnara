import { ApiError } from '@omnara/sdk'
import type { UseQueryResult } from '@tanstack/react-query'
import { useState } from 'react'

export function useReadableAssistantData<T>(
  query: Pick<UseQueryResult<T, unknown>, 'isSuccess' | 'isError' | 'error' | 'data'>,
) {
  const [confirmed, setConfirmed] = useState(query.isSuccess)
  const accessLost = query.error instanceof ApiError && [401, 403, 404].includes(query.error.status)
  const readable = query.isSuccess || (confirmed && query.isError && !accessLost)
  if (readable !== confirmed) setConfirmed(readable)
  return readable ? query.data : undefined
}
