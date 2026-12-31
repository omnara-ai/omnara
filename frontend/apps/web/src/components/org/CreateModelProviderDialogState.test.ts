import { describe, expect, it } from 'vitest'

import {
  bedrockTarget,
  createModelProviderFormDefaults,
  createModelProviderFormValid,
  modelProviderEndpointDefaults,
  modelProviderKind,
  parseBedrockEndpoint,
} from './CreateModelProviderDialogState'

describe('modelProviderEndpointDefaults', () => {
  it('uses the GA Gemini Interactions endpoint', () => {
    expect(modelProviderEndpointDefaults('gemini')).toMatchObject({
      baseUrl: 'https://generativelanguage.googleapis.com/v1',
      apiFormat: 'gemini-interactions',
    })
  })
})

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
    expect(modelProviderKind({ ...config, base_url: 'https://api.trustedrouter.com/v1' })).toBe(
      'trustedrouter',
    )
    expect(
      modelProviderKind({ ...config, base_url: 'https://bedrock-mantle.us-east-1.api.aws/v1' }),
    ).toBe('bedrock')
    expect(
      modelProviderKind({
        ...config,
        base_url: 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1',
      }),
    ).toBe('bedrock')
  })

  it('prefers the API variant and SigV4 auth over the host', () => {
    expect(modelProviderKind({ ...config, api_variant: 'openrouter' })).toBe('openrouter')
    expect(modelProviderKind({ ...config, auth_kind: 'sigv4' })).toBe('bedrock')
  })

  it('falls back to custom for unknown or lookalike hosts', () => {
    expect(modelProviderKind({ ...config, base_url: 'https://llm.example.com/v1' })).toBe('custom')
    expect(modelProviderKind({ ...config, base_url: 'https://notopenai.com/v1' })).toBe('custom')
    expect(
      modelProviderKind({
        ...config,
        base_url: 'https://bedrock-runtime.us-east-1.amazonaws.com.example.org',
      }),
    ).toBe('custom')
    expect(modelProviderKind({ ...config, base_url: 'not a url' })).toBe('custom')
  })
})

describe('Bedrock provider requests', () => {
  it('recognizes a Gateway behind a VPC endpoint', () => {
    const host = 'https://vpce-0example.bedrock-runtime.us-east-1.vpce.amazonaws.com'
    expect(parseBedrockEndpoint(host, '/gateway/gw_example/openai/v1/responses')).toMatchObject({
      region: 'us-east-1',
      service: 'bedrock',
      gateway: true,
    })
  })

  it('recognizes Runtime FIPS without treating it as a Gateway endpoint', () => {
    const host = 'https://bedrock-runtime-fips.us-east-1.amazonaws.com'
    const path = '/gateway/gw_example/openai/v1/responses'
    expect(parseBedrockEndpoint(host, path)).toMatchObject({
      region: 'us-east-1',
      service: 'bedrock',
      gateway: false,
    })
    expect(parseBedrockEndpoint(host + '.example.org')).toBeUndefined()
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
