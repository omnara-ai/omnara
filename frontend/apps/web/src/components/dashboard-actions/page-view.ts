import { latestAgentTurnID } from '@omnara/react'
import type { AgentEvent } from '@omnara/sdk'

import { isViewOnlyControl } from '@/lib/dashboard-page'

import {
  describeOnPage,
  isOnPage,
  type PageLine,
  pageRoot,
  readPage,
  rowContext,
} from './page-snapshot'

export class PageChanged extends Error {}

export class SnapshotChanged extends Error {
  constructor(why = 'The target changed. Choose a fresh reference from the outline below.') {
    super(why)
  }
}

interface Target {
  element: WeakRef<Element>
  line: string
  text: string
  clickable: boolean
  viewOnly: boolean
  href: string | undefined
  row: string
}

function hrefOf(element: Element) {
  return element instanceof HTMLAnchorElement ? element.href : undefined
}

interface SeenLine {
  text: string
  element?: WeakRef<Element>
}

function publish() {
  const root = pageRoot()
  const byRef = new Map<string, Target>()
  const lines: SeenLine[] = []
  const outline = readPage(root).map(({ text, target }) => {
    if (target == null) {
      lines.push({ text })
      return text
    }
    const { element, clickable, offScreen } = target
    const [random] = crypto.getRandomValues(new BigUint64Array(1))
    const ref = `e${String(random)}`
    const line = `${text}${offScreen ? ' (off-screen)' : ''} [${ref}]`
    const node = new WeakRef(element)
    lines.push({ text, element: node })
    byRef.set(ref, {
      element: node,
      line: line.trim(),
      text: text.trim(),
      clickable,
      viewOnly: isViewOnlyControl(element),
      href: hrefOf(element),
      row: rowContext(element),
    })
    return line
  })
  return { root: new WeakRef(root), lines, outline: outline.join('\n'), byRef }
}

function sameLines(seen: SeenLine[], now: PageLine[]) {
  return (
    seen.length === now.length &&
    seen.every((line, index) => {
      const current = now[index]
      if (!current || line.text !== current.text) return false
      return current.target == null
        ? line.element == null
        : line.element?.deref() === current.target.element
    })
  )
}

export function capturePage(location: () => string) {
  let route = location()
  let view = publish()
  function checkRoute() {
    if (location() !== route) throw new PageChanged()
  }
  return {
    get outline() {
      return view.outline
    },
    checkRoute,
    resolve(request: string, how: 'click' | 'point'): Element {
      checkRoute()
      const wanted = request.trim()
      const ref = /^e\d+$/.test(wanted) ? wanted : /\[(e\d+)\]$/.exec(wanted)?.[1]
      if (ref == null)
        throw new SnapshotChanged('Copy the target’s reference from the outline below.')
      const target = view.byRef.get(ref)
      if (target == null) throw new SnapshotChanged()
      if (![ref, `[${ref}]`, target.line].includes(wanted)) {
        throw new SnapshotChanged('Copy the whole line exactly, or use the reference alone.')
      }
      if (how === 'click' && !target.clickable) {
        throw new SnapshotChanged(
          'Use point for a heading or plain row, or click a control from the outline below.',
        )
      }
      const element = target.element.deref()
      const root = pageRoot()
      if (!element || root !== view.root.deref() || !isOnPage(element, root)) {
        throw new SnapshotChanged()
      }
      if (
        target.viewOnly !== isViewOnlyControl(element) ||
        describeOnPage(element) !== target.text ||
        hrefOf(element) !== target.href ||
        (!target.viewOnly && rowContext(element) !== target.row)
      ) {
        throw new SnapshotChanged()
      }
      if (!target.viewOnly && how === 'click' && !sameLines(view.lines, readPage(root))) {
        throw new SnapshotChanged(
          'The surrounding page changed. Point to the control so the user can click it.',
        )
      }
      return element
    },
    click(action: () => void) {
      checkRoute()
      action()
      route = location()
    },
    refresh() {
      checkRoute()
      view = publish()
      return view.outline
    },
  }
}

export type CapturedPage = ReturnType<typeof capturePage>
export type ClickReceipts = Map<string, { what: string; page: CapturedPage }>

export function releasePreviousPages(
  inputs: Map<string, CapturedPage>,
  clicks: ClickReceipts,
  events: AgentEvent[],
) {
  const activeTurn = latestAgentTurnID(events)
  for (const event of events) {
    if (event.event_kind === 'tool_result') clicks.delete(event.tool_call_id)
    if (
      event.event_kind === 'agent_input' &&
      event.input_idempotency_key != null &&
      event.turn_id !== activeTurn
    ) {
      inputs.delete(event.input_idempotency_key)
    }
  }
  if (clicks.size === 0) return
  const pages = new Set(inputs.values())
  for (const [id, click] of clicks) {
    if (!pages.has(click.page)) clicks.delete(id)
  }
}
