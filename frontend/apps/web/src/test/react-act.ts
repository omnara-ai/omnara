import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach } from 'vitest'

declare global {
  var IS_REACT_ACT_ENVIRONMENT: boolean | undefined
}

export function enableReactActEnvironment(): () => void {
  const previous = globalThis.IS_REACT_ACT_ENVIRONMENT
  globalThis.IS_REACT_ACT_ENVIRONMENT = true
  return () => {
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous
  }
}

export function setupTestRoot() {
  let mounted: { root: Root; container: HTMLDivElement; restore: () => void } | undefined
  beforeEach(() => {
    const restore = enableReactActEnvironment()
    const container = document.createElement('div')
    document.body.append(container)
    mounted = { root: createRoot(container), container, restore }
  })
  afterEach(() => {
    const { root, container, restore } = current()
    mounted = undefined
    act(() => {
      root.unmount()
    })
    container.remove()
    restore()
  })
  function current() {
    if (!mounted) throw new Error('setupTestRoot is only available inside tests')
    return mounted
  }
  return {
    get root() {
      return current().root
    },
    get container() {
      return current().container
    },
  }
}
