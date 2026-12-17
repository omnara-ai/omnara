import { Button } from '@/components/ui/button'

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
