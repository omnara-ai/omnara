import { useEffect, useEffectEvent } from 'react'

const mac = /Macintosh|iPhone|iPad|iPod/.test(navigator.userAgent)
export const assistantShortcut = mac ? 'Meta+K' : 'Control+K'

export function useAssistantShortcut(enabled: boolean, toggle: (from: HTMLElement | null) => void) {
  const togglePanel = useEffectEvent(toggle)
  useEffect(() => {
    if (!enabled) return
    function onKeyDown(event: KeyboardEvent) {
      if (event.key.toLowerCase() !== 'k' || event.defaultPrevented || event.isComposing) return
      const modifier = mac ? event.metaKey && !event.ctrlKey : event.ctrlKey && !event.metaKey
      if (!modifier || event.altKey || event.shiftKey) return
      const focused = document.activeElement
      if (focused?.closest('dialog:modal,[role="dialog"],[role="alertdialog"]')) return
      event.preventDefault()
      if (!event.repeat)
        togglePanel(focused instanceof HTMLElement && focused !== document.body ? focused : null)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => {
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [enabled])
}
