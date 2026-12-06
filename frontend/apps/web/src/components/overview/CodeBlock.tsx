import { Suspense, useEffect, useLayoutEffect, useRef, useState } from 'react'

import { ArrowRight, CheckIcon, CopyIcon, XIcon } from '@/components/icons'
import { type CodeLanguage, Highlighted } from '@/components/overview/highlight'
import { Button } from '@/components/ui/button'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { cn } from '@/lib/utils'

export const terminalHint = 'Copy and run in your terminal'
export const nodeHint = 'Copy and run in Node'

export interface CodeContent {
  code: string
  language: CodeLanguage
}

export interface CodeTab {
  value: string
  label: string
  content: CodeContent
  hint?: string
}

const codePanelClass =
  'bg-card/70 relative overflow-hidden rounded-2xl shadow-[0_10px_32px_-20px_rgba(0,0,0,0.14)] backdrop-blur-md'

export const panelHintClass =
  'text-primary items-center gap-1 text-[12px] dark:text-[color-mix(in_oklab,var(--primary)_60%,white)]'

export const tabTriggerClass =
  'text-muted-foreground hover:text-foreground data-[state=active]:bg-foreground/10! data-[state=active]:text-foreground! dark:data-[state=active]:bg-foreground/15! data-[state=active]:shadow-xs h-9 shrink-0 rounded-md px-3 text-[12.5px] font-medium transition-[color,background-color] after:hidden sm:h-7'

function CodePanelRing() {
  return (
    <div
      aria-hidden="true"
      className="code-panel-ring pointer-events-none absolute inset-0 rounded-2xl"
    />
  )
}

function useMeasuredHeight() {
  const ref = useRef<HTMLDivElement>(null)
  const [height, setHeight] = useState<number>()
  useLayoutEffect(() => {
    const element = ref.current
    if (!element) return
    const update = () => {
      setHeight(element.offsetHeight)
    }
    update()
    const observer = new ResizeObserver(update)
    observer.observe(element)
    return () => {
      observer.disconnect()
    }
  }, [])
  return { ref, height }
}

type CopyState = 'idle' | 'copied' | 'failed'

const copyLabels = {
  idle: (label: string) => `Copy ${label}`,
  copied: (label: string) => `Copied ${label}`,
  failed: (label: string) => `Could not copy ${label}`,
} satisfies Record<CopyState, (label: string) => string>

export function CopyButton({ text, label }: { text: string; label: string }) {
  const [state, setState] = useState<CopyState>('idle')

  useEffect(() => {
    if (state === 'idle') return
    const timer = window.setTimeout(() => {
      setState('idle')
    }, 2000)
    return () => {
      window.clearTimeout(timer)
    }
  }, [state])
  return (
    <Button
      type="button"
      variant="ghost"
      size="icon"
      className={cn(
        'text-muted-foreground hover:text-foreground size-10 sm:size-8',
        state === 'failed' && 'text-destructive hover:text-destructive',
      )}
      aria-label={copyLabels[state](label)}
      onClick={() => {
        navigator.clipboard.writeText(text).then(
          () => {
            setState('copied')
          },
          () => {
            setState('failed')
          },
        )
      }}
    >
      {state === 'copied' ? <CheckIcon /> : state === 'failed' ? <XIcon /> : <CopyIcon />}
    </Button>
  )
}

function Code({ content, className }: { content: CodeContent; className?: string }) {
  return (
    <pre
      className={cn(
        'code-highlight text-foreground/85 overflow-x-auto px-4 py-4 font-mono text-[12.5px] leading-[1.8] whitespace-pre sm:px-6 sm:py-5',
        className,
      )}
    >
      <Suspense fallback={content.code}>
        <Highlighted code={content.code} language={content.language} />
      </Suspense>
    </pre>
  )
}

export function CodeBlock({
  content,
  label,
  className,
}: {
  content: CodeContent
  label: string
  className?: string
}) {
  return (
    <div className={cn(codePanelClass, className)}>
      <CodePanelRing />
      <div className="absolute top-2 right-2.5">
        <CopyButton text={content.code} label={label} />
      </div>
      <div className="pr-12 sm:pr-14">
        <Code content={content} />
      </div>
    </div>
  )
}

export function CodeTabsBlock({
  tabs,
  label,
  className,
}: {
  tabs: CodeTab[]
  label: string
  className?: string
}) {
  const [value, setValue] = useState(tabs[0]?.value ?? '')
  const active = tabs.find((tab) => tab.value === value) ?? tabs[0]
  const { ref: bodyRef, height: bodyHeight } = useMeasuredHeight()
  return (
    <div className={cn(codePanelClass, className)}>
      <CodePanelRing />
      <Tabs value={value} onValueChange={setValue}>
        <div className="flex flex-col items-stretch gap-2 py-2 pr-2.5 pl-2.5 sm:flex-row sm:items-center sm:justify-between">
          <TabsList
            variant="line"
            aria-label={label}
            className="w-full max-w-full justify-start gap-1 overflow-x-auto p-0 sm:w-fit"
          >
            {tabs.map((tab) => (
              <TabsTrigger key={tab.value} value={tab.value} className={tabTriggerClass}>
                {tab.label}
              </TabsTrigger>
            ))}
          </TabsList>
          <div className="flex items-center gap-1.5 self-end sm:self-auto">
            {active?.hint && (
              <span className={cn(panelHintClass, 'hidden sm:flex')}>
                {active.hint}
                <ArrowRight className="size-3.5" aria-hidden="true" />
              </span>
            )}
            {active && <CopyButton text={active.content.code} label={active.label.toLowerCase()} />}
          </div>
        </div>
        <div className="code-panel-body overflow-hidden" style={{ height: bodyHeight }}>
          <div ref={bodyRef}>
            {active && (
              <TabsContent value={active.value}>
                <Code content={active.content} className="pt-1 pb-4 sm:pt-1 sm:pb-5" />
              </TabsContent>
            )}
          </div>
        </div>
      </Tabs>
    </div>
  )
}
