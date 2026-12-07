import { latestAgentTurnID } from '@omnara/react'
import type { AgentEvent } from '@omnara/sdk'

import { isNavigationLink } from '@/lib/dashboard-page'

import {
  clickBlocker,
  controlSelector,
  describeOnPage,
  discardPageRefs,
  pageSnapshot,
  targetSelector,
  topDialog,
} from './page-snapshot'

export class PageChanged extends Error {}
export class SnapshotChanged extends Error {}

export function capturePage(location: () => string) {
  let route = location()
  let dialog: Element | null
  let targets = new WeakMap<Element, { line: string; href?: string; navigation: boolean }>()
  let controls: { line: string; role: string; name: string }[] = []
  const read = () => {
    dialog = topDialog()
    controls = []
    targets = new WeakMap()
    return pageSnapshot((element, line) => {
      const control = controlSelector(element)
      if (control) controls.push({ ...control, line })
      targets.set(element, {
        line,
        href: element instanceof HTMLAnchorElement ? element.href : undefined,
        navigation: isNavigationLink(element),
      })
    })
  }
  function identifies(request: string, line: string) {
    if (request.trim().startsWith('/')) return false
    const { ref, role, name } = targetSelector(request)
    if (ref !== undefined) return line.endsWith(`[${ref}]`)
    const exact = controls.filter(
      (control) => control.name === name && (role === undefined || control.role === role),
    )
    return exact.length === 1 && exact[0]?.line === line
  }
  let outline = read()
  function checkRoute() {
    if (location() !== route) throw new PageChanged()
  }
  return {
    get outline() {
      return outline
    },
    checkRoute,
    checkTarget(element: Element, request?: string) {
      checkRoute()
      const target = targets.get(element)
      if (
        target == null ||
        !outline.split('\n').includes(target.line) ||
        (element instanceof HTMLAnchorElement && target.href !== element.href)
      ) {
        throw new SnapshotChanged()
      }
      const normalize = (text: string) => text.replaceAll(' (off-screen)', '')
      const unchanged =
        target.navigation &&
        isNavigationLink(element) &&
        (request === undefined || identifies(request, target.line))
          ? dialog === topDialog() &&
            clickBlocker(element) !== 'gone' &&
            normalize(describeOnPage(element)) === normalize(target.line)
          : normalize(outline) === normalize(pageSnapshot())
      if (!unchanged) throw new SnapshotChanged()
    },
    click(action: () => void) {
      checkRoute()
      action()
      route = location()
    },
    refresh(resetRefs = false) {
      checkRoute()
      if (resetRefs) discardPageRefs()
      outline = read()
      return outline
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
