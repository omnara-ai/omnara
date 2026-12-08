import { ClaudeLogo, CodexLogo, CursorLogo } from '@/components/overview/codingAppLogos'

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

export function CodingAppLinks() {
  return (
    <div
      role="group"
      aria-label="Open in a desktop coding app"
      className="hidden gap-3 [@media(hover:hover)_and_(pointer:fine)]:flex"
    >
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
  )
}
