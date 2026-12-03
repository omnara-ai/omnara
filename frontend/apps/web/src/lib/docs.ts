export const DOCS_BASE_URL = 'https://docs.omnara.com'

export function docsUrl(path: string) {
  return `${DOCS_BASE_URL}/${path}`
}

export const guides = {
  agents: 'agents/overview',
  agentCommunication: 'tools/built-in#agents-and-subagents',
  agentProfiles: 'agents/configuration',
  apiTokens: 'api/authentication',
  costs: 'organization/costs',
  machinePools: 'machines/pools',
  machines: 'machines/connect',
  members: 'organization/members',
  memory: 'agents/configuration#memory-stores',
  modelProviders: 'organization/model-providers',
  secrets: 'organization/secrets',
  skills: 'tools/skills',
} as const

export type Guide = (typeof guides)[keyof typeof guides]
