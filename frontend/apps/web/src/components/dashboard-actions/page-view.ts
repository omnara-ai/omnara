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
  form: WeakRef<HTMLFormElement> | null
  line: string
  clickable: boolean
  href: string | undefined
  row: string
  checks: { unchanged: PageContext[]; pressable: boolean } | undefined
}

function hrefOf(element: Element) {
  return element instanceof HTMLAnchorElement ? element.href : undefined
}

type PageContext = ReturnType<typeof captureContext>

function captureContext(
  area: Element,
  { lines, truncated }: ReturnType<typeof readPage>,
  skip?: (element: Element) => boolean,
) {
  const where = new WeakRef(area)
  const seen: SeenLine[] = lines.map(({ text, scope, target }) => {
    const identity = lineIdentity(target)
    return { text, scope: scope && new WeakRef(scope), element: identity && new WeakRef(identity) }
  })
  return (scope?: Element) => {
    const region = where.deref()
    if (region == null) return false
    const now = readPage(region, skip)
    return (scope != null || now.truncated === truncated) && sameLines(seen, now.lines, scope)
  }
}

function submittedForm(element: Element) {
  if (element instanceof HTMLButtonElement) return element.type === 'submit' ? element.form : null
  if (element instanceof HTMLInputElement && ['submit', 'image'].includes(element.type)) {
    return element.form
  }
  return null
}

function isNativeChoice(element: Element) {
  return (
    element instanceof HTMLSelectElement ||
    (element instanceof HTMLInputElement && ['checkbox', 'radio'].includes(element.type))
  )
}

function publish() {
  const root = pageRoot()
  const byRef = new Map<string, Target>()
  const full = readPage(root)
  const whole = captureContext(root, full)
  const fullControls = new Set(
    full.lines.flatMap(({ target }) => (target?.clickable ? [target.element] : [])),
  )
  const viewport = full.truncated ? outsideViewportWhenFirstRead() : undefined
  const shown = viewport ? readPage(root, viewport) : full
  const page = viewport ? [whole, captureContext(root, shown, viewport)] : [whole]
  const regions = new WeakMap<Element, { unchanged: PageContext; complete: boolean }>()
  function checksFor(element: Element, form: HTMLFormElement | null) {
    if (form != null && !root.contains(form)) return { unchanged: page, pressable: false }
    const owner = full.truncated ? (form ?? guidanceScope(element)) : null
    const region = owner ?? (fullControls.has(element) ? null : actionRegion(element))
    const independent = owner == null || isNativeChoice(element)
    if (region == null || region === root) return { unchanged: page, pressable: independent }
    let local = regions.get(region)
    if (local == null) {
      const read = readPage(region)
      local = { unchanged: captureContext(region, read), complete: !read.truncated }
      regions.set(region, local)
    }
    return { unchanged: [...page, local.unchanged], pressable: independent || local.complete }
  }
  const outline = shown.lines.map(({ text, target, scope }) => {
    if (target == null) return text
    const { element, clickable, offScreen } = target
    const form = submittedForm(element)
    const [random] = crypto.getRandomValues(new BigUint64Array(1))
    const ref = `e${String(random)}`
    const line = `${text}${offScreen ? ' (off-screen)' : ''} [${ref}]`
    byRef.set(ref, {
      element: new WeakRef(element),
      form: form && new WeakRef(form),
      scope: scope && new WeakRef(scope),
      line: line.trim(),
      text: text.trim(),
      clickable,
      href: hrefOf(element),
      row: rowContext(element),
      checks: clickable && !isViewOnlyControl(element) ? checksFor(element, form) : undefined,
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
        (how === 'click' &&
          (target.form ? target.form.deref() : null) !== submittedForm(element)) ||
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
        if (target.checks == null) throw new SnapshotChanged()
        if (how === 'click' && !target.checks.pressable) {
          throw new SnapshotChanged(
            'This form could not be checked in full before pressing. Point to the control and ask the user to press it.',
          )
        }
        const checkedScope = pointingInForm ? scope : undefined
        if (!target.checks.unchanged.every((unchanged) => unchanged(checkedScope))) {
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
