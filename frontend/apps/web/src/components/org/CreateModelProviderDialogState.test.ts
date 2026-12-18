import { describe, expect, it } from 'vitest'
import * as z from 'zod'

import { modelProviderConfig } from '@/test/fixtures'

import routeCases from '../../../../../../testdata/bedrock-routes.json?raw'
import {
  bedrockModelError,
  bedrockTarget,
  createModelProviderFormDefaults,
  createModelProviderFormValid,
  modelProviderEndpointDefaults,
  modelProviderKind,
  parseBedrockEndpoint,
} from './CreateModelProviderDialogState'

describe('createModelProviderFormValid', () => {
  const custom = {
    ...createModelProviderFormDefaults,
    ...modelProviderEndpointDefaults('custom'),
    provider: 'custom' as const,
    name: 'my-endpoint',
    secretId: 'sec_123',
  }

  it('requires an http(s) base URL for every provider but Bedrock', () => {
    expect(createModelProviderFormValid(custom)).toBe(false)
    expect(createModelProviderFormValid({ ...custom, baseUrl: 'api.example.com' })).toBe(false)
    expect(
      createModelProviderFormValid({ ...custom, baseUrl: ' https://api.example.com/v1 ' }),
    ).toBe(true)
    expect(createModelProviderFormValid({ ...custom, baseUrl: 'HTTPS://api.example.com/v1' })).toBe(
      true,
    )
    const openai = {
      ...custom,
      ...modelProviderEndpointDefaults('openai'),
      provider: 'openai' as const,
    }
    expect(createModelProviderFormValid(openai)).toBe(true)
    expect(createModelProviderFormValid({ ...openai, baseUrl: 'not a url' })).toBe(false)
    const bedrock = { ...custom, provider: 'bedrock' as const }
    expect(createModelProviderFormValid(bedrock)).toBe(false)
    expect(createModelProviderFormValid({ ...bedrock, bedrockAPI: 'anthropic-messages' })).toBe(
      true,
    )
  })

  it('requires named headers and a secret for each secret header', () => {
    const openai = {
      ...custom,
      ...modelProviderEndpointDefaults('openai'),
      provider: 'openai' as const,
    }
    const header = { id: 'text', key: 'X-Team', value: 'platform' }
    const secretHeader = { id: 'secret', key: 'X-Gateway-Key', secretId: 'sec_456' }
    expect(
      createModelProviderFormValid({
        ...openai,
        headerRows: [header],
        secretHeaderRows: [secretHeader],
      }),
    ).toBe(true)
    expect(createModelProviderFormValid({ ...openai, headerRows: [{ ...header, key: ' ' }] })).toBe(
      false,
    )
    expect(
      createModelProviderFormValid({
        ...openai,
        secretHeaderRows: [{ ...secretHeader, secretId: '' }],
      }),
    ).toBe(false)
  })

  it('requires each fallback key to be a distinct secret other than the main key', () => {
    const openai = {
      ...custom,
      ...modelProviderEndpointDefaults('openai'),
      provider: 'openai' as const,
    }
    const fallback = (secretId: string) => ({ id: secretId, secretId })
    expect(
      createModelProviderFormValid({
        ...openai,
        fallbackKeyRows: [fallback('sec_456'), fallback('sec_789')],
      }),
    ).toBe(true)
    expect(createModelProviderFormValid({ ...openai, fallbackKeyRows: [fallback('')] })).toBe(false)
    expect(
      createModelProviderFormValid({ ...openai, fallbackKeyRows: [fallback(openai.secretId)] }),
    ).toBe(false)
    expect(
      createModelProviderFormValid({
        ...openai,
        fallbackKeyRows: [fallback('sec_456'), { id: 'again', secretId: 'sec_456' }],
      }),
    ).toBe(false)
  })
})

describe('modelProviderKind', () => {
  const config = { api_variant: 'default', auth_kind: 'bearer', base_url: '' }

  it('matches presets by host', () => {
    expect(modelProviderKind({ ...config, base_url: 'https://api.openai.com/v1' })).toBe('openai')
    expect(modelProviderKind({ ...config, base_url: 'https://api.anthropic.com/v1' })).toBe(
      'anthropic',
    )
    expect(modelProviderKind({ ...config, base_url: 'https://openrouter.ai/api/v1' })).toBe(
      'openrouter',
    )
    expect(modelProviderKind({ ...config, base_url: 'https://api.theopenlake.com/v1' })).toBe(
      'openlake',
    )
    expect(
      modelProviderKind({ ...config, base_url: 'https://bedrock-mantle.us-east-1.api.aws/v1' }),
    ).toBe('bedrock')
  })

  it('prefers the API variant and SigV4 auth over the host', () => {
    expect(modelProviderKind({ ...config, api_variant: 'openrouter' })).toBe('openrouter')
    expect(modelProviderKind({ ...config, auth_kind: 'sigv4' })).toBe('bedrock')
  })

  it('falls back to custom for unknown or lookalike hosts', () => {
    expect(modelProviderKind({ ...config, base_url: 'https://llm.example.com/v1' })).toBe('custom')
    expect(modelProviderKind({ ...config, base_url: 'https://notopenai.com/v1' })).toBe('custom')
    expect(modelProviderKind({ ...config, base_url: 'not a url' })).toBe('custom')
  })
})

describe('Bedrock provider requests', () => {
  it('agrees with the server on supported Bedrock routes', () => {
    const cases = z
      .array(
        z.object({
          base: z.string(),
          path: z.string(),
          format: z.enum(['openai-responses', 'openai-chat-completions', 'anthropic-messages']),
          allowed: z.array(z.string()),
          rejected: z.array(z.string()),
        }),
      )
      .parse(JSON.parse(routeCases))
    for (const { base, path, format, allowed, rejected } of cases) {
      const config = modelProviderConfig({
        base_url: base,
        endpoint_path: path,
        api_format: format,
        api_variant: 'bedrock',
      })
      for (const slug of allowed) expect(bedrockModelError(config, slug), slug).toBe('')
      for (const slug of rejected) expect(bedrockModelError(config, slug), slug).not.toBe('')
    }
  })

  it('rejects GPT models on direct Messages routes and allows gateway aliases', () => {
    const messages = modelProviderConfig({
      api_format: 'anthropic-messages',
      api_variant: 'default',
      base_url: 'https://bedrock-mantle.us-west-2.api.aws/anthropic/v1',
      endpoint_path: '/messages',
    })
    expect(bedrockModelError(messages, 'openai.gpt-oss-20b')).toContain('GPT')
    expect(bedrockModelError(messages, 'vendor.gpt-alias')).toBe('')
    const runtime = { ...messages, base_url: 'https://bedrock-runtime.us-west-2.amazonaws.com' }
    const direct = { ...runtime, endpoint_path: '/anthropic/v1/messages' }
    expect(bedrockModelError(direct, 'us.openai.gpt-6.3-astra')).toContain('GPT')
    const gateway = { ...runtime, endpoint_path: '/gateway/gw_test/anthropic/v1/messages' }
    expect(bedrockModelError(gateway, 'openai.gpt-alias')).toBe('')
  })

  it('allows Runtime profiles, unknown model IDs and independently routed aliases', () => {
    const runtime = modelProviderConfig({
      api_variant: 'bedrock',
      base_url: 'https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1',
    })
    expect(bedrockModelError(runtime, 'us.openai.gpt-6.3-astra')).toBe('')
    expect(bedrockModelError(runtime, 'vendor.claude-alias')).toBe('')
    const claude = 'eu.anthropic.claude-sonnet-5-5'
    expect(bedrockModelError(runtime, claude)).toContain('Claude')
    expect(bedrockModelError({ ...runtime, base_url: 'https://proxy.example.org' }, claude)).toBe(
      '',
    )
    const gateway = {
      ...runtime,
      base_url: 'https://bedrock-runtime.us-west-2.amazonaws.com',
      endpoint_path: '/gateway/gw_test/openai/v1/responses',
    }
    expect(bedrockModelError(gateway, claude)).toBe('')
  })

  it.each([
    ['runtime', 'openai-chat-completions', '/v1', '/openai/v1/chat/completions'],
    ['runtime', 'openai-responses', '/v1', '/openai/v1/responses'],
    ['runtime', 'anthropic-messages', '/v1', '/anthropic/v1/messages'],
    ['mantle', 'openai-chat-completions', '/v1', '/v1/chat/completions'],
    ['mantle', 'openai-chat-completions', '/openai/v1', '/openai/v1/chat/completions'],
    ['mantle', 'openai-responses', '/v1', '/v1/responses'],
    ['mantle', 'openai-responses', '/openai/v1', '/openai/v1/responses'],
    ['mantle', 'anthropic-messages', '/v1', '/anthropic/v1/messages'],
  ] as const)('builds %s %s with prefix %s', (bedrockEndpoint, bedrockAPI, mantlePrefix, path) => {
    const target = bedrockTarget({
      ...createModelProviderFormDefaults,
      bedrockEndpoint,
      bedrockAPI,
      mantlePrefix,
    })
    if (!target) throw new Error('Missing Bedrock target')
    const runtime = bedrockEndpoint === 'runtime'
    const host = runtime
      ? 'https://bedrock-runtime.us-west-2.amazonaws.com'
      : 'https://bedrock-mantle.us-west-2.api.aws'
    expect(target.baseUrl + target.path).toBe(host + path)
    expect(target.service).toBe(runtime ? 'bedrock' : 'bedrock-mantle')
    expect(parseBedrockEndpoint(target.baseUrl)).toMatchObject({
      service: target.service,
      region: 'us-west-2',
    })
    expect(parseBedrockEndpoint(host + '.example.org')).toBeUndefined()
  })
})
