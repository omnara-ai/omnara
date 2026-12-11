import type { CodeContent } from '@/components/overview/CodeBlock'

export function inputCommands(input: {
  apiUrl: string
  orgId: string
  projectId: string
  agentId: string
}): Record<'cli' | 'sdk' | 'curl', CodeContent> {
  const message = 'Hi! What can you do?'
  const cli = `npx omnara agents input ${input.agentId} \\
  --org ${input.orgId} \\
  --project ${input.projectId} \\
  --message "${message}"`
  const sdk = `import { bearerToken, createOmnaraClient, sdk } from '@omnara/sdk'

await sdk.createAgentInput({
  client: createOmnaraClient({
    baseUrl: '${input.apiUrl}',
    auth: bearerToken(process.env.OMNARA_TOKEN),
  }),
  path: {
    orgID: '${input.orgId}',
    projectID: '${input.projectId}',
    agentID: '${input.agentId}',
  },
  body: {
    content_blocks: [{ type: 'text', text: '${message}' }],
  },
})`
  const curl = `curl "${input.apiUrl}/orgs/${input.orgId}/projects/${input.projectId}/agents/${input.agentId}/inputs" \\
  -H "Authorization: Bearer $OMNARA_TOKEN" \\
  -H "Content-Type: application/json" \\
  -d '{
    "content_blocks": [{ "type": "text", "text": "${message}" }]
  }'`
  return {
    cli: { code: cli, language: 'shell' },
    sdk: { code: sdk, language: 'typescript' },
    curl: { code: curl, language: 'shell' },
  }
}
