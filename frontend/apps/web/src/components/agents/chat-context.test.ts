import { expect, it } from 'vitest'

import { webChatContext } from './chat-context'

it('adds reply guidance only for integrations and keeps the page in a separate block', () => {
  const agent = {
    integration_target: { provider: 'slack' as const, conversation: {}, display_name: '#support' },
  }
  const page = { type: 'text', text: 'Current page' }
  expect(webChatContext({})).toEqual([])
  expect(webChatContext({}, page.text)).toEqual([page])
  const [guidance, snapshot] = webChatContext(agent, page.text)
  expect(guidance?.text).toContain('Omnara web app')
  expect(snapshot).toEqual(page)
})
