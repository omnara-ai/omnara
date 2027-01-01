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
    value: 'gemini',
    label: 'Google Gemini',
    keyPlaceholder: 'AIza…',
    endpoint: {
      baseUrl: 'https://generativelanguage.googleapis.com/v1',
      apiFormat: 'gemini-interactions',
    },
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
    value: 'trustedrouter',
    label: 'TrustedRouter',
    keyPlaceholder: 'TrustedRouter API key',
    endpoint: { baseUrl: 'https://api.trustedrouter.com/v1', apiFormat: 'openai-chat-completions' },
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
  if (matches('trustedrouter.com')) return 'trustedrouter'
  if (matches('anthropic.com')) return 'anthropic'
  if (matches('openai.com')) return 'openai'
  if (matches('generativelanguage.googleapis.com')) return 'gemini'
  if (bedrockHost(host)) return 'bedrock'
  return 'custom'
}

export function modelProviderLabel(provider: ModelProviderOption) {
  return modelProviderOptions.find((option) => option.value === provider)?.label ?? provider
}

export const apiFormatOptions = [
  { value: 'openai-chat-completions', label: 'OpenAI Chat Completions', path: '/chat/completions' },
  { value: 'openai-responses', label: 'OpenAI Responses', path: '/responses' },
  { value: 'anthropic-messages', label: 'Anthropic Messages', path: '/messages' },
  { value: 'gemini-interactions', label: 'Gemini Interactions', path: '/interactions' },
] satisfies { value: ModelApiFormat; label: string; path: string }[]

export function apiFormatOption(value: string) {
  return apiFormatOptions.find((option) => option.value === value)
}

export const baseUrlPattern = /^https?:\/\/\S+$/i

export const bedrockAuthOptions = [
  { value: 'api-key', label: 'API key' },
  { value: 'sigv4', label: 'AWS credentials (SigV4)' },
] as const

export type BedrockAuth = (typeof bedrockAuthOptions)[number]['value']

export const awsRegionPattern = /^[a-z0-9]+(?:-[a-z0-9]+)+-\d+$/

export function modelProviderOption(value: ModelProviderOption) {
  return modelProviderOptions.find((option) => option.value === value) ?? modelProviderOptions[0]
}

function bedrockHost(host: string) {
  const runtime =
    /^(?:vpce-[a-z0-9-]+\.)?bedrock-runtime(-fips)?\.([^.]+)\.(?:vpce\.)?amazonaws\.com\.?$/.exec(
      host,
    )
  const region = runtime?.[2] ?? /^bedrock-mantle\.([^.]+)\.api\.aws\.?$/.exec(host)?.[1]
  if (!region) return undefined
  return { region, service: runtime ? 'bedrock' : 'bedrock-mantle', fips: !!runtime?.[1] }
}

export function parseBedrockEndpoint(baseUrl: string, endpointPath = '') {
  let url: URL
  try {
    url = new URL(baseUrl)
  } catch {
    return undefined
  }
  const endpoint = bedrockHost(url.hostname)
  if (!endpoint) return undefined
  const path = url.pathname.replace(/\/+$/, '') + endpointPath
  return {
    ...endpoint,
    gateway:
      endpoint.service === 'bedrock' && !endpoint.fips && /^\/gateway\/[a-zA-Z0-9_-]+\//.test(path),
  }
}

export function mantlePrefix(values: CreateModelProviderFormValues) {
  return values.mantlePrefix ?? (values.bedrockAPI === 'openai-responses' ? '/openai/v1' : '/v1')
}

export function bedrockTarget(values: CreateModelProviderFormValues) {
  const region = values.region.trim()
  const api = apiFormatOption(values.bedrockAPI)
  if (!api || !awsRegionPattern.test(region)) return null
  const runtime = values.bedrockEndpoint === 'runtime'
  const host = runtime
    ? `bedrock-runtime.${region}.amazonaws.com`
    : `bedrock-mantle.${region}.api.aws`
  const prefix =
    api.value === 'anthropic-messages'
      ? '/anthropic/v1'
      : runtime
        ? '/openai/v1'
        : mantlePrefix(values)
  return {
    apiFormat: api.value,
    baseUrl: `https://${host}${prefix}`,
    path: api.path,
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
