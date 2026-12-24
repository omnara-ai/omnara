import { useCallback, useEffect, useEffectEvent, useRef } from 'react'

const mac = /Macintosh|iPhone|iPad|iPod/.test(navigator.userAgent)
export const assistantShortcut = mac ? 'Meta+K' : 'Control+K'

export function useAssistantShortcut(
  enabled: boolean,
  toggle: (from: HTMLElement | null) => boolean,
) {
  const composer = useRef<HTMLTextAreaElement>(null)
  const focusPending = useRef(false)
  const press = useEffectEvent((from: HTMLElement | null) => {
    focusPending.current = false
    if (!toggle(from)) return
    if (composer.current != null) composer.current.focus()
    else focusPending.current = true
  })
  useEffect(() => {
    if (!enabled) return
    function cancelFocus() {
      focusPending.current = false
    }
    function onKeyDown(event: KeyboardEvent) {
      if (event.key.toLowerCase() !== 'k' || event.defaultPrevented || event.isComposing) return
      const modifier = mac ? event.metaKey && !event.ctrlKey : event.ctrlKey && !event.metaKey
      if (!modifier || event.altKey || event.shiftKey) return
      const focused = document.activeElement
      if (focused?.closest('dialog:modal,[role="dialog"],[role="alertdialog"]')) return
      event.preventDefault()
      if (!event.repeat)
        press(focused instanceof HTMLElement && focused !== document.body ? focused : null)
    }
    window.addEventListener('keydown', onKeyDown)
    document.addEventListener('focusin', cancelFocus)
    return () => {
      cancelFocus()
      window.removeEventListener('keydown', onKeyDown)
      document.removeEventListener('focusin', cancelFocus)
    }
  }, [enabled])
  return useCallback((textarea: HTMLTextAreaElement) => {
    if (focusPending.current) textarea.focus()
    focusPending.current = false
    composer.current = textarea
    return () => {
      composer.current = null
    }
  }, [])
}
