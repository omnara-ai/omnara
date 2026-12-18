import type { ModelApiFormat, ModelProviderConfig } from '@omnara/sdk'

import {
  type SecretRow,
  secretRowsValid,
  type TextRow,
  textRowsValid,
} from '@/components/key-value/keyValueRows'
import { resourceNameValid } from '@/lib/resource-name'

export const modelProviderOptions = [
  {
    value: 'openai',
    label: 'OpenAI',
    keyPlaceholder: 'sk-…',
    endpoint: { baseUrl: 'https://api.openai.com/v1', apiFormat: 'openai-responses' },
  },
  {
    value: 'openrouter',
    label: 'OpenRouter',
    keyPlaceholder: 'sk-or-v1-…',
    endpoint: { baseUrl: 'https://openrouter.ai/api/v1', apiFormat: 'openai-chat-completions' },
  },
  {
    value: 'anthropic',
    label: 'Anthropic',
    keyPlaceholder: 'sk-ant-…',
    endpoint: { baseUrl: 'https://api.anthropic.com/v1', apiFormat: 'anthropic-messages' },
  },
  {
    value: 'bedrock',
    label: 'Amazon Bedrock',
    keyPlaceholder: 'Bedrock API key',
    endpoint: undefined,
  },
  {
    value: 'openlake',
    label: 'OpenLake',
    keyPlaceholder: 'OpenLake API key',
    endpoint: { baseUrl: 'https://api.theopenlake.com/v1', apiFormat: 'openai-chat-completions' },
  },
  {
    value: 'custom',
    label: 'Custom endpoint',
    keyPlaceholder: 'API key',
    endpoint: undefined,
  },
] as const satisfies readonly {
  value: string
  label: string
  keyPlaceholder: string
  /** The endpoint a preset configures server-side; Bedrock and custom derive theirs from fields. */
  endpoint: { baseUrl: string; apiFormat: ModelApiFormat } | undefined
}[]

export type ModelProviderOption = (typeof modelProviderOptions)[number]['value']

/** Which preset a stored provider config matches, judged by its API variant, auth, and host. */
export function modelProviderKind(
  provider: Pick<ModelProviderConfig, 'api_variant' | 'auth_kind' | 'base_url'>,
): ModelProviderOption {
  if (provider.api_variant === 'bedrock' || provider.auth_kind === 'sigv4') return 'bedrock'
  if (provider.api_variant === 'openrouter') return 'openrouter'
  let host: string
  try {
    host = new URL(provider.base_url).hostname.toLowerCase()
  } catch {
    return 'custom'
  }
  const matches = (domain: string) => host === domain || host.endsWith(`.${domain}`)
  if (matches('openrouter.ai')) return 'openrouter'
  if (matches('theopenlake.com')) return 'openlake'
  if (matches('anthropic.com')) return 'anthropic'
  if (matches('openai.com')) return 'openai'
  if (host.startsWith('bedrock') && host.endsWith('.api.aws')) return 'bedrock'
  return 'custom'
}

export function modelProviderLabel(provider: ModelProviderOption) {
  return modelProviderOptions.find((option) => option.value === provider)?.label ?? provider
}

export const apiFormatOptions = [
  { value: 'openai-chat-completions', label: 'OpenAI Chat Completions' },
  { value: 'openai-responses', label: 'OpenAI Responses' },
  { value: 'anthropic-messages', label: 'Anthropic Messages' },
] satisfies { value: ModelApiFormat; label: string }[]

export function apiFormatLabel(value: ModelApiFormat) {
  return apiFormatOptions.find((option) => option.value === value)?.label ?? value
}

export const baseUrlPattern = /^https?:\/\/\S+$/i

const bedrockPaths = {
  'openai-chat-completions': '/chat/completions',
  'openai-responses': '/responses',
  'anthropic-messages': '/messages',
} satisfies Record<ModelApiFormat, string>

export const bedrockAuthOptions = [
  { value: 'api-key', label: 'API key' },
  { value: 'sigv4', label: 'AWS credentials (SigV4)' },
] as const

export type BedrockAuth = (typeof bedrockAuthOptions)[number]['value']

export const awsRegionPattern = /^[a-z0-9]+(?:-[a-z0-9]+)+-\d+$/

export function modelProviderOption(value: ModelProviderOption) {
  return modelProviderOptions.find((option) => option.value === value) ?? modelProviderOptions[0]
}

export function parseBedrockEndpoint(baseUrl: string, endpointPath = '') {
  let url: URL
  try {
    url = new URL(baseUrl)
  } catch {
    return undefined
  }
  const runtime = /^bedrock-runtime\.([^.]+)\.amazonaws\.com\.?$/.exec(url.hostname)
  const region = runtime?.[1] ?? /^bedrock-mantle\.([^.]+)\.api\.aws\.?$/.exec(url.hostname)?.[1]
  if (!region) return undefined
  const path = url.pathname.replace(/\/+$/, '') + endpointPath
  return {
    region,
    service: runtime ? 'bedrock' : 'bedrock-mantle',
    path,
    gateway: !!runtime && /^\/gateway\/[a-zA-Z0-9_-]+\//.test(path),
  }
}

export function bedrockModelError(provider: ModelProviderConfig | undefined, slug: string) {
  if (!provider) return ''
  const endpoint = parseBedrockEndpoint(provider.base_url, provider.endpoint_path)
  if (!endpoint || endpoint.gateway) return ''

  const id = slug.trim()
  const profile = /^(?:global|us|us-gov|eu|apac|au|ca|jp|in)\.([a-z0-9-]+\.[a-zA-Z0-9.:-]+)$/.exec(
    id,
  )
  const needsRuntime = endpoint.service === 'bedrock-mantle' && profile
  const model = profile?.[1] ?? id
  const messages = provider.api_format === 'anthropic-messages'
  const wrongClaudeAPI = model.startsWith('anthropic.claude-') && !messages
  const wrongGPTAPI = model.startsWith('openai.gpt-') && messages
  if (needsRuntime && wrongClaudeAPI)
    return 'Use Bedrock Runtime for this Claude profile and check the AWS model card for Anthropic Messages support.'
  if (needsRuntime && wrongGPTAPI)
    return 'Use Bedrock Runtime for this GPT profile and check the AWS model card for Chat Completions or Responses support.'
  if (needsRuntime)
    return 'Cross-region inference profiles require Bedrock Runtime instead of Mantle.'
  if (wrongClaudeAPI)
    return 'This Claude model does not support Chat Completions or Responses on Bedrock. Check the AWS model card for Anthropic Messages support.'
  if (wrongGPTAPI)
    return 'This GPT model does not support Anthropic Messages on Bedrock. Check the AWS model card for Chat Completions or Responses support.'
  const chatOnly =
    /^google\.gemma-3-(4|12|27)b-it$/.test(model) ||
    /^qwen\.qwen3-((235b-a22b-2507|32b)(-v1:0)?|coder-(30b-a3b|480b-a35b)(-instruct|-v1:0)|coder-next|(next-80b-a3b|vl-235b-a22b)(-instruct)?)$/.test(
      model,
    )
  const gemma4 = /^google\.gemma-4-(31b|26b-a4b|e2b)$/.test(model)
  if (chatOnly && provider.api_format !== 'openai-chat-completions')
    return 'Use Chat Completions for this Bedrock model.'
  if (gemma4 && (endpoint.service === 'bedrock' || messages))
    return 'Use Mantle /openai/v1 with Chat Completions or Responses for Gemma 4.'
  const oss = /^openai\.gpt-oss-(safeguard-)?(20b|120b)(-1:0)?$/.test(model)
  const closedGPT =
    /^openai\.gpt-(5\.[45]|5\.6-(sol|luna|terra|cyber)|6-(sol|astra|luna|cyber)|6\.1-(sol|terra)|6\.2-(sol|astra)|6\.3-astra|daybreak-blue-(5\.6-sol|6-(sol|luna)))$/.test(
      model,
    )
  if (endpoint.service === 'bedrock') {
    if (oss && provider.api_format === 'openai-responses')
      return 'Use Runtime Chat Completions or Mantle Responses for GPT OSS.'
    if (closedGPT && !profile)
      return 'Choose a supported cross-region inference profile for this GPT model on Bedrock Runtime.'
  } else {
    if (endpoint.path.startsWith('/openai/v1/') && (oss || chatOnly))
      return 'Use the Mantle /v1 prefix.'
    if (endpoint.path.startsWith('/v1/') && (closedGPT || gemma4))
      return 'Use the Mantle /openai/v1 prefix.'
  }
  return ''
}

export function mantlePrefix(values: CreateModelProviderFormValues) {
  return values.mantlePrefix ?? (values.bedrockAPI === 'openai-responses' ? '/openai/v1' : '/v1')
}

export function bedrockTarget(values: CreateModelProviderFormValues) {
  const region = values.region.trim()
  const api = values.bedrockAPI
  if (!api || !awsRegionPattern.test(region)) return null
  const runtime = values.bedrockEndpoint === 'runtime'
  const host = runtime
    ? `bedrock-runtime.${region}.amazonaws.com`
    : `bedrock-mantle.${region}.api.aws`
  const prefix =
    api === 'anthropic-messages' ? '/anthropic/v1' : runtime ? '/openai/v1' : mantlePrefix(values)
  return {
    apiFormat: api,
    baseUrl: `https://${host}${prefix}`,
    path: bedrockPaths[api],
    service: runtime ? 'bedrock' : 'bedrock-mantle',
    region,
  }
}

export function bedrockAuthOption(value: BedrockAuth) {
  return bedrockAuthOptions.find((option) => option.value === value) ?? bedrockAuthOptions[0]
}

export interface CreateModelProviderFormValues {
  name: string
  provider: ModelProviderOption
  bedrockEndpoint: 'runtime' | 'mantle'
  bedrockAPI: ModelApiFormat | ''
  mantlePrefix?: '/v1' | '/openai/v1'
  bedrockAuth: BedrockAuth
  region: string
  apiFormat: ModelApiFormat
  baseUrl: string
  secretId: string
  fallbackKeyRows: FallbackKeyRow[]
  headerRows: TextRow[]
  secretHeaderRows: SecretRow[]
}

export const createModelProviderFormDefaults: CreateModelProviderFormValues = {
  name: '',
  provider: 'openai',
  bedrockEndpoint: 'runtime',
  bedrockAPI: '',
  bedrockAuth: 'api-key',
  region: 'us-west-2',
  apiFormat: 'openai-responses',
  baseUrl: 'https://api.openai.com/v1',
  secretId: '',
  fallbackKeyRows: [],
  headerRows: [],
  secretHeaderRows: [],
}

export function createModelProviderFormValid(values: CreateModelProviderFormValues) {
  return (
    resourceNameValid(values.name) &&
    values.secretId !== '' &&
    (values.provider !== 'bedrock' || bedrockTarget(values) !== null) &&
    (values.provider === 'bedrock' || baseUrlPattern.test(values.baseUrl.trim())) &&
    fallbackKeyRowsValid(values.fallbackKeyRows, values.secretId) &&
    textRowsValid(values.headerRows) &&
    secretRowsValid(values.secretHeaderRows)
  )
}

export const maxFallbackKeys = 10

export interface FallbackKeyRow {
  id: string
  secretId: string
}

export function newFallbackKeyRow(secretId = ''): FallbackKeyRow {
  return { id: crypto.randomUUID(), secretId }
}

export function fallbackKeyRowsValid(rows: FallbackKeyRow[], primarySecretId: string) {
  const ids = rows.map((row) => row.secretId)
  return ids.every((id) => id !== '' && id !== primarySecretId) && new Set(ids).size === ids.length
}

export function providerSecretName(provider: ModelProviderOption) {
  return `${provider}-api-key`
}

/** The endpoint fields a provider starts with: its preset endpoint, or blank for a custom one. */
export function modelProviderEndpointDefaults(
  provider: ModelProviderOption,
): Pick<CreateModelProviderFormValues, 'baseUrl' | 'apiFormat'> {
  const endpoint = modelProviderOption(provider).endpoint
  return endpoint
    ? { baseUrl: endpoint.baseUrl, apiFormat: endpoint.apiFormat }
    : { baseUrl: '', apiFormat: 'openai-chat-completions' }
}
