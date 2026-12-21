/** @vitest-environment happy-dom */

import { ApiError } from '@omnara/sdk'
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it } from 'vitest'

import { setupTestRoot } from '@/test/react-act'

import { useReadableAssistantData } from './useReadableAssistantData'

const dom = setupTestRoot()

it('does not revive denied project data after reopening or switching projects', async () => {
  const cache = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  for (const id of ['A', 'B']) cache.setQueryData(['project', id], { id })
  let status = 403
  function Project({ id }: { id: string }) {
    const query = useQuery<{ id: string }>({
      queryKey: ['project', id],
      queryFn: () => Promise.reject(new ApiError(status, 'Project unavailable')),
    })
    const { data } = useReadableAssistantData(query)
    return <p>{data?.id ?? 'Unavailable'}</p>
  }
  function show(id: string, key = 'initial') {
    act(() => {
      dom.root.render(
        <QueryClientProvider client={cache}>
          <Project key={key} id={id} />
        </QueryClientProvider>,
      )
    })
  }
  show('B')
  expect(dom.container.textContent).toBe('B')
  for (const code of [403, 503]) {
    status = code
    await act(async () => {
      await cache.refetchQueries({ queryKey: ['project', 'B'] })
      await new Promise((done) => setTimeout(done, 0))
    })
    expect(dom.container.textContent).toBe('Unavailable')
  }
  show('B', 'reopened')
  expect(dom.container.textContent).toBe('Unavailable')
  show('A', 'reopened')
  expect(dom.container.textContent).toBe('A')
  show('B', 'reopened')
  expect(dom.container.textContent).toBe('Unavailable')
})
