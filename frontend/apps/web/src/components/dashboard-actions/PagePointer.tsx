import { Tooltip } from '@base-ui/react/tooltip'
import { useEffectEvent, useLayoutEffect } from 'react'

import type { PagePointer as Pointer } from './page-actions'

export function PagePointer({
  pointer,
  onDismiss,
}: {
  pointer: Pointer | null
  onDismiss: () => void
}) {
  const dismiss = useEffectEvent(onDismiss)
  useLayoutEffect(() => {
    if (pointer == null) return
    const { element } = pointer
    element.setAttribute('data-assistant-point', '')
    const timer = setTimeout(() => {
      dismiss()
    }, 30_000)
    const listeners = new AbortController()
    const options = { capture: true, signal: listeners.signal }
    function dismissOutside(event: Event) {
      if (event.target instanceof Element && !event.target.closest('[data-assistant-surface]'))
        dismiss()
    }
    window.addEventListener('pointerdown', dismissOutside, options)
    window.addEventListener(
      'keydown',
      (event) => {
        if (event.key === 'Escape') dismissOutside(event)
      },
      options,
    )
    return () => {
      element.removeAttribute('data-assistant-point')
      clearTimeout(timer)
      listeners.abort()
    }
  }, [pointer])
  if (!pointer?.note) return null
  const dialog = pointer.element.closest<HTMLElement>('dialog,[role="dialog"],[role="alertdialog"]')
  return (
    <Tooltip.Root open>
      <Tooltip.Portal container={dialog ?? document.body} data-assistant-surface>
        <Tooltip.Positioner
          anchor={pointer.element}
          positionMethod="fixed"
          align="start"
          sideOffset={6}
          className="pointer-events-none z-30 data-[anchor-hidden]:invisible"
        >
          <p
            role="status"
            className="bg-primary text-primary-foreground w-max max-w-64 rounded-md px-2.5 py-1.5 text-xs font-medium shadow-md"
          >
            {pointer.note}
          </p>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  )
}
