import { latestAgentTurnID } from '@omnara/react'
import type { AgentEvent } from '@omnara/sdk'

import { isViewOnlyControl } from '@/lib/dashboard-page'

import {
  actionRegion,
  describeOnPage,
  guidanceScope,
  isOnPage,
  lineIdentity,
  outsideViewportWhenFirstRead,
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

interface SeenLine {
  text: string
  element?: WeakRef<Element>
  scope?: WeakRef<Element>
}

interface Target extends SeenLine {
  element: WeakRef<Element>
  line: string
  clickable: boolean
  href: string | undefined
  row: string
  checks: PageContext[] | undefined
}

function hrefOf(element: Element) {
  return element instanceof HTMLAnchorElement ? element.href : undefined
}

type PageContext = ReturnType<typeof captureContext>

function captureContext(area: Element, lines: PageLine[], skip?: (element: Element) => boolean) {
  const where = new WeakRef(area)
  const controls = new WeakSet<Element>()
  const seen: SeenLine[] = lines.map(({ text, scope, target }) => {
    if (target?.clickable) controls.add(target.element)
    const identity = lineIdentity(target)
    return { text, scope: scope && new WeakRef(scope), element: identity && new WeakRef(identity) }
  })
  return {
    has: (element: Element) => controls.has(element),
    unchanged(scope?: Element) {
      const region = where.deref()
      return region != null && sameLines(seen, readPage(region, skip).lines, scope)
    },
  }
}

function publish() {
  const root = pageRoot()
  const byRef = new Map<string, Target>()
  const full = readPage(root)
  const whole = captureContext(root, full.lines)
  const viewport = full.truncated ? outsideViewportWhenFirstRead() : undefined
  const shown = viewport ? readPage(root, viewport).lines : full.lines
  const page = viewport ? [whole, captureContext(root, shown, viewport)] : [whole]
  const regions = new WeakMap<Element, PageContext>()
  function checksFor(element: Element) {
    if (whole.has(element)) return page
    const region = actionRegion(element)
    if (region == null || region === root) return undefined
    const local = regions.get(region) ?? captureContext(region, readPage(region).lines)
    regions.set(region, local)
    return local.has(element) ? [...page, local] : undefined
  }
  const outline = shown.map(({ text, target, scope }) => {
    if (target == null) return text
    const { element, clickable, offScreen } = target
    const [random] = crypto.getRandomValues(new BigUint64Array(1))
    const ref = `e${String(random)}`
    const line = `${text}${offScreen ? ' (off-screen)' : ''} [${ref}]`
    byRef.set(ref, {
      element: new WeakRef(element),
      scope: scope && new WeakRef(scope),
      line: line.trim(),
      text: text.trim(),
      clickable,
      href: hrefOf(element),
      row: rowContext(element),
      checks: clickable && !isViewOnlyControl(element) ? checksFor(element) : undefined,
    })
    return line
  })
  return { root: new WeakRef(root), outline: outline.join('\n'), byRef }
}

function sameLines(seen: SeenLine[], now: PageLine[], scope?: Element) {
  if (scope != null) {
    seen = seen.filter((line) => line.scope?.deref() === scope)
    now = now.filter((line) => line.scope === scope)
  }
  return (
    seen.length === now.length &&
    seen.every((line, index) => {
      const current = now[index]
      if (!current || line.text !== current.text) return false
      const identity = lineIdentity(current.target)
      return identity == null ? line.element == null : line.element?.deref() === identity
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
          'This item can be highlighted. Choose a control from the outline below to click.',
        )
      }
      const element = target.element.deref()
      const root = pageRoot()
      if (!element || root !== view.root.deref() || !isOnPage(element, root)) {
        throw new SnapshotChanged()
      }
      const viewOnly = isViewOnlyControl(element)
      if (
        describeOnPage(element) !== target.text ||
        hrefOf(element) !== target.href ||
        (!viewOnly && rowContext(element) !== target.row)
      ) {
        throw new SnapshotChanged()
      }
      const scope = guidanceScope(element)
      if (!viewOnly && (target.scope ? target.scope.deref() : null) !== scope) {
        throw new SnapshotChanged()
      }
      const pointingInForm = how === 'point' && target.clickable && scope != null
      if (!viewOnly && (how === 'click' || pointingInForm)) {
        if (target.checks == null) {
          throw new SnapshotChanged(
            'This page is too large to verify the controls around this item. Ask the user to click it.',
          )
        }
        const checkedScope = pointingInForm ? scope : undefined
        if (!target.checks.every((context) => context.unchanged(checkedScope))) {
          throw new SnapshotChanged(
            pointingInForm
              ? 'The form changed. Check the current selection before guiding the user.'
              : 'The surrounding page changed. Choose the control again below. If the page keeps changing, point to it for the user.',
          )
        }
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

export function releasePreviousPages(inputs: Map<string, CapturedPage>, events: AgentEvent[]) {
  const activeTurn = latestAgentTurnID(events)
  for (const event of events) {
    if (
      event.event_kind === 'agent_input' &&
      event.input_idempotency_key != null &&
      event.turn_id !== activeTurn
    ) {
      inputs.delete(event.input_idempotency_key)
    }
  }
}
