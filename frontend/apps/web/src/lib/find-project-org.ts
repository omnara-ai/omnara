import { ApiError, type OmnaraClient, sdk } from '@omnara/sdk'
import pLimit from 'p-limit'

export async function findProjectOrg(
  client: OmnaraClient,
  projectID: string,
  orgIds: string[],
  parent: AbortSignal,
) {
  const limit = pLimit({ concurrency: 4, rejectOnClear: true })
  const stop = new AbortController()
  const signal = AbortSignal.any([parent, stop.signal, AbortSignal.timeout(5_000)])
  signal.addEventListener('abort', limit.clearQueue, { once: true })

  async function check(orgID: string) {
    signal.throwIfAborted()
    try {
      await sdk.getProject({ client, path: { orgID, projectID }, signal, maxRetries: 0 })
      stop.abort()
      return orgID
    } catch (error) {
      if (error instanceof ApiError && error.status === 401) stop.abort(error)
      if (error instanceof ApiError && error.status === 429) limit.clearQueue()
      throw error
    }
  }

  try {
    return await Promise.any(orgIds.map((id) => limit(check, id)))
  } catch (error) {
    stop.signal.throwIfAborted()
    if (
      error instanceof AggregateError &&
      error.errors.every((cause) => cause instanceof ApiError && [403, 404].includes(cause.status))
    ) {
      return null
    }
    throw error
  }
}
