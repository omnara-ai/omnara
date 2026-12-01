import { expect, it } from 'vitest'

import { basicConfigProblems } from '@/components/agents/agentConfigProblems'
import { createBasicConfigSession } from '@/components/agents/useAgentBuilderForm'

const minimalYaml =
  'instruction: Coordinate agents.\nmodel: {provider_config: openai, name: primary}\n'

function draft(source: string) {
  const config = createBasicConfigSession(source, 'yaml').initialDraft
  if (config === null) throw new Error('Expected a valid builder configuration')
  return config
}

it('round-trips independent hidden tool settings through builder edits', () => {
  const source = `${minimalYaml}tools:
  list_project_agents:
    config: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaae]}
  message_agent:
    config: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaai]}
  read_agent_events:
    config: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaae]}
`
  const original = draft(source)
  const updated = createBasicConfigSession(source, 'yaml').apply({
    ...original,
    instruction: 'Updated instruction.',
  })
  expect(draft(updated).tools).toEqual(original.tools)
  const changed = createBasicConfigSession(updated, 'yaml').apply({
    ...draft(updated),
    tools: original.tools.map((tool) =>
      tool.name === 'message_agent'
        ? { ...tool, config: { agent_ids: ['agt_aaaaaaaaaaaaaaaaaaaaaaaaam'] } }
        : tool,
    ),
  })
  expect(
    draft(changed).tools.find((tool) => tool.name === 'message_agent')?.config?.agent_ids,
  ).toEqual(['agt_aaaaaaaaaaaaaaaaaaaaaaaaam'])
  expect(draft(changed).tools.find((tool) => tool.name === 'read_agent_events')).toEqual(
    original.tools.find((tool) => tool.name === 'read_agent_events'),
  )
})

it('preserves general JSON tool settings and blocks invalid drafts', () => {
  const source = `${minimalYaml}tools:
  configurable:
    config: {limit: 3, enabled: true, nested: {values: [1, null, text]}}
`
  const original = draft(source)
  const updated = createBasicConfigSession(source, 'yaml').apply({
    ...original,
    instruction: 'Updated',
  })
  expect(draft(updated).tools).toEqual(original.tools)
  expect(basicConfigProblems(original)).toEqual([])
  expect(
    basicConfigProblems({
      ...original,
      tools: [{ name: 'configurable', permission: null, configDraft: '{' }],
    }),
  ).toContain('Tool “configurable”: Complete its configuration.')
})
