import { useState } from 'react'

import { CheckIcon, CopyIcon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { useWebConfig } from '@/lib/web-config'

function setupPrompt(configuredAPIURL?: string) {
  const { origin } = window.location
  const prompt = 'Read https://www.omnara.com/SKILL.md and follow it to set up my Omnara agent.'
  if (origin === 'https://app.omnara.com') return prompt
  const apiURL = configuredAPIURL ?? `${origin}/api/v1`
  return `${prompt} My Omnara server is ${origin}. First run \`npx omnara logout\`, then \`npx omnara config --api-url ${apiURL} --issuer-url ${origin}\`. Use only that server, including for MCP tools and links.`
}

const labels = {
  idle: 'Copy setup prompt',
  copied: 'Copied',
  failed: 'Could not copy',
}

export function CopySetupPrompt() {
  const { data: webConfig } = useWebConfig()
  const [state, setState] = useState<keyof typeof labels>('idle')
  async function copy() {
    try {
      await navigator.clipboard.writeText(setupPrompt(webConfig?.apiURL))
      setState('copied')
    } catch {
      setState('failed')
    }
  }
  return (
    <div className="text-muted-foreground flex flex-wrap items-center justify-center gap-3 text-sm">
      Using a coding agent?
      <Button
        variant="outline"
        size="sm"
        icon={state === 'copied' ? <CheckIcon /> : <CopyIcon />}
        onClick={() => void copy()}
      >
        {labels[state]}
      </Button>
    </div>
  )
}
