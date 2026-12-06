import { ClaudeLogo, CodexLogo, CursorLogo } from '@/components/overview/codingAppLogos'
import { Button } from '@/components/ui/button'

const prompt = encodeURIComponent(
  'Read https://www.omnara.com/SKILL.md and follow it to set up my Omnara agent.',
)
const codingApps = [
  { name: 'Claude Code', Icon: ClaudeLogo, href: `claude://code/new?q=${prompt}` },
  { name: 'Codex', Icon: CodexLogo, href: `codex://threads/new?prompt=${prompt}` },
  {
    name: 'Cursor',
    Icon: CursorLogo,
    href: `cursor://anysphere.cursor-deeplink/prompt?text=${prompt}`,
  },
]

const starterPrompts = ['What is Omnara?', 'Help me build an agent']

export function AssistantWelcome({
  canAsk,
  disabled,
  ask,
}: {
  canAsk: boolean
  disabled: boolean
  ask: (text: string) => void
}) {
  return (
    <div className="m-auto flex flex-col items-center gap-4 py-6 text-center">
      <div aria-label="Open in a coding agent" className="flex gap-3">
        {codingApps.map(({ name, Icon, href }) => (
          <a
            className="text-muted-foreground hover:text-foreground flex items-center gap-1.5 text-xs"
            href={href}
            key={name}
          >
            <Icon className="size-4 fill-current" aria-hidden="true" />
            {name}
          </a>
        ))}
      </div>
      <p className="font-medium">How can I help?</p>
      {canAsk && (
        <div className="flex flex-wrap justify-center gap-2">
          {starterPrompts.map((prompt) => (
            <Button
              key={prompt}
              variant="outline"
              size="sm"
              disabled={disabled}
              onClick={() => {
                ask(prompt)
              }}
            >
              {prompt}
            </Button>
          ))}
        </div>
      )}
    </div>
  )
}
