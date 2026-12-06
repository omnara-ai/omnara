import type { AgentEvent } from '@omnara/sdk'

import { pageSnapshot } from './page-snapshot'

export class PageChanged extends Error {}

export function capturePage(location: () => string) {
  let route = location()
  let targets = new WeakMap<Element, { line: string; href?: string }>()
  const read = () => {
    targets = new WeakMap()
    return pageSnapshot((element, line) => {
      targets.set(element, {
        line,
        href: element instanceof HTMLAnchorElement ? element.href : undefined,
      })
    })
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
    checkTarget(element: Element) {
      checkRoute()
      const target = targets.get(element)
      const normalize = (text: string) => text.replaceAll(' (off-screen)', '')
      if (
        target == null ||
        !outline.split('\n').includes(target.line) ||
        normalize(outline) !== normalize(pageSnapshot()) ||
        (element instanceof HTMLAnchorElement && target.href !== element.href)
      ) {
        throw new PageChanged()
      }
    },
    click(action: () => void) {
      checkRoute()
      action()
      route = location()
    },
    refresh() {
      checkRoute()
      outline = read()
      return outline
    },
  }
}

export type CapturedPage = ReturnType<typeof capturePage>

export function releaseFinishedPages(
  inputs: Map<string, CapturedPage>,
  events: AgentEvent[],
  isWorking: boolean,
) {
  const activeTurn = isWorking ? events.at(-1)?.turn_id : undefined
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
